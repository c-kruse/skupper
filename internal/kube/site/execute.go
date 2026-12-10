package site

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/site/resources"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// Scope's inventories and lifetime are controller-owned. All execution is on
// the serial EventProcessor. Runtime notifications may enqueue it, not call it.
type Scope struct {
	Caches       *ScopeCaches
	Clients      internalclient.Clients
	ConfigWriter kubeqdr.ConfigMapWriter
	Parameters   func(string) SnapshotParameters
	Controlled   func(string) bool
	Stop         <-chan struct{}
	Controller   skupperv2alpha1.Controller
	applyCache   *resource.SSASuccessCache
}

type siteActionResult struct {
	kind, namespace, name, action string
	outcome                       string
	duration                      time.Duration
	conditions                    []metav1.Condition
	err                           error
}

// A closed lifetime is authoritative immediately; informer IsStopped only
// becomes true after its goroutine exits. Check again at each write boundary.
// A cache must be detached from Caches before its owner retires it separately.
func (m *Scope) allowWrite(namespace string) error {
	if m.Stop == nil {
		return fmt.Errorf("Site scope lifetime unavailable")
	}
	select {
	case <-m.Stop:
		return fmt.Errorf("Site scope retired")
	default:
	}
	if m.Controlled == nil || !m.Controlled(namespace) {
		return fmt.Errorf("Site scope namespace is not controlled")
	}
	return nil
}

func observedIdentity(object metav1.Object) error {
	if object.GetUID() == "" || object.GetResourceVersion() == "" {
		return fmt.Errorf("guarded Site operation requires observed UID and resourceVersion")
	}
	return nil
}

// execute persists every TLS association before publishing ANY config. It
// stops dependent work on failure; a new snapshot reconstructs remaining work
// after a partial pass or process restart. No completion map is authoritative.
func (m *Scope) execute(ctx context.Context, p sitePlan) (results []siteActionResult, err error) {
	results = append(results, p.failures...)
	defer func() {
		cleanupResults, cleanupErr := m.cleanup(ctx, p)
		results = append(results, cleanupResults...)
		err = errors.Join(err, cleanupErr)
	}()
	run := func(kind, action string, object metav1.Object, operation func() error) error {
		result := m.executeAction(kind, action, object, operation)
		results = append(results, result)
		return result.err
	}
	for _, object := range p.recreateNative {
		if err := run(object.GetKind(), "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			background := metav1.DeletePropagationBackground
			err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}, PropagationPolicy: &background,
			})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}); err != nil {
			return results, err
		}
	}
	if len(p.recreateNative) != 0 {
		return results, fmt.Errorf("router Deployment selector migration awaiting fresh observation")
	}
	for _, secret := range p.tlsSecrets {
		run("Secret", "update", secret, func() error {
			if err := observedIdentity(secret); err != nil {
				return err
			}
			_, err := m.Clients.GetKubeClient().CoreV1().Secrets(secret.Namespace).Update(ctx, secret.DeepCopy(), metav1.UpdateOptions{})
			return err
		})
	}
	for _, certificate := range p.certificates {
		action := "create"
		if certificate.UID != "" {
			action = "update"
		}
		run("Certificate", action, certificate, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().Certificates(certificate.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, certificate, metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(certificate); err != nil {
				return err
			}
			_, err := client.Update(ctx, certificate, metav1.UpdateOptions{})
			return err
		})
	}
	var defaultAccessUID types.UID
	if access := p.routerAccess; access != nil {
		action := "create"
		if access.UID != "" {
			action = "update"
		}
		run("RouterAccess", action, access, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(access.Namespace)
			var written *skupperv2alpha1.RouterAccess
			var err error
			if action == "create" {
				written, err = client.Create(ctx, access.DeepCopy(), metav1.CreateOptions{})
			} else if err = observedIdentity(access); err == nil {
				written, err = client.Update(ctx, access.DeepCopy(), metav1.UpdateOptions{})
			}
			if err == nil {
				defaultAccessUID = written.UID
			}
			return err
		})
	}
	for _, intent := range p.accesses {
		access := intent.DeepCopy()
		if defaultAccessUID != "" && p.desired.DefaultAccess != nil {
			for i, ref := range access.OwnerReferences {
				if ref.Kind == "RouterAccess" && ref.Name == p.desired.DefaultAccess.Name && ref.UID == "" {
					access.OwnerReferences[i].UID = defaultAccessUID
				}
			}
		}
		if len(access.OwnerReferences) == 1 && access.OwnerReferences[0].UID == "" {
			continue
		}
		action := "create"
		if access.UID != "" {
			action = "update"
		}
		run("SecuredAccess", action, access, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(access.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, access, metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(access); err != nil {
				return err
			}
			_, err := client.Update(ctx, access, metav1.UpdateOptions{})
			return err
		})
	}
	apply := func(operation nativeOperation) error {
		object := operation.desired
		if operation.err != nil {
			return run(object.GetKind(), "plan", object, func() error { return operation.err })
		}
		if !operation.required {
			results = append(results, siteActionResult{kind: object.GetKind(), namespace: object.GetNamespace(), name: object.GetName(), action: "apply", outcome: "unchanged"})
			return nil
		}
		if len(operation.handoff) != 0 {
			if err := run(object.GetKind(), "update", object, func() error {
				written, err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Patch(ctx, object.GetName(), types.MergePatchType, operation.handoff, metav1.PatchOptions{})
				if err == nil {
					operation.observed = written
				}
				return err
			}); err != nil {
				return err
			}
		}
		action := "create"
		if operation.observed != nil {
			action = "update"
		}
		unchanged := false
		if err := run(object.GetKind(), action, object, func() error {
			written, err := resources.ApplyNative(ctx, m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()), operation.observed, object, "skupper-controller")
			if err == nil && operation.observed != nil {
				err = m.applyCache.Remember(written, object)
			}
			unchanged = err == nil && operation.observed != nil && written.GetResourceVersion() == operation.observed.GetResourceVersion()
			return err
		}); err != nil {
			return err
		}
		if unchanged {
			results[len(results)-1].outcome = "unchanged"
		}
		return nil
	}
	blocked := map[string]error{}
	// Durable TLS associations and Certificate definitions precede every
	// configuration that can refer to them. Native outputs may still progress.
	for _, result := range results {
		if result.err != nil && (result.kind == "Secret" || result.kind == "Certificate") {
			for _, group := range p.desired.Groups {
				blocked[group] = errors.Join(blocked[group], result.err)
			}
		}
	}
	for _, operation := range p.native {
		if failure := apply(operation); failure != nil {
			// Replica/image/metadata conflicts do not by themselves make a
			// running router unable to consume its configuration. Missing mounts
			// or a foreign/missing Deployment do: gate that group's publication.
			if operation.desired.GetKind() == "Deployment" &&
				(operation.observed == nil || !ownedBySite(operation.observed, p.desired.Site) || !routerConfigMounted(operation.observed, operation.desired)) {
				blocked[operation.desired.GetName()] = failure
			}
		}
	}
	for _, group := range p.desired.Groups {
		if failure := blocked[group]; failure != nil {
			results = append(results, siteActionResult{kind: "ConfigMap", namespace: p.desired.Site.Namespace, name: group, action: "blocked", outcome: "failed", err: failure})
		}
	}
	for _, cm := range p.configMaps {
		if blocked[cm.Name] != nil {
			continue
		}
		action := "create"
		if cm.UID != "" {
			action = "update"
		}
		run("ConfigMap", action, cm, func() error {
			client := m.Clients.GetKubeClient().CoreV1().ConfigMaps(cm.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, cm.DeepCopy(), metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(cm); err != nil {
				return err
			}
			_, err := client.Update(ctx, cm.DeepCopy(), metav1.UpdateOptions{})
			return err
		})
	}
	return results, resultErrors(results)
}

// Failed applies may still leave a usable current-Site router. Check only the
// configuration's filesystem/environment contract, not replicas, sizing or
// metadata. Require every authored mount/source; extra sidecars are preserved.
func routerConfigMounted(observed, desired *unstructured.Unstructured) bool {
	if observed == nil {
		return false
	}
	podSpec := func(object *unstructured.Unstructured) (corev1.PodSpec, error) {
		value, _, err := unstructured.NestedMap(object.Object, "spec", "template", "spec")
		var spec corev1.PodSpec
		if err == nil {
			err = runtime.DefaultUnstructuredConverter.FromUnstructured(value, &spec)
		}
		return spec, err
	}
	actual, err := podSpec(observed)
	if err != nil {
		return false
	}
	wanted, err := podSpec(desired)
	if err != nil {
		return false
	}
	for _, volume := range wanted.Volumes {
		if !slices.ContainsFunc(actual.Volumes, func(v corev1.Volume) bool {
			return v.Name == volume.Name && ((v.EmptyDir != nil && volume.EmptyDir != nil) || reflect.DeepEqual(v.VolumeSource, volume.VolumeSource))
		}) {
			return false
		}
	}
	containersMatch := func(actual, wanted []corev1.Container) bool {
		for _, container := range wanted {
			index := slices.IndexFunc(actual, func(c corev1.Container) bool { return c.Name == container.Name })
			if index < 0 {
				return false
			}
			for _, mount := range container.VolumeMounts {
				if !slices.ContainsFunc(actual[index].VolumeMounts, func(m corev1.VolumeMount) bool { return reflect.DeepEqual(m, mount) }) {
					return false
				}
			}
			for _, env := range container.Env {
				if (env.Name == "SKUPPER_ROUTER_CONFIG" || env.Name == "QDROUTERD_CONF" || env.Name == "QDROUTERD_CONF_TYPE") && !slices.ContainsFunc(actual[index].Env, func(e corev1.EnvVar) bool { return reflect.DeepEqual(e, env) }) {
					return false
				}
			}
		}
		return true
	}
	return containersMatch(actual.Containers, wanted.Containers) && containersMatch(actual.InitContainers, wanted.InitContainers)
}

func resultErrors(results []siteActionResult) error {
	var err error
	for _, result := range results {
		err = errors.Join(err, result.err)
	}
	return err
}

func (m *Scope) executeAction(kind, action string, object metav1.Object, operation func() error) siteActionResult {
	started := time.Now()
	result := siteActionResult{kind: kind, action: action, namespace: object.GetNamespace(), name: object.GetName(), outcome: "succeeded"}
	result.err = m.allowWrite(result.namespace)
	if result.err == nil {
		result.err = operation()
	}
	if result.err != nil {
		result.outcome = "failed"
	}
	result.duration = time.Since(started)
	return result
}

// Cleanup is independent both across resources and of unrelated realization
// failures. Surviving outputs reconstruct it after finite retries are exhausted.
func (m *Scope) cleanup(ctx context.Context, p sitePlan) ([]siteActionResult, error) {
	var results []siteActionResult
	var cleanupErr error
	remove := func(kind string, object metav1.Object, operation func(metav1.DeleteOptions) error) {
		missing := false
		result := m.executeAction(kind, "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			err := operation(metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
			if apierrors.IsNotFound(err) {
				missing = true
				return nil
			}
			return err
		})
		if missing {
			result.outcome = "unchanged"
		}
		results = append(results, result)
		cleanupErr = errors.Join(cleanupErr, result.err)
	}
	for _, object := range p.deleteNative {
		remove(object.GetKind(), object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), options)
		})
	}
	for _, object := range p.deleteServices {
		remove("Service", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().Services(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteConfigMaps {
		remove("ConfigMap", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().ConfigMaps(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteAccesses {
		remove("SecuredAccess", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteRouterAccesses {
		remove("RouterAccess", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	return results, cleanupErr
}
