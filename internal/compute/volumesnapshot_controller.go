package compute

import (
	"cmp"
	"context"
	"errors"
	"sort"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const sizeBytesAnnotation = "bedrock.cloudyfolks.io/size-bytes"

const annotationDefaultSnapshotClass = "snapshot.storage.kubernetes.io/is-default-class"

type VolumeSnapshotReconciler struct {
	Client client.Client
	Now    func() time.Time
}

type snapshotOutcome struct {
	Gate       *Gate
	Phase      string
	VolumeType string
	SizeBytes  int64
	Message    string
	Requeue    time.Duration
}

func SnapshotExpiry(created time.Time, retention *metav1.Duration) (time.Time, bool) {
	if retention == nil || retention.Duration <= 0 {
		return time.Time{}, false
	}
	return created.Add(retention.Duration), true
}

func SnapshotClassFor(provisioner string, classes []unstructured.Unstructured) (string, error) {
	var matching []unstructured.Unstructured
	for _, class := range classes {
		if driver, _, _ := unstructured.NestedString(class.Object, "driver"); driver == provisioner {
			matching = append(matching, class)
		}
	}
	if len(matching) == 0 {
		return "", errors.New("no snapshot class serves the provisioner of the volume")
	}
	sort.Slice(matching, func(i, j int) bool { return matching[i].GetName() < matching[j].GetName() })
	for _, class := range matching {
		if class.GetAnnotations()[annotationDefaultSnapshotClass] == "true" {
			return class.GetName(), nil
		}
	}
	return matching[0].GetName(), nil
}

func (r *VolumeSnapshotReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *VolumeSnapshotReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var snapshot bedrockstoragev1.VolumeSnapshot
	if err := r.Client.Get(ctx, req.NamespacedName, &snapshot); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !snapshot.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	expiry, expires := SnapshotExpiry(snapshot.CreationTimestamp.Time, snapshot.Spec.Retention)
	if expires && !r.now().Before(expiry) {
		return ctrl.Result{}, client.IgnoreNotFound(r.Client.Delete(ctx, &snapshot))
	}
	done, err := r.converge(ctx, snapshot)
	if err != nil {
		return ctrl.Result{}, err
	}
	if expires {
		done.Requeue = expiry.Sub(r.now())
	}
	return ctrl.Result{RequeueAfter: done.Requeue}, r.writeStatus(ctx, snapshot, done)
}

func (r *VolumeSnapshotReconciler) converge(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot) (snapshotOutcome, error) {
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: snapshot.Namespace}, &ns); err != nil {
		return snapshotOutcome{}, err
	}
	labels, ok := OwnerLabels("VolumeSnapshot", snapshot.Name, ns)
	if !ok {
		return snapshotOutcome{Gate: gateOf(ReasonNotInProject, "the namespace is not a project namespace")}, nil
	}
	class, gate, err := r.classOfSource(ctx, snapshot)
	if err == nil && gate != nil && gate.Reason == ReasonVolumeNotFound {
		return r.observeRetained(ctx, snapshot, gate)
	}
	if err != nil || gate != nil {
		return snapshotOutcome{Gate: gate}, err
	}
	var classes unstructured.UnstructuredList
	classes.SetGroupVersionKind(csiSnapshotClassGVK.GroupVersion().WithKind("VolumeSnapshotClassList"))
	if err := r.Client.List(ctx, &classes); err != nil && !notFound(err) {
		return snapshotOutcome{}, err
	}
	snapshotClass, err := SnapshotClassFor(class.Provisioner, classes.Items)
	if err != nil {
		return snapshotOutcome{Gate: gateOf(ReasonNoSnapshotClass, "%s", err.Error())}, nil
	}
	claim := csiSnapshot(snapshot, labels, snapshotClass)
	if err := createIfAbsent(ctx, r.Client, claim); err != nil {
		var conflict nameConflict
		if errors.As(err, &conflict) {
			return snapshotOutcome{Gate: gateOf(ReasonNameConflict, "%s", conflict.Error())}, nil
		}
		return snapshotOutcome{}, err
	}
	done, err := r.observe(ctx, snapshot)
	done.VolumeType = bedrockstoragev1.TypeOfClass(class.Name)
	return done, err
}

func (r *VolumeSnapshotReconciler) observeRetained(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot, missing *Gate) (snapshotOutcome, error) {
	unavailable := snapshotOutcome{Gate: missing, Phase: computev1.VolumeSnapshotPhasePending}
	csi := emptyOf(csiSnapshotGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&snapshot), csi); err != nil {
		return unavailable, client.IgnoreNotFound(err)
	}
	owner := metav1.GetControllerOf(csi)
	if owner == nil || owner.UID != snapshot.UID || owner.Name != snapshot.Name ||
		owner.Kind != "VolumeSnapshot" || owner.APIVersion != bedrockstoragev1.GroupVersion.String() ||
		csi.GetUID() == "" || csi.GetDeletionTimestamp() != nil {
		return unavailable, nil
	}
	bound, _, _ := unstructured.NestedString(csi.Object, "status", "boundVolumeSnapshotContentName")
	static, _, _ := unstructured.NestedString(csi.Object, "spec", "source", "volumeSnapshotContentName")
	pvc, _, _ := unstructured.NestedString(csi.Object, "spec", "source", "persistentVolumeClaimName")
	ready, _, _ := unstructured.NestedBool(csi.Object, "status", "readyToUse")
	if !ready || bound == "" {
		return unavailable, nil
	}
	if static != "" {
		if static != bound || pvc != "" {
			return unavailable, nil
		}
	} else if pvc == "" || pvc != snapshot.Spec.VolumeRef {
		return unavailable, nil
	}
	content := emptyOf(csiSnapshotContentGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Name: bound}, content); err != nil {
		return unavailable, client.IgnoreNotFound(err)
	}
	ref, _, _ := unstructured.NestedStringMap(content.Object, "spec", "volumeSnapshotRef")
	contentReady, _, _ := unstructured.NestedBool(content.Object, "status", "readyToUse")
	handle, _, _ := unstructured.NestedString(content.Object, "status", "snapshotHandle")
	sourceHandle, _, _ := unstructured.NestedString(content.Object, "spec", "source", "snapshotHandle")
	volumeHandle, _, _ := unstructured.NestedString(content.Object, "spec", "source", "volumeHandle")
	if content.GetDeletionTimestamp() != nil || !contentReady || ref["name"] != csi.GetName() ||
		ref["namespace"] != csi.GetNamespace() || ref["uid"] != string(csi.GetUID()) ||
		(ref["kind"] != "" && ref["kind"] != csi.GetKind()) ||
		(ref["apiVersion"] != "" && ref["apiVersion"] != csi.GetAPIVersion()) {
		return unavailable, nil
	}
	if static != "" {
		if sourceHandle == "" || volumeHandle != "" || (handle != "" && handle != sourceHandle) {
			return unavailable, nil
		}
	} else if volumeHandle == "" || sourceHandle != "" || handle == "" {
		return unavailable, nil
	}
	for _, child := range []*unstructured.Unstructured{csi, content} {
		if message, _, _ := unstructured.NestedString(child.Object, "status", "error", "message"); message != "" {
			return snapshotOutcome{Phase: computev1.VolumeSnapshotPhaseFailed, Message: "the storage driver reported a snapshot error"}, nil
		}
	}
	restore, _, _ := unstructured.NestedString(csi.Object, "status", "restoreSize")
	quantity, _ := resource.ParseQuantity(restore)
	contentSize, _, _ := unstructured.NestedInt64(content.Object, "status", "restoreSize")
	size := int64(0)
	for _, reported := range []int64{quantity.Value(), contentSize, parseSizeAnnotation(content.GetAnnotations()[sizeBytesAnnotation])} {
		if reported > 0 {
			if size > 0 && size != reported {
				return snapshotOutcome{Gate: gateOf(ReasonSourceNotReady, "the retained snapshot sizes disagree"), Phase: computev1.VolumeSnapshotPhasePending}, nil
			}
			size = reported
		}
	}
	if size <= 0 {
		return snapshotOutcome{Gate: gateOf(ReasonSourceNotReady, "the retained snapshot has no restore size"), Phase: computev1.VolumeSnapshotPhasePending}, nil
	}
	return snapshotOutcome{Phase: computev1.VolumeSnapshotPhaseReady, SizeBytes: size}, nil
}

func (r *VolumeSnapshotReconciler) classOfSource(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot) (storagev1.StorageClass, *Gate, error) {
	var class storagev1.StorageClass
	var volume bedrockstoragev1.Volume
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: snapshot.Namespace, Name: snapshot.Spec.VolumeRef}, &volume)
	if apierrors.IsNotFound(err) {
		return class, gateOf(ReasonVolumeNotFound, "the volume %q does not exist", snapshot.Spec.VolumeRef), nil
	}
	if err != nil {
		return class, nil, err
	}
	var pvc corev1.PersistentVolumeClaim
	err = r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &pvc)
	if apierrors.IsNotFound(err) || (err == nil && pvc.Spec.StorageClassName == nil) {
		return class, gateOf(ReasonVolumeNotFound, "the claim of the volume %q does not exist yet", volume.Name), nil
	}
	if err != nil {
		return class, nil, err
	}
	err = r.Client.Get(ctx, client.ObjectKey{Name: *pvc.Spec.StorageClassName}, &class)
	if apierrors.IsNotFound(err) {
		return class, gateOf(ReasonNoSnapshotClass, "the storage class of the volume does not exist"), nil
	}
	return class, nil, err
}

func csiSnapshot(snapshot bedrockstoragev1.VolumeSnapshot, labels map[string]string, class string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1",
		"kind":       "VolumeSnapshot",
		"metadata":   map[string]any{"name": snapshot.Name, "namespace": snapshot.Namespace},
		"spec": map[string]any{
			"volumeSnapshotClassName": class,
			"source":                  map[string]any{"persistentVolumeClaimName": snapshot.Spec.VolumeRef},
		},
	}}
	obj.SetLabels(copyOf(labels))
	obj.SetOwnerReferences([]metav1.OwnerReference{controllerRef("VolumeSnapshot", &snapshot)})
	return obj
}

func (r *VolumeSnapshotReconciler) observe(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot) (snapshotOutcome, error) {
	csi := emptyOf(csiSnapshotGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&snapshot), csi); err != nil {
		return snapshotOutcome{}, err
	}
	if message, _, _ := unstructured.NestedString(csi.Object, "status", "error", "message"); message != "" {
		logf.FromContext(ctx).Info("the storage driver reported a snapshot error", "snapshot", client.ObjectKeyFromObject(&snapshot), "message", message)
		return snapshotOutcome{Phase: computev1.VolumeSnapshotPhaseFailed, Message: "the storage driver could not create the snapshot"}, nil
	}
	if ready, _, _ := unstructured.NestedBool(csi.Object, "status", "readyToUse"); ready {
		restore, _, _ := unstructured.NestedString(csi.Object, "status", "restoreSize")
		size, _ := resource.ParseQuantity(restore)
		bytes := r.contentSizeBytes(ctx, csi)
		if bytes <= 0 {
			bytes = size.Value()
		}
		if bytes <= 0 {
			var err error
			if bytes, err = r.sourceSizeBytes(ctx, snapshot); err != nil {
				return snapshotOutcome{}, err
			}
		}
		return snapshotOutcome{Phase: computev1.VolumeSnapshotPhaseReady, SizeBytes: bytes}, nil
	}
	return snapshotOutcome{Phase: computev1.VolumeSnapshotPhasePending}, nil
}

func parseSizeAnnotation(value string) int64 {
	bytes, err := strconv.ParseInt(value, 10, 64)
	if err != nil || bytes <= 0 {
		return 0
	}
	return bytes
}

func (r *VolumeSnapshotReconciler) contentSizeBytes(ctx context.Context, csi *unstructured.Unstructured) int64 {
	if static, _, _ := unstructured.NestedString(csi.Object, "spec", "source", "volumeSnapshotContentName"); static == "" {
		return 0
	}
	name, _, _ := unstructured.NestedString(csi.Object, "status", "boundVolumeSnapshotContentName")
	if name == "" {
		return 0
	}
	content := emptyOf(csiSnapshotContentGVK)
	if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, content); err != nil {
		return 0
	}
	return parseSizeAnnotation(content.GetAnnotations()[sizeBytesAnnotation])
}

func (r *VolumeSnapshotReconciler) sourceSizeBytes(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot) (int64, error) {
	var pvc corev1.PersistentVolumeClaim
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: snapshot.Namespace, Name: snapshot.Spec.VolumeRef}, &pvc)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	if err == nil {
		if capacity := pvc.Status.Capacity[corev1.ResourceStorage]; capacity.Value() > 0 {
			return capacity.Value(), nil
		}
	}
	var volume bedrockstoragev1.Volume
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: snapshot.Namespace, Name: snapshot.Spec.VolumeRef}, &volume)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	return int64(volume.Spec.SizeGi) << 30, nil
}

func snapshotCondition(snapshot bedrockstoragev1.VolumeSnapshot, done snapshotOutcome) metav1.Condition {
	cond := metav1.Condition{Type: commonv1.ConditionReady, ObservedGeneration: snapshot.Generation}
	switch {
	case done.Gate != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, done.Gate.Reason, done.Gate.Message
	case done.Phase == computev1.VolumeSnapshotPhaseReady && done.SizeBytes <= 0:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "SizeUnknown", "the snapshot is ready but its size is not known"
	case done.Phase == computev1.VolumeSnapshotPhaseReady:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "Ready", "the snapshot is ready"
	case done.Phase == computev1.VolumeSnapshotPhaseFailed:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, "Failed", done.Message
	default:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, "Pending", "the snapshot is not ready yet"
	}
	return cond
}

func (r *VolumeSnapshotReconciler) writeStatus(ctx context.Context, snapshot bedrockstoragev1.VolumeSnapshot, done snapshotOutcome) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current bedrockstoragev1.VolumeSnapshot
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&snapshot), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		desired := current.DeepCopy()
		desired.Status.ObservedGeneration = current.Generation
		if done.Phase != "" {
			desired.Status.Phase, desired.Status.SizeBytes = done.Phase, done.SizeBytes
		} else if desired.Status.Phase == "" {
			desired.Status.Phase = computev1.VolumeSnapshotPhasePending
		}
		// The first answer stays: a later volume of the same name may have another type.
		desired.Status.VolumeType = cmp.Or(current.Status.VolumeType, done.VolumeType)
		desired.Status.Conditions = mergeConditions(current.Status.Conditions, []metav1.Condition{snapshotCondition(current, done)}, r.now())
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.ComputeFieldManager))
	})
}

func (r *VolumeSnapshotReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("compute-volumesnapshot").
		For(&bedrockstoragev1.VolumeSnapshot{}).
		Owns(emptyOf(csiSnapshotGVK)).
		Watches(emptyOf(csiSnapshotContentGVK), handler.EnqueueRequestsFromMapFunc(snapshotContentOwner)).
		Complete(r)
}

func snapshotContentOwner(_ context.Context, obj client.Object) []ctrl.Request {
	content, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	ref, _, _ := unstructured.NestedStringMap(content.Object, "spec", "volumeSnapshotRef")
	if ref["uid"] == "" || ref["namespace"] == "" || ref["name"] == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: ref["namespace"], Name: ref["name"]}}}
}
