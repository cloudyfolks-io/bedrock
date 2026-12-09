package operator

import (
	"context"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// reconcileControlReplicas scales the leader-elected control components when
// the controller count crosses three. A release apply sets the same count
// through release.SetControlReplicas, so the two never fight.
func reconcileControlReplicas(ctx context.Context, c client.Client) error {
	controllers, err := release.ControlPlaneNodes(ctx, c)
	if err != nil || controllers == 0 {
		return err
	}
	want := int32(release.ControlReplicas(controllers))
	for _, component := range release.ControlComponents {
		var deployment appsv1.Deployment
		err := c.Get(ctx, client.ObjectKey{Namespace: component.Namespace, Name: component.Name}, &deployment)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if deployment.Spec.Replicas != nil && *deployment.Spec.Replicas == want {
			continue
		}
		patched := deployment.DeepCopy()
		patched.Spec.Replicas = &want
		if err := c.Patch(ctx, patched, client.MergeFrom(&deployment)); err != nil {
			return err
		}
	}
	return nil
}
