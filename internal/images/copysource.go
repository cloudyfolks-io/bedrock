package images

import (
	"cmp"
	"context"
	"slices"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

var claimGVK = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaim"}

// encrypting says whether a volume type encrypts, so that every golden
// snapshot needs a claim that CDI can copy.
func encrypting(ctx context.Context, c client.Reader) (bool, error) {
	var types bedrockstoragev1.VolumeTypeList
	if err := c.List(ctx, &types); err != nil {
		return false, err
	}
	return slices.ContainsFunc(types.Items, func(t bedrockstoragev1.VolumeType) bool {
		return t.Spec.Encryption != nil && t.DeletionTimestamp.IsZero()
	}), nil
}

func encryptedClaim(ctx context.Context, c client.Reader, claim *corev1.PersistentVolumeClaim) (bool, error) {
	if claim == nil || claim.Spec.StorageClassName == nil {
		return false, nil
	}
	var class storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: *claim.Spec.StorageClassName}, &class); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return class.Parameters["encrypted"] == "true", nil
}

// copySources keeps one claim per image while a type encrypts, of the golden
// snapshot of the alias, and none when no type does.
func copySources(s Subject, w World, plan *Plan) {
	current := ""
	if w.Encrypting {
		target := aliasTarget(s, w)
		if target == "" {
			return
		}
		current = CopySourceName(target)
		if claim := copySourceOf(s, w, target); claim != nil {
			plan.Create = append(plan.Create, claim)
		}
	}
	for _, claim := range w.Claims {
		if claim.Name == current || !isCopySourceOf(s, claim) {
			continue
		}
		if copying(w, claim.Namespace, claim.Name) {
			plan.Requeue = cmp.Or(plan.Requeue, pruneRetry)
			continue
		}
		stale := &unstructured.Unstructured{}
		stale.SetGroupVersionKind(claimGVK)
		stale.SetNamespace(claim.Namespace)
		stale.SetName(claim.Name)
		plan.Delete = append(plan.Delete, stale)
	}
}

func isCopySourceOf(s Subject, claim corev1.PersistentVolumeClaim) bool {
	for key, value := range ownedLabels(s) {
		if claim.Labels[key] != value {
			return false
		}
	}
	return claim.Labels[LabelCopySource] == "true"
}

// copying says whether a DataVolume still reads the claim.
func copying(w World, namespace, claim string) bool {
	return slices.ContainsFunc(w.DataVolumes, func(dv unstructured.Unstructured) bool {
		name, _, _ := unstructured.NestedString(dv.Object, "spec", "source", "pvc", "name")
		phase, _, _ := unstructured.NestedString(dv.Object, "status", "phase")
		return name == claim && refNamespace(dv, "source", "pvc") == namespace && phase != "Succeeded"
	})
}

func aliasTarget(s Subject, w World) string {
	target := ""
	for i := range w.DataSources {
		if w.DataSources[i].GetName() == s.Name {
			target = snapshotOf(&w.DataSources[i])
		}
	}
	return target
}

// copySourceOf is the claim to make of the snapshot, or nil when there is one
// or the snapshot is not ready.
func copySourceOf(s Subject, w World, target string) *unstructured.Unstructured {
	index := slices.IndexFunc(w.Snapshots, func(snapshot unstructured.Unstructured) bool { return snapshot.GetName() == target })
	if index < 0 || !SnapshotReady(&w.Snapshots[index]) {
		return nil
	}
	snapshot := w.Snapshots[index]
	size, _, _ := unstructured.NestedString(snapshot.Object, "status", "restoreSize")
	name := CopySourceName(snapshot.GetName())
	if size == "" || slices.ContainsFunc(w.Claims, func(claim corev1.PersistentVolumeClaim) bool { return claim.Name == name }) {
		return nil
	}
	claim := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"storageClassName": StorageClass,
		// Block and shared, so that several copies read it at once.
		"volumeMode":  "Block",
		"accessModes": []any{"ReadWriteMany"},
		"dataSource":  map[string]any{"apiGroup": VolumeSnapshotGVK.Group, "kind": VolumeSnapshotGVK.Kind, "name": snapshot.GetName()},
		"resources":   map[string]any{"requests": map[string]any{"storage": size}},
	}}}
	claim.SetGroupVersionKind(claimGVK)
	claim.SetNamespace(s.Namespace)
	claim.SetName(name)
	labels := map[string]string{LabelCopySource: "true"}
	for key, value := range s.Labels {
		labels[key] = value
	}
	claim.SetLabels(labels)
	owner := false
	// The claim goes with its version of the image.
	claim.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: VolumeSnapshotGVK.GroupVersion().String(), Kind: VolumeSnapshotGVK.Kind,
		Name: snapshot.GetName(), UID: snapshot.GetUID(), Controller: &owner,
	}})
	return claim
}
