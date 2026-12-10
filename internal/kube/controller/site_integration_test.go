//go:build integration

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	"github.com/skupperproject/skupper/internal/kube/grants"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	"github.com/skupperproject/skupper/internal/network"
	"github.com/skupperproject/skupper/internal/qdr"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type siteMutations struct {
	next    http.RoundTripper
	writes  *atomic.Int64
	applies *atomic.Int64
	before  func(*http.Request) error
	after   func(*http.Request, *http.Response)
}

func (c siteMutations) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case "POST", "PUT", "PATCH", "DELETE":
		c.writes.Add(1)
	}
	if req.Method == "PATCH" && req.Header.Get("Content-Type") == "application/apply-patch+yaml" {
		c.applies.Add(1)
	}
	if c.before != nil {
		if err := c.before(req); err != nil {
			return nil, err
		}
	}
	response, err := c.next.RoundTrip(req)
	if err == nil && c.after != nil {
		c.after(req, response)
	}
	return response, err
}

type siteHeldWatch struct {
	io.ReadCloser
	ctx     context.Context
	release <-chan struct{}
}

func (w siteHeldWatch) Read(p []byte) (int, error) {
	n, err := w.ReadCloser.Read(p)
	if n > 0 {
		select {
		case <-w.release:
		case <-w.ctx.Done():
			return 0, w.ctx.Err()
		}
	}
	return n, err
}

func TestRealAPISiteOwnerObservationLag(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	ctx := context.Background()
	admin, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	for _, namespace := range []string{"controller", "test"} {
		_, err := admin.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	var writes, applies, creates, deletes atomic.Int64
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return siteMutations{next: next, writes: &writes, applies: &applies, before: func(req *http.Request) error {
			if req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/routeraccesses") {
				creates.Add(1)
			}
			if req.Method == "DELETE" {
				deletes.Add(1)
			}
			return nil
		}, after: func(req *http.Request, response *http.Response) {
			if req.URL.Query().Get("watch") == "true" && strings.HasSuffix(req.URL.Path, "/routeraccesses") {
				response.Body = siteHeldWatch{ReadCloser: response.Body, ctx: req.Context(), release: release}
			}
		}}
	}
	clients, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	c, err := NewController(clients, routingConfig(&securedaccess.Config{EnabledAccessTypes: []string{"local"}}))
	assert.NilError(t, err)
	stop := make(chan struct{})
	assert.NilError(t, c.init(stop))
	c.eventProcessor.Start(stop)
	defer func() { unblock(); close(stop); c.eventProcessor.Stop() }()
	until := func(description string, check func() bool) {
		t.Helper()
		assert.NilError(t, wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 15*time.Second, true, func(context.Context) (bool, error) { return check(), nil }), description)
	}
	_, err = admin.Skupper.SkupperV2alpha1().Sites("test").Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}, Spec: skupperv2alpha1.SiteSpec{LinkAccess: "default"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	until("exposure observed independently of its author", func() bool {
		observed, err := c.siteScope.Caches.Accesses.ListNamespace("test")
		return err == nil && len(observed) != 0
	})
	accesses := admin.Skupper.SkupperV2alpha1().SecuredAccesses("test")
	first, err := accesses.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	until("multiple passes with unobserved author", func() bool {
		c.eventProcessor.Enqueue(c.siteScope, "test")
		return creates.Load() >= 3
	})
	authors, err := c.siteScope.Caches.RouterAccesses.ListNamespace("test")
	assert.NilError(t, err)
	assert.Equal(t, len(authors), 0, "the watch is held, not merely slow")
	assert.Equal(t, deletes.Load(), int64(0), "cache absence must never delete an exposure")
	unblock()
	until("author observation and Site convergence", func() bool {
		s, _ := admin.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
		return s != nil && meta.IsStatusConditionTrue(s.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
	})
	last, err := accesses.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, last.UID, first.UID)
	assert.Equal(t, deletes.Load(), int64(0))
	t.Logf("held author: POST attempts=%d DELETEs=%d stable SecuredAccess UID=%s", creates.Load(), deletes.Load(), last.UID)
}

func TestRealAPISiteWriteConflictStatus(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	admin, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	ctx := context.Background()
	for _, namespace := range []string{"controller", "test"} {
		_, err := admin.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	deployments := admin.Kube.AppsV1().Deployments("test")
	path := "/apis/apps/v1/namespaces/test/deployments"
	var createRace, updateRace atomic.Bool
	createRace.Store(true)
	var writes, applies, createsRejected, updatesRejected, falseRaceStatuses, invalidBodies atomic.Int64
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return siteMutations{next: next, writes: &writes, applies: &applies,
			before: func(req *http.Request) error {
				if req.Method == "POST" && req.URL.Path == path && createRace.CompareAndSwap(true, false) {
					body, err := req.GetBody()
					if err != nil {
						return err
					}
					defer body.Close()
					var desired appsv1.Deployment
					if err := json.NewDecoder(body).Decode(&desired); err != nil {
						return err
					}
					// Persist the exact owned output before this stale create reaches the API.
					_, err = deployments.Create(ctx, &desired, metav1.CreateOptions{FieldManager: "skupper-controller"})
					return err
				}
				if req.Method == "PATCH" && req.URL.Path == path+"/skupper-router" && updateRace.CompareAndSwap(true, false) {
					current, err := deployments.Get(ctx, "skupper-router", metav1.GetOptions{})
					if err != nil {
						return err
					}
					current.Status.ObservedGeneration++
					_, err = deployments.UpdateStatus(ctx, current, metav1.UpdateOptions{})
					return err
				}
				return nil
			},
			after: func(req *http.Request, response *http.Response) {
				if response.StatusCode == http.StatusConflict && strings.HasPrefix(req.URL.Path, path) {
					if req.Method == "POST" {
						createsRejected.Add(1)
					} else if req.Method == "PATCH" {
						updatesRejected.Add(1)
					}
				}
				if req.Method != "PUT" || !strings.HasSuffix(req.URL.Path, "/status") || response.StatusCode != http.StatusOK {
					return
				}
				body, err := req.GetBody()
				if err != nil {
					invalidBodies.Add(1)
					return
				}
				defer body.Close()
				var written struct {
					Status struct{ Conditions []metav1.Condition }
				}
				if json.NewDecoder(body).Decode(&written) != nil {
					invalidBodies.Add(1)
				}
				condition := meta.FindStatusCondition(written.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
				if condition != nil && condition.Status == metav1.ConditionFalse &&
					(strings.Contains(condition.Message, "already exists") || strings.Contains(condition.Message, "the object has been modified")) {
					falseRaceStatuses.Add(1)
				}
			},
		}
	}
	clients, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	metrics := &routingMetrics{}
	c, err := NewController(clients, routingConfig(&securedaccess.Config{EnabledAccessTypes: []string{"local"}}), watchers.WithMetricsProvider(metrics))
	assert.NilError(t, err)
	stop := make(chan struct{})
	assert.NilError(t, c.init(stop))
	c.eventProcessor.Start(stop)
	defer func() { close(stop); c.eventProcessor.Stop() }()
	until := func(description string, check func() bool) {
		t.Helper()
		assert.NilError(t, wait.PollUntilContextTimeout(ctx, 10*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
			return check(), nil
		}), description)
	}
	api := admin.Skupper.SkupperV2alpha1()
	_, err = api.Sites("test").Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	_, err = api.Listeners("test").Create(ctx, &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "listen"}, Spec: skupperv2alpha1.ListenerSpec{Host: "listen", Port: 8080, RoutingKey: "key"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	generation := int64(1)
	configured := func() bool {
		current, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		if err != nil {
			return false
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
		return condition != nil && condition.Status == metav1.ConditionTrue && condition.ObservedGeneration == generation
	}
	until("AlreadyExists retries and converges", func() bool { return createsRejected.Load() > 0 && metrics.siteRetries.Load() > 0 && configured() })
	assert.Equal(t, falseRaceStatuses.Load(), int64(0))

	retries := metrics.siteRetries.Load()
	updateRace.Store(true)
	current, err := deployments.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Status.ObservedGeneration++
	_, err = deployments.UpdateStatus(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	until("resourceVersion conflict retries", func() bool { return updatesRejected.Load() > 0 && metrics.siteRetries.Load() > retries })
	definition, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
	assert.NilError(t, err)
	definition.Spec.Settings = map[string]string{"router-data-connection-count": "2"}
	definition, err = api.Sites("test").Update(ctx, definition, metav1.UpdateOptions{})
	assert.NilError(t, err)
	generation = definition.Generation
	until("fresh generation configures after resourceVersion conflict", configured)
	assert.Equal(t, falseRaceStatuses.Load(), int64(0))

	_, err = deployments.UpdateScale(ctx, "skupper-router", &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "skupper-router"}, Spec: autoscalingv1.ScaleSpec{Replicas: 2}}, metav1.UpdateOptions{FieldManager: "external-scale"})
	assert.NilError(t, err)
	until("SSA field ownership conflict still reports configuration failure", func() bool {
		current, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		if err != nil {
			return false
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
		return condition != nil && condition.Status == metav1.ConditionFalse && strings.Contains(condition.Message, "conflict with") && strings.Contains(condition.Message, "replicas")
	})
	_, err = deployments.UpdateScale(ctx, "skupper-router", &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "skupper-router"}, Spec: autoscalingv1.ScaleSpec{Replicas: 1}}, metav1.UpdateOptions{FieldManager: "external-scale"})
	assert.NilError(t, err)
	until("configuration recovers after ownership conflict is resolved", configured)
	assert.Equal(t, invalidBodies.Load(), int64(0))
	assert.Equal(t, falseRaceStatuses.Load(), int64(0))
	t.Logf("real worker: create 409=%d, PATCH 409=%d, retryable-race false statuses=%d", createsRejected.Load(), updatesRejected.Load(), falseRaceStatuses.Load())
}

func TestRealAPISiteCertificateAuthoring(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	raw, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	ctx := context.Background()
	_, err = raw.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "controller"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	for cut := int64(1); cut <= 3; cut++ {
		t.Run(fmt.Sprintf("restart after %d creates", cut), func(t *testing.T) {
			namespace := fmt.Sprintf("cut-%d", cut)
			_, err := raw.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			definition, err := raw.Skupper.SkupperV2alpha1().Sites(namespace).Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			for _, name := range []string{"a", "z"} {
				_, err := raw.Kube.CoreV1().ConfigMaps(namespace).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name,
					Labels: map[string]string{"skupper.io/label-template": "true"}, Annotations: map[string]string{"policy": name}}, Data: map[string]string{"kind": "Certificate"}}, metav1.CreateOptions{})
				assert.NilError(t, err)
			}
			var writes, applies, created, blocked, conflicts, createConflicts, race atomic.Int64
			var paused, collide atomic.Bool
			paused.Store(true)
			certificates := raw.Skupper.SkupperV2alpha1().Certificates(namespace)
			path := "/apis/skupper.io/v2alpha1/namespaces/" + namespace + "/certificates"
			config := rest.CopyConfig(cfg)
			config.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
				return siteMutations{next: next, writes: &writes, applies: &applies,
					before: func(req *http.Request) error {
						if req.Method != "GET" && strings.Contains(req.URL.Path, "/namespaces/"+namespace+"/") && !strings.HasSuffix(req.URL.Path, "/status") && paused.Load() && created.Load() >= cut {
							blocked.Add(1)
							return fmt.Errorf("injected interruption after %d Certificate creates", cut)
						}
						if req.Method == "POST" && req.URL.Path == path && collide.CompareAndSwap(true, false) {
							_, err := certificates.Create(ctx, &skupperv2alpha1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: "skupper-local-ca"}, Spec: skupperv2alpha1.CertificateSpec{Ca: "missing-ca", Subject: "occupied", Server: true}}, metav1.CreateOptions{})
							return err
						}
						if req.Method == "PUT" && req.URL.Path == path+"/skupper-local-server" {
							switch race.Swap(0) {
							case 1:
								current, err := certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
								if err != nil {
									return err
								}
								current.Annotations["external-race"] = "preserved"
								_, err = certificates.Update(ctx, current, metav1.UpdateOptions{})
								return err
							case 2:
								if err := certificates.Delete(ctx, "skupper-local-server", metav1.DeleteOptions{}); err != nil {
									return err
								}
								_, err := certificates.Create(ctx, &skupperv2alpha1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: "skupper-local-server"}, Spec: skupperv2alpha1.CertificateSpec{Signing: true, Subject: "replacement"}}, metav1.CreateOptions{})
								return err
							}
						}
						return nil
					},
					after: func(req *http.Request, response *http.Response) {
						if req.Method == "POST" && req.URL.Path == path {
							if response.StatusCode == http.StatusCreated {
								created.Add(1)
							} else if response.StatusCode == http.StatusConflict {
								createConflicts.Add(1)
							}
						}
						if req.Method == "PUT" && req.URL.Path == path+"/skupper-local-server" && response.StatusCode == http.StatusConflict {
							conflicts.Add(1)
						}
					},
				}
			}
			clients, err := internalclient.NewClientFromRestConfig(config, "controller")
			assert.NilError(t, err)
			c, stop := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}})
			routingUntil(t, c, "interrupted Certificate writes return an error", func() bool { return blocked.Load() > 0 })
			partial, err := certificates.List(ctx, metav1.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(partial.Items), int(cut))
			currentSite, err := raw.Skupper.SkupperV2alpha1().Sites(namespace).Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, !meta.IsStatusConditionTrue(currentSite.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED))
			stop()
			paused.Store(false)
			collide.Store(cut == 1)
			metrics := &routingMetrics{}
			c, stop = routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics))
			defer stop()
			if cut == 1 {
				routingUntil(t, c, "concurrent create rejects adoption", func() bool {
					current, _ := raw.Skupper.SkupperV2alpha1().Sites(namespace).Get(ctx, "site", metav1.GetOptions{})
					if current == nil {
						return false
					}
					condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
					return createConflicts.Load() > 0 && condition != nil && condition.Status == metav1.ConditionFalse && strings.Contains(condition.Message, "conflicting ownership")
				})
				occupied, err := certificates.Get(ctx, "skupper-local-ca", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, occupied.Spec.Subject, "occupied")
				assert.Equal(t, len(occupied.OwnerReferences), 0)
				assert.NilError(t, certificates.Delete(ctx, occupied.Name, metav1.DeleteOptions{}))
			}
			routingUntil(t, c, "new controller recovers all Certificate definitions and Secrets", func() bool {
				list, err := certificates.List(ctx, metav1.ListOptions{})
				if err != nil || len(list.Items) != 3 {
					return false
				}
				for _, certificate := range list.Items {
					if !meta.IsStatusConditionTrue(certificate.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_READY) {
						return false
					}
				}
				return true
			})
			for _, before := range partial.Items {
				after, err := certificates.Get(ctx, before.Name, metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, after.UID, before.UID)
			}
			leaf, err := certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.DeepEqual(t, leaf.OwnerReferences, []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: "site", UID: definition.UID}})
			assert.DeepEqual(t, leaf.Spec.Hosts, []string{"skupper-router-local", "skupper-router-local." + namespace, "skupper-router-local." + namespace + ".svc.cluster.local"})
			assert.Equal(t, leaf.Annotations["internal.skupper.io/hosts-"+string(definition.UID)], strings.Join(leaf.Spec.Hosts, ","))
			assert.Equal(t, leaf.Annotations["policy"], "z")
			settle := func() {
				last, changed := writes.Load(), time.Now()
				routingUntil(t, c, "Certificate feedback settles", func() bool {
					if now := writes.Load(); now != last {
						last, changed = now, time.Now()
					}
					return time.Since(changed) >= 500*time.Millisecond
				})
			}
			settle()
			before, handled := writes.Load(), metrics.site.Load()
			_, err = raw.Kube.CoreV1().Services(namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "redundant Site work is processed", func() bool {
				observed, _ := c.siteCaches.Services.Get(namespace + "/unrelated")
				return observed != nil && metrics.site.Load() > handled
			})
			settle()
			assert.Equal(t, writes.Load()-before, int64(0), "settled Certificate intent and metadata templates must not write")
			if cut != 3 {
				return
			}
			leaf, err = certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
			assert.NilError(t, err)
			leaf.Status.Conditions = append(leaf.Status.Conditions, metav1.Condition{Type: "External", Status: metav1.ConditionTrue, Reason: "Observed", LastTransitionTime: metav1.Now()})
			_, err = certificates.UpdateStatus(ctx, leaf, metav1.UpdateOptions{})
			assert.NilError(t, err)
			// Force an RV race after planning, then a same-name UID replacement.
			// Both requests reach the real API server with their original guards.
			for mode := int64(1); mode <= 2; mode++ {
				leaf, err = certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
				assert.NilError(t, err)
				leaf.Spec.Hosts = []string{"drift.example"}
				if mode == 1 {
					delete(leaf.Annotations, "internal.skupper.io/controlled")
					delete(leaf.Annotations, "internal.skupper.io/hosts-"+string(definition.UID))
				}
				_, err = certificates.Update(ctx, leaf, metav1.UpdateOptions{})
				assert.NilError(t, err)
				race.Store(mode)
				routingUntil(t, c, "stale Certificate update conflicts", func() bool { return conflicts.Load() >= mode })
				if mode == 1 {
					routingUntil(t, c, "fresh snapshot repairs drift without losing concurrent metadata", func() bool {
						current, _ := certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
						if current == nil {
							return false
						}
						ready := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_READY)
						return len(current.Spec.Hosts) == 3 && current.Annotations["external-race"] == "preserved" &&
							meta.IsStatusConditionTrue(current.Status.Conditions, "External") && ready != nil &&
							ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == current.Generation
					})
					current, err := certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
					assert.NilError(t, err)
					assert.Equal(t, current.Annotations["internal.skupper.io/controlled"], "true")
					assert.Equal(t, current.Annotations["internal.skupper.io/hosts-"+string(definition.UID)], strings.Join(current.Spec.Hosts, ","))
				} else {
					routingUntil(t, c, "replacement ownership error propagates to Site status", func() bool {
						current, _ := raw.Skupper.SkupperV2alpha1().Sites(namespace).Get(ctx, "site", metav1.GetOptions{})
						if current == nil {
							return false
						}
						condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
						return condition != nil && condition.Status == metav1.ConditionFalse && strings.Contains(condition.Message, "conflicting ownership")
					})
					current, err := certificates.Get(ctx, "skupper-local-server", metav1.GetOptions{})
					assert.NilError(t, err)
					assert.Assert(t, current.UID != leaf.UID)
					assert.Equal(t, current.Spec.Subject, "replacement")
					assert.Equal(t, len(current.OwnerReferences), 0)
				}
			}
		})
	}
}

// Exercise the registered serial writer, not a direct Scope invocation. The
// persisted Secret8/config7 fixture represents the legacy two-write boundary.
func TestRealAPISiteRecoveryAndNoop(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	var writes, applies, siteStatusWrites atomic.Int64
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return siteMutations{next: next, writes: &writes, applies: &applies, before: func(req *http.Request) error {
			if req.Method == "PUT" && strings.HasSuffix(req.URL.Path, "/sites/site/status") {
				siteStatusWrites.Add(1)
			}
			return nil
		}}
	}
	clients, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	ctx := context.Background()
	for _, namespace := range []string{"controller", "test"} {
		_, err := clients.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	api := clients.Skupper.SkupperV2alpha1()
	definition, err := api.Sites("test").Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}, Spec: skupperv2alpha1.SiteSpec{HA: true}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	_, err = api.Listeners("test").Create(ctx, &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "listen"}, Spec: skupperv2alpha1.ListenerSpec{Host: "app", Port: 8080, RoutingKey: "app", TlsCredentials: "tls"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	_, err = clients.Kube.CoreV1().Secrets("test").Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "tls", Annotations: map[string]string{
		"internal.skupper.io/tls-profile-context": `[{"profileName":"tls","ordinal":8}]`,
	}}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"ca.crt": []byte("observed-credential")}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	initial := qdr.InitialConfig("existing", string(definition.UID), "old", false, 3)
	initial.SslProfiles["tls"] = qdr.SslProfile{Name: "tls", Ordinal: 7}
	initial.Bridges.TcpListeners["listener/listen"] = qdr.TcpEndpoint{Name: "listener/listen", Address: "app", Port: "2407"}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "skupper-router", Labels: map[string]string{"internal.skupper.io/router-config": ""}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: definition.Name, UID: definition.UID}}}}
	assert.NilError(t, (kubeqdr.ConfigMapWriter{}).WriteConfigMap(&initial, cm))
	_, err = clients.Kube.CoreV1().ConfigMaps("test").Create(ctx, cm, metav1.CreateOptions{})
	assert.NilError(t, err)
	var c *Controller
	var stop chan struct{}
	metrics := &routingMetrics{}
	start := func() {
		c, err = NewController(clients, &Config{Namespace: "controller", Name: "site-test", GrantConfig: &grants.GrantConfig{}, SecuredAccessConfig: &securedaccess.Config{EnabledAccessTypes: []string{"local"}}}, watchers.WithMetricsProvider(metrics))
		assert.NilError(t, err)
		stop = make(chan struct{})
		assert.NilError(t, c.init(stop))
	}
	shutdown := func() { close(stop); c.eventProcessor.Stop() }
	start()
	defer func() { shutdown() }()
	settle := func() {
		last, changed := writes.Load(), time.Now()
		routingUntil(t, c, "Site reaches a quiet interval", func() bool {
			if now := writes.Load(); now != last {
				last, changed = now, time.Now()
			}
			return time.Since(changed) >= 500*time.Millisecond
		})
	}
	routingUntil(t, c, "Site realizes from complete observations", func() bool {
		site, _ := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		return site != nil && meta.IsStatusConditionTrue(site.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
	})
	settle()
	versions := func() []string {
		var versions []string
		for _, group := range []string{"skupper-router", "skupper-router-2"} {
			cm, err := clients.Kube.CoreV1().ConfigMaps("test").Get(ctx, group, metav1.GetOptions{})
			assert.NilError(t, err)
			config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
			assert.NilError(t, err)
			assert.Equal(t, config.SslProfiles["tls"].Ordinal, uint64(9))
			assert.Equal(t, config.Bridges.TcpListeners["listener/listen"].Port, "2407")
			versions = append(versions, cm.ResourceVersion)
		}
		return versions
	}
	before := versions()
	shutdown()
	cold := applies.Load()
	start()
	settle()
	assert.Check(t, applies.Load() > cold, "fresh controller rewarms successful-apply receipts")
	assert.DeepEqual(t, versions(), before)
	// Wait until the real unrelated notification has been handled. Merely
	// draining an already-empty queue would not exercise no-op reconciliation.
	handled := metrics.site.Load()
	_, err = clients.Kube.CoreV1().Services("test").Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "unrelated"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 8080}}}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	count := writes.Load()
	routingUntil(t, c, "unrelated Service reaches intake", func() bool {
		observed, _ := c.siteCaches.Services.Get("test/unrelated")
		return observed != nil && metrics.site.Load() > handled
	})
	settle()
	assert.Equal(t, writes.Load()-count, int64(0), "delivered redundant work must not send mutating requests")
	assert.DeepEqual(t, versions(), before)

	t.Run("network order does not rewrite Site status", func(t *testing.T) {
		status := network.NetworkStatusInfo{SiteStatus: []network.SiteStatusInfo{
			{Site: network.SiteInfo{Identity: string(definition.UID), Name: "local"}, RouterStatus: []network.RouterStatusInfo{{}}},
			{Site: network.SiteInfo{Identity: "remote", Name: "remote"}},
		}}
		for i := range 16 {
			router := &status.SiteStatus[0].RouterStatus[0]
			key := fmt.Sprintf("route-%02d", i)
			router.Connectors = append(router.Connectors, network.ConnectorInfo{Address: key, DestHost: "z-host"}, network.ConnectorInfo{Address: key, DestHost: "a-host"})
			router.Listeners = append(router.Listeners, network.ListenerInfo{Address: key, Name: "z-listener"}, network.ListenerInfo{Address: key, Name: "a-listener"})
		}
		publish := func() {
			handled := metrics.site.Load()
			data, err := json.Marshal(status)
			assert.NilError(t, err)
			maps := clients.Kube.CoreV1().ConfigMaps("test")
			cm, err := maps.Get(ctx, "skupper-network-status", metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				cm, err = maps.Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "skupper-network-status"}, Data: map[string]string{"NetworkStatus": string(data)}}, metav1.CreateOptions{})
			} else if err == nil {
				cm.Data["NetworkStatus"] = string(data)
				cm, err = maps.Update(ctx, cm, metav1.UpdateOptions{})
			}
			assert.NilError(t, err)
			routingUntil(t, c, "network observation reaches SiteScope", func() bool {
				observed, _ := c.siteCaches.ConfigMaps.Get("test/skupper-network-status")
				return observed != nil && observed.ResourceVersion == cm.ResourceVersion && metrics.site.Load() > handled
			})
			settle()
		}
		publish()
		stored, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		assert.NilError(t, err)
		count := siteStatusWrites.Load()
		for range 12 {
			slices.Reverse(status.SiteStatus)
			for i := range status.SiteStatus {
				for j := range status.SiteStatus[i].RouterStatus {
					router := &status.SiteStatus[i].RouterStatus[j]
					slices.Reverse(router.Connectors)
					slices.Reverse(router.Listeners)
				}
			}
			publish()
		}
		after, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, siteStatusWrites.Load()-count, int64(0), "order-only observations must not attempt status writes")
		assert.Equal(t, after.ResourceVersion, stored.ResourceVersion, "order-only observations must not store status mutations")

		// A real member change must still publish; do not hide changes behind
		// an order-insensitive comparison that ignores nested service fields.
		status.SiteStatus[0].RouterStatus[0].Connectors[0].DestHost = "changed-host"
		publish()
		after, err = api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, siteStatusWrites.Load()-count, int64(1))
		found := false
		for _, record := range after.Status.Network {
			for _, service := range record.Services {
				found = found || slices.Contains(service.Connectors, "changed-host")
			}
		}
		assert.Assert(t, found)
		t.Log("12 reordered observations: 0 Site status requests/0 stored mutations; one content change: 1 status request")
	})
}

func TestRealAPISiteFailureIsolation(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	for _, scenario := range []string{"service", "scale", "ownership", "provenance", "mount", "tls"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			var failures atomic.Int64
			var blockTLS atomic.Bool
			config := rest.CopyConfig(cfg)
			config.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
				return siteMutations{next: next, writes: &atomic.Int64{}, applies: &atomic.Int64{}, before: func(req *http.Request) error {
					if blockTLS.Load() && req.Method == "PUT" && strings.HasSuffix(req.URL.Path, "/secrets/extra") {
						failures.Add(1)
						return fmt.Errorf("injected TLS association persistence failure")
					}
					return nil
				}, after: func(req *http.Request, response *http.Response) {
					if req.Method == "PATCH" && strings.Contains(req.URL.Path, "/namespaces/"+scenario+"/") && (response.StatusCode == 409 || response.StatusCode == 422) {
						failures.Add(1)
					}
				}}
			}
			clients, err := internalclient.NewClientFromRestConfig(config, "controller")
			assert.NilError(t, err)
			for _, namespace := range []string{"controller", scenario} {
				_, err := clients.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}, metav1.CreateOptions{})
				assert.Assert(t, err == nil || apierrors.IsAlreadyExists(err))
			}
			api := clients.Skupper.SkupperV2alpha1()
			_, err = api.Sites(scenario).Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			listeners := api.Listeners(scenario)
			_, err = listeners.Create(ctx, &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "old"}, Spec: skupperv2alpha1.ListenerSpec{Host: "old", Port: 8080, RoutingKey: "old"}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			metrics := &routingMetrics{}
			c, stop := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics))
			t.Cleanup(func() {
				stop()
				// Envtest has no namespace/GC controller; retire this namespace
				// explicitly so subsequent cases cannot count its retries.
				_, err := clients.Kube.CoreV1().ConfigMaps(scenario).Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "skupper"}, Data: map[string]string{"controller": "qa/retired"}}, metav1.CreateOptions{})
				assert.NilError(t, err)
			})
			configured := func(name string) bool {
				current, _ := listeners.Get(ctx, name, metav1.GetOptions{})
				return current != nil && meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
			}
			routingUntil(t, c, "initial Listener configured", func() bool { return configured("old") })
			// Drain successful ownership handoff before introducing persistent drift.
			last, quiet := failures.Load(), time.Now()
			routingUntil(t, c, "initial observations settle", func() bool {
				if failures.Load() != last {
					last, quiet = failures.Load(), time.Now()
				}
				return time.Since(quiet) > 500*time.Millisecond
			})
			retriesBefore := metrics.siteRetries.Load()
			if scenario == "service" {
				service, err := clients.Kube.CoreV1().Services(scenario).Get(ctx, "old", metav1.GetOptions{})
				assert.NilError(t, err)
				service.Spec.Ports[0].Port = 9999
				_, err = clients.Kube.CoreV1().Services(scenario).Update(ctx, service, metav1.UpdateOptions{FieldManager: "external-drift"})
				assert.NilError(t, err)
			} else if scenario == "ownership" || scenario == "provenance" {
				binding, err := clients.Kube.RbacV1().RoleBindings(scenario).Get(ctx, "skupper-router", metav1.GetOptions{})
				assert.NilError(t, err)
				if scenario == "ownership" {
					binding.OwnerReferences = nil
				} else {
					if binding.Annotations == nil {
						binding.Annotations = map[string]string{}
					}
					binding.Annotations["internal.skupper.io/native-initial-fields"] = "invalid"
				}
				_, err = clients.Kube.RbacV1().RoleBindings(scenario).Update(ctx, binding, metav1.UpdateOptions{FieldManager: "controller"})
				assert.NilError(t, err)
			} else if scenario == "tls" {
				_, err = clients.Kube.CoreV1().Secrets(scenario).Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "extra"}, Data: map[string][]byte{"ca.crt": []byte("observed-credential")}}, metav1.CreateOptions{})
				assert.NilError(t, err)
				blockTLS.Store(true)
			} else {
				_, err = clients.Kube.AppsV1().Deployments(scenario).UpdateScale(ctx, "skupper-router", &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "skupper-router", Namespace: scenario}, Spec: autoscalingv1.ScaleSpec{Replicas: 2}}, metav1.UpdateOptions{FieldManager: "external-scale"})
				assert.NilError(t, err)
				if scenario == "mount" {
					// A replica conflict must not mask an actually missing required mount.
					_, err = clients.Kube.AppsV1().Deployments(scenario).Patch(ctx, "skupper-router", types.StrategicMergePatchType, []byte(`{"spec":{"template":{"spec":{"containers":[{"name":"router","volumeMounts":[{"mountPath":"/etc/skupper-router-certs","$patch":"delete"}]}]}}}}`), metav1.PatchOptions{FieldManager: "external-mount"})
					assert.NilError(t, err)
				}
			}
			if scenario != "tls" {
				routingUntil(t, c, "persistent error is reported", func() bool {
					current, _ := api.Sites(scenario).Get(ctx, "site", metav1.GetOptions{})
					return current != nil && meta.IsStatusConditionFalse(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
				})
			}
			if scenario == "service" || scenario == "scale" {
				before, started := failures.Load(), time.Now()
				routingUntil(t, c, "measure persistent conflict retries", func() bool { return time.Since(started) >= 2*time.Second })
				t.Logf("retry sample: %d failed API requests over %.3fs", failures.Load()-before, time.Since(started).Seconds())
			}
			before, err := clients.Kube.CoreV1().ConfigMaps(scenario).Get(ctx, "skupper-router", metav1.GetOptions{})
			assert.NilError(t, err)
			listener := &skupperv2alpha1.Listener{ObjectMeta: metav1.ObjectMeta{Name: "new"}, Spec: skupperv2alpha1.ListenerSpec{Host: "new", Port: 9099, RoutingKey: "new"}}
			if scenario == "tls" {
				listener.Spec.TlsCredentials = "extra"
			}
			_, err = listeners.Create(ctx, listener, metav1.CreateOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "independent Service created despite persistent error", func() bool {
				service, err := clients.Kube.CoreV1().Services(scenario).Get(ctx, "new", metav1.GetOptions{})
				return err == nil && len(service.Spec.Ports) == 1 && service.Spec.Ports[0].Port == 9099
			})
			if scenario == "mount" || scenario == "tls" {
				if scenario == "tls" {
					routingUntil(t, c, "TLS persistence failure observed", func() bool { return failures.Load() > 0 })
				}
				c.eventProcessor.TestProcessAll()
				after, err := clients.Kube.CoreV1().ConfigMaps(scenario).Get(ctx, "skupper-router", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, after.ResourceVersion, before.ResourceVersion, "missing config mount must block dependent publication")
				assert.Assert(t, !configured("new"))
			} else {
				routingUntil(t, c, "independent Listener config published", func() bool {
					cm, _ := clients.Kube.CoreV1().ConfigMaps(scenario).Get(ctx, "skupper-router", metav1.GetOptions{})
					config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
					return err == nil && config != nil && config.Bridges.TcpListeners["listener/new"].Address == "new" && configured("new")
				})
				if scenario == "service" {
					assert.Assert(t, !configured("old"))
				}
			}
			current, err := api.Sites(scenario).Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, meta.IsStatusConditionFalse(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED), "Site must retain aggregate failure")
			if scenario == "ownership" || scenario == "provenance" {
				binding, err := clients.Kube.RbacV1().RoleBindings(scenario).Get(ctx, "skupper-router", metav1.GetOptions{})
				assert.NilError(t, err)
				if scenario == "ownership" {
					assert.Equal(t, len(binding.OwnerReferences), 0)
				} else {
					assert.Equal(t, binding.Annotations["internal.skupper.io/native-initial-fields"], "invalid")
				}
			} else {
				assert.Assert(t, failures.Load() > 0)
			}
			assert.Assert(t, metrics.siteRetries.Load() > retriesBefore, "failure must still reach queue retry handling")
			t.Logf("persistent failed requests observed: %d; Site retries: %d", failures.Load(), metrics.siteRetries.Load()-retriesBefore)
		})
	}
}
