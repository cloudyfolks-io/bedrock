package agent

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

func ApplyStatus(ctx context.Context, c client.Client, name string, status platformv1.HostStatus) error {
	desired := &platformv1.Host{
		TypeMeta:   metav1.TypeMeta{APIVersion: platformv1.GroupVersion.String(), Kind: "Host"},
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status:     status,
	}
	return ssa.ApplyStatus(ctx, c, desired, platformv1.AgentFieldManager)
}
