package tenancy

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
)

func launcherPod(namespace, name, claim string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"kubevirt.io": "virt-launcher"}},
		Spec: corev1.PodSpec{
			SecurityContext: &corev1.PodSecurityContext{FSGroup: ptr.To(int64(107))},
			Containers:      []corev1.Container{{Name: "compute", Image: "registry.test/virt-launcher"}},
			Volumes: []corev1.Volume{{Name: "disk", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}},
		},
	}
}

func TestLauncherPodsWithAShareKeepTheModesOfItsFiles(t *testing.T) {
	admin, _ := startEnv(t)
	ctx := context.Background()
	tenant := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-web", Labels: map[string]string{commonv1.LabelTenant: "acme"}}}
	platform := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "platform"}}
	mustCreate(t, admin, tenant, platform)
	applyFile(t, admin, manifestPath("86-tenancy", "47-file-share-policy.yaml"))

	policyOf := func(pod *corev1.Pod) *corev1.PodFSGroupChangePolicy {
		if err := admin.Create(ctx, pod, client.DryRunAll); err != nil {
			t.Fatal(err)
		}
		if got := ptr.Deref(pod.Spec.SecurityContext.FSGroup, 0); got != 107 {
			t.Fatalf("fsGroup %d", got)
		}
		return pod.Spec.SecurityContext.FSGroupChangePolicy
	}
	waitFor(t, func() bool { return policyOf(launcherPod("acme-web", "probe", "share-media")) != nil })

	if got := policyOf(launcherPod("acme-web", "vm", "share-media")); got == nil || *got != corev1.FSGroupChangeOnRootMismatch {
		t.Errorf("launcher pod with a share: %v", got)
	}
	if got := policyOf(launcherPod("acme-web", "plain", "data1")); got != nil {
		t.Errorf("launcher pod without a share: %v", *got)
	}
	other := launcherPod("acme-web", "container", "share-media")
	other.Labels = nil
	if got := policyOf(other); got != nil {
		t.Errorf("a pod of another workload: %v", *got)
	}
	if got := policyOf(launcherPod("platform", "vm", "share-media")); got != nil {
		t.Errorf("a pod outside the projects: %v", *got)
	}
}
