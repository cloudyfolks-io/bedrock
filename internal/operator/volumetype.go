package operator

import (
	"context"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	finalizerVolumeTypeInUse = "bedrock.cloudyfolks.io/volume-type-in-use"
	volumeTypeRetry          = 30 * time.Second
	volumePoolRecheck        = 5 * time.Minute
)

var dataVolumeListGVK = schema.GroupVersionKind{Group: "cdi.kubevirt.io", Version: "v1beta1", Kind: "DataVolumeList"}

// VolumeTypeReconciler keeps the type block and gives every other VolumeType
// its pools and its StorageClass. The class of block belongs to the storage
// add-on.
type VolumeTypeReconciler struct {
	Client client.Client
	// Exec runs the Ceph commands that the pools of a type need.
	Exec execFunc
}

func (r *VolumeTypeReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var volumeType bedrockstoragev1.VolumeType
	err := r.Client.Get(ctx, req.NamespacedName, &volumeType)
	if apierrors.IsNotFound(err) && req.Name == bedrockstoragev1.DefaultVolumeType {
		return reconcile.Result{}, r.seed(ctx)
	}
	if err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !volumeType.DeletionTimestamp.IsZero() {
		return r.release(ctx, volumeType)
	}
	var base storagev1.StorageClass
	err = r.Client.Get(ctx, client.ObjectKey{Name: bedrockstoragev1.DefaultVolumeType}, &base)
	if apierrors.IsNotFound(err) {
		return reconcile.Result{}, r.writeStatus(ctx, volumeType, metav1.ConditionFalse, "StorageNotReady", "the storage add-on has no StorageClass block yet")
	}
	if err != nil {
		return reconcile.Result{}, err
	}
	if volumeType.Name != bedrockstoragev1.DefaultVolumeType {
		if controllerutil.AddFinalizer(&volumeType, finalizerVolumeTypeInUse) {
			if err := r.Client.Update(ctx, &volumeType); err != nil {
				return reconcile.Result{}, err
			}
		}
		wait, err := r.ensurePools(ctx, volumeType.Spec)
		if err != nil {
			return reconcile.Result{}, fmt.Errorf("make the pools of volume type %s: %w", volumeType.Name, err)
		}
		if wait.Reason == "" && volumeType.Spec.Encryption != nil {
			if wait, err = ensureVolumeKey(ctx, r.Client); err != nil {
				return reconcile.Result{}, err
			}
		}
		if wait.Reason != "" {
			return reconcile.Result{RequeueAfter: volumeTypeRetry}, r.writeStatus(ctx, volumeType, metav1.ConditionFalse, wait.Reason, wait.Message)
		}
		if err := r.applyClass(ctx, typeClass(volumeType.Name, volumeType.Spec, base)); err != nil {
			return reconcile.Result{}, fmt.Errorf("apply the class of volume type %s: %w", volumeType.Name, err)
		}
	}
	var result reconcile.Result
	// The replicas follow the Setting when the hosts allow it, and nothing
	// tells that the volume key is gone.
	if len(typePools(volumeType.Spec)) > 0 || volumeType.Spec.Encryption != nil {
		result.RequeueAfter = volumePoolRecheck
	}
	return result, r.writeStatus(ctx, volumeType, metav1.ConditionTrue, "Ready", "the volume type is ready")
}

func (r *VolumeTypeReconciler) seed(ctx context.Context) error {
	name := bedrockstoragev1.DefaultVolumeType
	err := r.Client.Create(ctx, &bedrockstoragev1.VolumeType{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{commonv1.LabelKind: "VolumeType", commonv1.LabelName: name}},
		Spec:       bedrockstoragev1.VolumeTypeSpec{Description: "Replicated block storage."},
	})
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

// typeClass is the class of a type: the parameters of the block class of the
// cluster, so an adopted or changed pool applies to every type, with the pools
// of the type instead of the block pool.
func typeClass(name string, spec bedrockstoragev1.VolumeTypeSpec, base storagev1.StorageClass) *unstructured.Unstructured {
	parameters := map[string]any{}
	for key, value := range base.Parameters {
		parameters[key] = value
	}
	for _, pool := range typePools(spec) {
		if pool.Chunks == nil {
			parameters["pool"] = pool.Name
		} else {
			parameters["dataPool"] = pool.Name
		}
	}
	if spec.Encryption != nil {
		parameters["encrypted"] = "true"
		parameters["encryptionKMSID"] = volumeKMSID
	}
	return openToTenants(storageClass(bedrockstoragev1.ClassOfType(name), base.Provisioner, string(corev1.PersistentVolumeReclaimDelete), false, parameters), true)
}

func (r *VolumeTypeReconciler) applyClass(ctx context.Context, class *unstructured.Unstructured) error {
	if err := keepTenantChoice(ctx, r.Client, class); err != nil {
		return err
	}
	if err := dropStaleStorageClass(ctx, r.Client, class); err != nil {
		return err
	}
	return ssa.Apply(ctx, r.Client, class, platformv1.OperatorFieldManager)
}

// release holds a deleted type while a disk, a snapshot or the default
// setting uses it.
func (r *VolumeTypeReconciler) release(ctx context.Context, volumeType bedrockstoragev1.VolumeType) (reconcile.Result, error) {
	if !controllerutil.ContainsFinalizer(&volumeType, finalizerVolumeTypeInUse) {
		return reconcile.Result{}, nil
	}
	kind, user, err := r.userOf(ctx, volumeType.Name)
	if err != nil {
		return reconcile.Result{}, err
	}
	if kind != "" {
		// Every signed-in user reads the status, so it names no object of a project.
		logf.FromContext(ctx).Info("the volume type is in use", "volumeType", volumeType.Name, "by", kind, "name", user)
		return reconcile.Result{RequeueAfter: volumeTypeRetry}, r.writeStatus(ctx, volumeType, metav1.ConditionFalse, "InUse", kind+" uses the volume type")
	}
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: bedrockstoragev1.ClassOfType(volumeType.Name)}}
	if err := r.Client.Delete(ctx, class); client.IgnoreNotFound(err) != nil {
		return reconcile.Result{}, err
	}
	wait, err := r.releasePools(ctx, volumeType)
	if err != nil {
		return reconcile.Result{}, err
	}
	if wait.Reason != "" {
		return reconcile.Result{RequeueAfter: volumeTypeRetry}, r.writeStatus(ctx, volumeType, metav1.ConditionFalse, wait.Reason, wait.Message)
	}
	controllerutil.RemoveFinalizer(&volumeType, finalizerVolumeTypeInUse)
	return reconcile.Result{}, client.IgnoreNotFound(r.Client.Update(ctx, &volumeType))
}

// userOf is the kind and the name of one object that uses the type, or nothing.
func (r *VolumeTypeReconciler) userOf(ctx context.Context, name string) (string, string, error) {
	class := bedrockstoragev1.ClassOfType(name)
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: settings.StorageDefaultVolumeType}, &setting)
	if client.IgnoreNotFound(err) != nil {
		return "", "", err
	}
	if setting.Spec.Value == name {
		return "the setting " + settings.StorageDefaultVolumeType, settings.StorageDefaultVolumeType, nil
	}
	var volumes corev1.PersistentVolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		return "", "", err
	}
	if i := slices.IndexFunc(volumes.Items, func(v corev1.PersistentVolume) bool { return v.Spec.StorageClassName == class }); i >= 0 {
		return "a persistent volume", volumes.Items[i].Name, nil
	}
	var claims corev1.PersistentVolumeClaimList
	if err := r.Client.List(ctx, &claims); err != nil {
		return "", "", err
	}
	if i := slices.IndexFunc(claims.Items, func(c corev1.PersistentVolumeClaim) bool {
		return c.Spec.StorageClassName != nil && *c.Spec.StorageClassName == class
	}); i >= 0 {
		return "a claim", client.ObjectKeyFromObject(&claims.Items[i]).String(), nil
	}
	var snapshots bedrockstoragev1.VolumeSnapshotList
	if err := r.Client.List(ctx, &snapshots); err != nil {
		return "", "", err
	}
	if i := slices.IndexFunc(snapshots.Items, func(s bedrockstoragev1.VolumeSnapshot) bool { return s.Status.VolumeType == name }); i >= 0 {
		return "a snapshot", client.ObjectKeyFromObject(&snapshots.Items[i]).String(), nil
	}
	// CDI makes the claim of a DataVolume later, for example when the quota
	// has room, and needs the class then.
	dataVolumes := &unstructured.UnstructuredList{}
	dataVolumes.SetGroupVersionKind(dataVolumeListGVK)
	if err := r.Client.List(ctx, dataVolumes); err != nil && !meta.IsNoMatchError(err) {
		return "", "", err
	}
	if i := slices.IndexFunc(dataVolumes.Items, func(d unstructured.Unstructured) bool {
		storage, _, _ := unstructured.NestedString(d.Object, "spec", "storage", "storageClassName")
		pvc, _, _ := unstructured.NestedString(d.Object, "spec", "pvc", "storageClassName")
		return storage == class || pvc == class
	}); i >= 0 {
		return "a data volume", client.ObjectKeyFromObject(&dataVolumes.Items[i]).String(), nil
	}
	return "", "", nil
}

func (r *VolumeTypeReconciler) writeStatus(ctx context.Context, volumeType bedrockstoragev1.VolumeType, status metav1.ConditionStatus, reason, message string) error {
	desired := volumeType.DeepCopy()
	desired.Status.ObservedGeneration = volumeType.Generation
	meta.SetStatusCondition(&desired.Status.Conditions, metav1.Condition{Type: commonv1.ConditionReady, Status: status, Reason: reason, Message: message, ObservedGeneration: volumeType.Generation})
	if equality.Semantic.DeepEqual(volumeType.Status, desired.Status) {
		return nil
	}
	return r.Client.Status().Update(ctx, desired)
}

func (r *VolumeTypeReconciler) everyType(ctx context.Context, _ client.Object) []reconcile.Request {
	var types bedrockstoragev1.VolumeTypeList
	if err := r.Client.List(ctx, &types); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(types.Items))
	for index := range types.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&types.Items[index])})
	}
	return requests
}

func (r *VolumeTypeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// No event comes for a type that does not exist yet: reconcile block once at start.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: bedrockstoragev1.DefaultVolumeType}}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("volumetype").
		For(&bedrockstoragev1.VolumeType{}).
		Watches(&storagev1.StorageClass{}, handler.EnqueueRequestsFromMapFunc(r.everyType)).
		WatchesRawSource(source.Channel(start, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

func setupVolumeTypes(mgr ctrl.Manager, _ release.Bundle) error {
	exec, err := podExec(mgr.GetConfig())
	if err != nil {
		return err
	}
	return (&VolumeTypeReconciler{Client: mgr.GetClient(), Exec: exec}).SetupWithManager(mgr)
}
