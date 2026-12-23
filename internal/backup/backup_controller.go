package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	ReasonScheduled              = "Scheduled"
	ReasonCompleted              = "Completed"
	ReasonTargetNotConfigured    = "TargetNotConfigured"
	ReasonTargetNotFound         = "TargetNotFound"
	ReasonTargetUnavailable      = "TargetUnavailable"
	ReasonVirtualMachineNotFound = "VirtualMachineNotFound"
	ReasonScheduleInvalid        = "ScheduleInvalid"
	ReasonScheduleTooFrequent    = "ScheduleTooFrequent"
	ReasonKeepInvalid            = "KeepInvalid"
	ReasonNamespaceNotProject    = "NamespaceNotProject"
	ReasonVeleroNotInstalled     = "VeleroNotInstalled"
	ReasonInProgress             = "InProgress"
	ReasonBackupFailed           = "BackupFailed"
	ReasonDeleting               = "Deleting"
	ReasonPaused                 = "Paused"
	ReasonSpecTooLarge           = "VirtualMachineSpecTooLarge"
	ConditionSpecCopied          = "SpecCopied"

	requeueBusy      = 15 * time.Second
	requeueDeleting  = 10 * time.Second
	deletionTimeout  = 10 * time.Minute
	ReasonLeftBehind = "BackupsLeftBehind"
	// ReasonTargetGone: the backups of a deleted VirtualMachineBackup were
	// left behind at once because the backup target is gone.
	ReasonTargetGone = "BackupTargetGone"
	// ReasonDeletionFailed: Velero failed to delete a backup; it is asked
	// again until the deletion timeout.
	ReasonDeletionFailed = "BackupDeletionFailed"
)

var (
	backupListGVK        = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupList"}
	dataUploadListGVK    = schema.GroupVersionKind{Group: "velero.io", Version: "v2alpha1", Kind: "DataUploadList"}
	locationGVK          = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupStorageLocation"}
	deleteRequestListGVK = schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "DeleteBackupRequestList"}
)

type BackupReconciler struct {
	Client   client.Client
	Now      func() time.Time
	Recorder record.EventRecorder
}

func (r *BackupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	vmb := &storagev1.VirtualMachineBackup{}
	if err := r.Client.Get(ctx, req.NamespacedName, vmb); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vmb.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, vmb)
	}
	if err := r.ensureFinalizer(ctx, vmb); err != nil {
		return ctrl.Result{}, err
	}
	scope, refusal, err := r.scopeOf(ctx, vmb)
	if err != nil {
		return ctrl.Result{}, err
	}
	if refusal != nil {
		return r.refuse(ctx, vmb, *refusal, 0)
	}
	desired, refusal := desiredFor(*vmb, scope, r.Now())
	if refusal != nil {
		return r.refuse(ctx, vmb, *refusal, 0)
	}
	vm, refusal, err := r.virtualMachine(ctx, vmb)
	if err != nil {
		return ctrl.Result{}, err
	}
	if refusal != nil {
		paused, err := r.pauseSchedule(ctx, Paused(desired))
		if err != nil {
			return ctrl.Result{}, err
		}
		if paused {
			refusal = pausedRefusal(refusal.Message)
		}
		return r.refuse(ctx, vmb, *refusal, requeueInstalling)
	}
	if refusal, err = locationState(ctx, r.Client); err != nil {
		return ctrl.Result{}, err
	}
	if refusal != nil {
		if _, err := r.pauseSchedule(ctx, pausedWhileHeld(*vm, desired)); err != nil {
			return ctrl.Result{}, err
		}
		return r.refuse(ctx, vmb, *refusal, requeueInstalling)
	}
	if err := r.markBackupTargets(ctx, vm); err != nil {
		return ctrl.Result{}, err
	}
	snapshot, err := SnapshotOf(*vm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(vm.Spec.Shares) > 0 {
		desired = WithoutClaimCheck(desired)
	}
	volumeTypes, err := r.volumeTypesOf(ctx, scope, vm)
	if err != nil {
		return ctrl.Result{}, err
	}
	if len(volumeTypes) > 0 {
		desired = withAnnotation(desired, VolumeTypesAnnotation, strings.Join(volumeTypes, ","))
	}
	problem := SnapshotProblem(len(snapshot))
	if problem == nil {
		desired = WithSnapshot(desired, snapshot)
	}
	return r.drive(ctx, vmb, scope, pausedWhileHeld(*vm, desired), holdCause(*vm), problem)
}

func pausedRefusal(cause string) *refusal {
	return &refusal{Reason: ReasonPaused, Message: "the schedule is paused because " + cause}
}

func holdCause(vm computev1.VirtualMachine) string {
	holder, held := commonv1.RestoreHolder(&vm)
	switch {
	case !held:
		return ""
	case holder == "":
		return "a restore holds the virtual machine"
	default:
		return "the restore " + holder + " holds the virtual machine"
	}
}

func whilePaused(condition metav1.Condition, cause string) metav1.Condition {
	if cause == "" || condition.Reason != ReasonScheduled {
		return condition
	}
	return notReady(ReasonPaused, "the schedule is paused because "+cause)
}

func pausedWhileHeld(vm computev1.VirtualMachine, desired *unstructured.Unstructured) *unstructured.Unstructured {
	if _, held := commonv1.RestoreHolder(&vm); !held {
		return desired
	}
	return Paused(desired)
}

type refusal struct {
	Reason  string
	Message string
}

func refusalOf(err error) refusal {
	reasons := []struct {
		target error
		reason string
	}{
		{ErrTargetNotFound, ReasonTargetNotFound},
		{ErrKeepInvalid, ReasonKeepInvalid},
		{ErrScheduleTooFrequent, ReasonScheduleTooFrequent},
		{ErrScheduleInvalid, ReasonScheduleInvalid},
	}
	for _, candidate := range reasons {
		if errors.Is(err, candidate.target) {
			return refusal{Reason: candidate.reason, Message: err.Error()}
		}
	}
	return refusal{Reason: ReasonScheduleInvalid, Message: err.Error()}
}

func desiredFor(vmb storagev1.VirtualMachineBackup, scope Scope, now time.Time) (*unstructured.Unstructured, *refusal) {
	build := func() (*unstructured.Unstructured, error) { return OneShotFor(vmb, scope) }
	if vmb.Spec.Schedule != "" {
		build = func() (*unstructured.Unstructured, error) { return ScheduleFor(vmb, scope, now) }
	}
	desired, err := build()
	if err != nil {
		why := refusalOf(err)
		return nil, &why
	}
	return desired, nil
}

func (r *BackupReconciler) ensureFinalizer(ctx context.Context, vmb *storagev1.VirtualMachineBackup) error {
	if controllerutil.ContainsFinalizer(vmb, BackupFinalizer) {
		return nil
	}
	before := vmb.DeepCopy()
	controllerutil.AddFinalizer(vmb, BackupFinalizer)
	return r.Client.Patch(ctx, vmb, client.MergeFrom(before), client.FieldOwner(storagev1.BackupFieldManager))
}

func (r *BackupReconciler) scopeOf(ctx context.Context, vmb *storagev1.VirtualMachineBackup) (Scope, *refusal, error) {
	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: vmb.Namespace}, ns); err != nil {
		return Scope{}, nil, err
	}
	scope, ok := ScopeOf(*ns)
	if !ok {
		return Scope{}, &refusal{Reason: ReasonNamespaceNotProject, Message: "namespace " + vmb.Namespace + " is not a project namespace"}, nil
	}
	return scope, nil, nil
}

func locationState(ctx context.Context, c client.Reader) (*refusal, error) {
	location := &unstructured.Unstructured{}
	location.SetGroupVersionKind(locationGVK)
	err := c.Get(ctx, types.NamespacedName{Namespace: VeleroNamespace, Name: LocationName}, location)
	switch {
	case meta.IsNoMatchError(err):
		return &refusal{Reason: ReasonVeleroNotInstalled, Message: "Velero is not installed"}, nil
	case apierrors.IsNotFound(err):
		return &refusal{Reason: ReasonTargetNotConfigured, Message: "backup.target is not configured"}, nil
	case err != nil:
		return nil, err
	}
	if phase, _, _ := unstructured.NestedString(location.Object, "status", "phase"); phase != "Available" {
		return &refusal{Reason: ReasonTargetUnavailable, Message: "the backup location is not available"}, nil
	}
	return nil, nil
}

func (r *BackupReconciler) virtualMachine(ctx context.Context, vmb *storagev1.VirtualMachineBackup) (*computev1.VirtualMachine, *refusal, error) {
	vm := &computev1.VirtualMachine{}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: vmb.Namespace, Name: vmb.Spec.VMRef}, vm)
	if apierrors.IsNotFound(err) {
		return nil, &refusal{Reason: ReasonVirtualMachineNotFound, Message: "virtual machine " + vmb.Spec.VMRef + " does not exist"}, nil
	}
	return vm, nil, err
}

func (r *BackupReconciler) pauseSchedule(ctx context.Context, paused *unstructured.Unstructured) (bool, error) {
	if !IsPaused(paused) {
		return false, nil
	}
	live := veleroStub("Schedule", paused.GetName())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(live), live)
	if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if IsPaused(live) {
		return true, nil
	}
	return true, ssa.Apply(ctx, r.Client, paused, storagev1.BackupFieldManager)
}

func (r *BackupReconciler) markBackupTargets(ctx context.Context, vm *computev1.VirtualMachine) error {
	if err := r.labelBackupVM(ctx, vm, vm.Name); err != nil {
		return err
	}
	if err := r.keepOutOfVelero(ctx, vm); err != nil {
		return err
	}
	for _, ref := range computev1.VolumeRefs(*vm) {
		volume := &storagev1.Volume{}
		err := r.Client.Get(ctx, types.NamespacedName{Namespace: vm.Namespace, Name: ref}, volume)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		if err := r.labelBackupVM(ctx, volume, vm.Name); err != nil {
			return err
		}
	}
	return r.unlabelDetachedVolumes(ctx, vm)
}

// volumeTypesOf lists the volume types of the disks of the VM. The classes of
// their claims go with a type, so a restore needs to know them.
func (r *BackupReconciler) volumeTypesOf(ctx context.Context, scope Scope, vm *computev1.VirtualMachine) ([]string, error) {
	var found []string
	for _, selector := range underlyingSelectors(scope, vm) {
		var claims corev1.PersistentVolumeClaimList
		if err := r.Client.List(ctx, &claims, client.InNamespace(vm.Namespace), client.MatchingLabels(selector)); err != nil {
			return nil, err
		}
		for _, claim := range claims.Items {
			if claim.Spec.StorageClassName == nil {
				continue
			}
			if volumeType := storagev1.TypeOfClass(*claim.Spec.StorageClassName); volumeType != "" {
				found = append(found, volumeType)
			}
		}
	}
	slices.Sort(found)
	return slices.Compact(found), nil
}

func (r *BackupReconciler) unlabelDetachedVolumes(ctx context.Context, vm *computev1.VirtualMachine) error {
	var labeled storagev1.VolumeList
	if err := r.Client.List(ctx, &labeled, client.InNamespace(vm.Namespace), client.MatchingLabels{BackupVMLabel: vm.Name}); err != nil {
		return err
	}
	attached := computev1.VolumeRefs(*vm)
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+BackupVMLabel+`":null}}}`))
	for index := range labeled.Items {
		if slices.Contains(attached, labeled.Items[index].Name) {
			continue
		}
		mounted, err := container.MountingInstance(ctx, r.Client, vm.Namespace, labeled.Items[index].Name)
		if err != nil {
			return err
		}
		if mounted == vm.Name {
			continue
		}
		if err := r.Client.Patch(ctx, &labeled.Items[index], patch, client.FieldOwner(storagev1.BackupFieldManager)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func (r *BackupReconciler) keepOutOfVelero(ctx context.Context, vm *computev1.VirtualMachine) error {
	if vm.GetLabels()[ExcludeFromBackup] == "true" {
		return nil
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+ExcludeFromBackup+`":"true"}}}`))
	return r.Client.Patch(ctx, vm, patch, client.FieldOwner(storagev1.BackupFieldManager))
}

func (r *BackupReconciler) labelBackupVM(ctx context.Context, obj client.Object, vm string) error {
	if obj.GetLabels()[BackupVMLabel] == vm {
		return nil
	}
	patch := client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"labels":{"`+BackupVMLabel+`":"`+vm+`"}}}`))
	return r.Client.Patch(ctx, obj, patch, client.FieldOwner(storagev1.BackupFieldManager))
}

func (r *BackupReconciler) drive(ctx context.Context, vmb *storagev1.VirtualMachineBackup, scope Scope, desired *unstructured.Unstructured, heldBy string, copyProblem *metav1.Condition) (ctrl.Result, error) {
	labels := commonv1.TenantLabels("VirtualMachineBackup", vmb.Name, scope.Tenant, scope.Project)
	backups, err := r.ensureVelero(ctx, vmb, desired, labels, heldBy)
	if err != nil {
		return r.veleroFailure(ctx, vmb, err)
	}
	infos, err := r.infosOf(ctx, backups)
	if err != nil {
		return ctrl.Result{}, err
	}
	if desired.GetKind() == "Schedule" && !IsPaused(desired) {
		infos, err = r.prune(ctx, vmb, scope, infos)
		if err != nil {
			return r.veleroFailure(ctx, vmb, err)
		}
	}
	summary := Summarize(infos)
	phase := summary.Phase
	if len(infos) == 0 && !isFresh(vmb) {
		phase = vmb.Status.Phase
	}
	condition := oneShotReady(phase, newestRaw(infos))
	if heldBy != "" && len(infos) == 0 && isFresh(vmb) {
		condition = notReady(ReasonPaused, "the backup waits because "+heldBy)
	}
	if desired.GetKind() == "Schedule" {
		condition, err = r.scheduleCondition(ctx, desired, phase, newestRaw(infos))
		if err != nil {
			return ctrl.Result{}, err
		}
		condition = whilePaused(condition, heldBy)
	}
	r.writeStatus(ctx, vmb, observedStatus(*vmb, summary, phase, condition, copyProblem))
	return ctrl.Result{RequeueAfter: requeueFor(phase)}, nil
}

func isFresh(vmb *storagev1.VirtualMachineBackup) bool {
	return vmb.Status.Phase == "" || vmb.Status.Phase == storagev1.BackupPhasePending
}

func (r *BackupReconciler) ensureVelero(ctx context.Context, vmb *storagev1.VirtualMachineBackup, desired *unstructured.Unstructured, labels map[string]string, heldBy string) ([]unstructured.Unstructured, error) {
	if desired.GetKind() == "Schedule" {
		applied, err := r.skippingWhenResumed(ctx, desired)
		if err != nil {
			return nil, err
		}
		if err := ssa.Apply(ctx, r.Client, applied, storagev1.BackupFieldManager); err != nil {
			return nil, err
		}
		return r.ownedVelero(ctx, vmb, labels)
	}
	backups, err := r.ownedVelero(ctx, vmb, labels)
	if err != nil || len(backups) > 0 || !isFresh(vmb) || heldBy != "" {
		return backups, err
	}
	if err := client.IgnoreAlreadyExists(r.Client.Create(ctx, desired, client.FieldOwner(storagev1.BackupFieldManager))); err != nil {
		return nil, err
	}
	return r.ownedVelero(ctx, vmb, labels)
}

// ownedVelero lists the Velero Backups of the VirtualMachineBackup: those
// with its labels, less those of a former object of the same name.
func (r *BackupReconciler) ownedVelero(ctx context.Context, vmb *storagev1.VirtualMachineBackup, labels map[string]string) ([]unstructured.Unstructured, error) {
	backups, err := r.listVelero(ctx, backupListGVK, labels)
	if err != nil {
		return nil, err
	}
	return ownedBackups(*vmb, backups), nil
}

func (r *BackupReconciler) skippingWhenResumed(ctx context.Context, desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if IsPaused(desired) {
		return desired, nil
	}
	live := veleroStub("Schedule", desired.GetName())
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(live), live)
	if apierrors.IsNotFound(err) {
		return desired, nil
	}
	if err != nil {
		return nil, err
	}
	if IsPaused(live) || skipsOverdue(live) {
		return SkippingOverdue(desired), nil
	}
	return desired, nil
}

func (r *BackupReconciler) veleroFailure(ctx context.Context, vmb *storagev1.VirtualMachineBackup, err error) (ctrl.Result, error) {
	if meta.IsNoMatchError(err) {
		return r.refuse(ctx, vmb, refusal{Reason: ReasonVeleroNotInstalled, Message: "Velero is not installed"}, requeueInstalling)
	}
	return ctrl.Result{}, err
}

func (r *BackupReconciler) listVelero(ctx context.Context, gvk schema.GroupVersionKind, labels map[string]string) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk)
	if err := r.Client.List(ctx, list, client.InNamespace(VeleroNamespace), client.MatchingLabels(labels)); err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (r *BackupReconciler) infosOf(ctx context.Context, backups []unstructured.Unstructured) ([]BackupInfo, error) {
	infos := make([]BackupInfo, 0, len(backups))
	for i := range backups {
		size, err := r.uploadedBytes(ctx, backups[i].GetName())
		if err != nil {
			return nil, err
		}
		infos = append(infos, InfoOf(&backups[i], size))
	}
	return infos, nil
}

func (r *BackupReconciler) uploadedBytes(ctx context.Context, backupName string) (int64, error) {
	uploads, err := r.listVelero(ctx, dataUploadListGVK, map[string]string{"velero.io/backup-name": backupName})
	if meta.IsNoMatchError(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var total int64
	for _, upload := range uploads {
		total += totalBytesOf(upload)
	}
	return total, nil
}

func totalBytesOf(upload unstructured.Unstructured) int64 {
	value, found, _ := unstructured.NestedFieldNoCopy(upload.Object, "status", "progress", "totalBytes")
	if !found {
		return 0
	}
	switch n := value.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	default:
		return 0
	}
}

func newestRaw(infos []BackupInfo) string {
	if len(infos) == 0 {
		return ""
	}
	newest := infos[0]
	for _, info := range infos {
		if compareNewestFirst(info, newest) < 0 {
			newest = info
		}
	}
	return newest.Phase
}

func requeueFor(phase string) time.Duration {
	if phase == storagev1.BackupPhaseInProgress || phase == storagev1.BackupPhasePending {
		return requeueBusy
	}
	return requeueIdle
}

func (r *BackupReconciler) scheduleCondition(ctx context.Context, desired *unstructured.Unstructured, phase, rawPhase string) (metav1.Condition, error) {
	live := veleroStub("Schedule", desired.GetName())
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(live), live); err != nil {
		return metav1.Condition{}, err
	}
	if schedulePhase, _, _ := unstructured.NestedString(live.Object, "status", "phase"); schedulePhase == "FailedValidation" {
		problems, _, _ := unstructured.NestedStringSlice(live.Object, "status", "validationErrors")
		return notReady(ReasonScheduleInvalid, "Velero rejected the schedule: "+strings.Join(problems, "; ")), nil
	}
	return scheduledReady(phase, rawPhase), nil
}

func notReady(reason, message string) metav1.Condition {
	return metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message}
}

func ready(reason, message string) metav1.Condition {
	return metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionTrue, Reason: reason, Message: message}
}

func runningCondition(phase, rawPhase string) (metav1.Condition, bool) {
	switch phase {
	case storagev1.BackupPhaseFailed:
		return notReady(ReasonBackupFailed, "Velero backup ended in phase "+rawPhase), true
	case storagev1.BackupPhaseInProgress:
		return notReady(ReasonInProgress, "a backup is running"), true
	default:
		return metav1.Condition{}, false
	}
}

func scheduledReady(phase, rawPhase string) metav1.Condition {
	if condition, running := runningCondition(phase, rawPhase); running {
		return condition
	}
	return ready(ReasonScheduled, "the schedule is applied")
}

func oneShotReady(phase, rawPhase string) metav1.Condition {
	if condition, running := runningCondition(phase, rawPhase); running {
		return condition
	}
	if phase == storagev1.BackupPhaseCompleted {
		return ready(ReasonCompleted, "the backup is complete")
	}
	return notReady(ReasonInProgress, "the backup is starting")
}

func recordsOf(infos []BackupInfo) []storagev1.VMBackupRecord {
	records := make([]storagev1.VMBackupRecord, 0, len(infos))
	for _, info := range infos {
		records = append(records, storagev1.VMBackupRecord{ID: info.ID, Time: metav1.NewTime(info.Time), SizeBytes: info.Bytes})
	}
	return records
}

func observedStatus(vmb storagev1.VirtualMachineBackup, summary Summary, phase string, condition metav1.Condition, copyProblem *metav1.Condition) storagev1.VirtualMachineBackupStatus {
	status := *vmb.Status.DeepCopy()
	status.ObservedGeneration = vmb.Generation
	status.Phase = phase
	status.Backups = recordsOf(summary.Completed)
	status.LastBackup = nil
	if !summary.Last.IsZero() {
		last := metav1.NewTime(summary.Last)
		status.LastBackup = &last
	}
	commonv1.SetCondition(&status.Conditions, condition)
	if copyProblem != nil {
		commonv1.SetCondition(&status.Conditions, *copyProblem)
	} else {
		meta.RemoveStatusCondition(&status.Conditions, ConditionSpecCopied)
	}
	return status
}

func refusedStatus(vmb storagev1.VirtualMachineBackup, why refusal) storagev1.VirtualMachineBackupStatus {
	status := *vmb.Status.DeepCopy()
	status.ObservedGeneration = vmb.Generation
	commonv1.SetCondition(&status.Conditions, metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: why.Reason, Message: why.Message})
	return status
}

func (r *BackupReconciler) refuse(ctx context.Context, vmb *storagev1.VirtualMachineBackup, why refusal, requeue time.Duration) (ctrl.Result, error) {
	r.writeStatus(ctx, vmb, refusedStatus(*vmb, why))
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func (r *BackupReconciler) writeStatus(ctx context.Context, vmb *storagev1.VirtualMachineBackup, desired storagev1.VirtualMachineBackupStatus) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1.VirtualMachineBackup{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(vmb), current); err != nil {
			return err
		}
		current.Status = desired
		return r.Client.Status().Update(ctx, current, client.FieldOwner(storagev1.BackupFieldManager))
	})
	if err != nil {
		logf.FromContext(ctx).Error(err, "write backup status")
	}
}

func (r *BackupReconciler) prune(ctx context.Context, vmb *storagev1.VirtualMachineBackup, scope Scope, infos []BackupInfo) ([]BackupInfo, error) {
	deleting, err := r.pendingDeletions(ctx, scope)
	if err != nil {
		return nil, err
	}
	live := withoutIDs(infos, deleting)
	restores := &storagev1.VirtualMachineRestoreList{}
	if err := r.Client.List(ctx, restores, client.InNamespace(vmb.Namespace)); err != nil {
		return nil, err
	}
	doomed := Unpinned(Prune(live, KeepOf(*vmb)), restores.Items)
	for _, id := range doomed {
		if err := r.requestDeletion(ctx, scope, id); err != nil {
			return nil, err
		}
	}
	return withoutIDs(live, doomed), nil
}

func (r *BackupReconciler) pendingDeletions(ctx context.Context, scope Scope) ([]string, error) {
	labels := map[string]string{commonv1.LabelKind: "DeleteBackupRequest", commonv1.LabelTenant: scope.Tenant, commonv1.LabelProject: scope.Project}
	requests, err := r.listVelero(ctx, deleteRequestListGVK, labels)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(requests))
	failed := deletionFailures{}
	for i := range requests {
		name, _, _ := unstructured.NestedString(requests[i].Object, "spec", "backupName")
		if !deletionFailed(requests[i]) {
			names = append(names, name)
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &requests[i])); err != nil {
			return nil, err
		}
		problems, _, _ := unstructured.NestedStringSlice(requests[i].Object, "status", "errors")
		failed.Names = append(failed.Names, name)
		failed.Problems = append(failed.Problems, problems...)
	}
	if len(failed.Names) > 0 {
		return nil, failed
	}
	return names, nil
}

// deletionFailures are DeleteBackupRequests that Velero processed with
// errors. They are removed, so the next pass asks again.
type deletionFailures struct {
	Names    []string
	Problems []string
}

func (f deletionFailures) Error() string {
	message := fmt.Sprintf("deletion of backups %s failed in Velero; the requests are removed and retried", strings.Join(f.Names, ", "))
	if len(f.Problems) > 0 {
		message += ": " + strings.Join(slices.Compact(slices.Sorted(slices.Values(f.Problems))), "; ")
	}
	return message
}

func deletionFailed(request unstructured.Unstructured) bool {
	phase, _, _ := unstructured.NestedString(request.Object, "status", "phase")
	problems, _, _ := unstructured.NestedSlice(request.Object, "status", "errors")
	return phase == "Processed" && len(problems) > 0
}

func (r *BackupReconciler) requestDeletion(ctx context.Context, scope Scope, backupName string) error {
	return client.IgnoreAlreadyExists(r.Client.Create(ctx, DeleteBackupRequest(scope, backupName), client.FieldOwner(storagev1.BackupFieldManager)))
}

func withoutIDs(infos []BackupInfo, ids []string) []BackupInfo {
	kept := make([]BackupInfo, 0, len(infos))
	for _, info := range infos {
		if !slices.Contains(ids, info.ID) {
			kept = append(kept, info)
		}
	}
	return kept
}

func (r *BackupReconciler) finalize(ctx context.Context, vmb *storagev1.VirtualMachineBackup) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(vmb, BackupFinalizer) {
		return ctrl.Result{}, nil
	}
	remaining, err := r.removeVeleroObjects(ctx, vmb)
	if meta.IsNoMatchError(err) {
		return ctrl.Result{}, r.releaseFinalizer(ctx, vmb)
	}
	// A failed Velero deletion is asked again on the next pass, but it
	// must not hold the backup past the deletion timeout.
	var failed deletionFailures
	if errors.As(err, &failed) {
		r.Recorder.Event(vmb, corev1.EventTypeWarning, ReasonDeletionFailed, failed.Error())
		err = nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if remaining == 0 {
		return ctrl.Result{}, r.releaseFinalizer(ctx, vmb)
	}
	if r.Now().Sub(vmb.DeletionTimestamp.Time) > deletionTimeout {
		r.Recorder.Eventf(vmb, corev1.EventTypeWarning, ReasonLeftBehind, "%d Velero backups remain after the deletion timeout", remaining)
		return ctrl.Result{}, r.releaseFinalizer(ctx, vmb)
	}
	r.writeStatus(ctx, vmb, refusedStatus(*vmb, refusal{Reason: ReasonDeleting, Message: "the Velero backups are being deleted"}))
	return ctrl.Result{RequeueAfter: requeueDeleting}, nil
}

// removeVeleroObjects deletes the Schedule and asks Velero to delete the
// backups of the VirtualMachineBackup. It returns how many backups are left.
// A deletionFailures error comes with that count.
func (r *BackupReconciler) removeVeleroObjects(ctx context.Context, vmb *storagev1.VirtualMachineBackup) (int, error) {
	scope, refused, err := r.scopeOf(ctx, vmb)
	if err != nil || refused != nil {
		return 0, err
	}
	schedule := veleroStub("Schedule", VeleroName("vmb", scope.Namespace, vmb.Name))
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, schedule)); err != nil {
		return 0, err
	}
	backups, err := r.ownedVelero(ctx, vmb, commonv1.TenantLabels("VirtualMachineBackup", vmb.Name, scope.Tenant, scope.Project))
	if err != nil {
		return 0, err
	}
	backups, err = r.forgetWithoutLocation(ctx, vmb, scope, backups)
	if err != nil {
		return 0, err
	}
	_, failed := r.pendingDeletions(ctx, scope)
	if failed != nil && !errors.As(failed, new(deletionFailures)) {
		return 0, failed
	}
	for _, backup := range backups {
		if err := r.requestDeletion(ctx, scope, backup.GetName()); err != nil {
			return 0, err
		}
	}
	return len(backups), failed
}

// forgetWithoutLocation returns the Velero backups whose
// BackupStorageLocation exists. Velero deletes a backup through its
// location: without it every DeleteBackupRequest fails ("backup storage
// location default not found"), and the VirtualMachineBackup, its project
// and namespace stayed Terminating (S1-A O-backup). The backups without a
// location are not asked for again: their requests are removed and the
// VirtualMachineBackup lets them go with an event. The operator may not
// delete Velero backups itself (narrow rules), so their objects stay in the
// velero namespace; if the same location comes back, Velero deletes them,
// with their data, when they expire.
func (r *BackupReconciler) forgetWithoutLocation(ctx context.Context, vmb *storagev1.VirtualMachineBackup, scope Scope, backups []unstructured.Unstructured) ([]unstructured.Unstructured, error) {
	present := map[string]bool{}
	var kept []unstructured.Unstructured
	var forgotten []string
	for i := range backups {
		location, _, _ := unstructured.NestedString(backups[i].Object, "spec", "storageLocation")
		location = cmpOr(location, LocationName)
		exists, known := present[location]
		if !known {
			err := r.Client.Get(ctx, types.NamespacedName{Namespace: VeleroNamespace, Name: location}, veleroStub("BackupStorageLocation", location))
			if err != nil && !apierrors.IsNotFound(err) {
				return nil, err
			}
			exists = err == nil
			present[location] = exists
		}
		if exists {
			kept = append(kept, backups[i])
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, DeleteBackupRequest(scope, backups[i].GetName()))); err != nil {
			return nil, err
		}
		forgotten = append(forgotten, backups[i].GetName())
	}
	if len(forgotten) > 0 {
		r.Recorder.Eventf(vmb, corev1.EventTypeWarning, ReasonTargetGone,
			"the backup target no longer exists (no Velero BackupStorageLocation), so Velero cannot delete the backups %s: they are left in the velero namespace and in the old bucket", strings.Join(forgotten, ", "))
	}
	return kept, nil
}

func (r *BackupReconciler) releaseFinalizer(ctx context.Context, vmb *storagev1.VirtualMachineBackup) error {
	before := vmb.DeepCopy()
	controllerutil.RemoveFinalizer(vmb, BackupFinalizer)
	return client.IgnoreNotFound(r.Client.Patch(ctx, vmb, client.MergeFrom(before), client.FieldOwner(storagev1.BackupFieldManager)))
}

func (r *BackupReconciler) backupsOfVM(ctx context.Context, vm client.Object) []reconcile.Request {
	backups := &storagev1.VirtualMachineBackupList{}
	if err := r.Client.List(ctx, backups, client.InNamespace(vm.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "list the backups of a virtual machine")
		return nil
	}
	var requests []reconcile.Request
	for i := range backups.Items {
		if backups.Items[i].Spec.VMRef == vm.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&backups.Items[i])})
		}
	}
	return requests
}

func (r *BackupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	vmChanged := predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		Named("backup-vmb").
		For(&storagev1.VirtualMachineBackup{}).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(r.backupsOfVM), builder.WithPredicates(vmChanged)).
		Complete(r)
}
