package compute

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func noMutation(*computev1.VirtualMachine) {}

func TestVMRendersUnderlyingObjects(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	want := commonv1.TenantLabels("VirtualMachine", "web-1", "acme", "web")
	kubeVirt := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	root := requirePresent(t, c, dataVolumeGVK, ns, "web-1-root")
	var secret corev1.Secret
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
	for _, obj := range []client.Object{kubeVirt, root, &secret} {
		if !reflect.DeepEqual(obj.GetLabels(), want) {
			t.Errorf("%s labels %+v", obj.GetName(), obj.GetLabels())
		}
		refs := obj.GetOwnerReferences()
		if len(refs) != 1 || refs[0].UID != vm.UID || refs[0].Controller == nil || !*refs[0].Controller {
			t.Errorf("%s owner %+v", obj.GetName(), refs)
		}
	}
	managed := false
	for _, entry := range kubeVirt.GetManagedFields() {
		managed = managed || entry.Manager == "bedrock-compute"
	}
	if !managed {
		t.Error("the KubeVirt VM has no bedrock-compute field manager")
	}
	var alice computev1.SSHKey
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "alice"}, &alice))
	normalized, _ := AuthorizedKey(alice.Spec.PublicKey)
	if !strings.Contains(string(secret.Data["userdata"]), normalized) {
		t.Errorf("userdata %q lacks the key", secret.Data["userdata"])
	}
	annotations, _, _ := unstructured.NestedStringMap(kubeVirt.Object, "spec", "template", "metadata", "annotations")
	labels, _, _ := unstructured.NestedStringMap(kubeVirt.Object, "spec", "template", "metadata", "labels")
	if annotations["default."+ns+".fabric.cloudyfolks.io/port_security"] != "true" || annotations["default."+ns+".fabric.cloudyfolks.io/security_groups"] != network.FabricName(ns, "web") || labels["sg.bedrock.cloudyfolks.io/web"] != "true" {
		t.Errorf("annotations %+v labels %+v", annotations, labels)
	}
	requireReason(t, vm, "Starting")
}

func TestVMOutsideProjectNamespaceIsRefused(t *testing.T) {
	c, _ := startEnv(t)
	ns := "plain-" + uniqueNamespaceSuffix()
	createObject(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "NotInProject")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	requireAbsent(t, c, dataVolumeGVK, ns, "web-1-root")
}

func TestVMRefusesInvalidSpec(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "scoped", func(vm *computev1.VirtualMachine) {
		vm.Spec.Scheduling = &computev1.VMScheduling{Affinity: &corev1.Affinity{PodAffinity: &corev1.PodAffinity{RequiredDuringSchedulingIgnoredDuringExecution: []corev1.PodAffinityTerm{{
			TopologyKey: "kubernetes.io/hostname", NamespaceSelector: &metav1.LabelSelector{},
		}}}}}
	})
	createVM(t, c, ns, "script", func(vm *computev1.VirtualMachine) {
		vm.Spec.CloudInit = &computev1.VMCloudInit{UserData: "#!/bin/bash\necho hi\n"}
	})
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "scoped")
	reconcileVM(t, r, ns, "script")
	requireReason(t, getVM(t, c, ns, "scoped"), "InvalidSpec")
	requireReason(t, getVM(t, c, ns, "script"), "InvalidUserData")
	for _, name := range []string{"scoped", "script"} {
		requireAbsent(t, c, kubeVirtVMGVK, ns, name)
		requireAbsent(t, c, dataVolumeGVK, ns, name+"-root")
	}
}

func TestVMNeverAttachesAnotherNamespace(t *testing.T) {
	c, _ := startEnv(t)
	other := seedPlatform(t, c)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	networks, _, _ := unstructured.NestedSlice(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "template", "spec", "networks")
	if name, _, _ := unstructured.NestedString(networks[0].(map[string]any), "multus", "networkName"); name != ns+"/default" {
		t.Fatalf("network name %q", name)
	}
	createVM(t, c, other, "lonely", noMutation)
	must(t, c.Delete(context.Background(), &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: other, Name: "default"}}))
	reconcileVM(t, r, other, "lonely")
	requireReason(t, getVM(t, c, other, "lonely"), "SubnetNotReady")
	requireAbsent(t, c, kubeVirtVMGVK, other, "lonely")
}

func TestVMWaitsForImage(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "missing", func(vm *computev1.VirtualMachine) {
		vm.Spec.Image.Name = "ghost-image"
		vm.Spec.Disks = nil
	})
	reconcileVM(t, r, ns, "missing")
	requireReason(t, getVM(t, c, ns, "missing"), "ImageNotFound")
	createVM(t, c, ns, "iso", func(vm *computev1.VirtualMachine) {
		vm.Spec.Image.Name = "install-iso"
		vm.Spec.Disks = nil
	})
	reconcileVM(t, r, ns, "iso")
	requireReason(t, getVM(t, c, ns, "iso"), "ImageWrongType")
	ensureClusterImage(t, c, "ubuntu-24.04", computev1.ImageTypeDisk, "ubuntu-24-04", computev1.ImagePhaseImporting, 0, "ubuntu")
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, r, ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "ImageNotReady")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	ensureClusterImage(t, c, "ubuntu-24.04", computev1.ImageTypeDisk, "ubuntu-24-04", computev1.ImagePhaseReady, 3<<30, "ubuntu")
	reconcileVM(t, r, ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVMWaitsForSubnet(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	var subnet networkv1.Subnet
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "default"}, &subnet))
	subnet.Status.Conditions = readyConditions(metav1.ConditionFalse)
	must(t, c.Status().Update(context.Background(), &subnet))
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	requireReason(t, vm, "SubnetNotReady")
	if network := conditionOf(vm, ConditionNetworkReady); network == nil || network.Status != metav1.ConditionFalse {
		t.Fatalf("network condition %+v", network)
	}
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	requireAbsent(t, c, dataVolumeGVK, ns, "web-1-root")
}

func conditionOf(vm computev1.VirtualMachine, name string) *metav1.Condition {
	for index := range vm.Status.Conditions {
		if vm.Status.Conditions[index].Type == name {
			return &vm.Status.Conditions[index]
		}
	}
	return nil
}

func TestVMWaitsForSecurityGroup(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Networks[0].SecurityGroups = []string{"ghost"} })
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "SecurityGroupNotReady")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	createSecurityGroup(t, c, ns, "ghost", metav1.ConditionTrue)
	reconcileVM(t, r, ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVMWaitsForSSHKey(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createSSHKey(t, c, ns, "pending", metav1.ConditionFalse)
	r := newVMReconciler(c)
	for _, key := range []string{"absent", "pending"} {
		name := "vm-" + key
		createVM(t, c, ns, name, func(vm *computev1.VirtualMachine) { vm.Spec.SSHKeys = []string{key} })
		reconcileVM(t, r, ns, name)
		requireReason(t, getVM(t, c, ns, name), "SSHKeyNotReady")
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name + "-cloudinit"}, &corev1.Secret{}); !apierrors.IsNotFound(err) {
			t.Fatalf("no Secret expected: %v", err)
		}
	}
}

func TestVMRefusesVolumeInUse(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "a", noMutation)
	createVM(t, c, ns, "b", noMutation)
	reconcileVM(t, r, ns, "a")
	reconcileVM(t, r, ns, "b")
	requirePresent(t, c, kubeVirtVMGVK, ns, "a")
	requireReason(t, getVM(t, c, ns, "b"), "VolumeInUse")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "b")
	createVM(t, c, ns, "c", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = []computev1.VMDisk{{VolumeRef: "ghost"}} })
	reconcileVM(t, r, ns, "c")
	requireReason(t, getVM(t, c, ns, "c"), "VolumeNotFound")
}

func TestVMListsVolumeHoldersOncePerReconcile(t *testing.T) {
	base, plain := watchClient(t)
	ns := seedPlatform(t, plain)
	readyVolume(t, plain, ns, "data2")
	readyVolume(t, plain, ns, "data3")
	readyVolume(t, plain, ns, "data4")
	lists := func(name string, disks ...string) map[string]int {
		createVM(t, plain, ns, name, func(vm *computev1.VirtualMachine) {
			vm.Spec.Disks = nil
			for _, disk := range disks {
				vm.Spec.Disks = append(vm.Spec.Disks, computev1.VMDisk{VolumeRef: disk})
			}
		})
		counts := map[string]int{}
		counting := interceptor.NewClient(base, interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				counts[fmt.Sprintf("%T", list)+list.GetObjectKind().GroupVersionKind().Kind]++
				return c.List(ctx, list, opts...)
			},
		})
		reconcileVM(t, newVMReconciler(counting), ns, name)
		requirePresent(t, plain, kubeVirtVMGVK, ns, name)
		return counts
	}
	one := lists("one", "data1")
	three := lists("three", "data2", "data3", "data4")
	if !reflect.DeepEqual(one, three) {
		t.Fatalf("lists grow with the disks: one disk %v, three disks %v", one, three)
	}
}

func TestVolumeOwner(t *testing.T) {
	at := func(name string, minute int, volumes ...string) computev1.VirtualMachine {
		vm := computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(fixedNow.Add(time.Duration(minute) * time.Minute))}}
		for _, volume := range volumes {
			vm.Spec.Disks = append(vm.Spec.Disks, computev1.VMDisk{VolumeRef: volume})
		}
		return vm
	}
	cases := []struct {
		name string
		vms  []computev1.VirtualMachine
		want string
	}{
		{"oldest wins", []computev1.VirtualMachine{at("b", 1, "d"), at("a", 2, "d")}, "b"},
		{"tie by name", []computev1.VirtualMachine{at("b", 1, "d"), at("a", 1, "d")}, "a"},
		{"none", []computev1.VirtualMachine{at("a", 1, "other")}, ""},
		{"empty", nil, ""},
	}
	for _, tc := range cases {
		if got := VolumeOwner(tc.vms, "d"); got != tc.want {
			t.Errorf("%s gave %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestVMRootDiskTooSmall(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.RootDisk.SizeGi = 2 })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "RootDiskTooSmall")
}

func TestVMInstanceTypeAndPreferenceMustExist(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "no-type", func(vm *computev1.VirtualMachine) { vm.Spec.InstanceType = "u9.none" })
	createVM(t, c, ns, "no-preference", func(vm *computev1.VirtualMachine) { vm.Spec.Preference = "nope" })
	createVM(t, c, ns, "from-image", func(vm *computev1.VirtualMachine) {
		vm.Spec.Preference = ""
		vm.Spec.Disks = nil
	})
	for _, name := range []string{"no-type", "no-preference", "from-image"} {
		reconcileVM(t, r, ns, name)
	}
	requireReason(t, getVM(t, c, ns, "no-type"), "InstanceTypeNotFound")
	requireReason(t, getVM(t, c, ns, "no-preference"), "PreferenceNotFound")
	obj := requirePresent(t, c, kubeVirtVMGVK, ns, "from-image")
	if name, _, _ := unstructured.NestedString(obj.Object, "spec", "preference", "name"); name != "ubuntu" {
		t.Fatalf("preference %q", name)
	}
}

func TestVMUsesTheDefaultSubnet(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Networks = nil })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	networks, _, _ := unstructured.NestedSlice(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "template", "spec", "networks")
	if len(networks) != 1 || networks[0].(map[string]any)["name"] != "default" {
		t.Fatalf("networks %+v", networks)
	}
	if got := getVM(t, c, ns, "web-1").Spec.Networks; len(got) != 0 {
		t.Fatalf("the default must not be written back: %+v", got)
	}
}

func TestVMGateOrder(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	must(t, c.Delete(context.Background(), &networkv1.Subnet{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "default"}}))
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Image.Name = "ghost-image" })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	requireReason(t, vm, "ImageNotFound")
	if conditionOf(vm, ConditionNetworkReady) != nil {
		t.Fatal("an earlier gate leaves NetworkReady out")
	}
}

func TestVMRunningFalseRendersHalted(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Running = false })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	if got, _, _ := unstructured.NestedString(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "runStrategy"); got != "Halted" {
		t.Fatalf("runStrategy %q", got)
	}
}

func TestVMReadsCloudInitSecretRef(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createObject(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "init"}, Data: map[string][]byte{"userdata": []byte("#cloud-config\nhostname: from-secret\n")}})
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.CloudInit = &computev1.VMCloudInit{SecretRef: "init"} })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	var secret corev1.Secret
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
	if !strings.Contains(string(secret.Data["userdata"]), "hostname: from-secret") {
		t.Fatalf("userdata %q", secret.Data["userdata"])
	}
}

func TestRootClaimIsNotReapplied(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	before := requirePresent(t, c, dataVolumeGVK, ns, "web-1-root")
	createPVC(t, c, ns, "web-1-root", 40, "block")
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.RootDisk.SizeGi = 80
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	after := requirePresent(t, c, dataVolumeGVK, ns, "web-1-root")
	if !reflect.DeepEqual(before.Object["spec"], after.Object["spec"]) {
		t.Fatalf("the DataVolume spec changed: %+v", after.Object["spec"])
	}
	var pvc corev1.PersistentVolumeClaim
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-root"}, &pvc))
	if got := pvc.Spec.Resources.Requests.Storage(); got.String() != "80Gi" {
		t.Fatalf("PVC request %s", got)
	}
}

func TestVMDriftIsCorrected(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	key := "default." + ns + ".fabric.cloudyfolks.io/port_security"
	obj := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	must(t, unstructured.SetNestedField(obj.Object, "false", "spec", "template", "metadata", "annotations", key))
	must(t, c.Update(context.Background(), obj))
	reconcileVM(t, r, ns, "web-1")
	annotations, _, _ := unstructured.NestedStringMap(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "template", "metadata", "annotations")
	if annotations[key] != "true" {
		t.Fatalf("annotation %q", annotations[key])
	}
}

func TestVMRestoreHoldLeavesUnderlyingObjectsUntouched(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	versions := func() []string {
		var secret corev1.Secret
		must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
		return []string{
			requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").GetResourceVersion(),
			requirePresent(t, c, dataVolumeGVK, ns, "web-1-root").GetResourceVersion(),
			secret.ResourceVersion,
		}
	}
	before := versions()
	vm := getVM(t, c, ns, "web-1")
	vm.Annotations = map[string]string{AnnotationRestoreHold: "restore-1"}
	vm.Spec.Running = false
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	if after := versions(); !reflect.DeepEqual(before, after) {
		t.Fatalf("versions changed: %v -> %v", before, after)
	}
	requireReason(t, getVM(t, c, ns, "web-1"), "RestoreInProgress")
	vm = getVM(t, c, ns, "web-1")
	vm.Annotations = nil
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	if got, _, _ := unstructured.NestedString(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "runStrategy"); got != "Halted" {
		t.Fatalf("runStrategy %q", got)
	}
}

func TestPVCsCarryTheOwnerLabels(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createPVC(t, c, ns, "web-1-root", 40, "block")
	createPVC(t, c, ns, "web-1-cdrom-0", 1, "block")
	createPVC(t, c, ns, "other", 1, "block")
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.CDROMs = []computev1.VMCDROM{{ImageRef: "install-iso"}} })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	want := commonv1.TenantLabels("VirtualMachine", "web-1", "acme", "web")
	for _, name := range []string{"web-1-root", "web-1-cdrom-0"} {
		var pvc corev1.PersistentVolumeClaim
		must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &pvc))
		if !reflect.DeepEqual(pvc.Labels, want) {
			t.Errorf("%s labels %+v", name, pvc.Labels)
		}
	}
	var other corev1.PersistentVolumeClaim
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "other"}, &other))
	if len(other.Labels) != 0 {
		t.Errorf("other labels %+v", other.Labels)
	}
}

func launcherPodFor(t *testing.T, c client.Client, ns, name, vm string, annotations, labels map[string]string) {
	t.Helper()
	labels[launcherPodLabel] = vm
	createObject(t, c, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: annotations, Labels: labels, Finalizers: []string{"test/hold"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "c", Image: "registry.test/c"}}},
	})
}

func TestRunningPodGetsSecurityGroupChange(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	key := "default." + ns + ".fabric.cloudyfolks.io/security_groups"
	stale := func() (map[string]string, map[string]string) {
		return map[string]string{key: "old"}, map[string]string{"sg.bedrock.cloudyfolks.io/old": "true"}
	}
	annotations, labels := stale()
	launcherPodFor(t, c, ns, "launcher-web-1", "web-1", annotations, labels)
	annotations, labels = stale()
	launcherPodFor(t, c, ns, "launcher-other", "other", annotations, labels)
	annotations, labels = stale()
	launcherPodFor(t, c, ns, "launcher-dying", "web-1", annotations, labels)
	must(t, c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "launcher-dying"}}))
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	get := func(name string) corev1.Pod {
		var pod corev1.Pod
		must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &pod))
		return pod
	}
	live := get("launcher-web-1")
	if live.Annotations[key] != network.FabricName(ns, "web") || live.Labels["sg.bedrock.cloudyfolks.io/web"] != "true" {
		t.Fatalf("live pod %+v %+v", live.Annotations, live.Labels)
	}
	if _, found := live.Labels["sg.bedrock.cloudyfolks.io/old"]; found {
		t.Fatalf("the stale group label stays: %+v", live.Labels)
	}
	for _, name := range []string{"launcher-other", "launcher-dying"} {
		if pod := get(name); pod.Annotations[key] != "old" {
			t.Errorf("%s was patched: %+v", name, pod.Annotations)
		}
	}
}

func TestVMIgnoresElasticIPRef(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Networks[0].ElasticIPRef = "ghost" })
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	if got := getVM(t, c, ns, "web-1").Status.ElasticIP; got != "" {
		t.Fatalf("elastic IP %q", got)
	}
}

func TestVMApplyFailureIsReported(t *testing.T) {
	_, cfg := startEnv(t)
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme(t)})
	must(t, err)
	ns := seedPlatform(t, base)
	applies := 0
	wrapped := interceptor.NewClient(base, interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applies++
			if applies == 2 {
				return apierrors.NewInvalid(schema.GroupKind{Group: "kubevirt.io", Kind: "VirtualMachine"}, "web-1", nil)
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	createVM(t, base, ns, "web-1", noMutation)
	result := reconcileVM(t, newVMReconciler(wrapped), ns, "web-1")
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("requeue %s", result.RequeueAfter)
	}
	vm := getVM(t, base, ns, "web-1")
	requireReason(t, vm, "ApplyFailed")
	if strings.Contains(readyOf(vm).Message, "Invalid") {
		t.Fatalf("the API error reached the status: %q", readyOf(vm).Message)
	}
}

func TestVMRefusesAClaimOfAnotherOwner(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	newVolume(t, c, ns, "web-1-root", func(v *storagev1.Volume) {})
	volume := reconcileVolume(t, c, ns, "web-1-root")
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	result := reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "NameConflict")
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("requeue %s", result.RequeueAfter)
	}
	claim := requirePresent(t, c, dataVolumeGVK, ns, "web-1-root")
	refs := claim.GetOwnerReferences()
	if len(refs) != 1 || refs[0].UID != volume.UID || claim.GetLabels()[commonv1.LabelKind] != "Volume" {
		t.Fatalf("the claim was taken over: %+v", claim.Object["metadata"])
	}
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVMRefusesAForeignSecretAndMachine(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createObject(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "web-1-cloudinit"}, Data: map[string][]byte{"userdata": []byte("mine")}})
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "NameConflict")
	var secret corev1.Secret
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
	if string(secret.Data["userdata"]) != "mine" || len(secret.ManagedFields) > 1 {
		t.Fatalf("the Secret changed: %+v", secret.Data)
	}
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVolumeRefusesAClaimOfAnotherOwner(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "a", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	reconcileVM(t, newVMReconciler(c), ns, "a")
	vm := getVM(t, c, ns, "a")
	newVolume(t, c, ns, "a-root", func(v *storagev1.Volume) {})
	volume := reconcileVolume(t, c, ns, "a-root")
	requireVolumeReason(t, volume, "NameConflict")
	claim := requirePresent(t, c, dataVolumeGVK, ns, "a-root")
	if refs := claim.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != vm.UID {
		t.Fatalf("the claim was taken over: %+v", refs)
	}
	if claim.GetLabels()[commonv1.LabelKind] != "VirtualMachine" {
		t.Fatalf("labels %+v", claim.GetLabels())
	}
}

func TestVMWaitsForTheDefaultSecurityGroup(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	must(t, c.Delete(context.Background(), emptyNamed(fabricGroupGVK, network.DefaultSecurityGroupName(ns))))
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { vm.Spec.Networks[0].SecurityGroups = nil })
	r := newVMReconciler(c)
	result := reconcileVM(t, r, ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	requireReason(t, vm, "WaitingForDefaultSecurityGroup")
	if network := conditionOf(vm, ConditionNetworkReady); network == nil || network.Status != metav1.ConditionFalse || result.RequeueAfter != 30*time.Second {
		t.Fatalf("network %+v requeue %s", network, result.RequeueAfter)
	}
	requireAbsent(t, c, kubeVirtVMGVK, ns, "web-1")
	ensureUnstructured(t, c, fabricGroupGVK, network.DefaultSecurityGroupName(ns), map[string]any{})
	reconcileVM(t, r, ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func TestVMWithNamedGroupsNeedsNoDefaultGroup(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	must(t, c.Delete(context.Background(), emptyNamed(fabricGroupGVK, network.DefaultSecurityGroupName(ns))))
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func emptyNamed(gvk schema.GroupVersionKind, name string) *unstructured.Unstructured {
	obj := emptyOf(gvk)
	obj.SetName(name)
	return obj
}

func TestVMDoesNotAttachAClaimOfAnotherOwner(t *testing.T) {
	c, _ := startEnv(t)
	for _, claim := range []string{"a-root", "a-cdrom-0"} {
		ns := seedPlatform(t, c)
		r := newVMReconciler(c)
		createVM(t, c, ns, "a", func(vm *computev1.VirtualMachine) {
			vm.Spec.Disks = nil
			vm.Spec.CDROMs = []computev1.VMCDROM{{ImageRef: "install-iso"}}
		})
		reconcileVM(t, r, ns, "a")
		newVolume(t, c, ns, claim, func(v *storagev1.Volume) {})
		createVM(t, c, ns, "b", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = []computev1.VMDisk{{VolumeRef: claim}} })
		reconcileVM(t, r, ns, "b")
		requireReason(t, getVM(t, c, ns, "b"), "VolumeNotUsable")
		reconcileVolume(t, c, ns, claim)
		reconcileVM(t, r, ns, "b")
		requireReason(t, getVM(t, c, ns, "b"), "VolumeNotUsable")
		requireAbsent(t, c, kubeVirtVMGVK, ns, "b")
	}
}

func TestVMRefusesAForeignKubeVirtMachine(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	foreign := emptyOf(kubeVirtVMGVK)
	foreign.SetNamespace(ns)
	foreign.SetName("web-1")
	foreign.Object["spec"] = map[string]any{"runStrategy": "Halted", "template": map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{}}}}}
	createObject(t, c, foreign)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "NameConflict")
	after := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	if got, _, _ := unstructured.NestedString(after.Object, "spec", "runStrategy"); got != "Halted" || len(after.GetOwnerReferences()) != 0 {
		t.Fatalf("the foreign machine changed: %+v", after.Object)
	}
}

func foreignKubeVirtMachine(ns, name string) *unstructured.Unstructured {
	foreign := emptyOf(kubeVirtVMGVK)
	foreign.SetNamespace(ns)
	foreign.SetName(name)
	controller := true
	foreign.SetOwnerReferences([]metav1.OwnerReference{{APIVersion: computev1.GroupVersion.String(), Kind: "VirtualMachine", Name: "other", UID: "another-uid", Controller: &controller}})
	foreign.Object["spec"] = map[string]any{"runStrategy": "Halted", "template": map[string]any{"spec": map[string]any{"domain": map[string]any{"devices": map[string]any{}}}}}
	return foreign
}

func TestKubeVirtVMOwnerGuard(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createObject(t, c, foreignKubeVirtMachine(ns, "web-1"))
	createVM(t, c, ns, "web-1", noMutation)
	vm := getVM(t, c, ns, "web-1")
	vm.UID = "web-1-uid"
	desired := emptyOf(kubeVirtVMGVK)
	desired.SetNamespace(ns)
	desired.SetName("web-1")
	desired.SetOwnerReferences([]metav1.OwnerReference{OwnerRef(vm)})
	var conflict nameConflict
	if err := guardOwnership(context.Background(), c, kubeVirtVMGVK, desired); !errors.As(err, &conflict) {
		t.Fatalf("guard error %v", err)
	}
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireReason(t, getVM(t, c, ns, "web-1"), "NameConflict")
	after := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	refs := after.GetOwnerReferences()
	if got, _, _ := unstructured.NestedString(after.Object, "spec", "runStrategy"); got != "Halted" || len(refs) != 1 || refs[0].UID != "another-uid" {
		t.Fatalf("the foreign machine changed: %+v", after.Object)
	}
}

func stripOwners(t *testing.T, c client.Client, obj client.Object) {
	t.Helper()
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"ownerReferences":null}}`))
	must(t, c.Patch(context.Background(), obj, patch))
}

func TestVMAdoptsObjectsThatARestoreLeftWithoutOwner(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	r := newVMReconciler(c)
	reconcileVM(t, r, ns, "web-1")
	vm := getVM(t, c, ns, "web-1")

	var secret corev1.Secret
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
	stripOwners(t, c, &secret)
	stripOwners(t, c, requirePresent(t, c, kubeVirtVMGVK, ns, "web-1"))
	stripOwners(t, c, requirePresent(t, c, dataVolumeGVK, ns, "web-1-root"))

	reconcileVM(t, r, ns, "web-1")

	if got := getVM(t, c, ns, "web-1"); readyOf(got).Reason == "NameConflict" {
		t.Fatalf("the virtual machine reports %q", readyOf(got).Message)
	}
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web-1-cloudinit"}, &secret))
	for _, obj := range []client.Object{&secret, requirePresent(t, c, kubeVirtVMGVK, ns, "web-1"), requirePresent(t, c, dataVolumeGVK, ns, "web-1-root")} {
		if refs := obj.GetOwnerReferences(); len(refs) != 1 || refs[0].UID != vm.UID {
			t.Errorf("%s owners %+v, want the virtual machine %s", obj.GetName(), refs, vm.UID)
		}
	}
}

func setSetting(t *testing.T, c client.Client, name, value string) {
	t.Helper()
	ctx := context.Background()
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.SettingSpec{Value: value}}
	must(t, c.Create(ctx, setting))
	t.Cleanup(func() { _ = c.Delete(ctx, setting) })
}

func customSize(cores, memoryMiB int32) func(*computev1.VirtualMachine) {
	return func(vm *computev1.VirtualMachine) {
		vm.Spec.InstanceType = ""
		vm.Spec.Disks = nil
		vm.Spec.Compute = &computev1.VMCompute{Cores: cores, MemoryMiB: memoryMiB}
	}
}

func TestVMWithCustomSizeSkipsTheInstanceType(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", customSize(6, 6144))
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	kubeVirt := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	if _, found, _ := unstructured.NestedMap(kubeVirt.Object, "spec", "instancetype"); found {
		t.Fatal("instance type rendered")
	}
	sockets, _, _ := unstructured.NestedInt64(kubeVirt.Object, "spec", "template", "spec", "domain", "cpu", "sockets")
	guest, _, _ := unstructured.NestedString(kubeVirt.Object, "spec", "template", "spec", "domain", "memory", "guest")
	if sockets != 6 || guest != "6144Mi" {
		t.Fatalf("sockets %d guest %q", sockets, guest)
	}
	requireReason(t, getVM(t, c, ns, "web-1"), "Starting")
}

func TestVMCustomSizeFollowsThePreferenceTopology(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ensureUnstructured(t, c, preferenceGVK, "by-cores",
		map[string]any{"cpu": map[string]any{"preferredCPUTopology": "preferCores"}})
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) {
		customSize(2, 512)(vm)
		vm.Spec.Preference = "by-cores"
	})
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	cpu, _, _ := unstructured.NestedMap(requirePresent(t, c, kubeVirtVMGVK, ns, "web-1").Object, "spec", "template", "spec", "domain", "cpu")
	if want := map[string]any{"sockets": int64(1), "cores": int64(2), "threads": int64(1)}; !reflect.DeepEqual(cpu, want) {
		t.Fatalf("cpu %+v", cpu)
	}
}

func renderedDiskBuses(t *testing.T, c client.Client, ns, name string) (root, cloudInit any) {
	t.Helper()
	disks, _, _ := unstructured.NestedSlice(requirePresent(t, c, kubeVirtVMGVK, ns, name).Object, "spec", "template", "spec", "domain", "devices", "disks")
	for _, item := range disks {
		disk := item.(map[string]any)
		bus := disk["disk"].(map[string]any)["bus"]
		switch disk["name"] {
		case "rootdisk":
			root = bus
		case "cloudinit":
			cloudInit = bus
		}
	}
	return root, cloudInit
}

func TestVMRootDiskBusDefaultsToVirtioUnlessThePreferenceChooses(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ensureUnstructured(t, c, preferenceGVK, "sata-disks",
		map[string]any{"devices": map[string]any{"preferredDiskBus": "sata"}})
	r := newVMReconciler(c)
	createVM(t, c, ns, "plain", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	createVM(t, c, ns, "legacy-os", func(vm *computev1.VirtualMachine) {
		vm.Spec.Disks = nil
		vm.Spec.Preference = "sata-disks"
	})
	reconcileVM(t, r, ns, "plain")
	reconcileVM(t, r, ns, "legacy-os")
	if root, cloudInit := renderedDiskBuses(t, c, ns, "plain"); root != "virtio" || cloudInit != "virtio" {
		t.Fatalf("plain: root bus %v, cloud-init bus %v", root, cloudInit)
	}
	if root, cloudInit := renderedDiskBuses(t, c, ns, "legacy-os"); root != nil || cloudInit != nil {
		t.Fatalf("preference: root bus %v, cloud-init bus %v", root, cloudInit)
	}
}

func TestVMRenderedByAnOlderReleaseKeepsItsDiskBus(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "web-1", func(*computev1.VirtualMachine) {})
	reconcileVM(t, r, ns, "web-1")
	kubeVirt := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	kubeVirt.SetAnnotations(nil)
	must(t, c.Update(context.Background(), kubeVirt))
	reconcileVM(t, r, ns, "web-1")
	if root, cloudInit := renderedDiskBuses(t, c, ns, "web-1"); root != nil || cloudInit != nil {
		t.Fatalf("root bus %v, cloud-init bus %v", root, cloudInit)
	}
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.RootDisk.Bus = computev1.DiskBusVirtio
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	if root, cloudInit := renderedDiskBuses(t, c, ns, "web-1"); root != "virtio" || cloudInit != "virtio" {
		t.Fatalf("explicit: root bus %v, cloud-init bus %v", root, cloudInit)
	}
}

func TestVMRefusesASizeOverTheDefaultLimits(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "many-cores", customSize(33, 1024))
	createVM(t, c, ns, "much-memory", customSize(1, 131073))
	for _, name := range []string{"many-cores", "much-memory"} {
		reconcileVM(t, r, ns, name)
		requireReason(t, getVM(t, c, ns, name), "InvalidSpec")
		requireAbsent(t, c, kubeVirtVMGVK, ns, name)
	}
}

func TestVMSizeLimitsFollowTheSettings(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSetting(t, c, "compute.max-cores", "64")
	setSetting(t, c, "compute.max-memory-mib", "1024")
	r := newVMReconciler(c)
	createVM(t, c, ns, "wide", customSize(64, 1024))
	createVM(t, c, ns, "heavy", customSize(2, 2048))
	reconcileVM(t, r, ns, "wide")
	requirePresent(t, c, kubeVirtVMGVK, ns, "wide")
	reconcileVM(t, r, ns, "heavy")
	requireReason(t, getVM(t, c, ns, "heavy"), "InvalidSpec")
}

func TestVMWithAnInstanceTypeIgnoresTheSizeLimits(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSetting(t, c, "compute.max-cores", "1")
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
}

func readyVolume(t *testing.T, c client.Client, ns, name string) {
	t.Helper()
	createVolume(t, c, ns, name)
	reconcileVolume(t, c, ns, name)
	createPVC(t, c, ns, name, 10, "block")
	setDataVolumePhase(t, c, ns, name, "Succeeded")
	reconcileVolume(t, c, ns, name)
}

func bootFrom(volume string) func(*computev1.VirtualMachine) {
	return func(vm *computev1.VirtualMachine) {
		vm.Spec.Image = nil
		vm.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: volume}
	}
}

func bootClaimName(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	volumes, _, _ := unstructured.NestedSlice(requirePresent(t, c, kubeVirtVMGVK, ns, name).Object, "spec", "template", "spec", "volumes")
	claim, _, _ := unstructured.NestedString(volumes[0].(map[string]any), "persistentVolumeClaim", "claimName")
	return claim
}

func TestVMBootsFromAVolume(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	createVM(t, c, ns, "web-1", bootFrom("boot1"))
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireAbsent(t, c, dataVolumeGVK, ns, "web-1-root")
	if claim := bootClaimName(t, c, ns, "web-1"); claim != "boot1" {
		t.Fatalf("root claim %q", claim)
	}
	requireReason(t, getVM(t, c, ns, "web-1"), "Starting")
	volume := reconcileVolume(t, c, ns, "boot1")
	if volume.Status.AttachedTo != "web-1" || volume.Status.Phase != computev1.VolumePhaseInUse {
		t.Fatalf("volume status %+v", volume.Status)
	}
}

func TestVMRefusesARootVolumeAnotherVMUses(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	readyVolume(t, c, ns, "boot2")
	r := newVMReconciler(c)
	createVM(t, c, ns, "first", bootFrom("boot1"))
	createVM(t, c, ns, "second", bootFrom("boot1"))
	createVM(t, c, ns, "third", func(vm *computev1.VirtualMachine) {
		bootFrom("boot2")(vm)
		vm.Spec.Disks = []computev1.VMDisk{{VolumeRef: "boot1"}}
	})
	for _, name := range []string{"first", "second", "third"} {
		reconcileVM(t, r, ns, name)
	}
	requirePresent(t, c, kubeVirtVMGVK, ns, "first")
	for _, name := range []string{"second", "third"} {
		requireReason(t, getVM(t, c, ns, name), "VolumeInUse")
		requireAbsent(t, c, kubeVirtVMGVK, ns, name)
	}
}

func TestVMRefusesADiskVolumeAsRootOfAnotherVM(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "older", noMutation)
	createVM(t, c, ns, "z-booter", func(vm *computev1.VirtualMachine) {
		bootFrom("data1")(vm)
		vm.Spec.Disks = nil
	})
	reconcileVM(t, r, ns, "older")
	reconcileVM(t, r, ns, "z-booter")
	requireReason(t, getVM(t, c, ns, "z-booter"), "VolumeInUse")
}

func TestVMWaitsForTheRootVolume(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVolume(t, c, ns, "pending")
	r := newVMReconciler(c)
	createVM(t, c, ns, "ghost-boot", bootFrom("ghost"))
	createVM(t, c, ns, "pending-boot", bootFrom("pending"))
	reconcileVM(t, r, ns, "ghost-boot")
	reconcileVM(t, r, ns, "pending-boot")
	requireReason(t, getVM(t, c, ns, "ghost-boot"), "VolumeNotFound")
	requireReason(t, getVM(t, c, ns, "pending-boot"), "VolumeNotUsable")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "pending-boot")
}

func TestDeletingTheVMKeepsTheRootVolume(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	createVM(t, c, ns, "web-1", bootFrom("boot1"))
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	if volume := reconcileVolume(t, c, ns, "boot1"); volume.Status.AttachedTo != "web-1" {
		t.Fatalf("volume status %+v", volume.Status)
	}
	vm := getVM(t, c, ns, "web-1")
	claim := requirePresent(t, c, dataVolumeGVK, ns, "boot1")
	for _, ref := range claim.GetOwnerReferences() {
		if ref.UID == vm.UID {
			t.Fatalf("the VM owns the claim of the Volume: %+v", ref)
		}
	}
	must(t, c.Delete(context.Background(), &vm))
	volume := reconcileVolume(t, c, ns, "boot1")
	if volume.Status.AttachedTo != "" || volume.Status.Phase != computev1.VolumePhaseAvailable || !volume.DeletionTimestamp.IsZero() {
		t.Fatalf("volume %+v", volume)
	}
	requirePresent(t, c, dataVolumeGVK, ns, "boot1")
}

func TestSwappingTheRootVolumeMovesTheClaim(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	readyVolume(t, c, ns, "boot2")
	r := newVMReconciler(c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) {
		bootFrom("boot1")(vm)
		vm.Spec.Running = false
	})
	reconcileVM(t, r, ns, "web-1")
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.RootDisk.VolumeRef = "boot2"
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	if claim := bootClaimName(t, c, ns, "web-1"); claim != "boot2" {
		t.Fatalf("root claim %q", claim)
	}
	if released := reconcileVolume(t, c, ns, "boot1"); released.Status.AttachedTo != "" {
		t.Fatalf("boot1 %+v", released.Status)
	}
	if taken := reconcileVolume(t, c, ns, "boot2"); taken.Status.AttachedTo != "web-1" {
		t.Fatalf("boot2 %+v", taken.Status)
	}
}

func TestRefsAndOwnerCountTheRootVolume(t *testing.T) {
	vm := fixtureVM("acme-web", "web-1")
	vm.Spec.Image = nil
	vm.Spec.RootDisk = computev1.VMRootDisk{VolumeRef: "boot1"}
	if !slices.Contains(Refs(vm), "volume/boot1") {
		t.Fatalf("refs %v", Refs(vm))
	}
	if got := VolumeOwner([]computev1.VirtualMachine{vm}, "boot1"); got != "web-1" {
		t.Fatalf("owner %q", got)
	}
}

func TestSnapshotOfARootVolume(t *testing.T) {
	c, _ := startEnv(t)
	ns, r := snapshotFixture(t, c, "block", rbdProvisioner, nil)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) {
		bootFrom("data1")(vm)
		vm.Spec.Disks = nil
	})
	reconcileSnapshot(t, r, ns)
	requireSnapshotReason(t, c, ns, "Pending")
	csi := requirePresent(t, c, csiSnapshotGVK, ns, "snap1")
	if claim, _, _ := unstructured.NestedString(csi.Object, "spec", "source", "persistentVolumeClaimName"); claim != "data1" {
		t.Fatalf("snapshot source %q", claim)
	}
}

func mountingInstance(t *testing.T, c client.Client, ns, name, claim string) *unstructured.Unstructured {
	t.Helper()
	vmi := emptyOf(kubeVirtVMIGVK)
	vmi.SetNamespace(ns)
	vmi.SetName(name)
	vmi.Object["spec"] = map[string]any{
		"domain":  map[string]any{"devices": map[string]any{}},
		"volumes": []any{map[string]any{"name": "rootdisk", "persistentVolumeClaim": map[string]any{"claimName": claim}}},
	}
	must(t, c.Create(context.Background(), vmi))
	return vmi
}

func TestRootVolumeSwapWaitsForTheInstanceToStop(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	readyVolume(t, c, ns, "boot2")
	r := newVMReconciler(c)
	createVM(t, c, ns, "web-1", func(vm *computev1.VirtualMachine) { bootFrom("boot1")(vm) })
	reconcileVM(t, r, ns, "web-1")
	vmi := mountingInstance(t, c, ns, "web-1", "boot1")
	vm := getVM(t, c, ns, "web-1")
	vm.Spec.Running = false
	vm.Spec.RootDisk.VolumeRef = "boot2"
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "web-1")
	if claim := bootClaimName(t, c, ns, "web-1"); claim != "boot1" {
		t.Fatalf("root claim %q while the instance runs", claim)
	}
	requireReason(t, getVM(t, c, ns, "web-1"), "RootVolumeSwapPending")
	if kubeVirt := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1"); func() string { s, _, _ := unstructured.NestedString(kubeVirt.Object, "spec", "runStrategy"); return s }() != "Halted" {
		t.Fatal("the stop must still reach KubeVirt")
	}
	if old := reconcileVolume(t, c, ns, "boot1"); old.Status.AttachedTo != "web-1" {
		t.Fatalf("boot1 %+v", old.Status)
	}
	must(t, c.Delete(context.Background(), vmi))
	reconcileVM(t, r, ns, "web-1")
	if claim := bootClaimName(t, c, ns, "web-1"); claim != "boot2" {
		t.Fatalf("root claim %q after the stop", claim)
	}
	if old := reconcileVolume(t, c, ns, "boot1"); old.Status.AttachedTo != "" {
		t.Fatalf("boot1 %+v", old.Status)
	}
}

func evictionOf(t *testing.T, c client.Client, ns, name string) string {
	t.Helper()
	value, _, _ := unstructured.NestedString(requirePresent(t, c, kubeVirtVMGVK, ns, name).Object, "spec", "template", "spec", "evictionStrategy")
	return value
}

func TestVMEvictionStrategyFollowsTheSetting(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	r := newVMReconciler(c)
	createVM(t, c, ns, "plain", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	reconcileVM(t, r, ns, "plain")
	if got := evictionOf(t, c, ns, "plain"); got != "LiveMigrateIfPossible" {
		t.Fatalf("default %q", got)
	}
	setSetting(t, c, "virt.eviction-strategy", "LiveMigrate")
	createVM(t, c, ns, "followed", func(vm *computev1.VirtualMachine) { vm.Spec.Disks = nil })
	createVM(t, c, ns, "own", func(vm *computev1.VirtualMachine) {
		vm.Spec.Disks = nil
		vm.Spec.EvictionStrategy = computev1.EvictionStrategyNone
	})
	reconcileVM(t, r, ns, "followed")
	reconcileVM(t, r, ns, "own")
	if got := evictionOf(t, c, ns, "followed"); got != "LiveMigrate" {
		t.Fatalf("followed %q", got)
	}
	if got := evictionOf(t, c, ns, "own"); got != "None" {
		t.Fatalf("own %q", got)
	}
}

func bootOnly(volume string) func(*computev1.VirtualMachine) {
	return func(vm *computev1.VirtualMachine) {
		bootFrom(volume)(vm)
		vm.Spec.Disks = nil
	}
}

func TestAVolumeStaysWithTheInstanceThatMountsIt(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	readyVolume(t, c, ns, "boot1")
	readyVolume(t, c, ns, "boot2")
	r := newVMReconciler(c)
	createVM(t, c, ns, "a-vm", bootOnly("boot1"))
	reconcileVM(t, r, ns, "a-vm")
	vmi := mountingInstance(t, c, ns, "a-vm", "boot1")
	vm := getVM(t, c, ns, "a-vm")
	vm.Spec.Running = false
	vm.Spec.RootDisk.VolumeRef = "boot2"
	must(t, c.Update(context.Background(), &vm))
	reconcileVM(t, r, ns, "a-vm")
	createVM(t, c, ns, "b-vm", bootOnly("boot1"))
	reconcileVM(t, r, ns, "b-vm")
	requireReason(t, getVM(t, c, ns, "b-vm"), "VolumeInUse")
	requireAbsent(t, c, kubeVirtVMGVK, ns, "b-vm")
	must(t, c.Delete(context.Background(), vmi))
	reconcileVM(t, r, ns, "a-vm")
	reconcileVM(t, r, ns, "b-vm")
	if claim := bootClaimName(t, c, ns, "b-vm"); claim != "boot1" {
		t.Fatalf("root claim %q", claim)
	}
}

func setSubnetDNS(t *testing.T, c client.Client, ns, name string, servers []string) {
	t.Helper()
	var subnet networkv1.Subnet
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &subnet))
	subnet.Spec.DNSServers = servers
	must(t, c.Update(context.Background(), &subnet))
}

func renderedNameservers(t *testing.T, c client.Client, ns string) (string, []string) {
	t.Helper()
	obj := requirePresent(t, c, kubeVirtVMGVK, ns, "web-1")
	policy, _, _ := unstructured.NestedString(obj.Object, "spec", "template", "spec", "dnsPolicy")
	servers, _, _ := unstructured.NestedStringSlice(obj.Object, "spec", "template", "spec", "dnsConfig", "nameservers")
	return policy, servers
}

func requireNameservers(t *testing.T, c client.Client, ns, wantPolicy string, want []string) {
	t.Helper()
	policy, servers := renderedNameservers(t, c, ns)
	if policy != wantPolicy || !slices.Equal(servers, want) {
		t.Fatalf("dnsPolicy %q nameservers %v, want %q %v", policy, servers, wantPolicy, want)
	}
}

func TestVMReadsTheDNSServersOfTheSubnet(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSetting(t, c, "network.dns-servers", "203.0.113.1")
	setSubnetDNS(t, c, ns, "default", []string{"198.51.100.53", "198.51.100.54"})
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireNameservers(t, c, ns, "None", []string{"198.51.100.53", "198.51.100.54"})
}

func TestVMDNSFallsBackToTheSetting(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSetting(t, c, "network.dns-servers", "203.0.113.1,203.0.113.2")
	setSetting(t, c, "network.services.resolver", "203.0.113.9")
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireNameservers(t, c, ns, "None", []string{"203.0.113.1", "203.0.113.2"})
}

func TestVMDNSFallsBackToTheResolver(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSetting(t, c, "network.services.resolver", "203.0.113.9")
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireNameservers(t, c, ns, "None", []string{"203.0.113.9"})
}

func TestVMWithoutDNSConfigurationKeepsTheClusterDNS(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createVM(t, c, ns, "web-1", noMutation)
	reconcileVM(t, newVMReconciler(c), ns, "web-1")
	requireNameservers(t, c, ns, "", nil)
}
