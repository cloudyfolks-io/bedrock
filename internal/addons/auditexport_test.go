package addons

import (
	"context"
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const testImage = "registry.example/bedrock:v1"

func changeSetting(t *testing.T, c client.Client, key, value string) {
	t.Helper()
	var setting platformv1.Setting
	if err := c.Get(context.Background(), client.ObjectKey{Name: key}, &setting); err != nil {
		t.Fatal(err)
	}
	setting.Spec.Value = value
	if err := c.Update(context.Background(), &setting); err != nil {
		t.Fatal(err)
	}
}

func exportDaemonSet(t *testing.T, c client.Client) *appsv1.DaemonSet {
	t.Helper()
	var set appsv1.DaemonSet
	err := c.Get(context.Background(), client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-audit-forward"}, &set)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &set
}

func newExport(t *testing.T) (*ObservabilityReconciler, client.Client) {
	t.Helper()
	r, c := newObservability(t)
	r.Image = testImage
	remove := func() {
		_ = c.Delete(context.Background(), &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "bedrock-audit-forward"}})
	}
	remove()
	t.Cleanup(remove)
	return r, c
}

func TestAuditExportFollowsTheURL(t *testing.T) {
	r, c := newExport(t)
	run := func() *appsv1.DaemonSet {
		t.Helper()
		if err := runObservability(t, r); err != nil {
			t.Fatal(err)
		}
		return exportDaemonSet(t, c)
	}
	if set := run(); set != nil {
		t.Fatal("an export without a URL")
	}
	setSetting(t, c, settings.AuditExportURL, "https://siem.example/audit")
	set := run()
	if set == nil {
		t.Fatal("no DaemonSet")
	}
	env := map[string]string{}
	for _, variable := range set.Spec.Template.Spec.Containers[0].Env {
		env[variable.Name] = variable.Value
	}
	if env["BEDROCK_AUDIT_EXPORT_URL"] != "https://siem.example/audit" {
		t.Errorf("env %v", env)
	}
	if _, set := env["BEDROCK_AUDIT_EXPORT_OBJECTS"]; set {
		t.Error("the objects can hold secrets and stay in the cluster by default")
	}
	setSetting(t, c, settings.AuditExportObjects, "true")
	if set = run(); !slices.Contains(set.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "BEDROCK_AUDIT_EXPORT_OBJECTS", Value: "true"}) {
		t.Errorf("env %v", set.Spec.Template.Spec.Containers[0].Env)
	}

	setSetting(t, c, "platform.additional-ca", "platform-ca")
	setSetting(t, c, settings.AuditExportCA, "")
	set = run()
	if !slices.Contains(set.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: "BEDROCK_AUDIT_EXPORT_CA", Value: "platform-ca\n"}) {
		t.Errorf("the platform CA is not trusted: %v", set.Spec.Template.Spec.Containers[0].Env)
	}

	changeSetting(t, c, settings.AuditExportURL, "http://siem.example/audit")
	if set = run(); set == nil || set.Spec.Template.Spec.Containers[0].Env[0].Value != "https://siem.example/audit" {
		t.Error("an invalid URL must change nothing")
	}
	changeSetting(t, c, settings.AuditExportURL, "https://other.example")
	changeSetting(t, c, settings.AuditExportCA, "garbage")
	if set = run(); set == nil || set.Spec.Template.Spec.Containers[0].Env[0].Value != "https://siem.example/audit" {
		t.Error("an invalid CA must change nothing")
	}

	changeSetting(t, c, settings.AuditExportURL, "")
	if set = run(); set != nil {
		t.Error("the DaemonSet stays without a URL")
	}
}

func TestAuditExportPodsHaveNoRightsAndReadTheLogOnly(t *testing.T) {
	set := auditForwardDaemonSet(testImage, "https://siem.example", "", false)
	spec := set.Spec.Template.Spec
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.ServiceAccountName != "" || spec.HostNetwork {
		t.Error("the pod needs no access to the cluster or to the host network")
	}
	if spec.NodeSelector["bedrock.cloudyfolks.io/role-control-plane"] != "true" {
		t.Errorf("node selector %v", spec.NodeSelector)
	}
	container := spec.Containers[0]
	if container.Image != testImage || !slices.Equal(container.Args, []string{"audit", "forward"}) {
		t.Errorf("image %s args %v", container.Image, container.Args)
	}
	sc := container.SecurityContext
	if !*sc.ReadOnlyRootFilesystem || *sc.AllowPrivilegeEscalation || !slices.Equal(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || !slices.Equal(sc.Capabilities.Add, []corev1.Capability{"DAC_READ_SEARCH"}) {
		t.Errorf("security context %+v", sc)
	}
	if container.Resources.Limits.Memory().IsZero() || container.Resources.Limits.Cpu().IsZero() {
		t.Error("the pod has no limits")
	}
	writable := map[string]string{}
	mounts := map[string]bool{}
	for _, mount := range container.VolumeMounts {
		mounts[mount.MountPath] = mount.ReadOnly
	}
	for _, volume := range spec.Volumes {
		if volume.HostPath != nil {
			writable[volume.HostPath.Path] = volume.Name
		}
		if volume.Secret != nil && (volume.Secret.SecretName != "bedrock-audit-export" || !*volume.Secret.Optional) {
			t.Errorf("secret %+v", volume.Secret)
		}
	}
	if len(writable) != 2 || !mounts["/var/log/bedrock/audit"] || mounts["/var/lib/bedrock/audit-forward"] {
		t.Errorf("host volumes %v mounts read only %v", writable, mounts)
	}
}
