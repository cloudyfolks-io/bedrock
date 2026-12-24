package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

// ioHosts numbers the namespaces: the control plane keeps them between runs.
var ioHosts atomic.Int64

// ioHost is a fake workload host with its /sys, its pod cgroups and the
// objects of the pods on it. io.max of a pod behaves as in the kernel: a write
// changes one device, and a device without a limit is not listed.
type ioHost struct {
	t         *testing.T
	root      string
	node      string
	namespace string
	exec      *host.FakeExec
	deps      Deps
	writes    int
}

func newIOHost(t *testing.T, name string, tenant bool) *ioHost {
	t.Helper()
	ctx := context.Background()
	name = fmt.Sprintf("%s-%d", name, ioHosts.Add(1))
	labels := map[string]string{}
	if tenant {
		labels[commonv1.LabelTenant] = "acme"
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	if err := k8sClient.Create(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	h := &ioHost{t: t, root: t.TempDir(), node: "node-" + name, namespace: name, exec: &host.FakeExec{ResponsePrefixes: map[string]string{"systemctl set-property --runtime ": ""}}}
	h.file("sys/fs/cgroup/cgroup.controllers", "cpuset cpu io memory pids\n")
	h.deps = newDeps(h.exec, time.Now())
	h.deps.Root, h.deps.Node = h.root, h.node
	h.deps.IOLimits = &IOLimits{Write: h.writeIOMax}
	return h
}

func (h *ioHost) file(name, content string) {
	h.t.Helper()
	path := filepath.Join(h.root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ioHost) writeIOMax(root string, pod host.PodCgroup, device string, limits host.IOMax) error {
	h.writes++
	devices, err := host.ReadIOMax(root, pod)
	if err != nil {
		return err
	}
	devices[device] = limits
	maps.DeleteFunc(devices, func(_ string, l host.IOMax) bool { return l == host.IOMax{} })
	var lines []string
	for name, l := range devices {
		lines = append(lines, l.Line(name)+"\n")
	}
	h.file("sys/fs/cgroup/"+pod.Dir+"/io.max", strings.Join(lines, ""))
	return nil
}

// rbd maps an image as device 252:<16*id>.
func (h *ioHost) rbd(id int, image string) string {
	dev := fmt.Sprintf("252:%d", 16*id)
	h.file(fmt.Sprintf("sys/bus/rbd/devices/%d/pool", id), "bedrock-block\n")
	h.file(fmt.Sprintf("sys/bus/rbd/devices/%d/name", id), image+"\n")
	h.file(fmt.Sprintf("sys/block/rbd%d/dev", id), dev+"\n")
	return dev
}

func (h *ioHost) luks(id, dm int, image string) string {
	dev := fmt.Sprintf("253:%d", dm)
	h.file(fmt.Sprintf("sys/block/rbd%d/holders/dm-%d/x", id, dm), "")
	h.file(fmt.Sprintf("sys/block/dm-%d/dev", dm), dev+"\n")
	h.file(fmt.Sprintf("sys/block/dm-%d/dm/name", dm), "luks-rbd-"+image+"\n")
	return dev
}

// claim makes a bound claim of a volume type and its volume.
func (h *ioHost) claim(name, volumeType string, attributes map[string]string) {
	h.t.Helper()
	ctx := context.Background()
	pvName := h.namespace + "-" + name
	full := map[string]string{"pool": "bedrock-block", "imageName": "csi-vol-" + name}
	maps.Copy(full, attributes)
	pv := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: pvName},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{
				Driver: "rook-ceph.rbd.csi.ceph.com", VolumeHandle: "0001-" + name, VolumeAttributes: full,
			}},
		},
	}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: ptr.To(storagev1.ClassOfType(volumeType)), VolumeName: pvName,
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
		},
	}
	for _, object := range []client.Object{pv, pvc} {
		if err := k8sClient.Create(ctx, object); err != nil {
			h.t.Fatal(err)
		}
	}
	h.t.Cleanup(func() { _ = k8sClient.Delete(ctx, pv) })
}

// pod makes a running pod of the node with the claims, and its cgroup with the
// systemd driver.
func (h *ioHost) pod(name string, change func(*corev1.Pod), claims ...string) (types.UID, string) {
	h.t.Helper()
	ctx := context.Background()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: h.namespace},
		Spec: corev1.PodSpec{
			NodeName: h.node, TerminationGracePeriodSeconds: ptr.To(int64(0)),
			Containers: []corev1.Container{{Name: "c", Image: "c"}},
		},
	}
	for _, claim := range claims {
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim, VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}})
		pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{Name: claim, MountPath: "/" + claim})
	}
	if change != nil {
		change(pod)
	}
	if err := k8sClient.Create(ctx, pod); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = k8sClient.Delete(ctx, pod) })
	pod.Status.Phase = corev1.PodRunning
	if err := k8sClient.Status().Update(ctx, pod); err != nil {
		h.t.Fatal(err)
	}
	slice := "kubepods-burstable-pod" + strings.ReplaceAll(string(pod.UID), "-", "_") + ".slice"
	dir := "kubepods.slice/kubepods-burstable.slice/" + slice
	h.file("sys/fs/cgroup/"+dir+"/io.max", "")
	return pod.UID, dir
}

func (h *ioHost) volumeType(name string, limits *storagev1.VolumeLimits) {
	h.t.Helper()
	ctx := context.Background()
	volumeType := &storagev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: storagev1.VolumeTypeSpec{Limits: limits}}
	if err := k8sClient.Create(ctx, volumeType); err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = k8sClient.Delete(ctx, volumeType) })
}

func (h *ioHost) setLimits(name string, limits *storagev1.VolumeLimits) {
	h.t.Helper()
	var volumeType storagev1.VolumeType
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &volumeType); err != nil {
		h.t.Fatal(err)
	}
	volumeType.Spec.Limits = limits
	if err := k8sClient.Update(context.Background(), &volumeType); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ioHost) apply() metav1.Condition {
	h.t.Helper()
	if err := ApplyIOLimits(context.Background(), k8sClient, h.deps); err != nil {
		h.t.Fatal(err)
	}
	conditions := h.deps.IOLimits.conditions(nil, 1)
	if len(conditions) != 1 || conditions[0].Type != platformv1.ConditionIOLimitsApplied {
		h.t.Fatalf("conditions %+v", conditions)
	}
	return conditions[0]
}

func (h *ioHost) requireIOMax(dir string, want map[string]host.IOMax) {
	h.t.Helper()
	got, err := host.ReadIOMax(h.root, host.PodCgroup{Dir: dir})
	if err != nil || !maps.Equal(got, want) {
		h.t.Fatalf("%s: io.max %+v %v, want %+v", dir, got, err, want)
	}
}

func requireApplied(t *testing.T, cond metav1.Condition) {
	t.Helper()
	if cond.Status != metav1.ConditionTrue || cond.Reason != "Applied" {
		t.Fatalf("condition %+v", cond)
	}
}

func requireNotApplied(t *testing.T, cond metav1.Condition, reason, message string) {
	t.Helper()
	if cond.Status != metav1.ConditionFalse || cond.Reason != reason || !strings.Contains(cond.Message, message) {
		t.Fatalf("condition %+v, want %s with %q", cond, reason, message)
	}
}

func readIOPS(value int64) *storagev1.VolumeLimits {
	return &storagev1.VolumeLimits{ReadIOPS: ptr.To(value)}
}

func TestIOLimitsFollowTheTypeOfEachDisk(t *testing.T) {
	h := newIOHost(t, "io-follow", true)
	h.volumeType("follow", &storagev1.VolumeLimits{
		ReadIOPS: ptr.To(int64(500)), WriteIOPS: ptr.To(int64(400)),
		ReadBytesPerSecond: ptr.To(resource.MustParse("10Mi")), WriteBytesPerSecond: ptr.To(resource.MustParse("20M")),
	})
	h.volumeType("follow-free", nil)
	h.claim("disk", "follow", nil)
	h.claim("secret", "follow", map[string]string{"encrypted": "true"})
	h.claim("free", "follow-free", nil)
	plain := h.rbd(0, "csi-vol-disk")
	h.rbd(1, "csi-vol-secret")
	mapping := h.luks(1, 3, "csi-vol-secret")
	h.rbd(2, "csi-vol-free")
	_, dir := h.pod("virt-launcher-vm", nil, "disk", "secret", "free")
	full := host.IOMax{ReadBPS: 10 << 20, WriteBPS: 20_000_000, ReadIOPS: 500, WriteIOPS: 400}

	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{plain: full, mapping: full})
	if len(h.exec.Calls) != 1 || !strings.Contains(h.exec.Calls[0], "IOAccounting=yes") {
		t.Fatalf("calls %v", h.exec.Calls)
	}

	writes := h.writes
	requireApplied(t, h.apply())
	if h.writes != writes || len(h.exec.Calls) != 1 {
		t.Fatalf("a pass without a change wrote again: %d writes, calls %v", h.writes-writes, h.exec.Calls)
	}

	h.setLimits("follow", readIOPS(1000))
	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{plain: {ReadIOPS: 1000}, mapping: {ReadIOPS: 1000}})

	h.setLimits("follow", nil)
	h.deps.IOLimits = &IOLimits{Write: h.writeIOMax}
	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{})
}

func TestIOLimitsOfAHotplugDiskReachTheVirtLauncher(t *testing.T) {
	h := newIOHost(t, "io-hotplug", true)
	h.volumeType("hotplug", readIOPS(300))
	h.claim("data", "hotplug", nil)
	disk := h.rbd(0, "csi-vol-data")
	launcher, launcherDir := h.pod("virt-launcher-vm", nil)
	attachment, attachmentDir := h.pod("hp-volume-x", func(pod *corev1.Pod) {
		pod.Labels = map[string]string{"kubevirt.io": "hotplug-disk"}
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "virt-launcher-vm", UID: launcher, Controller: ptr.To(true)}}
	}, "data")
	want := map[string]host.IOMax{disk: {ReadIOPS: 300}}

	requireApplied(t, h.apply())
	h.requireIOMax(launcherDir, want)
	// The pod may be one that a tenant made, so it stays limited itself.
	h.requireIOMax(attachmentDir, want)

	// A project editor may change the labels of a pod.
	var pod corev1.Pod
	key := client.ObjectKey{Namespace: h.namespace, Name: "hp-volume-x"}
	if err := k8sClient.Get(context.Background(), key, &pod); err != nil {
		t.Fatal(err)
	}
	pod.Labels = nil
	if err := k8sClient.Update(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	requireApplied(t, h.apply())
	h.requireIOMax(launcherDir, want)

	// An ended attachment pod leaves the disk mapped, also for a new agent.
	pod.Status.Phase = corev1.PodFailed
	if err := k8sClient.Status().Update(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	h.deps.IOLimits = &IOLimits{Write: h.writeIOMax}
	requireApplied(t, h.apply())
	h.requireIOMax(launcherDir, want)

	if err := k8sClient.Delete(context.Background(), &pod); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Get(context.Background(), key, &pod); !apierrors.IsNotFound(err) {
		t.Fatalf("the pod %s is still there: %v", attachment, err)
	}
	requireApplied(t, h.apply())
	h.requireIOMax(launcherDir, want)

	// A detached disk is unmapped, and its line goes.
	if err := os.RemoveAll(filepath.Join(h.root, "sys/bus/rbd/devices/0")); err != nil {
		t.Fatal(err)
	}
	requireApplied(t, h.apply())
	h.requireIOMax(launcherDir, map[string]host.IOMax{})
}

func TestIOLimitsTakeOnlyTheClaimsThatAContainerUses(t *testing.T) {
	h := newIOHost(t, "io-unused", true)
	h.volumeType("unused", readIOPS(300))
	h.claim("data", "unused", nil)
	h.claim("raw", "unused", nil)
	h.claim("spare", "unused", nil)
	data := h.rbd(0, "csi-vol-data")
	raw := h.rbd(1, "csi-vol-raw")
	_, dir := h.pod("app", func(pod *corev1.Pod) {
		pod.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "c", VolumeMounts: pod.Spec.Containers[0].VolumeMounts[:1]}}
		pod.Spec.Containers[0].VolumeMounts = nil
		pod.Spec.Containers[0].VolumeDevices = []corev1.VolumeDevice{{Name: "raw", DevicePath: "/dev/raw"}}
	}, "data", "raw", "spare")

	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{data: {ReadIOPS: 300}, raw: {ReadIOPS: 300}})
}

func TestIOLimitsAreNotSetOutsideTenantNamespaces(t *testing.T) {
	h := newIOHost(t, "io-platform", false)
	h.volumeType("platform", readIOPS(300))
	h.claim("data", "platform", nil)
	h.rbd(0, "csi-vol-data")
	_, dir := h.pod("prometheus", nil, "data")

	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{})
	if h.writes != 0 || len(h.exec.Calls) != 0 {
		t.Fatalf("%d writes, calls %v", h.writes, h.exec.Calls)
	}
}

func TestIOLimitsThatCannotBeSetLeaveTheDiskUnlimitedAndSaySo(t *testing.T) {
	h := newIOHost(t, "io-fail", true)
	h.volumeType("failing", readIOPS(300))
	h.claim("data", "failing", nil)
	_, dir := h.pod("unmapped", nil, "data")

	requireNotApplied(t, h.apply(), "ApplyFailed", h.namespace+"/unmapped: the disk of claim data is not mapped")

	h.rbd(0, "csi-vol-data")
	h.deps.IOLimits.Write = func(string, host.PodCgroup, string, host.IOMax) error { return errors.New("no such device") }
	requireNotApplied(t, h.apply(), "ApplyFailed", "no such device")

	h.deps.IOLimits.Write = h.writeIOMax
	if err := os.RemoveAll(filepath.Join(h.root, "sys/fs/cgroup", dir)); err != nil {
		t.Fatal(err)
	}
	requireNotApplied(t, h.apply(), "ApplyFailed", h.namespace+"/unmapped: the pod has no cgroup")

	h.file("sys/fs/cgroup/cgroup.controllers", "cpu memory\n")
	requireNotApplied(t, h.apply(), "IOControllerUnavailable", "")

	h.setLimits("failing", nil)
	requireApplied(t, h.apply())
}

func TestIOLimitsOfAKataPodAreReportedAsNotSet(t *testing.T) {
	h := newIOHost(t, "io-kata", true)
	h.volumeType("kata-type", readIOPS(300))
	h.claim("data", "kata-type", nil)
	h.rbd(0, "csi-vol-data")
	runtimeClass := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "kata"}, Handler: "kata"}
	if err := k8sClient.Create(context.Background(), runtimeClass); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	h.pod("db", func(pod *corev1.Pod) { pod.Spec.RuntimeClassName = ptr.To("kata") }, "data")

	cond := h.apply()
	if cond.Status != metav1.ConditionTrue || cond.Reason != "KataNotLimited" || !strings.Contains(cond.Message, h.namespace+"/db") {
		t.Fatalf("condition %+v", cond)
	}

	// A real failure is not hidden behind the Kata pods.
	h.claim("lost", "kata-type", nil)
	h.pod("unmapped", nil, "lost")
	cond = h.apply()
	requireNotApplied(t, cond, "ApplyFailed", h.namespace+"/unmapped")
	if strings.Contains(cond.Message, h.namespace+"/db") {
		t.Fatalf("condition %+v", cond)
	}
}

func TestIOLimitsEnableTheControllerOfASliceThatHasNone(t *testing.T) {
	h := newIOHost(t, "io-enable", true)
	h.volumeType("enable", readIOPS(300))
	h.claim("data", "enable", nil)
	disk := h.rbd(0, "csi-vol-data")
	_, dir := h.pod("vm", nil, "data")
	max := filepath.Join(h.root, "sys/fs/cgroup", dir, "io.max")
	if err := os.Remove(max); err != nil {
		t.Fatal(err)
	}
	// systemd adds the file when it enables the controller.
	h.deps.Exec = execFunc(func(args string) error {
		h.file("sys/fs/cgroup/"+dir+"/io.max", "")
		return nil
	})

	requireApplied(t, h.apply())
	h.requireIOMax(dir, map[string]host.IOMax{disk: {ReadIOPS: 300}})
}

type execFunc func(args string) error

func (f execFunc) Run(_ context.Context, name string, args ...string) (string, error) {
	return "", f(name + " " + strings.Join(args, " "))
}

func TestIOLimitsReadsOnlyWhatTheNodeIdentityMay(t *testing.T) {
	ctx := context.Background()
	applyShippedAgentRBAC(t)
	// What the node authorizer lets a kubelet do with its own pods.
	role := &rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: "test-node-authorizer-disks"}, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims", "persistentvolumes"}, Verbs: []string{"get"}},
	}}
	binding := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: role.Name},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: "rbac.authorization.k8s.io", Kind: "User", Name: "system:node:" + identityNode}},
	}
	for _, object := range []client.Object{role, binding} {
		if err := k8sClient.Create(ctx, object); client.IgnoreAlreadyExists(err) != nil {
			t.Fatal(err)
		}
	}
	h := newIOHost(t, "io-rbac", true)
	h.node, h.deps.Node = identityNode, identityNode
	h.volumeType("rbac", readIOPS(300))
	h.claim("data", "rbac", nil)
	disk := h.rbd(0, "csi-vol-data")
	_, dir := h.pod("vm", nil, "data")
	watching, err := client.NewWithWatch(nodeIdentityConfig(t), client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}

	if err := ApplyIOLimits(ctx, watching, h.deps); err != nil {
		t.Fatal(err)
	}
	h.requireIOMax(dir, map[string]host.IOMax{disk: {ReadIOPS: 300}})
	for _, watched := range ioLimitWatches(identityNode) {
		events, err := watching.Watch(ctx, watched.list, watched.options...)
		if err != nil {
			t.Fatal(err)
		}
		events.Stop()
	}
}

func TestRunAppliesAChangedLimitAtOnce(t *testing.T) {
	h := newIOHost(t, "io-run", true)
	h.volumeType("run", nil)
	h.claim("data", "run", nil)
	disk := h.rbd(0, "csi-vol-data")
	_, dir := h.pod("vm", nil, "data")
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		ioLimitLoop(ctx, watching, h.deps, time.Hour)
	}()
	defer func() { cancel(); <-done }()
	wait := func(want map[string]host.IOMax) {
		t.Helper()
		var got map[string]host.IOMax
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			got, _ = host.ReadIOMax(h.root, host.PodCgroup{Dir: dir})
			if maps.Equal(got, want) {
				return
			}
		}
		t.Fatalf("io.max %+v, want %+v", got, want)
	}
	// The first pass and the watches have started when the change is seen.
	h.setLimits("run", readIOPS(300))
	wait(map[string]host.IOMax{disk: {ReadIOPS: 300}})
	h.setLimits("run", readIOPS(700))
	wait(map[string]host.IOMax{disk: {ReadIOPS: 700}})
}

func TestTickReportsTheIOLimits(t *testing.T) {
	createHost(t, "node-io-tick", false)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Node = "node-io-tick"
	deps.Root = t.TempDir()
	deps.IOLimits = &IOLimits{}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	deps.IOLimits.record(condition(platformv1.ConditionIOLimitsApplied, metav1.ConditionFalse, "ApplyFailed", "x", 0))
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	requireNotApplied(t, requireCondition(t, "node-io-tick", platformv1.ConditionIOLimitsApplied), "ApplyFailed", "x")

	// An agent that has just started keeps what the Host says until its first pass.
	deps.IOLimits = &IOLimits{}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if got := getHost(t, "node-io-tick").Status.Conditions; !slices.ContainsFunc(got, func(c metav1.Condition) bool {
		return c.Type == platformv1.ConditionIOLimitsApplied && c.Reason == "ApplyFailed"
	}) {
		t.Fatalf("conditions %+v", got)
	}
}
