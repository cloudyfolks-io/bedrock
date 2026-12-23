package backup

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// The KubeVirt plugin of Velero refuses a VM with a claim that the backup
// leaves out, as it leaves out the claim of a file share, unless the backup is
// marked as one for metadata.
func TestBackupOfAVMWithASharePassesTheClaimCheckOfKubeVirt(t *testing.T) {
	const mark = "velero.kubevirt.io/metadataBackup"
	setLocation(t, "Available")
	createVM(t, "shared-vm")
	updateVM(t, "shared-vm", func(vm *computev1.VirtualMachine) { vm.Spec.Shares = []computev1.VMShare{{ShareRef: "media"}} })
	createVM(t, "unshared-vm")
	createVMB(t, "sharedonce", storagev1.VirtualMachineBackupSpec{VMRef: "shared-vm"})
	createVMB(t, "unsharedonce", storagev1.VirtualMachineBackupSpec{VMRef: "unshared-vm"})
	createVMB(t, "sharedsched", storagev1.VirtualMachineBackupSpec{VMRef: "shared-vm", Schedule: "0 2 * * *"})
	r := newBackupReconciler(testNow)
	for _, name := range []string{"sharedonce", "unsharedonce", "sharedsched"} {
		reconcileVMB(t, r, name)
	}
	oneShot := func(vmb string) map[string]string {
		backup, err := getVelero(t, "Backup", oneShotOf(t, vmb))
		if err != nil {
			t.Fatal(err)
		}
		return backup.GetLabels()
	}
	scheduled := func() map[string]string {
		schedule, err := getVelero(t, "Schedule", VeleroName("vmb", projectNamespace, "sharedsched"))
		if err != nil {
			t.Fatal(err)
		}
		labels, _, _ := unstructured.NestedStringMap(schedule.Object, "spec", "template", "metadata", "labels")
		return labels
	}
	if oneShot("sharedonce")[mark] != "true" || scheduled()[mark] != "true" {
		t.Fatalf("labels %v %v", oneShot("sharedonce"), scheduled())
	}
	if _, marked := oneShot("unsharedonce")[mark]; marked {
		t.Fatal("a VM without a share keeps the check")
	}

	updateVM(t, "shared-vm", func(vm *computev1.VirtualMachine) { vm.Spec.Shares = nil })
	reconcileVMB(t, r, "sharedsched")
	if labels := scheduled(); labels[mark] != "" || len(labels) == 0 {
		t.Fatalf("labels after the share left %v", labels)
	}
}
