//go:build integration

package resources_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"sync/atomic"
	"testing"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/site/resources"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

type nativeWrites struct {
	next  http.RoundTripper
	count *atomic.Int64
}

func (c nativeWrites) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == "POST" || req.Method == "PUT" || req.Method == "PATCH" || req.Method == "DELETE" {
		c.count.Add(1)
	}
	return c.next.RoundTrip(req)
}

func TestRealAPINativeSiteApply(t *testing.T) {
	env := &envtest.Environment{}
	env.ControlPlane.GetAPIServer().Configure().Set("advertise-address", "127.0.0.1")
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	var writes atomic.Int64
	cfg.WrapTransport = func(next http.RoundTripper) http.RoundTripper { return nativeWrites{next, &writes} }
	kube, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "native-site"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "native-site", UID: "site-uid"}}
	image := skuppertypes.ImageDetails{Name: "example.invalid/router:test", PullPolicy: "IfNotPresent"}
	intent, err := site.Derive(site.Snapshot{Namespace: "native-site", SnapshotParameters: site.SnapshotParameters{Controlled: true, RouterImage: image, AdaptorImage: image}, Sites: []*skupperv2alpha1.Site{definition}})
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range intent.Native {
		if object.GetKind() == "Service" {
			legacy := object.DeepCopy()
			legacy.SetName("legacy-native")
			intent.Native = append(intent.Native, legacy)
			break
		}
	}
	decode := func(raw string) *unstructured.Unstructured {
		t.Helper()
		var object unstructured.Unstructured
		if err := json.Unmarshal([]byte(raw), &object); err != nil {
			t.Fatal(err)
		}
		object.SetNamespace("native-site")
		return &object
	}
	const manager = "skupper-controller"
	for _, desired := range intent.Native {
		t.Run(desired.GetKind()+"/"+desired.GetName(), func(t *testing.T) {
			cache := resource.NewSSASuccessCache(64, manager)
			gvr, _ := meta.UnsafeGuessKindToResource(desired.GroupVersionKind())
			api := client.Resource(gvr).Namespace(desired.GetNamespace())
			read := func() *unstructured.Unstructured {
				t.Helper()
				object, err := api.Get(ctx, desired.GetName(), metav1.GetOptions{})
				if err != nil {
					t.Fatal(err)
				}
				return object
			}
			apply := func(observed, intent *unstructured.Unstructured) *unstructured.Unstructured {
				t.Helper()
				handoff, err := resources.NativeOwnershipHandoff(observed, intent, manager)
				if err != nil {
					t.Fatal(err)
				}
				if len(handoff) != 0 {
					observed, err = api.Patch(ctx, intent.GetName(), types.MergePatchType, handoff, metav1.PatchOptions{})
					if err != nil {
						t.Fatal(err)
					}
				}
				object, err := resources.ApplyNative(ctx, api, observed, intent, manager)
				if err != nil {
					t.Fatal(err)
				}
				if observed != nil {
					if err := cache.Remember(object, intent); err != nil {
						t.Fatal(err)
					}
				}
				return object
			}
			required := func(observed, intent *unstructured.Unstructured, want bool) {
				t.Helper()
				before := observed.DeepCopy()
				applied, err := cache.Applied(observed, intent)
				if err != nil || !applied != want {
					t.Fatalf("required=%t want=%t error=%v", !applied, want, err)
				}
				if !reflect.DeepEqual(before, observed) {
					t.Fatal("comparison changed observation")
				}
			}
			initial := desired.DeepCopy()
			initial.SetAnnotations(map[string]string{"owned-before-apply": "remove-me"})
			if desired.GetKind() == "Service" {
				initial.Object["spec"].(map[string]interface{})["ports"] = []interface{}{
					map[string]interface{}{"name": "amqps", "port": int64(8080), "protocol": "TCP", "targetPort": int64(2407)},
					map[string]interface{}{"name": "obsolete", "port": int64(8081), "protocol": "TCP", "targetPort": int64(2408)},
				}
			}
			var created *unstructured.Unstructured
			if desired.GetKind() == "RoleBinding" || desired.GetName() == "legacy-native" {
				// Upgrade from the legacy typed writer: its atomic subjects list
				// omits the same-namespace ServiceAccount namespace and is owned
				// by an Update manager. Equivalent intent must not require force.
				legacy := initial.DeepCopy()
				if desired.GetKind() == "RoleBinding" {
					legacy.Object["subjects"] = []interface{}{map[string]interface{}{"kind": "ServiceAccount", "name": "skupper-router"}}
				}
				created, err = api.Create(ctx, legacy, metav1.CreateOptions{FieldManager: "controller"})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				created = apply(nil, initial)
			}
			// A different Update manager must survive the handoff. A stale
			// handoff must not erase ownership acquired since the snapshot.
			handoff, err := resources.NativeOwnershipHandoff(created, desired, manager)
			if err != nil {
				t.Fatal(err)
			}
			created, err = api.Patch(ctx, desired.GetName(), types.MergePatchType, []byte(`{"metadata":{"labels":{"external-update":"keep"}}}`), metav1.PatchOptions{FieldManager: "external-update"})
			if err != nil {
				t.Fatal(err)
			}
			if len(handoff) != 0 {
				if _, err := api.Patch(ctx, desired.GetName(), types.MergePatchType, handoff, metav1.PatchOptions{}); !apierrors.IsConflict(err) {
					t.Fatalf("stale ownership handoff accepted: %v", err)
				}
			}
			// POST is create-only even when the cache incorrectly reports absence.
			if _, err := resources.ApplyNative(ctx, api, nil, desired, manager); !apierrors.IsAlreadyExists(err) {
				t.Fatalf("stale absent observation: %v", err)
			}
			// POST does not create Apply ownership. Acquire it explicitly once.
			required(created, desired, true)
			settled := apply(created, desired)
			required(settled, desired, false)
			if desired.GetKind() != "RoleBinding" && desired.GetName() != "legacy-native" {
				if _, present := settled.GetAnnotations()["owned-before-apply"]; present {
					t.Fatal("initial authored omission lost before first apply")
				}
			}
			conflictingUpdate := desired.DeepCopy()
			updateLabels := conflictingUpdate.GetLabels()
			if updateLabels == nil {
				updateLabels = map[string]string{}
			}
			updateLabels["external-update"] = "different"
			conflictingUpdate.SetLabels(updateLabels)
			if _, err := resources.ApplyNative(ctx, api, settled, conflictingUpdate, manager); !apierrors.IsConflict(err) {
				t.Fatalf("external Update ownership was erased: %v", err)
			}
			if desired.GetKind() == "Service" {
				allocation, _, err := unstructured.NestedString(settled.Object, "spec", "clusterIP")
				if err != nil || allocation == "" {
					t.Fatalf("Service has no server allocation: %q %v", allocation, err)
				}
				originalAllocation, _, _ := unstructured.NestedString(created.Object, "spec", "clusterIP")
				ports, _, _ := unstructured.NestedSlice(settled.Object, "spec", "ports")
				if allocation != originalAllocation || len(ports) != 1 || ports[0].(map[string]interface{})["port"] != int64(5671) {
					t.Fatalf("first apply retained obsolete ports or changed allocation: %v %q -> %q", ports, originalAllocation, allocation)
				}
			}
			if desired.GetKind() == "Deployment" {
				// POST records Update ownership. A later nonforcing apply must
				// still be able to change a field authored by this same writer.
				resized := desired.DeepCopy()
				if err := unstructured.SetNestedField(resized.Object, int64(2), "spec", "replicas"); err != nil {
					t.Fatal(err)
				}
				settled = apply(settled, resized)
				required(settled, resized, false)
				settled = apply(settled, desired)
				// Preserve an independently authored sidecar and its defaulted
				// fields, while retaining the router's authored emptyDir volumes.
				sidecar := decode(`{"apiVersion":"apps/v1","kind":"Deployment","metadata":{"name":"skupper-router"},"spec":{"template":{"spec":{"containers":[{"name":"external-sidecar","image":"example.invalid/sidecar:test"}]}}}}`)
				raw, _ := json.Marshal(sidecar)
				if _, err := api.Patch(ctx, desired.GetName(), types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "sidecar"}); err != nil {
					t.Fatal(err)
				}
				settled = read()
				// An external-only revision still requires server reevaluation;
				// the resulting success warms the cache without claiming sidecars.
				required(settled, desired, true)
				settled = apply(settled, desired)
				required(settled, desired, false)
			}
			before := writes.Load()
			for range 5 {
				observed := read()
				applied, err := cache.Applied(observed, desired)
				if err != nil {
					t.Fatal(err)
				}
				if !applied {
					apply(observed, desired)
				}
			}
			if writes.Load() != before {
				t.Fatalf("settled write attempts=%d, want zero", writes.Load()-before)
			}
			if read().GetResourceVersion() != settled.GetResourceVersion() {
				t.Fatal("settled stored object mutated")
			}
			if applied, err := resource.NewSSASuccessCache(64, manager).Applied(settled, desired); err != nil || applied {
				t.Fatalf("cold cache must reapply: applied=%t %v", applied, err)
			}
			// Shared external value: values-only comparison misses acquisition and
			// release when the resulting stored label remains identical.
			external := decode(`{"apiVersion":"` + desired.GetAPIVersion() + `","kind":"` + desired.GetKind() + `","metadata":{"name":"` + desired.GetName() + `","labels":{"shared":"same"}}}`)
			raw, _ := json.Marshal(external)
			if _, err := api.Patch(ctx, desired.GetName(), types.ApplyPatchType, raw, metav1.PatchOptions{FieldManager: "external"}); err != nil {
				t.Fatal(err)
			}
			withLabel := desired.DeepCopy()
			labels := withLabel.GetLabels()
			if labels == nil {
				labels = map[string]string{}
			}
			labels["shared"] = "same"
			withLabel.SetLabels(labels)
			required(read(), withLabel, true)
			shared := apply(read(), withLabel)
			required(shared, withLabel, false)
			conflicting := withLabel.DeepCopy()
			conflictingLabels := conflicting.GetLabels()
			conflictingLabels["shared"] = "different"
			conflicting.SetLabels(conflictingLabels)
			if _, err := resources.ApplyNative(ctx, api, shared, conflicting, manager); !apierrors.IsConflict(err) {
				t.Fatalf("shared external ownership was forced: %v", err)
			}
			required(shared, desired, true)
			released := apply(shared, desired)
			if released.GetLabels()["shared"] != "same" {
				t.Fatal("released field owned by external manager removed")
			}
			required(released, desired, false)
			// A unique owned field must actually be removed, not retained by a
			// desired-hash or values-only shortcut.
			withAnnotation := desired.DeepCopy()
			annotations := withAnnotation.GetAnnotations()
			if annotations == nil {
				annotations = map[string]string{}
			}
			annotations["owned"] = "remove-me"
			withAnnotation.SetAnnotations(annotations)
			annotated := apply(read(), withAnnotation)
			required(annotated, desired, true)
			removed := apply(annotated, desired)
			if _, ok := removed.GetAnnotations()["owned"]; ok {
				t.Fatal("owned removal lost")
			}
			required(removed, desired, false)
			if desired.GetKind() == "ServiceAccount" {
				identityOnly := decode(`{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"skupper-router"}}`)
				required(removed, identityOnly, true)
				emptyOwnership := apply(removed, identityOnly)
				// The API need not retain an empty Apply manager entry. Equal
				// empty field sets must settle without repeated PATCH requests.
				required(emptyOwnership, identityOnly, false)
				removed = apply(emptyOwnership, desired)
			}
			// Same-name replacement and stale-RV updates must both be rejected.
			stale := removed.DeepCopy()
			changed := removed.DeepCopy()
			changed.SetAnnotations(map[string]string{"external-update": "new"})
			if _, err := api.Update(ctx, changed, metav1.UpdateOptions{FieldManager: "external-update"}); err != nil {
				t.Fatal(err)
			}
			if _, err := resources.ApplyNative(ctx, api, stale, desired, manager); !apierrors.IsConflict(err) {
				t.Fatalf("stale RV accepted: %v", err)
			}
			if err := api.Delete(ctx, desired.GetName(), metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			replacement := apply(nil, desired)
			if replacement.GetUID() == stale.GetUID() {
				t.Fatal("replacement reused UID")
			}
			if _, err := resources.ApplyNative(ctx, api, stale, desired, manager); err == nil {
				t.Fatal("replacement stolen")
			}
		})
	}
}
