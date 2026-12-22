package container

import (
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	Kind             = "Container"
	appContainerName = "app"
)

func SelectorLabels(name string) map[string]string {
	return map[string]string{commonv1.LabelKind: Kind, commonv1.LabelName: name}
}

func OwnerLabels(name string, ns corev1.Namespace) (map[string]string, bool) {
	tenant, project := ns.Labels[commonv1.LabelTenant], ns.Labels[commonv1.LabelProject]
	if tenant == "" || project == "" {
		return nil, false
	}
	return commonv1.TenantLabels(Kind, name, tenant, project), true
}

func OwnerRef(c computev1.Container) metav1.OwnerReference {
	controller, block := true, true
	return metav1.OwnerReference{
		APIVersion:         computev1.GroupVersion.String(),
		Kind:               Kind,
		Name:               c.Name,
		UID:                c.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &block,
	}
}

func IsPinned(spec computev1.ContainerSpec) bool {
	return spec.Network.Address != "" || len(spec.Network.Addresses) > 0
}

func PinnedAddresses(spec computev1.ContainerSpec) []string {
	if spec.Network.Address != "" {
		return []string{spec.Network.Address}
	}
	return slices.Clone(spec.Network.Addresses)
}
