package backup

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const projectNamespace = "acme-prod"

var projectLabels = map[string]string{commonv1.LabelTenant: "acme", commonv1.LabelProject: "prod"}

func veleroObject(kind, version, name string, spec, status map[string]any, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{}}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: version, Kind: kind})
	u.SetNamespace(VeleroNamespace)
	u.SetName(name)
	u.SetLabels(labels)
	if spec != nil {
		u.Object["spec"] = spec
	}
	if status != nil {
		u.Object["status"] = status
	}
	return u
}

func vmbVeleroLabels(vmb string) map[string]string {
	return commonv1.TenantLabels("VirtualMachineBackup", vmb, "acme", "prod")
}

func createFixtureBackup(t *testing.T, name, vmb, phase, completed string) {
	t.Helper()
	status := map[string]any{"phase": phase}
	if completed != "" {
		status["completionTimestamp"] = completed
	}
	obj := veleroObject("Backup", "v1", name, map[string]any{"storageLocation": LocationName}, status, vmbVeleroLabels(vmb))
	if err := k8sClient.Create(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
}

func setLocation(t *testing.T, phase string) {
	t.Helper()
	ctx := context.Background()
	removeLocation(t)
	status := map[string]any{"phase": phase}
	spec := map[string]any{"provider": "aws", "objectStorage": map[string]any{"bucket": "bedrock-backups"}}
	if err := k8sClient.Create(ctx, veleroObject("BackupStorageLocation", "v1", LocationName, spec, status, nil)); err != nil {
		t.Fatal(err)
	}
}

func removeLocation(t *testing.T) {
	t.Helper()
	err := k8sClient.Delete(context.Background(), veleroObject("BackupStorageLocation", "v1", LocationName, nil, nil, nil))
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
}

func ensureProject(t *testing.T) {
	t.Helper()
	if err := ensureNamespace(context.Background(), projectNamespace, projectLabels); err != nil {
		t.Fatal(err)
	}
}

func createVM(t *testing.T, name string, volumes ...string) {
	t.Helper()
	ensureProject(t)
	ctx := context.Background()
	vm := &computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: projectNamespace}, Spec: computev1.VirtualMachineSpec{InstanceType: "small", RootDisk: computev1.VMRootDisk{SizeGi: 10}}}
	for _, volume := range volumes {
		vm.Spec.Disks = append(vm.Spec.Disks, computev1.VMDisk{VolumeRef: volume})
		v := &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Name: volume, Namespace: projectNamespace}, Spec: storagev1.VolumeSpec{SizeGi: 5}}
		if err := k8sClient.Create(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := k8sClient.Create(ctx, vm); err != nil {
		t.Fatal(err)
	}
}

func createVMB(t *testing.T, name string, spec storagev1.VirtualMachineBackupSpec) *storagev1.VirtualMachineBackup {
	t.Helper()
	ensureProject(t)
	if spec.Target == "" {
		spec.Target = "default"
	}
	vmb := &storagev1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: projectNamespace}, Spec: spec}
	if err := k8sClient.Create(context.Background(), vmb); err != nil {
		t.Fatal(err)
	}
	return vmb
}

// oneShotOf is the name of the Velero Backup of the one-shot VMB name.
func oneShotOf(t *testing.T, name string) string {
	t.Helper()
	return oneShotName(projectNamespace, name, string(getVMB(t, name).UID))
}

func newBackupReconciler(now time.Time) *BackupReconciler {
	return &BackupReconciler{Client: k8sClient, Now: func() time.Time { return now }, Recorder: record.NewFakeRecorder(20)}
}

func reconcileVMB(t *testing.T, r *BackupReconciler, name string) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: projectNamespace, Name: name}})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func getVMB(t *testing.T, name string) *storagev1.VirtualMachineBackup {
	t.Helper()
	vmb := &storagev1.VirtualMachineBackup{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: name}, vmb); err != nil {
		t.Fatal(err)
	}
	return vmb
}

func readyOf(vmb *storagev1.VirtualMachineBackup) (metav1.ConditionStatus, string) {
	for _, c := range vmb.Status.Conditions {
		if c.Type == commonv1.ConditionReady {
			return c.Status, c.Reason
		}
	}
	return "", ""
}

func requireReady(t *testing.T, vmb *storagev1.VirtualMachineBackup, status metav1.ConditionStatus, reason string) {
	t.Helper()
	gotStatus, gotReason := readyOf(vmb)
	if gotStatus != status || gotReason != reason {
		t.Fatalf("Ready=%s/%s, want %s/%s", gotStatus, gotReason, status, reason)
	}
}

func listVelero(t *testing.T, kind string, labels map[string]string) []unstructured.Unstructured {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: kind + "List"})
	if err := k8sClient.List(context.Background(), list, client.InNamespace(VeleroNamespace), client.MatchingLabels(labels)); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

var testNow = time.Now().UTC()

func TestBackupOneShotCreatesOneVeleroBackup(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "oneshot-vm", "oneshot-data")
	createVMB(t, "once", storagev1.VirtualMachineBackupSpec{VMRef: "oneshot-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "once")
	reconcileVMB(t, r, "once")
	backups := listVelero(t, "Backup", vmbVeleroLabels("once"))
	if len(backups) != 1 || backups[0].GetName() != oneShotOf(t, "once") {
		t.Fatalf("backups %v", backups)
	}
	selectors, _, _ := unstructured.NestedSlice(backups[0].Object, "spec", "orLabelSelectors")
	if len(selectors) != 2 {
		t.Fatalf("selectors %v", selectors)
	}
	vmb := getVMB(t, "once")
	if vmb.Status.Phase != storagev1.BackupPhaseInProgress {
		t.Fatalf("phase %q", vmb.Status.Phase)
	}
	vm := &computev1.VirtualMachine{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "oneshot-vm"}, vm); err != nil || vm.Labels[BackupVMLabel] != "oneshot-vm" || vm.Labels[ExcludeFromBackup] != "true" {
		t.Fatalf("vm labels %v %v", vm.Labels, err)
	}
	volume := &storagev1.Volume{}
	if err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "oneshot-data"}, volume); err != nil || volume.Labels[BackupVMLabel] != "oneshot-vm" {
		t.Fatalf("volume labels %v %v", volume.Labels, err)
	}
	if len(vmb.Finalizers) != 1 || vmb.Finalizers[0] != BackupFinalizer {
		t.Fatalf("finalizers %v", vmb.Finalizers)
	}
}

func TestBackupScheduleAppliesTheSchedule(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "sched-vm")
	createVMB(t, "sched", storagev1.VirtualMachineBackupSpec{VMRef: "sched-vm", Schedule: "0 2 * * *", Keep: 7})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "sched")
	schedules := listVelero(t, "Schedule", vmbVeleroLabels("sched"))
	if len(schedules) != 1 {
		t.Fatalf("schedules %d", len(schedules))
	}
	if cron, _, _ := unstructured.NestedString(schedules[0].Object, "spec", "schedule"); cron != "0 2 * * *" {
		t.Fatalf("cron %q", cron)
	}
	if len(listVelero(t, "Backup", vmbVeleroLabels("sched"))) != 0 {
		t.Fatal("a schedule must not create a backup")
	}
	vmb := getVMB(t, "sched")
	requireReady(t, vmb, metav1.ConditionTrue, ReasonScheduled)
	vmb.Spec.Schedule = "0 3 * * *"
	if err := k8sClient.Update(context.Background(), vmb); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "sched")
	schedules = listVelero(t, "Schedule", vmbVeleroLabels("sched"))
	if cron, _, _ := unstructured.NestedString(schedules[0].Object, "spec", "schedule"); len(schedules) != 1 || cron != "0 3 * * *" {
		t.Fatalf("schedules after update %v", schedules)
	}
}

func TestBackupStatusFromVelero(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "status-vm")
	createVMB(t, "stat", storagev1.VirtualMachineBackupSpec{VMRef: "status-vm", Schedule: "0 2 * * *"})
	older := "stat-20261007020000"
	newer := "stat-20261008020000"
	createFixtureBackup(t, older, "stat", "Completed", "2026-10-07T02:05:00Z")
	createFixtureBackup(t, newer, "stat", "Completed", "2026-10-08T02:05:00Z")
	upload := veleroObject("DataUpload", "v2alpha1", "stat-upload", map[string]any{
		"backupStorageLocation": LocationName, "operationTimeout": "10m", "snapshotType": "CSI", "sourceNamespace": projectNamespace, "sourcePVC": "web-root",
	}, map[string]any{"progress": map[string]any{"totalBytes": int64(1073741824)}}, map[string]string{"velero.io/backup-name": newer})
	if err := k8sClient.Create(context.Background(), upload); err != nil {
		t.Fatal(err)
	}
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "stat")
	vmb := getVMB(t, "stat")
	if len(vmb.Status.Backups) != 2 {
		t.Fatalf("backups %+v", vmb.Status.Backups)
	}
	first := vmb.Status.Backups[0]
	if first.ID != newer || first.SizeBytes != 1073741824 || !first.Time.Time.Equal(time.Date(2026, 10, 8, 2, 5, 0, 0, time.UTC)) {
		t.Fatalf("first %+v", first)
	}
	if vmb.Status.LastBackup == nil || !vmb.Status.LastBackup.Time.Equal(first.Time.Time) || vmb.Status.Phase != storagev1.BackupPhaseCompleted {
		t.Fatalf("status %+v", vmb.Status)
	}
	requireReady(t, vmb, metav1.ConditionTrue, ReasonScheduled)
}

func TestBackupWaitsForTheLocation(t *testing.T) {
	createVM(t, "wait-vm")
	createVMB(t, "wait", storagev1.VirtualMachineBackupSpec{VMRef: "wait-vm"})
	r := newBackupReconciler(testNow)
	removeLocation(t)
	reconcileVMB(t, r, "wait")
	requireReady(t, getVMB(t, "wait"), metav1.ConditionFalse, ReasonTargetNotConfigured)
	setLocation(t, "Unavailable")
	result := reconcileVMB(t, r, "wait")
	requireReady(t, getVMB(t, "wait"), metav1.ConditionFalse, ReasonTargetUnavailable)
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	if len(listVelero(t, "Backup", vmbVeleroLabels("wait"))) != 0 || len(listVelero(t, "Schedule", vmbVeleroLabels("wait"))) != 0 {
		t.Fatal("no Velero object may exist")
	}
}

func TestBackupNeedsTheVirtualMachine(t *testing.T) {
	setLocation(t, "Available")
	createVMB(t, "novm", storagev1.VirtualMachineBackupSpec{VMRef: "missing"})
	r := newBackupReconciler(testNow)
	result := reconcileVMB(t, r, "novm")
	requireReady(t, getVMB(t, "novm"), metav1.ConditionFalse, ReasonVirtualMachineNotFound)
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
}

func TestBackupRefusesBadInput(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "bad-vm")
	cases := []struct {
		name   string
		spec   storagev1.VirtualMachineBackupSpec
		reason string
	}{
		{"bad-target", storagev1.VirtualMachineBackupSpec{VMRef: "bad-vm", Target: "other"}, ReasonTargetNotFound},
		{"bad-freq", storagev1.VirtualMachineBackupSpec{VMRef: "bad-vm", Schedule: "* * * * *"}, ReasonScheduleTooFrequent},
		{"bad-keep", storagev1.VirtualMachineBackupSpec{VMRef: "bad-vm", Schedule: "0 2 * * *", Keep: 400}, ReasonKeepInvalid},
		{"bad-cron", storagev1.VirtualMachineBackupSpec{VMRef: "bad-vm", Schedule: "@daily"}, ReasonScheduleInvalid},
	}
	r := newBackupReconciler(testNow)
	for _, tc := range cases {
		createVMB(t, tc.name, tc.spec)
		reconcileVMB(t, r, tc.name)
		requireReady(t, getVMB(t, tc.name), metav1.ConditionFalse, tc.reason)
		if len(listVelero(t, "Backup", vmbVeleroLabels(tc.name)))+len(listVelero(t, "Schedule", vmbVeleroLabels(tc.name))) != 0 {
			t.Fatalf("%s created Velero objects", tc.name)
		}
	}
}

func TestBackupOutsideAProjectNamespace(t *testing.T) {
	if err := ensureNamespace(context.Background(), "plain", nil); err != nil {
		t.Fatal(err)
	}
	vmb := &storagev1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{Name: "stray", Namespace: "plain"}, Spec: storagev1.VirtualMachineBackupSpec{VMRef: "web", Target: "default"}}
	if err := k8sClient.Create(context.Background(), vmb); err != nil {
		t.Fatal(err)
	}
	r := newBackupReconciler(testNow)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vmb)}); err != nil {
		t.Fatal(err)
	}
	got := &storagev1.VirtualMachineBackup{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(vmb), got); err != nil {
		t.Fatal(err)
	}
	requireReady(t, got, metav1.ConditionFalse, ReasonNamespaceNotProject)
}

func TestBackupFailedOneShotIsNotRetried(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "fail-vm")
	createVMB(t, "fail", storagev1.VirtualMachineBackupSpec{VMRef: "fail-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "fail")
	name := oneShotOf(t, "fail")
	backup, err := getVelero(t, "Backup", name)
	if err != nil {
		t.Fatal(err)
	}
	backup.Object["status"] = map[string]any{"phase": "Failed", "completionTimestamp": "2026-10-08T02:05:00Z"}
	if err := k8sClient.Update(context.Background(), backup); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "fail")
	vmb := getVMB(t, "fail")
	if vmb.Status.Phase != storagev1.BackupPhaseFailed {
		t.Fatalf("phase %q", vmb.Status.Phase)
	}
	requireReady(t, vmb, metav1.ConditionFalse, ReasonBackupFailed)
	if err := k8sClient.Delete(context.Background(), backup); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "fail")
	if len(listVelero(t, "Backup", vmbVeleroLabels("fail"))) != 0 {
		t.Fatal("a failed one-shot backup must not be retried")
	}
	if got := getVMB(t, "fail").Status.Phase; got != storagev1.BackupPhaseFailed {
		t.Fatalf("phase after delete %q", got)
	}
}

func deleteRequestFor(t *testing.T, backupName string) error {
	t.Helper()
	_, err := getVelero(t, "DeleteBackupRequest", VeleroName("del", projectNamespace, backupName))
	return err
}

func TestBackupPrunesBeyondKeep(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "prune-vm")
	createVMB(t, "prune", storagev1.VirtualMachineBackupSpec{VMRef: "prune-vm", Schedule: "0 2 * * *", Keep: 2})
	for i, day := range []string{"05", "06", "07", "08"} {
		createFixtureBackup(t, "prune-2026100"+string(rune('1'+i)), "prune", "Completed", "2026-10-"+day+"T02:05:00Z")
	}
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "prune")
	for _, old := range []string{"prune-20261001", "prune-20261002"} {
		if err := deleteRequestFor(t, old); err != nil {
			t.Fatalf("delete request for %s: %v", old, err)
		}
	}
	for _, kept := range []string{"prune-20261003", "prune-20261004"} {
		requireGone(t, deleteRequestFor(t, kept))
	}
	vmb := getVMB(t, "prune")
	if len(vmb.Status.Backups) != 2 || vmb.Status.Backups[0].ID != "prune-20261004" || vmb.Status.Backups[1].ID != "prune-20261003" {
		t.Fatalf("status backups %+v", vmb.Status.Backups)
	}
	reconcileVMB(t, r, "prune")
	if len(getVMB(t, "prune").Status.Backups) != 2 {
		t.Fatal("second reconcile changed the list")
	}
}

func TestBackupPruneIgnoresOneShots(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "keep1-vm")
	createVMB(t, "keep1", storagev1.VirtualMachineBackupSpec{VMRef: "keep1-vm", Keep: 1})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "keep1")
	created, err := getVelero(t, "Backup", oneShotOf(t, "keep1"))
	if err != nil {
		t.Fatal(err)
	}
	created.Object["status"] = map[string]any{"phase": "Completed", "completionTimestamp": "2026-10-08T02:05:00Z"}
	if err := k8sClient.Update(context.Background(), created); err != nil {
		t.Fatal(err)
	}
	createFixtureBackup(t, "keep1-extra", "keep1", "Completed", "2026-10-07T02:05:00Z")
	reconcileVMB(t, r, "keep1")
	requireGone(t, deleteRequestFor(t, "keep1-extra"))
	requireGone(t, deleteRequestFor(t, created.GetName()))
}

func TestBackupDeletionDeletesTheScheduleAndBackups(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "del-vm")
	createVMB(t, "del", storagev1.VirtualMachineBackupSpec{VMRef: "del-vm", Schedule: "0 2 * * *"})
	createFixtureBackup(t, "del-20261007", "del", "Completed", "2026-10-07T02:05:00Z")
	createFixtureBackup(t, "del-20261008", "del", "Completed", "2026-10-08T02:05:00Z")
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "del")
	if _, err := getVelero(t, "Schedule", VeleroName("vmb", projectNamespace, "del")); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(context.Background(), getVMB(t, "del")); err != nil {
		t.Fatal(err)
	}
	result := reconcileVMB(t, r, "del")
	if result.RequeueAfter != 10*time.Second {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	_, err := getVelero(t, "Schedule", VeleroName("vmb", projectNamespace, "del"))
	requireGone(t, err)
	for _, id := range []string{"del-20261007", "del-20261008"} {
		if err := deleteRequestFor(t, id); err != nil {
			t.Fatalf("delete request for %s: %v", id, err)
		}
	}
	vmb := getVMB(t, "del")
	if len(vmb.Finalizers) != 1 {
		t.Fatalf("finalizers %v", vmb.Finalizers)
	}
	requireReady(t, vmb, metav1.ConditionFalse, ReasonDeleting)
	for _, id := range []string{"del-20261007", "del-20261008"} {
		backup, err := getVelero(t, "Backup", id)
		if err != nil {
			t.Fatal(err)
		}
		if err := k8sClient.Delete(context.Background(), backup); err != nil {
			t.Fatal(err)
		}
	}
	reconcileVMB(t, r, "del")
	err = k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "del"}, &storagev1.VirtualMachineBackup{})
	requireGone(t, err)
}

func TestBackupDeletionTimesOut(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "late-vm")
	createVMB(t, "late", storagev1.VirtualMachineBackupSpec{VMRef: "late-vm", Schedule: "0 2 * * *"})
	createFixtureBackup(t, "late-20261008", "late", "Completed", "2026-10-08T02:05:00Z")
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "late")
	if err := k8sClient.Delete(context.Background(), getVMB(t, "late")); err != nil {
		t.Fatal(err)
	}
	recorder := record.NewFakeRecorder(10)
	late := &BackupReconciler{Client: k8sClient, Now: func() time.Time { return time.Now().Add(11 * time.Minute) }, Recorder: recorder}
	reconcileVMB(t, late, "late")
	err := k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "late"}, &storagev1.VirtualMachineBackup{})
	requireGone(t, err)
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "BackupsLeftBehind") || !strings.Contains(events[0], "1") {
		t.Fatalf("events %v", events)
	}
}

func TestBackupDeletionWithoutVelero(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	now := metav1.NewTime(testNow)
	vmb := &storagev1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{Name: "gone", Namespace: projectNamespace, Finalizers: []string{BackupFinalizer}, DeletionTimestamp: &now}, Spec: storagev1.VirtualMachineBackupSpec{VMRef: "web", Target: "default"}}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: projectNamespace, Labels: projectLabels}}
	missing := func(context.Context, client.WithWatch, client.Object, ...client.DeleteOption) error {
		return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "velero.io", Kind: "Schedule"}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(vmb, namespace).WithStatusSubresource(vmb).WithInterceptorFuncs(interceptor.Funcs{Delete: missing}).Build()
	r := &BackupReconciler{Client: c, Now: func() time.Time { return testNow }, Recorder: record.NewFakeRecorder(10)}
	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(vmb)}); err != nil {
		t.Fatal(err)
	}
	err := c.Get(context.Background(), client.ObjectKeyFromObject(vmb), &storagev1.VirtualMachineBackup{})
	requireGone(t, err)
}

func TestBackupScheduleRejectedByVelero(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "invalid-vm")
	createVMB(t, "invalid", storagev1.VirtualMachineBackupSpec{VMRef: "invalid-vm", Schedule: "0 2 * * *"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "invalid")
	requireReady(t, getVMB(t, "invalid"), metav1.ConditionTrue, ReasonScheduled)
	schedule, err := getVelero(t, "Schedule", VeleroName("vmb", projectNamespace, "invalid"))
	if err != nil {
		t.Fatal(err)
	}
	schedule.Object["status"] = map[string]any{"phase": "FailedValidation", "validationErrors": []any{"bad cron"}}
	if err := k8sClient.Update(context.Background(), schedule); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "invalid")
	vmb := getVMB(t, "invalid")
	requireReady(t, vmb, metav1.ConditionFalse, ReasonScheduleInvalid)
	if !strings.Contains(vmb.Status.Conditions[0].Message, "bad cron") {
		t.Fatalf("message %q", vmb.Status.Conditions[0].Message)
	}
}

func TestBackupRetriesAFailedDeleteRequest(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "retry-vm")
	createVMB(t, "retry", storagev1.VirtualMachineBackupSpec{VMRef: "retry-vm", Schedule: "0 2 * * *", Keep: 1})
	createFixtureBackup(t, "retry-20261007", "retry", "Completed", "2026-10-07T02:05:00Z")
	createFixtureBackup(t, "retry-20261008", "retry", "Completed", "2026-10-08T02:05:00Z")
	failed := DeleteBackupRequest(fixtureScope, "retry-20261007")
	failed.Object["status"] = map[string]any{"phase": "Processed", "errors": []any{"object store unreachable"}}
	if err := k8sClient.Create(context.Background(), failed); err != nil {
		t.Fatal(err)
	}
	r := newBackupReconciler(testNow)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: projectNamespace, Name: "retry"}})
	if err == nil || !strings.Contains(err.Error(), "retry-20261007") {
		t.Fatalf("a failed request must give an error, got %v", err)
	}
	if err := deleteRequestFor(t, "retry-20261007"); !apierrors.IsNotFound(err) {
		t.Fatalf("the failed request must be removed: %v", err)
	}
	reconcileVMB(t, r, "retry")
	if err := deleteRequestFor(t, "retry-20261007"); err != nil {
		t.Fatalf("the request must be created again: %v", err)
	}
}

func TestBackupNamesAreLimitedTo63Characters(t *testing.T) {
	ensureProject(t)
	ctx := context.Background()
	long := strings.Repeat("a", 64)
	vmb := &storagev1.VirtualMachineBackup{ObjectMeta: metav1.ObjectMeta{Name: long, Namespace: projectNamespace}, Spec: storagev1.VirtualMachineBackupSpec{VMRef: "web", Target: "default"}}
	if err := k8sClient.Create(ctx, vmb); !apierrors.IsInvalid(err) {
		t.Fatalf("a 64 character backup name must be invalid, got %v", err)
	}
	vmr := &storagev1.VirtualMachineRestore{ObjectMeta: metav1.ObjectMeta{Name: long, Namespace: projectNamespace}, Spec: storagev1.VirtualMachineRestoreSpec{BackupRef: "daily", Replace: true}}
	if err := k8sClient.Create(ctx, vmr); !apierrors.IsInvalid(err) {
		t.Fatalf("a 64 character restore name must be invalid, got %v", err)
	}
	vmb.Name = strings.Repeat("b", 63)
	if err := k8sClient.Create(ctx, vmb); err != nil {
		t.Fatalf("a 63 character name must be valid: %v", err)
	}
}

func TestBackupLabelsTheRootVolumeOfAVM(t *testing.T) {
	setLocation(t, "Available")
	ensureProject(t)
	ctx := context.Background()
	root := &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Name: "boot-root", Namespace: projectNamespace}, Spec: storagev1.VolumeSpec{SizeGi: 5}}
	if err := k8sClient.Create(ctx, root); err != nil {
		t.Fatal(err)
	}
	vm := &computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: "boot-vm", Namespace: projectNamespace},
		Spec:       computev1.VirtualMachineSpec{InstanceType: "small", RootDisk: computev1.VMRootDisk{VolumeRef: "boot-root"}},
	}
	if err := k8sClient.Create(ctx, vm); err != nil {
		t.Fatal(err)
	}
	createVMB(t, "boot-once", storagev1.VirtualMachineBackupSpec{VMRef: "boot-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "boot-once")
	reconcileVMB(t, r, "boot-once")
	labeled := &storagev1.Volume{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: projectNamespace, Name: "boot-root"}, labeled); err != nil || labeled.Labels[BackupVMLabel] != "boot-vm" {
		t.Fatalf("root volume labels %v %v", labeled.Labels, err)
	}
}

func TestBackupUnlabelsAVolumeThatLeftTheVM(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "swap-vm", "swap-data")
	ctx := context.Background()
	stale := &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Name: "swap-old", Namespace: projectNamespace, Labels: map[string]string{BackupVMLabel: "swap-vm"}}, Spec: storagev1.VolumeSpec{SizeGi: 5}}
	if err := k8sClient.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	createVMB(t, "swap-once", storagev1.VirtualMachineBackupSpec{VMRef: "swap-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "swap-once")
	reconcileVMB(t, r, "swap-once")
	got := &storagev1.Volume{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: projectNamespace, Name: "swap-old"}, got); err != nil {
		t.Fatal(err)
	}
	if _, labeled := got.Labels[BackupVMLabel]; labeled {
		t.Fatalf("labels %v", got.Labels)
	}
	kept := &storagev1.Volume{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: projectNamespace, Name: "swap-data"}, kept); err != nil || kept.Labels[BackupVMLabel] != "swap-vm" {
		t.Fatalf("attached volume labels %v %v", kept.Labels, err)
	}
}

func TestBackupKeepsTheLabelWhileAnInstanceMountsTheVolume(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "mount-vm", "mount-data")
	ctx := context.Background()
	old := &storagev1.Volume{ObjectMeta: metav1.ObjectMeta{Name: "mount-old", Namespace: projectNamespace, Labels: map[string]string{BackupVMLabel: "mount-vm"}}, Spec: storagev1.VolumeSpec{SizeGi: 5}}
	if err := k8sClient.Create(ctx, old); err != nil {
		t.Fatal(err)
	}
	vmi := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachineInstance",
		"metadata":   map[string]any{"name": "mount-vm", "namespace": projectNamespace},
		"spec": map[string]any{
			"domain":  map[string]any{"devices": map[string]any{}},
			"volumes": []any{map[string]any{"name": "rootdisk", "persistentVolumeClaim": map[string]any{"claimName": "mount-old"}}},
		},
	}}
	if err := k8sClient.Create(ctx, vmi); err != nil {
		t.Fatal(err)
	}
	createVMB(t, "mount-once", storagev1.VirtualMachineBackupSpec{VMRef: "mount-vm"})
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "mount-once")
	reconcileVMB(t, r, "mount-once")
	got := &storagev1.Volume{}
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: projectNamespace, Name: "mount-old"}, got); err != nil || got.Labels[BackupVMLabel] != "mount-vm" {
		t.Fatalf("labels while mounted %v %v", got.Labels, err)
	}
	if err := k8sClient.Delete(ctx, vmi); err != nil {
		t.Fatal(err)
	}
	reconcileVMB(t, r, "mount-once")
	if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: projectNamespace, Name: "mount-old"}, got); err != nil {
		t.Fatal(err)
	}
	if _, labeled := got.Labels[BackupVMLabel]; labeled {
		t.Fatalf("labels after stop %v", got.Labels)
	}
}

// S1-A O-backup: with the backup target gone every DeleteBackupRequest
// failed ("backup storage location default not found") and the deletion of
// the VirtualMachineBackup, its project and its namespace retried forever.
func TestBackupDeletionLetsGoOfTheBackupsOfAGoneTarget(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "gone-vm")
	createVMB(t, "gone", storagev1.VirtualMachineBackupSpec{VMRef: "gone-vm", Schedule: "0 2 * * *"})
	createFixtureBackup(t, "gone-20261007", "gone", "Completed", "2026-10-07T02:05:00Z")
	createFixtureBackup(t, "gone-20261008", "gone", "Completed", "2026-10-08T02:05:00Z")
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "gone")
	failed := DeleteBackupRequest(fixtureScope, "gone-20261007")
	failed.Object["status"] = map[string]any{"phase": "Processed", "errors": []any{"backup storage location default not found"}}
	if err := k8sClient.Create(context.Background(), failed); err != nil {
		t.Fatal(err)
	}
	removeLocation(t)
	if err := k8sClient.Delete(context.Background(), getVMB(t, "gone")); err != nil {
		t.Fatal(err)
	}
	recorder := record.NewFakeRecorder(10)
	r.Recorder = recorder
	reconcileVMB(t, r, "gone")
	requireGone(t, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "gone"}, &storagev1.VirtualMachineBackup{}))
	for _, id := range []string{"gone-20261007", "gone-20261008"} {
		// The operator may not delete Velero backups; they stay.
		if _, err := getVelero(t, "Backup", id); err != nil {
			t.Fatalf("backup %s: %v", id, err)
		}
		requireGone(t, deleteRequestFor(t, id))
	}
	var gone []string
	for _, event := range drainEvents(recorder) {
		if strings.Contains(event, ReasonTargetGone) {
			gone = append(gone, event)
		}
	}
	if len(gone) != 1 || !strings.Contains(gone[0], "gone-20261007, gone-20261008") {
		t.Fatalf("events %v", gone)
	}
}

// A Velero deletion that keeps failing is asked again, but it does not hold
// the VirtualMachineBackup past the deletion timeout.
func TestBackupDeletionThatKeepsFailingEndsAtTheTimeout(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "stuck-vm")
	createVMB(t, "stuck", storagev1.VirtualMachineBackupSpec{VMRef: "stuck-vm", Schedule: "0 2 * * *"})
	createFixtureBackup(t, "stuck-20261008", "stuck", "Completed", "2026-10-08T02:05:00Z")
	r := newBackupReconciler(testNow)
	reconcileVMB(t, r, "stuck")
	if err := k8sClient.Delete(context.Background(), getVMB(t, "stuck")); err != nil {
		t.Fatal(err)
	}
	failNextRequest := func() {
		t.Helper()
		_ = k8sClient.Delete(context.Background(), DeleteBackupRequest(fixtureScope, "stuck-20261008"))
		failed := DeleteBackupRequest(fixtureScope, "stuck-20261008")
		failed.Object["status"] = map[string]any{"phase": "Processed", "errors": []any{"object store unreachable"}}
		if err := k8sClient.Create(context.Background(), failed); err != nil {
			t.Fatal(err)
		}
	}
	recorder := record.NewFakeRecorder(10)
	soon := &BackupReconciler{Client: k8sClient, Now: func() time.Time { return time.Now() }, Recorder: recorder}
	failNextRequest()
	if result := reconcileVMB(t, soon, "stuck"); result.RequeueAfter != requeueDeleting {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	if err := deleteRequestFor(t, "stuck-20261008"); err != nil {
		t.Fatalf("the deletion must be asked again: %v", err)
	}
	failNextRequest()
	late := &BackupReconciler{Client: k8sClient, Now: func() time.Time { return time.Now().Add(11 * time.Minute) }, Recorder: recorder}
	reconcileVMB(t, late, "stuck")
	requireGone(t, k8sClient.Get(context.Background(), types.NamespacedName{Namespace: projectNamespace, Name: "stuck"}, &storagev1.VirtualMachineBackup{}))
	events := strings.Join(drainEvents(recorder), "\n")
	for _, want := range []string{ReasonDeletionFailed, "object store unreachable", ReasonLeftBehind} {
		if !strings.Contains(events, want) {
			t.Fatalf("events lack %q:\n%s", want, events)
		}
	}
}

func TestBackupRecordsTheVolumeTypesOfTheDisks(t *testing.T) {
	setLocation(t, "Available")
	createVM(t, "typed-vm", "typed-data")
	for name, disk := range map[string]struct{ kind, owner, class string }{
		"typed-vm-root": {"VirtualMachine", "typed-vm", "block"},
		"typed-data":    {"Volume", "typed-data", "vt-fast"},
		"typed-foreign": {"Volume", "typed-other", "vt-other"},
	} {
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: projectNamespace, Labels: commonv1.TenantLabels(disk.kind, disk.owner, "acme", "prod")},
			Spec: corev1.PersistentVolumeClaimSpec{
				StorageClassName: &disk.class,
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
			},
		}
		if err := k8sClient.Create(context.Background(), claim); err != nil {
			t.Fatal(err)
		}
	}
	createVMB(t, "typedonce", storagev1.VirtualMachineBackupSpec{VMRef: "typed-vm"})
	reconcileVMB(t, newBackupReconciler(testNow), "typedonce")
	backup, err := getVelero(t, "Backup", oneShotOf(t, "typedonce"))
	if err != nil {
		t.Fatal(err)
	}
	if got := backup.GetAnnotations()[VolumeTypesAnnotation]; got != "block,fast" {
		t.Fatalf("volume types %q", got)
	}
}
