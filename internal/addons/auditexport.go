package addons

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/audit/forward"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	auditForwardName = "bedrock-audit-forward"
	additionalCA     = "platform.additional-ca"
)

// applyAuditExport runs a forwarder on every controller while the export has a
// URL. It does not touch the API server. An invalid value leaves the export as
// it is; the Setting says why.
func (r *ObservabilityReconciler) applyAuditExport(ctx context.Context, values map[string]string) error {
	url, ca := values[settings.AuditExportURL], values[settings.AuditExportCA]
	if url == "" {
		var existing appsv1.DaemonSet
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: auditForwardName}, &existing)
		if err == nil {
			err = r.Client.Delete(ctx, &existing)
		}
		if err := client.IgnoreNotFound(err); err != nil {
			return fmt.Errorf("remove the audit export: %w", err)
		}
		return nil
	}
	if validOrEmpty(settings.AuditExportURL, url) == "" || validOrEmpty(settings.AuditExportCA, ca) != ca {
		return nil
	}
	var bundle strings.Builder
	for _, certificates := range []string{values[additionalCA], ca} {
		if certificates != "" {
			bundle.WriteString(strings.TrimSpace(certificates) + "\n")
		}
	}
	if err := ssa.Apply(ctx, r.Client, auditForwardDaemonSet(r.Image, url, bundle.String(), values[settings.AuditExportObjects] == "true"), platformv1.AddonsFieldManager); err != nil {
		return fmt.Errorf("audit export: %w", err)
	}
	return nil
}

// auditForwardDaemonSet needs no right in the cluster: the URL and the CA are in
// its environment and the kubelet mounts the token. kube-apiserver writes the
// log with mode 0600 as a user of its own, so the forwarder is root with the
// one capability that reads files of other users and cannot write them.
func auditForwardDaemonSet(image, url, ca string, objects bool) *appsv1.DaemonSet {
	selector := map[string]string{"app": auditForwardName}
	env := []corev1.EnvVar{{Name: forward.URLEnv, Value: url}}
	if ca != "" {
		env = append(env, corev1.EnvVar{Name: forward.CAEnv, Value: ca})
	}
	if objects {
		env = append(env, corev1.EnvVar{Name: forward.ObjectsEnv, Value: "true"})
	}
	env = append(env, corev1.EnvVar{Name: "GOMEMLIMIT", Value: "200MiB"})
	hostDirectory := func(path string, kind corev1.HostPathType) corev1.VolumeSource {
		return corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path, Type: &kind}}
	}
	return &appsv1.DaemonSet{
		TypeMeta: metav1.TypeMeta{APIVersion: "apps/v1", Kind: "DaemonSet"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: release.SystemNamespace,
			Name:      auditForwardName,
			Labels:    map[string]string{commonv1.LabelKind: "Setting", commonv1.LabelName: settings.AuditExportURL},
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: selector},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: selector},
				Spec: corev1.PodSpec{
					NodeSelector:                 map[string]string{roles.LabelPrefix + platformv1.RoleControlPlane: "true"},
					Tolerations:                  []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
					AutomountServiceAccountToken: ptr.To(false),
					EnableServiceLinks:           ptr.To(false),
					SecurityContext: &corev1.PodSecurityContext{
						RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0)),
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Containers: []corev1.Container{{
						Name:  "forward",
						Image: image,
						Args:  []string{"audit", "forward"},
						Env:   env,
						Ports: []corev1.ContainerPort{{Name: "metrics", ContainerPort: forward.MetricsPort}},
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}, Add: []corev1.Capability{"DAC_READ_SEARCH"}},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("256Mi")},
						},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "log", MountPath: audit.LogDir, ReadOnly: true},
							{Name: "position", MountPath: hostpaths.AuditForwardDir},
							{Name: "token", MountPath: forward.TokenDir, ReadOnly: true},
						},
					}},
					Volumes: []corev1.Volume{
						{Name: "log", VolumeSource: hostDirectory(audit.LogDir, corev1.HostPathDirectory)},
						{Name: "position", VolumeSource: hostDirectory(hostpaths.AuditForwardDir, corev1.HostPathDirectoryOrCreate)},
						{Name: "token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: forward.SecretName, Optional: ptr.To(true)}}},
					},
				},
			},
		},
	}
}
