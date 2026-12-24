package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

const (
	RestoreReasonBackupNotFound         = "BackupNotFound"
	RestoreReasonRenameNotSupported     = "RenameNotSupported"
	RestoreReasonTargetExists           = "TargetExists"
	RestoreReasonTargetBusy             = "TargetBusy"
	RestoreReasonVirtualMachineNotFound = "VirtualMachineNotFound"
	RestoreReasonSpecMissing            = "VirtualMachineSpecMissing"
	RestoreReasonSpecInvalid            = "VirtualMachineSpecInvalid"
	RestoreReasonVolumeTypeMissing      = "VolumeTypeMissing"
	RestoreReasonQuotaExceeded          = "QuotaExceeded"
	RestoreReasonPreparing              = "Preparing"
	RestoreReasonRestoring              = "Restoring"
	RestoreReasonVeleroNotInstalled     = "VeleroNotInstalled"
	RestoreReasonFailed                 = "Failed"
	RestoreReasonDeleting               = "Deleting"
	RestoreReasonCompleted              = "Completed"

	requeuePreparing  = 10 * time.Second
	maxListedBlockers = 5
)

var (
	kubevirtVMListGVK = schema.GroupVersionKind{Group: "kubevirt.io", Version: "v1", Kind: "VirtualMachineList"}
	dataVolumeListGVK = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolumeList"}
	pvcListGVK        = schema.GroupVersionKind{Version: "v1", Kind: "PersistentVolumeClaimList"}
	underlyingLists   = []schema.GroupVersionKind{kubevirtVMListGVK, dataVolumeListGVK, pvcListGVK}
)

type RestoreReconciler struct {
	Client    client.Client
	APIReader client.Reader
	Now       func() time.Time
}

type stop struct {
	Phase    string
	Reason   string
	Message  string
	Ready    metav1.ConditionStatus
	Requeue  time.Duration
	BackupID string
}

func (r *RestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	vmr := &storagev1.VirtualMachineRestore{}
	if err := r.Client.Get(ctx, req.NamespacedName, vmr); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !vmr.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, vmr)
	}
	if vmr.Status.Phase == storagev1.RestorePhaseCompleted || vmr.Status.Phase == storagev1.RestorePhaseFailed {
		return ctrl.Result{}, nil
	}
	if err := r.ensureFinalizer(ctx, vmr); err != nil {
		return ctrl.Result{}, err
	}
	next, err := r.advance(ctx, vmr)
	if err != nil {
		return ctrl.Result{}, err
	}
	return r.conclude(ctx, vmr, next)
}

func (r *RestoreReconciler) conclude(ctx context.Context, vmr *storagev1.VirtualMachineRestore, next stop) (ctrl.Result, error) {
	releases := next.Phase == storagev1.RestorePhaseFailed || next.Phase == storagev1.RestorePhaseCompleted ||
		(next.Phase == storagev1.RestorePhasePending && vmr.Status.Phase == storagev1.RestorePhaseInProgress && vmr.Spec.Replace)
	if releases {
		if err := r.releaseHold(ctx, vmr); err != nil {
			return ctrl.Result{}, err
		}
	}
	r.writeStatus(ctx, vmr, next)
	return ctrl.Result{RequeueAfter: next.Requeue}, nil
}

func halt(phase, reason, message string, requeue time.Duration) stop {
	return stop{Phase: phase, Reason: reason, Message: message, Ready: metav1.ConditionFalse, Requeue: requeue}
}

func (r *RestoreReconciler) advance(ctx context.Context, vmr *storagev1.VirtualMachineRestore) (stop, error) {
	scope, next, err := r.scopeOf(ctx, vmr)
	if err != nil || next != nil {
		return orZero(next), err
	}
	restore, err := r.getRestore(ctx, scope, vmr.Name)
	if meta.IsNoMatchError(err) {
		return halt(storagev1.RestorePhasePending, RestoreReasonVeleroNotInstalled, "Velero is not installed", requeueInstalling), nil
	}
	if err != nil {
		return stop{}, err
	}
	if restore != nil {
		backupName, _, _ := unstructured.NestedString(restore.Object, "spec", "backupName")
		return withBackupID(outcomeOf(restore), backupName), nil
	}
	vmb, next, err := r.backupOf(ctx, vmr)
	if err != nil || next != nil {
		return orZero(next), err
	}
	backupID, found := resolveBackupID(*vmb, requestedBackupID(*vmr))
	if !found {
		return sourceGone(*vmr, "backup ID is not in the backup list"), nil
	}
	vm := vmb.Spec.VMRef
	if !vmr.Spec.Replace && vmr.Spec.TargetName != vm {
		return halt(storagev1.RestorePhaseFailed, RestoreReasonRenameNotSupported, "restore to a different VM name is not supported; use the name "+vm, 0), nil
	}
	started, err := r.start(ctx, vmr, scope, vm, backupID)
	return withBackupID(started, backupID), err
}

func requestedBackupID(vmr storagev1.VirtualMachineRestore) string {
	if vmr.Spec.BackupID != "" {
		return vmr.Spec.BackupID
	}
	return vmr.Status.BackupID
}

func withBackupID(next stop, backupID string) stop {
	next.BackupID = backupID
	return next
}

func orZero(next *stop) stop {
	if next == nil {
		return stop{}
	}
	return *next
}

func (r *RestoreReconciler) scopeOf(ctx context.Context, vmr *storagev1.VirtualMachineRestore) (Scope, *stop, error) {
	ns := &corev1.Namespace{}
	if err := r.Client.Get(ctx, types.NamespacedName{Name: vmr.Namespace}, ns); err != nil {
		return Scope{}, nil, err
	}
	scope, ok := ScopeOf(*ns)
	if !ok {
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonFailed, "namespace "+vmr.Namespace+" is not a project namespace", 0)
		return Scope{}, &next, nil
	}
	return scope, nil, nil
}

func (r *RestoreReconciler) backupOf(ctx context.Context, vmr *storagev1.VirtualMachineRestore) (*storagev1.VirtualMachineBackup, *stop, error) {
	vmb := &storagev1.VirtualMachineBackup{}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: vmr.Namespace, Name: vmr.Spec.BackupRef}, vmb)
	if apierrors.IsNotFound(err) {
		next := sourceGone(*vmr, "backup "+vmr.Spec.BackupRef+" does not exist in this project")
		return nil, &next, nil
	}
	return vmb, nil, err
}

func sourceGone(vmr storagev1.VirtualMachineRestore, message string) stop {
	if !vmr.Spec.Replace && vmr.Status.Phase == storagev1.RestorePhaseInProgress {
		return halt(storagev1.RestorePhaseFailed, RestoreReasonBackupNotFound, message, 0)
	}
	return halt(storagev1.RestorePhasePending, RestoreReasonBackupNotFound, message, requeueInstalling)
}

func resolveBackupID(vmb storagev1.VirtualMachineBackup, requested string) (string, bool) {
	for i, record := range vmb.Status.Backups {
		if requested == "" && i == 0 || record.ID == requested {
			return record.ID, true
		}
	}
	return "", false
}

func (r *RestoreReconciler) getRestore(ctx context.Context, scope Scope, vmr string) (*unstructured.Unstructured, error) {
	restore := veleroStub("Restore", VeleroName("vmr", scope.Namespace, vmr))
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(restore), restore)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return restore, err
}

func (r *RestoreReconciler) start(ctx context.Context, vmr *storagev1.VirtualMachineRestore, scope Scope, vm, backupID string) (stop, error) {
	bedrockVM := &computev1.VirtualMachine{}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: scope.Namespace, Name: vm}, bedrockVM)
	if apierrors.IsNotFound(err) {
		bedrockVM = nil
	} else if err != nil {
		return stop{}, err
	}
	takeover, err := r.staleHoldNote(ctx, vmr, bedrockVM)
	if err != nil {
		return stop{}, err
	}
	if halted := refuseTarget(*vmr, vm, targetToCheck(bedrockVM, takeover)); halted != nil {
		return *halted, nil
	}
	backup, halted, err := r.preconditions(ctx, backupID)
	if err != nil || halted != nil {
		return orZero(halted), err
	}
	// A replace removes the disks of the VM, so this comes first.
	if halted, err := r.missingType(ctx, backup); err != nil || halted != nil {
		return orZero(halted), err
	}
	restored, halted := vmFromBackup(backup, scope.Namespace, vm)
	if halted != nil {
		return *halted, nil
	}
	if vmr.Spec.Replace {
		// Once disks are removed, the restore goes on: stopping would leave the VM without them.
		if vmr.Status.Phase != storagev1.RestorePhaseInProgress {
			if halted, err := r.noRoomToReplace(ctx, scope, bedrockVM); err != nil || halted != nil {
				return orZero(halted), err
			}
		}
		gone, err := r.prepare(ctx, vmr, scope, bedrockVM)
		if err != nil || !gone {
			return halt(storagev1.RestorePhaseInProgress, RestoreReasonPreparing, takeover+"the VM objects are being removed", requeuePreparing), err
		}
		launched, err := r.launch(ctx, vmr, scope, backupID)
		launched.Message = takeover + launched.Message
		return launched, err
	}
	if halted, err := r.recreate(ctx, vmr, scope, vm, restored, bedrockVM); err != nil || halted != nil {
		return orZero(halted), err
	}
	return r.launch(ctx, vmr, scope, backupID)
}

func (r *RestoreReconciler) staleHoldNote(ctx context.Context, vmr *storagev1.VirtualMachineRestore, existing *computev1.VirtualMachine) (string, error) {
	if !vmr.Spec.Replace || existing == nil {
		return "", nil
	}
	holder, held := commonv1.RestoreHolder(existing)
	if !held || holder == vmr.Name {
		return "", nil
	}
	if holder == "" {
		return "took over an empty restore hold; ", nil
	}
	err := r.Client.Get(ctx, types.NamespacedName{Namespace: vmr.Namespace, Name: holder}, &storagev1.VirtualMachineRestore{})
	if err == nil {
		return "", nil
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	return "took over the hold of the restore " + holder + ", which does not exist; ", nil
}

func targetToCheck(existing *computev1.VirtualMachine, takeover string) *computev1.VirtualMachine {
	if existing == nil || takeover == "" {
		return existing
	}
	cleared := existing.DeepCopy()
	delete(cleared.Annotations, HoldAnnotation)
	return cleared
}

func refuseTarget(vmr storagev1.VirtualMachineRestore, vm string, existing *computev1.VirtualMachine) *stop {
	if existing == nil {
		return refuseMissingTarget(vmr, vm)
	}
	holder, held := commonv1.RestoreHolder(existing)
	switch {
	case vmr.Spec.Replace && held && holder != vmr.Name:
		next := halt(storagev1.RestorePhasePending, RestoreReasonTargetBusy, "virtual machine "+vm+" is held by the restore "+holder, requeueInstalling)
		return &next
	case !vmr.Spec.Replace && (!held || holder != vmr.Name):
		next := targetExists(vm)
		return &next
	}
	return nil
}

func refuseMissingTarget(vmr storagev1.VirtualMachineRestore, vm string) *stop {
	if !vmr.Spec.Replace {
		return nil
	}
	next := halt(storagev1.RestorePhasePending, RestoreReasonVirtualMachineNotFound, "virtual machine "+vm+" does not exist; restore it by name instead", requeueInstalling)
	return &next
}

func targetExists(vm string) stop {
	return halt(storagev1.RestorePhasePending, RestoreReasonTargetExists, "virtual machine "+vm+" exists; use replace to overwrite it", requeueInstalling)
}

func (r *RestoreReconciler) preconditions(ctx context.Context, backupID string) (*unstructured.Unstructured, *stop, error) {
	why, err := locationState(ctx, r.Client)
	if err != nil {
		return nil, nil, err
	}
	if why != nil {
		next := halt(storagev1.RestorePhasePending, why.Reason, why.Message, requeueInstalling)
		return nil, &next, nil
	}
	backup := veleroStub("Backup", backupID)
	err = r.Client.Get(ctx, client.ObjectKeyFromObject(backup), backup)
	if apierrors.IsNotFound(err) {
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonBackupNotFound, "Velero backup "+backupID+" does not exist", 0)
		return nil, &next, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if phase, _, _ := unstructured.NestedString(backup.Object, "status", "phase"); phase != phaseCompleted {
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonBackupNotFound, "Velero backup "+backupID+" is in phase "+phase+", not Completed", 0)
		return nil, &next, nil
	}
	return backup, nil, nil
}

// missingType waits while a claim of the backup would name a class that is
// gone: a volume type that no live disk uses can be deleted.
func (r *RestoreReconciler) missingType(ctx context.Context, backup *unstructured.Unstructured) (*stop, error) {
	recorded := backup.GetAnnotations()[VolumeTypesAnnotation]
	if recorded == "" {
		return nil, nil
	}
	for _, name := range strings.Split(recorded, ",") {
		var volumeType storagev1.VolumeType
		err := r.Client.Get(ctx, types.NamespacedName{Name: name}, &volumeType)
		if client.IgnoreNotFound(err) != nil {
			return nil, err
		}
		if err == nil && volumeType.DeletionTimestamp.IsZero() && meta.IsStatusConditionTrue(volumeType.Status.Conditions, commonv1.ConditionReady) {
			continue
		}
		next := halt(storagev1.RestorePhasePending, RestoreReasonVolumeTypeMissing, fmt.Sprintf("a disk of the backup has the volume type %q, which does not exist or is not ready; an administrator creates it again", name), requeueInstalling)
		return &next, nil
	}
	return nil, nil
}

// noRoomToReplace waits while the quota could not take the disks of vm back. A
// replace frees what they use and a disk only grows, so the restore asks for at
// least as much: the quota refuses it when it is over a limit without them.
func (r *RestoreReconciler) noRoomToReplace(ctx context.Context, scope Scope, vm *computev1.VirtualMachine) (*stop, error) {
	freed := map[string]resource.Quantity{}
	for _, selector := range underlyingSelectors(scope, vm) {
		var claims corev1.PersistentVolumeClaimList
		if err := r.reader().List(ctx, &claims, client.InNamespace(scope.Namespace), client.MatchingLabels(selector)); err != nil {
			return nil, err
		}
		for _, claim := range claims.Items {
			volumeType := storagev1.TypeOfClass(ptr.Deref(claim.Spec.StorageClassName, ""))
			size := freed[volumeType]
			size.Add(claim.Spec.Resources.Requests[corev1.ResourceStorage])
			freed[volumeType] = size
		}
	}
	var quotas corev1.ResourceQuotaList
	if err := r.reader().List(ctx, &quotas, client.InNamespace(scope.Namespace)); err != nil {
		return nil, err
	}
	for _, volumeType := range slices.Sorted(maps.Keys(freed)) {
		size := freed[volumeType]
		if refused := storagequota.Room(without(quotas.Items, volumeType, size), volumeType, size); refused != "" {
			next := halt(storagev1.RestorePhasePending, RestoreReasonQuotaExceeded, refused+"; the disks of the VM stay until the quota has room to restore them", requeueInstalling)
			return &next, nil
		}
	}
	return nil, nil
}

// without is quotas as they are when claims of the type and this size are gone.
func without(quotas []corev1.ResourceQuota, volumeType string, size resource.Quantity) []corev1.ResourceQuota {
	out := make([]corev1.ResourceQuota, len(quotas))
	for i := range quotas {
		out[i] = *quotas[i].DeepCopy()
		for _, name := range []corev1.ResourceName{storagequota.Key(volumeType), corev1.ResourceRequestsStorage} {
			if used, found := out[i].Status.Used[name]; found {
				used.Sub(size)
				out[i].Status.Used[name] = used
			}
		}
	}
	return out
}

func vmFromBackup(backup *unstructured.Unstructured, namespace, name string) (*computev1.VirtualMachine, *stop) {
	snapshot := backup.GetAnnotations()[VMSnapshotAnnotation]
	if snapshot == "" {
		return nil, nil
	}
	restored, err := VMFromSnapshot(snapshot, namespace, name)
	if err != nil {
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonSpecInvalid, err.Error(), 0)
		return nil, &next
	}
	return &restored, nil
}

func (r *RestoreReconciler) recreate(ctx context.Context, vmr *storagev1.VirtualMachineRestore, scope Scope, vm string, restored, existing *computev1.VirtualMachine) (*stop, error) {
	if existing == nil {
		if halted, err := r.createHeldVM(ctx, vmr, scope.Namespace, vm, restored); err != nil || halted != nil {
			return halted, err
		}
	}
	target := existing
	if target == nil {
		target = restored
	}
	left, err := r.leftovers(ctx, scope, target)
	if err != nil || len(left) > 0 {
		next := halt(storagev1.RestorePhaseInProgress, RestoreReasonPreparing, "old objects of the VM remain: "+blockerList(left), preparingRequeue(r.Now().Sub(vmr.CreationTimestamp.Time)))
		return &next, err
	}
	return nil, nil
}

func blockerList(names []string) string {
	if len(names) <= maxListedBlockers {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:maxListedBlockers], ", "), len(names)-maxListedBlockers)
}

func preparingRequeue(age time.Duration) time.Duration {
	switch {
	case age < time.Minute:
		return requeuePreparing
	case age < 5*time.Minute:
		return 3 * requeuePreparing
	default:
		return 12 * requeuePreparing
	}
}

func (r *RestoreReconciler) createHeldVM(ctx context.Context, vmr *storagev1.VirtualMachineRestore, namespace, vm string, restored *computev1.VirtualMachine) (*stop, error) {
	if restored == nil {
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonSpecMissing, "the backup has no VM spec because an older release made it; create the VM again and restore with replace", 0)
		return &next, nil
	}
	held := restored.DeepCopy()
	held.Annotations = WithHold(held.Annotations, vmr.Name)
	err := r.Client.Create(ctx, held, client.FieldOwner(storagev1.BackupFieldManager))
	switch {
	case apierrors.IsAlreadyExists(err):
		return r.confirmHeld(ctx, vmr, namespace, vm)
	case apierrors.IsInvalid(err):
		next := halt(storagev1.RestorePhaseFailed, RestoreReasonSpecInvalid, "the cluster refused the VM spec of the backup: "+err.Error(), 0)
		return &next, nil
	}
	return nil, err
}

func (r *RestoreReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *RestoreReconciler) confirmHeld(ctx context.Context, vmr *storagev1.VirtualMachineRestore, namespace, vm string) (*stop, error) {
	fresh := &computev1.VirtualMachine{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: vm}, fresh)
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	}
	if holder, held := commonv1.RestoreHolder(fresh); err == nil && held && holder == vmr.Name {
		return nil, nil
	}
	next := targetExists(vm)
	return &next, nil
}

type oldObject struct {
	Name        string
	Terminating bool
}

func (r *RestoreReconciler) oldObjects(ctx context.Context, namespace string, labels map[string]string) ([]oldObject, error) {
	var found []oldObject
	for _, list := range underlyingLists {
		items, err := r.listUnderlying(ctx, list, namespace, labels)
		if err != nil {
			return nil, err
		}
		for i := range items {
			found = append(found, oldObject{Name: strings.TrimSuffix(list.Kind, "List") + "/" + items[i].GetName(), Terminating: items[i].GetDeletionTimestamp() != nil})
		}
	}
	return found, nil
}

func (r *RestoreReconciler) leftovers(ctx context.Context, scope Scope, vm *computev1.VirtualMachine) ([]string, error) {
	own, err := r.oldObjects(ctx, scope.Namespace, commonv1.TenantLabels("VirtualMachine", vm.Name, scope.Tenant, scope.Project))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, object := range own {
		names = append(names, object.Name)
	}
	for _, ref := range computev1.VolumeRefs(*vm) {
		ending, err := r.oldObjects(ctx, scope.Namespace, commonv1.TenantLabels("Volume", ref, scope.Tenant, scope.Project))
		if err != nil {
			return nil, err
		}
		for _, object := range ending {
			if object.Terminating {
				names = append(names, object.Name)
			}
		}
	}
	return names, nil
}

func (r *RestoreReconciler) launch(ctx context.Context, vmr *storagev1.VirtualMachineRestore, scope Scope, backupID string) (stop, error) {
	for _, obj := range []client.Object{RestoreModifiers(scope, vmr.Name), Restore(scope, vmr.Name, backupID)} {
		if err := ssa.Apply(ctx, r.Client, obj, storagev1.BackupFieldManager); err != nil {
			if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
				return halt(storagev1.RestorePhasePending, RestoreReasonVeleroNotInstalled, "Velero is not installed", requeueInstalling), nil
			}
			return stop{}, err
		}
	}
	return halt(storagev1.RestorePhaseInProgress, RestoreReasonRestoring, "Velero is restoring the VM", requeueBusy), nil
}

func (r *RestoreReconciler) prepare(ctx context.Context, vmr *storagev1.VirtualMachineRestore, scope Scope, vm *computev1.VirtualMachine) (bool, error) {
	if err := r.holdAll(ctx, vmr.Name, vm); err != nil {
		return false, err
	}
	remaining := 0
	for _, selector := range underlyingSelectors(scope, vm) {
		for _, list := range underlyingLists {
			left, err := r.removeAll(ctx, list, scope.Namespace, selector)
			if err != nil {
				return false, err
			}
			remaining += left
		}
	}
	return remaining == 0, nil
}

func underlyingSelectors(scope Scope, vm *computev1.VirtualMachine) []map[string]string {
	selectors := []map[string]string{commonv1.TenantLabels("VirtualMachine", vm.Name, scope.Tenant, scope.Project)}
	for _, ref := range computev1.VolumeRefs(*vm) {
		selectors = append(selectors, commonv1.TenantLabels("Volume", ref, scope.Tenant, scope.Project))
	}
	return selectors
}

func (r *RestoreReconciler) listUnderlying(ctx context.Context, list schema.GroupVersionKind, namespace string, labels map[string]string) ([]unstructured.Unstructured, error) {
	items := &unstructured.UnstructuredList{}
	items.SetGroupVersionKind(list)
	err := r.Client.List(ctx, items, client.InNamespace(namespace), client.MatchingLabels(labels))
	if meta.IsNoMatchError(err) {
		return nil, nil
	}
	return items.Items, err
}

func (r *RestoreReconciler) removeAll(ctx context.Context, list schema.GroupVersionKind, namespace string, labels map[string]string) (int, error) {
	items, err := r.listUnderlying(ctx, list, namespace, labels)
	if err != nil {
		return 0, err
	}
	for i := range items {
		if items[i].GetDeletionTimestamp() != nil {
			continue
		}
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &items[i], client.PropagationPolicy(metav1.DeletePropagationForeground))); err != nil {
			return 0, err
		}
	}
	return len(items), nil
}

func (r *RestoreReconciler) holdAll(ctx context.Context, restore string, vm *computev1.VirtualMachine) error {
	if err := r.patchHold(ctx, vm, WithHold(vm.Annotations, restore)); err != nil {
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
		if err := r.patchHold(ctx, volume, WithHold(volume.Annotations, restore)); err != nil {
			return err
		}
	}
	return nil
}

func (r *RestoreReconciler) patchHold(ctx context.Context, obj client.Object, desired map[string]string) error {
	current := obj.GetAnnotations()
	if desired[HoldAnnotation] == current[HoldAnnotation] {
		return nil
	}
	var value any = desired[HoldAnnotation]
	if _, held := desired[HoldAnnotation]; !held {
		value = nil
	}
	body, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{HoldAnnotation: value}}})
	if err != nil {
		return err
	}
	return r.Client.Patch(ctx, obj, client.RawPatch(types.MergePatchType, body), client.FieldOwner(storagev1.BackupFieldManager))
}

func (r *RestoreReconciler) releaseHold(ctx context.Context, vmr *storagev1.VirtualMachineRestore) error {
	vms := &computev1.VirtualMachineList{}
	if err := r.Client.List(ctx, vms, client.InNamespace(vmr.Namespace)); err != nil {
		return err
	}
	for i := range vms.Items {
		if err := r.patchHold(ctx, &vms.Items[i], WithoutHold(vms.Items[i].Annotations, vmr.Name)); err != nil {
			return err
		}
	}
	volumes := &storagev1.VolumeList{}
	if err := r.Client.List(ctx, volumes, client.InNamespace(vmr.Namespace)); err != nil {
		return err
	}
	for i := range volumes.Items {
		if err := r.patchHold(ctx, &volumes.Items[i], WithoutHold(volumes.Items[i].Annotations, vmr.Name)); err != nil {
			return err
		}
	}
	return nil
}

func outcomeOf(restore *unstructured.Unstructured) stop {
	phase, _, _ := unstructured.NestedString(restore.Object, "status", "phase")
	switch phase {
	case "Completed":
		return stop{Phase: storagev1.RestorePhaseCompleted, Reason: RestoreReasonCompleted, Message: "the restore is complete", Ready: metav1.ConditionTrue}
	case "Failed", "PartiallyFailed", "FailedValidation":
		return halt(storagev1.RestorePhaseFailed, RestoreReasonFailed, failureMessage(restore, phase), 0)
	default:
		return halt(storagev1.RestorePhaseInProgress, RestoreReasonRestoring, "Velero is restoring the VM", requeueBusy)
	}
}

func failureMessage(restore *unstructured.Unstructured, phase string) string {
	reason, _, _ := unstructured.NestedString(restore.Object, "status", "failureReason")
	validation, _, _ := unstructured.NestedSlice(restore.Object, "status", "validationErrors")
	return fmt.Sprintf("Velero restore ended in phase %s: %s; %d validation errors", phase, reason, len(validation))
}

func (r *RestoreReconciler) ensureFinalizer(ctx context.Context, vmr *storagev1.VirtualMachineRestore) error {
	if controllerutil.ContainsFinalizer(vmr, RestoreFinalizer) {
		return nil
	}
	before := vmr.DeepCopy()
	controllerutil.AddFinalizer(vmr, RestoreFinalizer)
	return r.Client.Patch(ctx, vmr, client.MergeFrom(before), client.FieldOwner(storagev1.BackupFieldManager))
}

func (r *RestoreReconciler) finalize(ctx context.Context, vmr *storagev1.VirtualMachineRestore) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(vmr, RestoreFinalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.releaseHold(ctx, vmr); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.deleteVeleroObjects(ctx, vmr); err != nil {
		return ctrl.Result{}, err
	}
	before := vmr.DeepCopy()
	controllerutil.RemoveFinalizer(vmr, RestoreFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(r.Client.Patch(ctx, vmr, client.MergeFrom(before), client.FieldOwner(storagev1.BackupFieldManager)))
}

func (r *RestoreReconciler) deleteVeleroObjects(ctx context.Context, vmr *storagev1.VirtualMachineRestore) error {
	scope := Scope{Namespace: vmr.Namespace}
	modifiers := RestoreModifiers(scope, vmr.Name)
	for _, obj := range []client.Object{veleroStub("Restore", VeleroName("vmr", vmr.Namespace, vmr.Name)), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: modifiers.Name, Namespace: VeleroNamespace}}} {
		err := r.Client.Delete(ctx, obj)
		if err != nil && !apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return err
		}
	}
	return nil
}

func statusAfter(vmr storagev1.VirtualMachineRestore, next stop) storagev1.VirtualMachineRestoreStatus {
	status := *vmr.Status.DeepCopy()
	status.ObservedGeneration = vmr.Generation
	status.Phase = next.Phase
	if next.BackupID != "" {
		status.BackupID = next.BackupID
	}
	commonv1.SetCondition(&status.Conditions, metav1.Condition{Type: commonv1.ConditionReady, Status: next.Ready, Reason: next.Reason, Message: next.Message})
	return status
}

func (r *RestoreReconciler) writeStatus(ctx context.Context, vmr *storagev1.VirtualMachineRestore, next stop) {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &storagev1.VirtualMachineRestore{}
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(vmr), current); err != nil {
			return err
		}
		current.Status = statusAfter(*current, next)
		return r.Client.Status().Update(ctx, current, client.FieldOwner(storagev1.BackupFieldManager))
	})
	if err != nil {
		logf.FromContext(ctx).Error(err, "write restore status")
	}
}

func (r *RestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("backup-vmr").For(&storagev1.VirtualMachineRestore{}).Complete(r)
}
