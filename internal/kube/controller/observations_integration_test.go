//go:build integration

package controller

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type observationRequests struct {
	next    http.RoundTripper
	mu      sync.Mutex
	queries map[string]bool
}

func (r *observationRequests) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == "GET" && req.URL.Query().Get("watch") == "true" {
		r.mu.Lock()
		r.queries[req.URL.Path+"?"+req.URL.Query().Get("fieldSelector")+"&"+req.URL.Query().Get("labelSelector")] = true
		r.mu.Unlock()
	}
	return r.next.RoundTrip(req)
}

func TestRealAPISiteSelectiveObservations(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	raw, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	ctx := context.Background()
	for _, ns := range []string{"controller", "test", "source"} {
		_, err = raw.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	api := raw.Skupper.SkupperV2alpha1()
	_, err = api.Sites("test").Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	for name, selector := range map[string]string{"all": "app=backend", "west": "zone=west,app=backend"} {
		connector, err := api.Connectors("test").Create(ctx, &skupperv2alpha1.Connector{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: skupperv2alpha1.ConnectorSpec{Selector: selector, Port: 8080, RoutingKey: name}}, metav1.CreateOptions{})
		assert.NilError(t, err)
		connector.Status.SelectedPods = []skupperv2alpha1.PodDetails{{Name: "stale", IP: "10.2.0.99"}}
		_, err = api.Connectors("test").UpdateStatus(ctx, connector, metav1.UpdateOptions{})
		assert.NilError(t, err)
	}
	_, err = api.AttachedConnectors("source").Create(ctx, &skupperv2alpha1.AttachedConnector{ObjectMeta: metav1.ObjectMeta{Name: "remote"}, Spec: skupperv2alpha1.AttachedConnectorSpec{SiteNamespace: "test", Selector: "app=backend", Port: 8080}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	_, err = api.AttachedConnectorBindings("test").Create(ctx, &skupperv2alpha1.AttachedConnectorBinding{ObjectMeta: metav1.ObjectMeta{Name: "remote"}, Spec: skupperv2alpha1.AttachedConnectorBindingSpec{ConnectorNamespace: "source", RoutingKey: "remote"}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	requests := &observationRequests{queries: map[string]bool{}}
	config := rest.CopyConfig(cfg)
	config.WrapTransport = func(next http.RoundTripper) http.RoundTripper { requests.next = next; return requests }
	clients, err := internalclient.NewClientFromRestConfig(config, "controller")
	assert.NilError(t, err)
	c, stop := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}})
	defer stop()
	backendIP := "10.2.0.7"
	counts := func(all, west, remote int) bool {
		a, _ := api.Connectors("test").Get(ctx, "all", metav1.GetOptions{})
		w, _ := api.Connectors("test").Get(ctx, "west", metav1.GetOptions{})
		r, _ := api.AttachedConnectors("source").Get(ctx, "remote", metav1.GetOptions{})
		if a == nil || w == nil || r == nil || len(a.Status.Conditions) == 0 || len(w.Status.Conditions) == 0 || len(r.Status.Conditions) == 0 ||
			len(a.Status.SelectedPods) != 0 || len(w.Status.SelectedPods) != 0 || len(r.Status.SelectedPods) != remote {
			return false
		}
		cm, err := raw.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		if err != nil {
			return false
		}
		config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
		if err != nil {
			return false
		}
		endpoints := map[string]int{}
		for _, endpoint := range config.Bridges.TcpConnectors {
			host := backendIP
			if endpoint.Address == "remote" {
				host = "10.2.0.7"
			}
			if endpoint.Host != host || endpoint.Port != "8080" {
				return false
			}
			endpoints[endpoint.Address]++
		}
		return endpoints["all"] == all && endpoints["west"] == west && endpoints["remote"] == remote
	}
	routingUntil(t, c, "initial empty synchronized selectors publish status", func() bool { return counts(0, 0, 0) })
	createPod := func(ns string) {
		pod, err := raw.Kube.CoreV1().Pods(ns).Create(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "backend", Labels: map[string]string{"app": "backend", "zone": "west"}}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "unused", Env: []corev1.EnvVar{{Name: "PAYLOAD", Value: strings.Repeat("x", 4096)}}}}}}, metav1.CreateOptions{})
		assert.NilError(t, err)
		pod.Status = corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.2.0.7", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, Message: "observed-ready"}}}
		_, err = raw.Kube.CoreV1().Pods(ns).UpdateStatus(ctx, pod, metav1.UpdateOptions{})
		assert.NilError(t, err)
	}
	createPod("test")
	createPod("source")
	routingUntil(t, c, "empty selectors gain backends including source without Site", func() bool { return counts(1, 1, 1) })
	snapshot, err := c.siteCaches.Snapshot("test", site.SnapshotParameters{Controlled: true, SourcesControlled: map[string]bool{"source": true}})
	assert.NilError(t, err)
	for _, pods := range snapshot.Pods {
		for _, pod := range pods {
			assert.Assert(t, reflect.DeepEqual(pod.Spec, corev1.PodSpec{}))
			assert.Equal(t, len(pod.ManagedFields), 0)
			assert.Equal(t, pod.Status.PodIP, "10.2.0.7")
			assert.Equal(t, pod.Status.Conditions[0].Message, "observed-ready")
		}
	}
	connector, err := api.Connectors("test").Get(ctx, "all", metav1.GetOptions{})
	assert.NilError(t, err)
	before := connector.ResourceVersion
	pod, err := raw.Kube.CoreV1().Pods("test").Get(ctx, "backend", metav1.GetOptions{})
	assert.NilError(t, err)
	backendIP = "10.2.0.8"
	pod.Status.PodIP = backendIP
	pod.Status.PodIPs = []corev1.PodIP{{IP: backendIP}}
	_, err = raw.Kube.CoreV1().Pods("test").UpdateStatus(ctx, pod, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "Pod IP changes router targets without publishing Connector membership", func() bool { return counts(1, 1, 1) })
	connector, err = api.Connectors("test").Get(ctx, "all", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, connector.ResourceVersion, before)
	patchLabels := func(labels map[string]string) {
		pod, err := raw.Kube.CoreV1().Pods("test").Get(ctx, "backend", metav1.GetOptions{})
		assert.NilError(t, err)
		pod.Labels = labels
		_, err = raw.Kube.CoreV1().Pods("test").Update(ctx, pod, metav1.UpdateOptions{})
		assert.NilError(t, err)
	}
	patchLabels(map[string]string{"app": "backend", "zone": "east"})
	routingUntil(t, c, "one overlapping membership leaves without erasing the other", func() bool { return counts(1, 0, 1) })
	patchLabels(map[string]string{"app": "unrelated"})
	routingUntil(t, c, "last backend leaves selector without Pod deletion", func() bool { return counts(0, 0, 1) })
	connector, err = api.Connectors("test").Get(ctx, "all", metav1.GetOptions{})
	assert.NilError(t, err)
	connector.Spec.Selector = "app=unrelated"
	_, err = api.Connectors("test").Update(ctx, connector, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "selector retarget synchronizes a new collection", func() bool { return counts(1, 0, 1) })
	_, err = raw.Kube.CoreV1().ConfigMaps("test").Create(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "marked-extra", Labels: map[string]string{"internal.skupper.io/router-config": ""}}}, metav1.CreateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "arbitrary marked config is not hidden by name filtering", func() bool {
		current, _ := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		return current != nil && strings.Contains(current.Status.Message, "marked-extra")
	})
	assert.NilError(t, raw.Kube.CoreV1().ConfigMaps("test").Delete(ctx, "marked-extra", metav1.DeleteOptions{}))
	routingUntil(t, c, "deleting the arbitrary marked blocker wakes recovery", func() bool {
		current, _ := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		return current != nil && !strings.Contains(current.Status.Message, "marked-extra")
	})
	cm, err := raw.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	delete(cm.Labels, "internal.skupper.io/router-config")
	_, err = raw.Kube.CoreV1().ConfigMaps("test").Update(ctx, cm, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "fixed config remains visible after marker loss", func() bool {
		current, _ := raw.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		_, marked := current.Labels["internal.skupper.io/router-config"]
		return marked
	})
	requests.mu.Lock()
	defer requests.mu.Unlock()
	assert.Assert(t, requests.queries["/api/v1/namespaces/source/pods?&app=backend"])
	assert.Assert(t, requests.queries["/api/v1/namespaces/test/pods?&app=backend,zone=west"])
	assert.Assert(t, requests.queries["/api/v1/namespaces/test/pods?&app=unrelated"])
	for query := range requests.queries {
		assert.Assert(t, query != "/api/v1/pods?&", "no global unfiltered Pod collection")
		assert.Assert(t, query != "/api/v1/configmaps?&", "no global unfiltered Site ConfigMap collection")
		if strings.Contains(query, "/deployments?") || strings.Contains(query, "/serviceaccounts?") || strings.Contains(query, "/roles?") || strings.Contains(query, "/rolebindings?") {
			assert.Assert(t, strings.Contains(query, "metadata.name=skupper-router"), "native output watches must be exact-name selected: %s", query)
		}
	}
}

func TestRealAPISiteListenerIncumbency(t *testing.T) {
	env := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "crd", "bases")}, ErrorIfCRDPathMissing: true}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	assert.NilError(t, err)
	t.Cleanup(func() { assert.NilError(t, env.Stop()) })
	var writes, applies atomic.Int64
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		return siteMutations{next: next, writes: &writes, applies: &applies}
	}
	clients, err := internalclient.NewClientFromRestConfig(cfg, "controller")
	assert.NilError(t, err)
	ctx := context.Background()
	for _, ns := range []string{"controller", "listener-first", "multikey-first"} {
		_, err = clients.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{})
		assert.NilError(t, err)
	}
	for _, incumbent := range []string{"Listener", "MultiKeyListener"} {
		t.Run(incumbent, func(t *testing.T) {
			var metrics routingMetrics
			c, stop := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(&metrics))
			defer func() { stop() }()
			ns, contender := "listener-first", "MultiKeyListener"
			if incumbent == "MultiKeyListener" {
				ns, contender = "multikey-first", "Listener"
			}
			resource := func(kind string) dynamic.ResourceInterface {
				plural := "listeners"
				if kind == "MultiKeyListener" {
					plural = "multikeylisteners"
				}
				return clients.GetDynamicClient().Resource(schema.GroupVersionResource{Group: "skupper.io", Version: "v2alpha1", Resource: plural}).Namespace(ns)
			}
			create := func(kind, name string) {
				spec := map[string]any{"host": "shared", "port": int64(8080)}
				if kind == "Listener" {
					spec["routingKey"] = name
				} else {
					spec["strategy"] = map[string]any{"priority": map[string]any{"routingKeys": []any{name}}}
				}
				_, err := resource(kind).Create(ctx, &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "skupper.io/v2alpha1", "kind": kind, "metadata": map[string]any{"name": name}, "spec": spec,
				}}, metav1.CreateOptions{})
				assert.NilError(t, err)
			}
			configured := func(kind, name, status string) bool {
				object, err := resource(kind).Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					return false
				}
				conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
				for _, value := range conditions {
					condition := value.(map[string]any)
					if condition["type"] == "Configured" {
						return condition["status"] == status && condition["observedGeneration"] == object.GetGeneration()
					}
				}
				return false
			}
			portName := func(kind, name string) string {
				if kind == "MultiKeyListener" {
					return "multiaddress-" + name
				}
				return name
			}
			_, err := clients.Skupper.SkupperV2alpha1().Sites(ns).Create(ctx, &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site"}}, metav1.CreateOptions{})
			assert.NilError(t, err)
			create(incumbent, "winner")
			servicePort := func(name string, count int) bool {
				service, err := clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
				if err != nil || len(service.Spec.Ports) != count {
					return false
				}
				for _, port := range service.Spec.Ports {
					if port.Port == 8080 {
						return port.Name == name
					}
				}
				return false
			}
			routerListeners := func(names ...string) bool {
				cm, err := clients.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "skupper-router", metav1.GetOptions{})
				if err != nil {
					return false
				}
				config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
				if err != nil || len(config.Bridges.TcpListeners) != len(names) {
					return false
				}
				for _, name := range names {
					if _, exists := config.Bridges.TcpListeners[name]; !exists {
						return false
					}
				}
				return true
			}
			winnerEndpoint, contenderEndpoint := "listener/winner", "multiAddress/waiting"
			if incumbent == "MultiKeyListener" {
				winnerEndpoint, contenderEndpoint = "multiAddress/winner", "listener/waiting"
			}
			retained := func() bool {
				return configured(incumbent, "winner", "True") && configured(contender, "waiting", "False") && servicePort(portName(incumbent, "winner"), 1) && routerListeners(winnerEndpoint)
			}
			routingUntil(t, c, "incumbent publishes its Service port", func() bool {
				return configured(incumbent, "winner", "True") && servicePort(portName(incumbent, "winner"), 1)
			})
			original, err := clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			create(contender, "waiting")
			routingUntil(t, c, "newcomer cannot steal the Service port", retained)
			stop()
			c, stop = routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(&metrics))
			routingUntil(t, c, "cold controller retains the same winner", retained)
			_, err = resource(incumbent).Patch(ctx, "winner", types.MergePatchType, []byte(`{"spec":{"tlsCredentials":"missing"}}`), metav1.PatchOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "missing TLS does not release a claimed port", func() bool {
				return configured(incumbent, "winner", "False") && configured(contender, "waiting", "False") && servicePort(portName(incumbent, "winner"), 1) && routerListeners()
			})
			_, err = resource(incumbent).Patch(ctx, "winner", types.MergePatchType, []byte(`{"spec":{"tlsCredentials":""}}`), metav1.PatchOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "TLS correction restores the incumbent", retained)
			current, err := clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, current.UID, original.UID)
			assert.DeepEqual(t, current.Spec.Ports, original.Spec.Ports)
			assert.Equal(t, current.Annotations["internal.skupper.io/listener-claim-8080"], incumbent+" winner")
			_, err = resource(incumbent).Patch(ctx, "winner", types.MergePatchType, []byte(`{"spec":{"port":8081}}`), metav1.PatchOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "changing port releases the old claim", func() bool {
				return configured(incumbent, "winner", "True") && configured(contender, "waiting", "True") && servicePort(portName(contender, "waiting"), 2) && routerListeners(winnerEndpoint, contenderEndpoint)
			})
			_, err = resource(incumbent).Patch(ctx, "winner", types.MergePatchType, []byte(`{"spec":{"port":8080}}`), metav1.PatchOptions{})
			assert.NilError(t, err)
			routingUntil(t, c, "former winner cannot steal back a released port", func() bool {
				return configured(incumbent, "winner", "False") && configured(contender, "waiting", "True") && servicePort(portName(contender, "waiting"), 1) && routerListeners(contenderEndpoint)
			})
			current, err = clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, current.Annotations["internal.skupper.io/listener-claim-8081"], "")
			assert.NilError(t, resource(contender).Delete(ctx, "waiting", metav1.DeleteOptions{}))
			routingUntil(t, c, "deleting winner allows the waiting definition to recover", func() bool {
				return configured(incumbent, "winner", "True") && servicePort(portName(incumbent, "winner"), 1) && routerListeners(winnerEndpoint)
			})
			last, changed := writes.Load(), time.Now()
			routingUntil(t, c, "claim metadata reaches a quiet interval", func() bool {
				if now := writes.Load(); now != last {
					last, changed = now, time.Now()
				}
				return time.Since(changed) >= 500*time.Millisecond
			})
			current, err = clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			beforeWrites, beforeApplies := writes.Load(), applies.Load()
			for range 3 {
				handled := metrics.site.Load()
				c.enqueueSite(ns)
				routingUntil(t, c, "redundant claim work reaches Site scope", func() bool { return metrics.site.Load() > handled })
			}
			assert.Equal(t, writes.Load()-beforeWrites, int64(0))
			assert.Equal(t, applies.Load()-beforeApplies, int64(0))
			after, err := clients.Kube.CoreV1().Services(ns).Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, after.ResourceVersion, current.ResourceVersion)
		})
	}
}
