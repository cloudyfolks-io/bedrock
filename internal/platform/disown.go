package platform

import (
	"context"
	"maps"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Disown drops the ownerReference to owner from the object at key, read into
// obj, and writes the annotations of mark in its place.
//
// An owner that holds a finalizer while something uses it must not own its
// dependents: the garbage collector deletes them at once when the owner is
// deleted in the foreground, whatever holds it. Its controller deletes them.
func Disown(ctx context.Context, c client.Client, obj client.Object, key client.ObjectKey, owner types.UID, mark map[string]string) error {
	err := c.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	refs := obj.GetOwnerReferences()
	kept := slices.DeleteFunc(slices.Clone(refs), func(ref metav1.OwnerReference) bool { return ref.UID == owner })
	if len(kept) == len(refs) {
		return nil
	}
	before := obj.DeepCopyObject().(client.Object)
	obj.SetOwnerReferences(kept)
	if len(mark) > 0 {
		annotations := maps.Clone(obj.GetAnnotations())
		if annotations == nil {
			annotations = map[string]string{}
		}
		maps.Copy(annotations, mark)
		obj.SetAnnotations(annotations)
	}
	return client.IgnoreNotFound(c.Patch(ctx, obj, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}
