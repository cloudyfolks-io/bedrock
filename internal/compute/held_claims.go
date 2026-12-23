package compute

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
)

// The claim of a Volume or a FileShare has no ownerReference (see
// platform.Disown). Its labels name the object, which deletes it.

// disownClaims converts the claims that still have an ownerReference.
func disownClaims(ctx context.Context, c client.Client, key client.ObjectKey, owner types.UID, claims ...client.Object) error {
	for _, claim := range claims {
		if err := platform.Disown(ctx, c, claim, key, owner, nil); err != nil {
			return err
		}
	}
	return nil
}

// deleteClaims deletes those claims at key that are labelled for the object.
func deleteClaims(ctx context.Context, c client.Client, key client.ObjectKey, kind, name string, claims ...client.Object) error {
	for _, claim := range claims {
		err := c.Get(ctx, key, claim)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !labelledFor(claim, kind, name) || !claim.GetDeletionTimestamp().IsZero() {
			continue
		}
		uid := claim.GetUID()
		err = c.Delete(ctx, claim, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationBackground))
		if client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func labelledFor(claim metav1.Object, kind, name string) bool {
	labels := claim.GetLabels()
	return labels[commonv1.LabelKind] == kind && labels[commonv1.LabelName] == name
}

func volumeClaims() []client.Object {
	return []client.Object{emptyOf(dataVolumeGVK), &corev1.PersistentVolumeClaim{}}
}
