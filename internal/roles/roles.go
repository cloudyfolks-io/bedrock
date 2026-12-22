package roles

import (
	"slices"

	corev1 "k8s.io/api/core/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	LabelPrefix     = "bedrock.cloudyfolks.io/role-"
	FabricGWLabel   = "fabric.cloudyfolks.io/external-gw"
	FabricRoleLabel = "fabric/role"
	NoWorkloadTaint = "bedrock.cloudyfolks.io/no-workload"
	// ImagesImportingTaint keeps workloads off a joined node until k0s has
	// imported the images of its bundle. bedrock join registers the node
	// with it, and the operator removes it when the agent reports the import.
	ImagesImportingTaint = "bedrock.cloudyfolks.io/images-importing"
)

// ImagesImportingRegistration is the --taints value of k0s for the taint.
const ImagesImportingRegistration = ImagesImportingTaint + "=true:NoSchedule"

func ManagedLabelKeys() []string {
	keys := []string{FabricGWLabel, FabricRoleLabel, platformv1.LabelManaged}
	for _, role := range platformv1.AllRoles() {
		keys = append(keys, LabelPrefix+role)
	}
	return keys
}

func Labels(names []string) map[string]string {
	labels := map[string]string{}
	for _, role := range names {
		labels[LabelPrefix+role] = "true"
	}
	if slices.Contains(names, platformv1.RoleFabricGateway) {
		labels[FabricGWLabel] = "true"
	}
	if slices.Contains(names, platformv1.RoleControlPlane) {
		labels[FabricRoleLabel] = "master"
	}
	return labels
}

func Taints(names []string) []corev1.Taint {
	if slices.Contains(names, platformv1.RoleWorkload) {
		return nil
	}
	return []corev1.Taint{{Key: NoWorkloadTaint, Effect: corev1.TaintEffectNoSchedule}}
}

func FromLabels(labels map[string]string) []string {
	var out []string
	for _, role := range platformv1.AllRoles() {
		if labels[LabelPrefix+role] == "true" {
			out = append(out, role)
		}
	}
	return out
}
