package compute

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	k8sstoragev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// ensureVolumeType creates a VolumeType in the state that the operator would report.
func ensureVolumeType(t *testing.T, c client.Client, name string, ready metav1.ConditionStatus) {
	t.Helper()
	volumeType := &storagev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}}
	createObject(t, c, volumeType)
	updateStatus(t, c, volumeType, func(v *storagev1.VolumeType) { v.Status.Conditions = readyConditions(ready) })
}

func setDefaultVolumeType(t *testing.T, c client.Client, value string) {
	t.Helper()
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "storage.default-volume-type"}, Spec: platformv1.SettingSpec{Value: value}}
	createObject(t, c, setting)
	t.Cleanup(func() { _ = c.Delete(context.Background(), setting) })
}

func claimedClass(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	class, _, _ := unstructured.NestedString(requirePresent(t, c, dataVolumeGVK, ns, name).Object, "spec", "storage", "storageClassName")
	return class
}

func requireClass(t *testing.T, c client.Client, ns, name, class string) {
	t.Helper()
	if got := claimedClass(t, c, ns, name); got != class {
		t.Fatalf("claim %s has class %q, want %q", name, got, class)
	}
}

func typedVolume(volumeType string) func(*storagev1.Volume) {
	return func(v *storagev1.Volume) { v.Spec.Type = volumeType }
}

func TestVolumeGetsTheClassOfItsTypeOnce(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "once-fast", metav1.ConditionTrue)
	newVolume(t, c, ns, "plain", typedVolume(""))
	newVolume(t, c, ns, "typed", typedVolume("once-fast"))
	for name, want := range map[string]string{"plain": "block", "typed": "once-fast"} {
		volume := reconcileVolume(t, c, ns, name)
		if volume.Status.Type != want {
			t.Fatalf("status.type of %s is %q, want %q", name, volume.Status.Type, want)
		}
	}
	requireClass(t, c, ns, "plain", "block")
	requireClass(t, c, ns, "typed", "vt-once-fast")

	setDefaultVolumeType(t, c, "once-fast")
	if volume := reconcileVolume(t, c, ns, "plain"); volume.Status.Type != "block" {
		t.Fatalf("a new default moved the volume to %q", volume.Status.Type)
	}
	newVolume(t, c, ns, "later", typedVolume(""))
	reconcileVolume(t, c, ns, "later")
	requireClass(t, c, ns, "later", "vt-once-fast")
}

func TestVolumeWaitsForItsTypeOnlyUntilItHasAClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "wait-slow", metav1.ConditionFalse)
	newVolume(t, c, ns, "missing", typedVolume("wait-none"))
	newVolume(t, c, ns, "slow", typedVolume("wait-slow"))
	for name, reason := range map[string]string{"missing": ReasonVolumeTypeNotFound, "slow": ReasonVolumeTypeNotReady} {
		volume := reconcileVolume(t, c, ns, name)
		requireVolumeReason(t, volume, reason)
		requireAbsent(t, c, dataVolumeGVK, ns, name)
		if volume.Status.Type != "" {
			t.Fatalf("%s took the type %q before its claim", name, volume.Status.Type)
		}
	}

	createPVC(t, c, ns, "existing", 10, "vt-wait-slow")
	newVolume(t, c, ns, "existing", typedVolume("wait-slow"))
	volume := reconcileVolume(t, c, ns, "existing")
	if cond := volumeReady(volume); cond == nil || cond.Reason == ReasonVolumeTypeNotReady || volume.Status.Type != "wait-slow" {
		t.Fatalf("status %+v", volume.Status)
	}
	requireClass(t, c, ns, "existing", "vt-wait-slow")
}

func typedSnapshot(t *testing.T, c client.Client, ns, name, volumeType string) {
	t.Helper()
	readySnapshot(t, c, ns, name, 5<<30)
	snapshot := &storagev1.VolumeSnapshot{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	updateStatus(t, c, snapshot, func(s *storagev1.VolumeSnapshot) { s.Status.VolumeType = volumeType })
}

func TestVolumeTakesTheTypeOfItsSource(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	ensureVolumeType(t, c, "src-fast", metav1.ConditionTrue)
	typedSnapshot(t, c, ns, "snap1", "src-fast")
	createPVC(t, c, ns, "base", 5, "vt-src-fast")
	source := func(volumeType string, from storagev1.VolumeDataSource) func(*storagev1.Volume) {
		return func(v *storagev1.Volume) { v.Spec.Type, v.Spec.Source = volumeType, &from }
	}
	snapshot, volume := storagev1.VolumeDataSource{SnapshotRef: "snap1"}, storagev1.VolumeDataSource{VolumeRef: "base"}
	newVolume(t, c, ns, "restored", source("", snapshot))
	newVolume(t, c, ns, "cloned", source("", volume))
	newVolume(t, c, ns, "moved", source("block", volume))
	newVolume(t, c, ns, "mismatch", source("block", snapshot))
	for name, class := range map[string]string{"restored": "vt-src-fast", "cloned": "vt-src-fast", "moved": "block"} {
		reconcileVolume(t, c, ns, name)
		requireClass(t, c, ns, name, class)
	}
	requireVolumeReason(t, reconcileVolume(t, c, ns, "mismatch"), ReasonTypeMismatch)
	requireAbsent(t, c, dataVolumeGVK, ns, "mismatch")
}

func TestVolumeSnapshotRecordsTheTypeOfItsVolume(t *testing.T) {
	c, _ := startEnv(t)
	ns, r := snapshotFixture(t, c, "vt-recorded", rbdProvisioner, nil)
	reconcileSnapshot(t, r, ns)
	snapshot, err := getSnapshot(t, c, ns)
	must(t, err)
	if snapshot.Status.VolumeType != "recorded" {
		t.Fatalf("volume type %q", snapshot.Status.VolumeType)
	}
}

func TestRootDiskGetsTheClassOfItsType(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ensureVolumeType(t, c, "root-fast", metav1.ConditionTrue)
	r := newVMReconciler(c)
	createVM(t, c, ns, "typed", func(vm *computev1.VirtualMachine) { vm.Spec.RootDisk.Type, vm.Spec.Disks = "root-fast", nil })
	reconcileVM(t, r, ns, "typed")
	requireClass(t, c, ns, RootClaimName("typed"), "vt-root-fast")

	createVM(t, c, ns, "gated", func(vm *computev1.VirtualMachine) { vm.Spec.RootDisk.Type, vm.Spec.Disks = "root-none", nil })
	reconcileVM(t, r, ns, "gated")
	requireReason(t, getVM(t, c, ns, "gated"), ReasonVolumeTypeNotFound)
	requireAbsent(t, c, dataVolumeGVK, ns, RootClaimName("gated"))

	var volumeType storagev1.VolumeType
	must(t, c.Get(context.Background(), client.ObjectKey{Name: "root-fast"}, &volumeType))
	must(t, c.Delete(context.Background(), &volumeType))
	reconcileVM(t, r, ns, "typed")
	if cond := readyOf(getVM(t, c, ns, "typed")); cond == nil || cond.Reason == ReasonVolumeTypeNotFound {
		t.Fatalf("a VM with a root disk is blocked by its type: %+v", cond)
	}
	requirePresent(t, c, kubeVirtVMGVK, ns, "typed")
}

func createTypeClass(t *testing.T, c client.Client, volumeType string, parameters map[string]string) {
	t.Helper()
	createObject(t, c, &k8sstoragev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: storagev1.ClassOfType(volumeType)},
		Provisioner: rbdProvisioner,
		Parameters:  parameters,
	})
}

func TestVolumeCopyToAnotherPoolLayoutCopiesAllBytesOfADetachedSource(t *testing.T) {
	c, _ := startEnv(t)
	ns := uniqueNamespace(t, c)
	layouts := map[string]map[string]string{
		"copy-plain": {"pool": "bedrock-block"},
		"copy-twin":  {"pool": "bedrock-block"},
		"copy-ssd":   {"pool": "bedrock-class-ssd"},
		"copy-ec":    {"pool": "bedrock-block", "dataPool": "bedrock-ec-2-2"},
	}
	for name, parameters := range layouts {
		ensureVolumeType(t, c, name, metav1.ConditionTrue)
		createTypeClass(t, c, name, parameters)
	}
	createPVC(t, c, ns, "base", 5, "vt-copy-plain")
	createPVC(t, c, ns, "busy", 5, "vt-copy-plain")
	createObject(t, c, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "writer"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "writer", Image: "writer"}},
			Volumes:    []corev1.Volume{{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "busy"}}}},
		},
	})
	clone := func(volumeType, source string) func(*storagev1.Volume) {
		return func(v *storagev1.Volume) {
			v.Spec.Type, v.Spec.Source = volumeType, &storagev1.VolumeDataSource{VolumeRef: source}
		}
	}
	for name, populated := range map[string]string{"copy-twin": "", "copy-ssd": "false", "copy-ec": "false"} {
		newVolume(t, c, ns, name, clone(name, "base"))
		reconcileVolume(t, c, ns, name)
		if got := requirePresent(t, c, dataVolumeGVK, ns, name).GetAnnotations()["cdi.kubevirt.io/storage.usePopulator"]; got != populated {
			t.Errorf("%s: usePopulator %q, want %q", name, got, populated)
		}
	}
	newVolume(t, c, ns, "from-busy", clone("copy-ssd", "busy"))
	requireVolumeReason(t, reconcileVolume(t, c, ns, "from-busy"), ReasonSourceInUse)
	requireAbsent(t, c, dataVolumeGVK, ns, "from-busy")
	newVolume(t, c, ns, "beside-busy", clone("copy-twin", "busy"))
	reconcileVolume(t, c, ns, "beside-busy")
	requirePresent(t, c, dataVolumeGVK, ns, "beside-busy")
}
