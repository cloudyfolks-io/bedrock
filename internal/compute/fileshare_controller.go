package compute

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
)

const (
	FinalizerShareInUse = "bedrock.cloudyfolks.io/share-in-use"
	// Velero restores a claim of this class empty, so a backup leaves it out.
	labelNoBackup = "velero.io/exclude-from-backup"
)

// FileShareReconciler keeps the claim of each FileShare.
type FileShareReconciler struct {
	Client client.Client
}

type shareOutcome struct {
	Gate     *Gate
	Bound    bool
	ActualGi int32
	Phase    string
	Retry    time.Duration
}

func (r *FileShareReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var share storagev1.FileShare
	if err := r.Client.Get(ctx, req.NamespacedName, &share); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	claimKey := client.ObjectKey{Namespace: share.Namespace, Name: storagev1.FileShareClaimName(share.Name)}
	if err := disownClaims(ctx, r.Client, claimKey, share.UID, &corev1.PersistentVolumeClaim{}); err != nil {
		return ctrl.Result{}, fmt.Errorf("disown the claim: %w", err)
	}
	if !share.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, share)
	}
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: share.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	labels, inProject := OwnerLabels("FileShare", share.Name, ns)
	if !inProject {
		return ctrl.Result{}, r.writeStatus(ctx, share, shareOutcome{Gate: gateOf(ReasonNotInProject, "the namespace is not a project namespace")})
	}
	share, err := r.addFinalizer(ctx, share)
	if err != nil {
		return ctrl.Result{}, err
	}
	done, err := r.converge(ctx, share, labels)
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: done.Retry}, r.writeStatus(ctx, share, done)
}

func (r *FileShareReconciler) converge(ctx context.Context, share storagev1.FileShare, labels map[string]string) (shareOutcome, error) {
	name := storagev1.FileShareClaimName(share.Name)
	// CDI adopts an existing claim with the name of a DataVolume.
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: share.Namespace, Name: name}, emptyOf(dataVolumeGVK))
	if err == nil {
		return nameTaken(nameConflict{Kind: dataVolumeGVK.Kind, Name: name}), nil
	}
	if !notFound(err) {
		return shareOutcome{}, err
	}
	claim, err := shareClaim(share, labels)
	if err != nil {
		return shareOutcome{}, err
	}
	err = createIfAbsent(ctx, r.Client, claim)
	var conflict nameConflict
	switch {
	case errors.As(err, &conflict):
		return nameTaken(conflict), nil
	case quotaRefused(err):
		return shareOutcome{Gate: gateOf(ReasonQuotaExceeded, "%s", err.Error()), Retry: applyFailureRetry}, nil
	case err != nil:
		return shareOutcome{}, fmt.Errorf("create the claim: %w", err)
	}
	var pvc corev1.PersistentVolumeClaim
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: share.Namespace, Name: name}, &pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return shareOutcome{}, nil
		}
		return shareOutcome{}, err
	}
	if pvc.Status.Phase == corev1.ClaimLost {
		return shareOutcome{Gate: gateOf("ClaimLost", "the persistent volume claim lost its backing volume"), Phase: storagev1.FileSharePhaseFailed}, nil
	}
	if err := labelClaim(ctx, r.Client, share.Namespace, name, claim.GetLabels()); err != nil {
		return shareOutcome{}, fmt.Errorf("label the claim: %w", err)
	}
	return r.observe(ctx, share, pvc)
}

// observe grows a bound claim and reports its size. A share stays usable while
// it grows and when the quota refuses the growth.
func (r *FileShareReconciler) observe(ctx context.Context, share storagev1.FileShare, pvc corev1.PersistentVolumeClaim) (shareOutcome, error) {
	if pvc.Status.Phase != corev1.ClaimBound {
		return shareOutcome{}, nil
	}
	done := shareOutcome{Bound: true, ActualGi: ActualSizeGi(pvc.Status.Capacity[corev1.ResourceStorage]), Phase: storagev1.FileSharePhaseAvailable}
	if done.ActualGi < share.Spec.SizeGi {
		done.Phase = storagev1.FileSharePhaseResizing
	}
	err := growClaim(ctx, r.Client, pvc.Namespace, pvc.Name, share.Spec.SizeGi)
	if quotaRefused(err) {
		done.Gate, done.Retry = gateOf(ReasonQuotaExceeded, "%s", err.Error()), applyFailureRetry
		return done, nil
	}
	if err != nil {
		return shareOutcome{}, fmt.Errorf("grow the claim: %w", err)
	}
	return done, nil
}

func nameTaken(conflict nameConflict) shareOutcome {
	return shareOutcome{Gate: gateOf(ReasonNameTaken, "%s", conflict.Error()), Retry: applyFailureRetry}
}

func quotaRefused(err error) bool {
	return apierrors.IsForbidden(err) && strings.Contains(err.Error(), "exceeded quota")
}

func shareClaim(share storagev1.FileShare, labels map[string]string) (*unstructured.Unstructured, error) {
	class, mode := storagev1.FileShareClass, corev1.PersistentVolumeFilesystem
	all := map[string]string{labelNoBackup: "true"}
	for key, value := range labels {
		all[key] = value
	}
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.PersistentVolumeClaim{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "PersistentVolumeClaim"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: share.Namespace,
			Name:      storagev1.FileShareClaimName(share.Name),
			Labels:    all,
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			VolumeMode:       &mode,
			StorageClassName: &class,
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(fmt.Sprintf("%dGi", share.Spec.SizeGi))}},
		},
	})
	return &unstructured.Unstructured{Object: object}, err
}

func (r *FileShareReconciler) addFinalizer(ctx context.Context, share storagev1.FileShare) (storagev1.FileShare, error) {
	if controllerutil.ContainsFinalizer(&share, FinalizerShareInUse) {
		return share, nil
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&share), &share); err != nil {
			return err
		}
		if !controllerutil.AddFinalizer(&share, FinalizerShareInUse) {
			return nil
		}
		return r.Client.Update(ctx, &share, client.FieldOwner(computev1.ComputeFieldManager))
	})
	return share, err
}

// release holds a deleted share while a workload uses it: the claim and the
// data go with the share.
func (r *FileShareReconciler) release(ctx context.Context, share storagev1.FileShare) error {
	if !controllerutil.ContainsFinalizer(&share, FinalizerShareInUse) {
		return nil
	}
	var containers computev1.ContainerList
	if err := r.Client.List(ctx, &containers, client.InNamespace(share.Namespace)); err != nil {
		return err
	}
	var users []string
	for _, item := range containers.Items {
		if container.UsesShare(item, share.Name) {
			users = append(users, fmt.Sprintf("container %q", item.Name))
		}
	}
	machines, err := shareMachines(ctx, r.Client, share.Namespace, share.Name)
	if err != nil {
		return err
	}
	for _, name := range machines {
		users = append(users, fmt.Sprintf("virtual machine %q", name))
	}
	if len(users) > 0 {
		slices.Sort(users)
		return r.writeStatus(ctx, share, shareOutcome{Gate: gateOf(ReasonInUse, "these workloads use the file share: %s", strings.Join(users, ", "))})
	}
	claim := client.ObjectKey{Namespace: share.Namespace, Name: storagev1.FileShareClaimName(share.Name)}
	if err := deleteClaims(ctx, r.Client, claim, "FileShare", share.Name, &corev1.PersistentVolumeClaim{}); err != nil {
		return fmt.Errorf("delete the claim: %w", err)
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&share), &share); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !controllerutil.RemoveFinalizer(&share, FinalizerShareInUse) {
			return nil
		}
		return client.IgnoreNotFound(r.Client.Update(ctx, &share, client.FieldOwner(computev1.ComputeFieldManager)))
	})
}

func shareCondition(share storagev1.FileShare, done shareOutcome) metav1.Condition {
	cond := metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, ObservedGeneration: share.Generation}
	if done.Bound {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "Bound", "the file share is ready"
	} else {
		cond.Reason, cond.Message = storagev1.FileSharePhasePending, "the file share is being created"
	}
	if done.Gate != nil {
		cond.Reason, cond.Message = done.Gate.Reason, done.Gate.Message
	}
	return cond
}

func (r *FileShareReconciler) writeStatus(ctx context.Context, share storagev1.FileShare, done shareOutcome) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current storagev1.FileShare
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&share), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != share.UID || current.Generation != share.Generation {
			return nil
		}
		desired := current.DeepCopy()
		desired.Status.ObservedGeneration = current.Generation
		switch {
		case done.Phase != "":
			desired.Status.Phase, desired.Status.ActualSizeGi = done.Phase, done.ActualGi
		case current.Status.Phase == "":
			desired.Status.Phase = storagev1.FileSharePhasePending
		}
		desired.Status.Conditions = mergeConditions(current.Status.Conditions, []metav1.Condition{shareCondition(current, done)}, metav1.Now().Time)
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.ComputeFieldManager))
	})
}

func (r *FileShareReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("compute-fileshare").
		For(&storagev1.FileShare{}).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, claim client.Object) []reconcile.Request { return claimedShare(ctx, claim) })).
		Watches(&computev1.Container{}, handler.EnqueueRequestsFromMapFunc(mountedShares)).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(listedShares)).
		Watches(emptyOf(kubeVirtVMIGVK), handler.EnqueueRequestsFromMapFunc(instanceShares)).
		Complete(r)
}

func claimedShare(_ context.Context, obj metav1.Object) []reconcile.Request {
	name, found := strings.CutPrefix(obj.GetName(), storagev1.FileShareClaimName(""))
	if !found {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: obj.GetNamespace(), Name: name}}}
}

func mountedShares(_ context.Context, obj client.Object) []reconcile.Request {
	mounting, ok := obj.(*computev1.Container)
	if !ok {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(mounting.Spec.Shares))
	for _, share := range mounting.Spec.Shares {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: mounting.Namespace, Name: share.ShareRef}})
	}
	return requests
}

func listedShares(_ context.Context, obj client.Object) []reconcile.Request {
	vm, ok := obj.(*computev1.VirtualMachine)
	if !ok {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(vm.Spec.Shares))
	for _, share := range vm.Spec.Shares {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: vm.Namespace, Name: share.ShareRef}})
	}
	return requests
}

func instanceShares(ctx context.Context, obj client.Object) []reconcile.Request {
	instance, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	var requests []reconcile.Request
	for _, claim := range claimsOfVolumes(instance, "spec", "volumes") {
		requests = append(requests, claimedShare(ctx, &metav1.ObjectMeta{Namespace: instance.GetNamespace(), Name: claim})...)
	}
	return requests
}
