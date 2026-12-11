package operator

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// reconcileControlReplicas scales the control components when the controller
// count crosses three. A release apply sets the same count through
// release.SetControlReplicas, so the two never fight. A component whose kind
// is not installed yet (no Prometheus CRD) is skipped like a missing one.
func reconcileControlReplicas(ctx context.Context, c client.Client) error {
	controllers, err := release.ControlPlaneNodes(ctx, c)
	if err != nil || controllers == 0 {
		return err
	}
	want := int64(release.ControlReplicas(controllers))
	for _, component := range release.ControlComponents {
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(release.ControlComponentGVK(component.Kind))
		err := c.Get(ctx, client.ObjectKey{Namespace: component.Namespace, Name: component.Name}, current)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return err
		}
		if replicas, found, _ := unstructured.NestedInt64(current.Object, "spec", "replicas"); found && replicas == want {
			continue
		}
		patched := current.DeepCopy()
		if err := unstructured.SetNestedField(patched.Object, want, "spec", "replicas"); err != nil {
			return err
		}
		if err := c.Patch(ctx, patched, client.MergeFrom(current)); err != nil {
			return err
		}
	}
	return nil
}
