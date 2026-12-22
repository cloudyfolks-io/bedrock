package cli

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

// freshInstallHealthCheck is the default health check of a TCP listener
// without healthCheck on a new cluster. The Setting default stays false, so
// a cluster installed before the Setting existed keeps its listeners as they
// are.
const freshInstallHealthCheck = "true"

// recordFreshInstallHealthCheck sets the health-check default of a new
// cluster. A cluster is new when init has not created the Cluster yet: a
// second init, or an init on an upgraded cluster, finds the Cluster and keeps
// the Setting as it is. An existing value is never changed.
func recordFreshInstallHealthCheck(ctx context.Context, c client.Client) error {
	var cluster platformv1.Cluster
	err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
		return err
	}
	key := network.SettingDefaultHealthCheck
	desired := &platformv1.Setting{
		ObjectMeta: metav1.ObjectMeta{Name: key, Labels: map[string]string{commonv1.LabelKind: "Setting", commonv1.LabelName: key}},
		Spec:       platformv1.SettingSpec{Value: freshInstallHealthCheck},
	}
	return createOrUpdateSpec(ctx, c, desired, func(current *platformv1.Setting) {
		if current.Spec.Value == "" {
			current.Spec = desired.Spec
		}
	})
}
