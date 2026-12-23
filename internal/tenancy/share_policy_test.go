package tenancy

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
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

// virtiofsContainer is the container that KubeVirt v1.9.0 adds to a launcher pod
// for a share.
func virtiofsContainer(share string) corev1.Container {
	return corev1.Container{
		Name:    "virtiofs-" + share,
		Image:   "registry.test/virt-launcher",
		Command: []string{"/usr/libexec/virtiofsd"},
		Args: []string{"--socket-path=/var/run/kubevirt/virtiofs-containers/" + share + ".sock", "--shared-dir=/" + share, "--sandbox=none", "--cache=auto",
			"--migration-on-error=guest-error", "--migration-mode=find-paths"},
		SecurityContext: &corev1.SecurityContext{
			RunAsUser:                ptr.To(int64(107)),
			RunAsGroup:               ptr.To(int64(107)),
			RunAsNonRoot:             ptr.To(true),
			AllowPrivilegeEscalation: ptr.To(false),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	}
}

func TestVirtiofsdOfAShareRunsAsRoot(t *testing.T) {
	admin, _ := startEnv(t)
	ctx := context.Background()
	mustCreate(t, admin, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "virtiofsd-web", Labels: map[string]string{commonv1.LabelTenant: "virtiofsd"}}})
	applyFile(t, admin, manifestPath("86-tenancy", "47-file-share-policy.yaml"))

	create := func(claim string, containers ...corev1.Container) []corev1.Container {
		pod := launcherPod("virtiofsd-web", "vm", claim)
		pod.Spec.Containers = append(pod.Spec.Containers, containers...)
		if err := admin.Create(ctx, pod, client.DryRunAll); err != nil {
			t.Fatal(err)
		}
		return pod.Spec.Containers
	}
	waitFor(t, func() bool {
		return ptr.Deref(create("share-media", virtiofsContainer("media"))[1].SecurityContext.RunAsUser, 0) == 0
	})

	want := func(share string) corev1.Container {
		container := virtiofsContainer(share)
		container.Args = append(container.Args, "--socket-group=qemu", "--modcaps=-mknod:-setfcap")
		container.SecurityContext.RunAsUser = ptr.To(int64(0))
		container.SecurityContext.RunAsGroup = ptr.To(int64(0))
		container.SecurityContext.RunAsNonRoot = ptr.To(false)
		container.SecurityContext.Capabilities.Add = []corev1.Capability{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "SETGID", "SETUID", "SETPCAP"}
		return container
	}
	got := create("share-media", virtiofsContainer("media"), virtiofsContainer("docs"))
	for index, expected := range []corev1.Container{want("media"), want("docs")} {
		container := got[index+1]
		if !equality.Semantic.DeepEqual(container.Args, expected.Args) || !equality.Semantic.DeepEqual(container.SecurityContext, expected.SecurityContext) {
			t.Errorf("%s: args %v, security context %s", container.Name, container.Args, toJSON(t, container.SecurityContext))
		}
	}
	if got[0].SecurityContext != nil || len(got[0].Args) != 0 {
		t.Errorf("the compute container changed: %v %v", got[0].Args, got[0].SecurityContext)
	}

	// A KubeVirt that renders the container differently gets it back unchanged:
	// a second --socket-group would stop virtiofsd and with it the VM.
	for name, change := range map[string]func(*corev1.Container){
		"another name":    func(c *corev1.Container) { c.Name = "fs-media" },
		"another command": func(c *corev1.Container) { c.Command = []string{"/usr/bin/virtiofsd"} },
		"another user":    func(c *corev1.Container) { c.SecurityContext.RunAsUser = ptr.To(int64(1001)) },
		"socket group":    func(c *corev1.Container) { c.Args = append(c.Args, "--socket-group=qemu") },
		"capabilities":    func(c *corev1.Container) { c.Args = append(c.Args, "--modcaps=+sys_admin") },
		"no security":     func(c *corev1.Container) { c.SecurityContext = nil },
		"no arguments":    func(c *corev1.Container) { c.Args = nil },
	} {
		container := virtiofsContainer("media")
		change(&container)
		sent := container.DeepCopy()
		after := create("share-media", container)[1]
		if !equality.Semantic.DeepEqual(after.Args, sent.Args) || !equality.Semantic.DeepEqual(after.SecurityContext, sent.SecurityContext) {
			t.Errorf("%s: changed to args %v, security context %s", name, after.Args, toJSON(t, after.SecurityContext))
		}
	}
	if after := create("data1", virtiofsContainer("media"))[1]; ptr.Deref(after.SecurityContext.RunAsUser, 0) != 107 {
		t.Errorf("a launcher pod without a share: %s", toJSON(t, after.SecurityContext))
	}
}

func TestAShareMigratesOnlyToARootVirtiofsd(t *testing.T) {
	admin, _ := startEnv(t)
	ctx := context.Background()
	mustCreate(t, admin,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "migration-web", Labels: map[string]string{commonv1.LabelTenant: "migration"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "migration-platform"}})
	applyFile(t, admin, manifestPath("86-tenancy", "47-file-share-policy.yaml"))

	target := func(namespace, volume string, change func(*corev1.Container)) error {
		pod := launcherPod(namespace, "vm", "share-media")
		pod.Labels["kubevirt.io/migrationJobUID"] = "6f1c"
		pod.Spec.Volumes[0].Name = volume
		container := virtiofsContainer("media")
		change(&container)
		pod.Spec.Containers = append(pod.Spec.Containers, container)
		return admin.Create(ctx, pod, client.DryRunAll)
	}
	// The mutating policy leaves a container with another command alone.
	unchanged := func(c *corev1.Container) { c.Command = []string{"/usr/bin/virtiofsd"} }
	// The validating and the mutating policy become active each on its own.
	waitFor(t, func() bool {
		return target("migration-web", "media", unchanged) != nil && target("migration-web", "media", func(*corev1.Container) {}) == nil
	})

	for name, change := range map[string]func(*corev1.Container){
		"another command": unchanged,
		"another name":    func(c *corev1.Container) { c.Name = "fs-media" },
		"no security":     func(c *corev1.Container) { c.SecurityContext = nil },
	} {
		if err := target("migration-web", "media", change); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A data disk has a volume name of its own, whatever its claim is called.
	if err := target("migration-web", "vol-share-media", unchanged); err != nil {
		t.Errorf("a disk with a claim that begins with share-: %v", err)
	}
	if err := target("migration-platform", "media", unchanged); err != nil {
		t.Errorf("a pod outside the projects: %v", err)
	}
	start := launcherPod("migration-web", "start", "share-media")
	start.Spec.Volumes[0].Name = "media"
	container := virtiofsContainer("media")
	unchanged(&container)
	start.Spec.Containers = append(start.Spec.Containers, container)
	if err := admin.Create(ctx, start, client.DryRunAll); err != nil {
		t.Errorf("a start of a virtual machine: %v", err)
	}
}

func toJSON(t *testing.T, value any) string {
	t.Helper()
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}
