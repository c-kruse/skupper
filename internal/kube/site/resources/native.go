package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/applyconfigurations"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/csaupgrade"
	"sigs.k8s.io/structured-merge-diff/v4/fieldpath"
)

var nativeConverter = applyconfigurations.NewTypeConverter(scheme.Scheme)

var nativeIdentity = fieldpath.NewSet(
	fieldpath.MakePathOrDie("apiVersion"), fieldpath.MakePathOrDie("kind"),
	fieldpath.MakePathOrDie("metadata", "name"), fieldpath.MakePathOrDie("metadata", "namespace"),
)

const nativeInitialFields = "internal.skupper.io/native-initial-fields"

// NativeOwnershipHandoff transfers proven authored fields from this logical
// writer's Update ownership to Apply, without changing values or other managers.
// POST persists its original authored field set so omitted fields can still be
// pruned if inputs change before first apply, including across a restart.
// Legacy typed writers have bounded authoritative collections; legacy router
// Deployments already used SSA. Defaults/allocations are never inferred as
// authored fields. Callers must establish exclusive current-Site ownership.
func NativeOwnershipHandoff(observed, desired *unstructured.Unstructured, manager string) ([]byte, error) {
	if observed == nil {
		return nil, nil
	}
	fields := observed.GetManagedFields()
	applied := &fieldpath.Set{}
	updates := false
	for _, entry := range fields {
		if entry.Subresource != "" {
			continue
		}
		if entry.Operation == metav1.ManagedFieldsOperationUpdate && (entry.Manager == manager || entry.Manager == "controller") {
			updates = true
		}
		if entry.Manager == manager && entry.Operation == metav1.ManagedFieldsOperationApply {
			if entry.APIVersion != desired.GetAPIVersion() || entry.FieldsV1 == nil {
				return nil, fmt.Errorf("unsupported native Apply ownership during handoff")
			}
			owned := &fieldpath.Set{}
			if err := owned.FromJSON(bytes.NewReader(entry.FieldsV1.Raw)); err != nil {
				return nil, err
			}
			applied = applied.Union(owned)
		}
	}
	if !updates {
		return nil, nil
	}
	projection := desired.DeepCopy()
	initial := observed.GetAnnotations()[nativeInitialFields]
	previous := applied
	if initial != "" {
		previous = &fieldpath.Set{}
		if err := previous.FromJSON(bytes.NewBufferString(initial)); err != nil {
			return nil, fmt.Errorf("decode initial native authored fields: %w", err)
		}
	} else if applied.Empty() {
		// Preserve the legacy authoritative collection semantics, not defaulted
		// native fields or arbitrary observed metadata. Deleted template keys
		// without prior authorship evidence retain the old preservation policy.
		paths := [][]string{}
		switch desired.GetKind() {
		case "Service":
			paths = [][]string{{"spec", "ports"}, {"spec", "selector"}}
		case "Role":
			paths = [][]string{{"rules"}}
		case "RoleBinding":
			paths = [][]string{{"subjects"}, {"roleRef"}}
		case "Deployment":
			return nil, fmt.Errorf("native Deployment has no durable authored-field provenance")
		}
		for _, path := range paths {
			value, found, err := unstructured.NestedFieldCopy(observed.Object, path...)
			if err != nil {
				return nil, err
			}
			if found {
				if err := unstructured.SetNestedField(projection.Object, value, path...); err != nil {
					return nil, err
				}
			}
		}
	}
	typed, err := nativeConverter.ObjectToTyped(projection)
	if err != nil {
		return nil, err
	}
	authored, err := typed.ToFieldSet()
	if err != nil {
		return nil, err
	}
	authored = authored.Union(previous).Difference(nativeIdentity)
	// Update ownership also records present map/list-item containers. Transfer
	// those ancestors when present, not only their authored leaves; otherwise
	// a later removal/recreation can conflict with our own empty-map ownership.
	ancestors := &fieldpath.Set{}
	authored.Iterate(func(path fieldpath.Path) {
		for length := 1; length < len(path); length++ {
			ancestors.Insert(path[:length])
		}
	})
	authored = authored.Union(ancestors)
	retained := make([]metav1.ManagedFieldsEntry, 0, len(fields))
	var defaults []metav1.ManagedFieldsEntry
	changed := false
	for _, entry := range fields {
		if entry.Operation == metav1.ManagedFieldsOperationUpdate && entry.Subresource == "" && (entry.Manager == manager || entry.Manager == "controller") {
			if entry.APIVersion != desired.GetAPIVersion() || entry.FieldsV1 == nil {
				return nil, fmt.Errorf("unsupported native Update ownership during handoff")
			}
			owned := &fieldpath.Set{}
			if err := owned.FromJSON(bytes.NewReader(entry.FieldsV1.Raw)); err != nil {
				return nil, err
			}
			transfer := owned.Intersection(authored)
			remaining := owned.Difference(transfer)
			if !remaining.Empty() {
				raw, err := remaining.ToJSON()
				if err != nil {
					return nil, err
				}
				unmanaged := entry
				unmanaged.FieldsV1 = &metav1.FieldsV1{Raw: raw}
				defaults = append(defaults, unmanaged)
			}
			if !transfer.Empty() {
				changed = true
				raw, err := transfer.ToJSON()
				if err != nil {
					return nil, err
				}
				entry.FieldsV1 = &metav1.FieldsV1{Raw: raw}
			} else {
				continue
			}
		}
		retained = append(retained, entry)
	}
	if !changed {
		return nil, nil
	}
	if observed.GetUID() == "" || observed.GetResourceVersion() == "" {
		return nil, fmt.Errorf("native ownership handoff requires observed UID and resourceVersion")
	}
	// Use client-go's ownership-upgrade primitive, but only on proven authored
	// fields. Its stock whole-Update migration would also claim allocations and
	// admission/defaulted fields. Reattach those untouched Update entries below.
	upgrade := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{ManagedFields: retained}}
	if err := csaupgrade.UpgradeManagedFields(upgrade, sets.New(manager, "controller"), manager); err != nil {
		return nil, err
	}
	metadata := map[string]interface{}{
		"uid": observed.GetUID(), "resourceVersion": observed.GetResourceVersion(), "managedFields": append(upgrade.GetManagedFields(), defaults...),
	}
	if initial != "" {
		metadata["annotations"] = map[string]interface{}{nativeInitialFields: nil}
	}
	return json.Marshal(map[string]interface{}{"metadata": metadata})
}

// ApplyNative executes an already authorized operation. Callers must establish
// exclusive current-Site ownership from the snapshot before planning updates.
// Absence means POST, not SSA with resourceVersion=0 (which is not a native
// create-only guard). Existing updates cannot steal a replacement or overwrite
// an object changed since the observation. Neither path forces field ownership.
func ApplyNative(ctx context.Context, client dynamic.ResourceInterface, observed, desired *unstructured.Unstructured, manager string) (*unstructured.Unstructured, error) {
	if desired == nil || manager == "" {
		return nil, fmt.Errorf("native Site intent and field manager are required")
	}
	object := desired.DeepCopy()
	if observed == nil {
		typed, err := nativeConverter.ObjectToTyped(object)
		if err != nil {
			return nil, err
		}
		fields, err := typed.ToFieldSet()
		if err != nil {
			return nil, err
		}
		raw, err := fields.Difference(nativeIdentity).ToJSON()
		if err != nil {
			return nil, err
		}
		annotations := object.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[nativeInitialFields] = string(raw)
		object.SetAnnotations(annotations)
		return client.Create(ctx, object, metav1.CreateOptions{FieldManager: manager})
	}
	if observed.GetUID() == "" || observed.GetResourceVersion() == "" ||
		observed.GroupVersionKind() != desired.GroupVersionKind() || observed.GetName() != desired.GetName() || observed.GetNamespace() != desired.GetNamespace() {
		return nil, fmt.Errorf("guarded native Site update requires matching observed identity, UID and resourceVersion")
	}
	object.SetUID(observed.GetUID())
	object.SetResourceVersion(observed.GetResourceVersion())
	data, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	return client.Patch(ctx, object.GetName(), types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: manager})
}
