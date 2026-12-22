package backup

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// S1-C tenant run 4: a one-shot VMB created again under the name of a former
// one reported the former's Completed Velero Backup (data in a bucket that
// was gone) and took no backup.
func TestANewOneShotBackupDoesNotAdoptTheBackupOfAFormerObject(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "reuse-vm")
	// The Velero Backup of the former VMB "reuse": made by an older release
	// under the old name, without the UID label.
	createFixtureBackup(t, VeleroName("vmb", projectNamespace, "reuse"), "reuse", "Completed", "2026-10-07T02:05:00Z")
	// The one of an earlier object made by this release, with another UID.
	createFixtureBackupOwnedBy(t, "reuse-other-uid", "reuse", "0f0f0f0f-other", "Completed", "2026-10-07T03:05:00Z")
	time.Sleep(1100 * time.Millisecond) // creation timestamps have whole seconds
	createVMB(t, "reuse", storagev1.VirtualMachineBackupSpec{VMRef: "reuse-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "reuse")
	reconcileVMB(t, r, "reuse")

	vmb := getVMB(t, "reuse")
	if vmb.Status.Phase == storagev1.BackupPhaseCompleted || len(vmb.Status.Backups) != 0 {
		t.Fatalf("the VMB took a former object's backup: %+v", vmb.Status)
	}
	var mine []unstructured.Unstructured
	for _, b := range listVelero(t, "Backup", vmbVeleroLabels("reuse")) {
		if b.GetLabels()[BackupUIDLabel] == string(vmb.UID) {
			mine = append(mine, b)
		}
	}
	if len(mine) != 1 || mine[0].GetName() != oneShotName(projectNamespace, "reuse", string(vmb.UID)) {
		t.Fatalf("want one fresh Velero Backup of this VMB, got %v", mine)
	}

	// Its deletion asks Velero to delete only its own backup.
	if err := k8sClient.Delete(context.Background(), vmb); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "reuse")
	if err := deleteRequestFor(t, mine[0].GetName()); err != nil {
		t.Fatalf("own backup: %v", err)
	}
	for _, other := range []string{VeleroName("vmb", projectNamespace, "reuse"), "reuse-other-uid"} {
		requireGone(t, deleteRequestFor(t, other))
	}
}

func TestABackupOfAnOlderReleaseStaysWithItsObject(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "legacy-vm")
	createVMB(t, "legacy", storagev1.VirtualMachineBackupSpec{VMRef: "legacy-vm", Schedule: "0 2 * * *"})
	createFixtureBackup(t, "legacy-20261008020000", "legacy", "Completed", "2026-10-08T02:05:00Z")
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "legacy")
	vmb := getVMB(t, "legacy")
	if len(vmb.Status.Backups) != 1 || vmb.Status.Backups[0].ID != "legacy-20261008020000" {
		t.Fatalf("a backup made after the object by an older release must stay its own: %+v", vmb.Status.Backups)
	}
	schedule, err := getVelero(t, "Schedule", VeleroName("vmb", projectNamespace, "legacy"))
	if err != nil {
		t.Fatal(err)
	}
	labels, _, _ := unstructured.NestedStringMap(schedule.Object, "spec", "template", "metadata", "labels")
	if labels[BackupUIDLabel] != string(vmb.UID) || schedule.GetLabels()[BackupUIDLabel] != string(vmb.UID) {
		t.Fatalf("the schedule and its backups must carry the VMB UID: %v %v", schedule.GetLabels(), labels)
	}
}

func TestTheOneShotNameIsStablePerObject(t *testing.T) {
	a := oneShotName("acme-prod", "once", "uid-1")
	if a != oneShotName("acme-prod", "once", "uid-1") || a == oneShotName("acme-prod", "once", "uid-2") || a == VeleroName("vmb", "acme-prod", "once") {
		t.Fatalf("names %s", a)
	}
	if len(oneShotName("acme-prod", strings.Repeat("a", 63), "uid")) > 63 {
		t.Fatal("too long")
	}
}

func createFixtureBackupOwnedBy(t *testing.T, name, vmb, uid, phase, completed string) {
	t.Helper()
	labels := vmbVeleroLabels(vmb)
	labels[BackupUIDLabel] = uid
	obj := veleroObject("Backup", "v1", name, map[string]any{"storageLocation": LocationName}, map[string]any{"phase": phase, "completionTimestamp": completed}, labels)
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}
