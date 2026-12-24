package compute

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

const FinalizerVolumeInUse = "bedrock.cloudyfolks.io/volume-in-use"

type VolumeReconciler struct {
	Client client.Client
	// Events reads the events of claims without a cache; nil reads with Client.
	Events client.Reader
}

func (r *VolumeReconciler) events() client.Reader {
	if r.Events != nil {
		return r.Events
	}
	return r.Client
}

type volumeOutcome struct {
	Gate            *Gate
	Phase           string
	DataVolumePhase string
	Type            string
	AttachedTo      string
	ActualGi        int32
	// Filling says that CDI may still need a temporary claim for the disk.
	Filling bool
	// GrowthRefused says why the quota refuses a larger disk. The disk stays as it is.
	GrowthRefused string
}

func (r *VolumeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var volume bedrockstoragev1.Volume
	if err := r.Client.Get(ctx, req.NamespacedName, &volume); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if err := disownClaims(ctx, r.Client, req.NamespacedName, volume.UID, volumeClaims()...); err != nil {
		return ctrl.Result{}, fmt.Errorf("disown the claim: %w", err)
	}
	holders, err := listVolumeHolders(ctx, r.Client, volume.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	owner := holders.owner(volume.Name)
	if !volume.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, volume, owner)
	}
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: volume.Namespace}, &ns); err != nil {
		return ctrl.Result{}, err
	}
	labels, inProject := OwnerLabels("Volume", volume.Name, ns)
	if !inProject {
		return ctrl.Result{}, r.writeStatus(ctx, volume, volumeOutcome{Gate: gateOf(ReasonNotInProject, "the namespace is not a project namespace")})
	}
	if holder, held := commonv1.RestoreHolder(&volume); held {
		return ctrl.Result{}, r.writeStatus(ctx, volume, volumeOutcome{Gate: gateOf(ReasonRestoreInProgress, "the restore %q holds the volume", holder)})
	}
	volume, err = r.addFinalizer(ctx, volume)
	if err != nil {
		return ctrl.Result{}, err
	}
	done, err := r.converge(ctx, volume, labels, owner)
	if err != nil {
		return ctrl.Result{}, err
	}
	result := ctrl.Result{}
	// CDI reports a refused temporary claim in an event only, and a raised quota changes no object here.
	if done.unfinished() {
		result.RequeueAfter = applyFailureRetry
	}
	return result, r.writeStatus(ctx, volume, done)
}

func (o volumeOutcome) unfinished() bool {
	if o.Gate != nil {
		return o.Gate.Reason == ReasonQuotaExceeded || o.Gate.Reason == ReasonSourceNotReady
	}
	return o.GrowthRefused != "" || o.Filling
}

// volumeHolders is one read of everything that can hold a volume in a namespace.
type volumeHolders struct {
	vms       []computev1.VirtualMachine
	instances []unstructured.Unstructured
}

func listVolumeHolders(ctx context.Context, c client.Reader, namespace string) (volumeHolders, error) {
	var vms computev1.VirtualMachineList
	if err := c.List(ctx, &vms, client.InNamespace(namespace)); err != nil {
		return volumeHolders{}, err
	}
	instances, err := container.ListInstances(ctx, c, namespace)
	return volumeHolders{vms: vms.Items, instances: instances}, err
}

func (h volumeHolders) owner(volume string) string {
	if mounted := container.InstanceMounting(h.instances, volume); mounted != "" {
		return mounted
	}
	return VolumeOwner(h.vms, volume)
}

func (r *VolumeReconciler) addFinalizer(ctx context.Context, volume bedrockstoragev1.Volume) (bedrockstoragev1.Volume, error) {
	if controllerutil.ContainsFinalizer(&volume, FinalizerVolumeInUse) {
		return volume, nil
	}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &volume); err != nil {
			return err
		}
		if !controllerutil.AddFinalizer(&volume, FinalizerVolumeInUse) {
			return nil
		}
		return r.Client.Update(ctx, &volume, client.FieldOwner(computev1.ComputeFieldManager))
	})
	return volume, err
}

func (r *VolumeReconciler) removeFinalizer(ctx context.Context, volume bedrockstoragev1.Volume) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &volume); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !controllerutil.RemoveFinalizer(&volume, FinalizerVolumeInUse) {
			return nil
		}
		return client.IgnoreNotFound(r.Client.Update(ctx, &volume, client.FieldOwner(computev1.ComputeFieldManager)))
	})
}

func (r *VolumeReconciler) release(ctx context.Context, volume bedrockstoragev1.Volume, owner string) error {
	if !controllerutil.ContainsFinalizer(&volume, FinalizerVolumeInUse) {
		return nil
	}
	if owner != "" {
		return r.writeStatus(ctx, volume, volumeOutcome{Gate: gateOf(ReasonInUse, "the virtual machine %q uses the volume", owner), AttachedTo: owner, Phase: computev1.VolumePhaseInUse})
	}
	if err := deleteClaims(ctx, r.Client, client.ObjectKeyFromObject(&volume), "Volume", volume.Name, volumeClaims()...); err != nil {
		return fmt.Errorf("delete the claim: %w", err)
	}
	return r.removeFinalizer(ctx, volume)
}

func (r *VolumeReconciler) converge(ctx context.Context, volume bedrockstoragev1.Volume, labels map[string]string, owner string) (volumeOutcome, error) {
	source, gate, err := r.resolveSource(ctx, volume)
	if err != nil || gate != nil {
		return volumeOutcome{Gate: gate, AttachedTo: owner}, err
	}
	volumeType, class, gate, err := r.typeOf(ctx, volume)
	if err != nil || gate != nil {
		return volumeOutcome{Gate: gate, AttachedTo: owner}, err
	}
	if source.Image != nil {
		gate, err := r.encryptedImage(ctx, volume, class, source.Image)
		if err != nil || gate != nil {
			return volumeOutcome{Gate: gate, AttachedTo: owner}, err
		}
	}
	claim, err := VolumeClaim(volume, labels, source, class)
	if err != nil {
		return volumeOutcome{Gate: gateOf(ReasonSourceNotReady, "%s", err.Error()), AttachedTo: owner}, nil
	}
	if source.VolumeName != "" {
		if gate, err := r.fullCopy(ctx, volume, source.VolumeName, class, claim); err != nil || gate != nil {
			return volumeOutcome{Gate: gate, AttachedTo: owner}, err
		}
	}
	if err := createIfAbsent(ctx, r.Client, claim); err != nil {
		var conflict nameConflict
		if errors.As(err, &conflict) {
			return volumeOutcome{Gate: gateOf(ReasonNameConflict, "%s", conflict.Error()), AttachedTo: owner}, nil
		}
		return volumeOutcome{}, fmt.Errorf("create the claim: %w", err)
	}
	done, err := r.claimed(ctx, volume, labels, owner)
	done.Type = volumeType
	return done, err
}

// encryptedImage gives a new encrypted disk the source that it copies. A disk
// that has its claim needs none.
func (r *VolumeReconciler) encryptedImage(ctx context.Context, volume bedrockstoragev1.Volume, class string, image *ResolvedImage) (*Gate, error) {
	if _, claimed, err := claimClass(ctx, r.Client, client.ObjectKeyFromObject(&volume)); err != nil || claimed {
		return nil, err
	}
	copied, gate, err := encryptedCopy(ctx, r.Client, class, volume.Spec.SizeGi, *image)
	// Only a change of the image wakes the volume, and the source claim is none.
	if gate != nil && gate.Reason == ReasonImageNotReady {
		gate.Reason = ReasonSourceNotReady
	}
	*image = copied
	return gate, err
}

// typeOf is the VolumeType of the volume and the class of its claim. Both are
// fixed once the claim exists, so a later default or source moves no disk.
func (r *VolumeReconciler) typeOf(ctx context.Context, volume bedrockstoragev1.Volume) (string, string, *Gate, error) {
	class, claimed, err := claimClass(ctx, r.Client, client.ObjectKeyFromObject(&volume))
	if err != nil {
		return "", "", nil, err
	}
	if claimed {
		return cmp.Or(volume.Status.Type, bedrockstoragev1.TypeOfClass(class)), class, nil, nil
	}
	name := cmp.Or(volume.Status.Type, volume.Spec.Type)
	sourceType, err := r.sourceType(ctx, volume)
	if err != nil {
		return "", "", nil, err
	}
	// A snapshot restores into its own type only. A clone may move to another.
	if source := volume.Spec.Source; source != nil && source.SnapshotRef != "" && name != "" && sourceType != "" && name != sourceType {
		return "", "", gateOf(ReasonTypeMismatch, "the snapshot %q is of the volume type %q, not %q", source.SnapshotRef, sourceType, name), nil
	}
	name = cmp.Or(name, sourceType)
	if name == "" {
		if name, err = defaultVolumeType(ctx, r.Client); err != nil {
			return "", "", nil, err
		}
	}
	gate, err := volumeTypeGate(ctx, r.Client, name)
	return name, bedrockstoragev1.ClassOfType(name), gate, err
}

// sourceType is the VolumeType of the snapshot or the volume that the volume
// copies, or empty for an image, a blank volume or an unknown type.
func (r *VolumeReconciler) sourceType(ctx context.Context, volume bedrockstoragev1.Volume) (string, error) {
	source := volume.Spec.Source
	if source == nil {
		return "", nil
	}
	if source.SnapshotRef != "" {
		var snapshot bedrockstoragev1.VolumeSnapshot
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: volume.Namespace, Name: source.SnapshotRef}, &snapshot)
		return snapshot.Status.VolumeType, client.IgnoreNotFound(err)
	}
	if source.VolumeRef == "" {
		return "", nil
	}
	class, _, err := claimClass(ctx, r.Client, client.ObjectKey{Namespace: volume.Namespace, Name: source.VolumeRef})
	return bedrockstoragev1.TypeOfClass(class), err
}

func (r *VolumeReconciler) claimed(ctx context.Context, volume bedrockstoragev1.Volume, labels map[string]string, owner string) (volumeOutcome, error) {
	var pvc corev1.PersistentVolumeClaim
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &pvc)
	if apierrors.IsNotFound(err) {
		return r.observe(ctx, volume, owner, nil)
	}
	if err != nil {
		return volumeOutcome{}, err
	}
	if pvc.Status.Phase == corev1.ClaimLost {
		return volumeOutcome{
			Gate:       gateOf("ClaimLost", "the persistent volume claim lost its backing volume"),
			Phase:      computev1.VolumePhaseFailed,
			AttachedTo: owner,
		}, nil
	}
	gate, err := r.resize(ctx, volume, pvc)
	refused, byQuota := growthRefusal(err)
	if byQuota {
		// The disk keeps the size that it has.
		volume.Spec.SizeGi = ceilGi(pvc.Spec.Resources.Requests.Storage().Value())
	} else if err != nil || gate != nil {
		return volumeOutcome{Gate: gate, AttachedTo: owner}, err
	}
	if err := labelClaim(ctx, r.Client, volume.Namespace, volume.Name, labels); err != nil {
		return volumeOutcome{}, fmt.Errorf("label the claim: %w", err)
	}
	done, err := r.observe(ctx, volume, owner, &pvc)
	done.GrowthRefused = refused
	return done, err
}

func (r *VolumeReconciler) resolveSource(ctx context.Context, volume bedrockstoragev1.Volume) (ClaimSource, *Gate, error) {
	source := volume.Spec.Source
	if source == nil {
		return ClaimSource{}, nil, nil
	}
	switch {
	case source.Image != nil:
		return r.imageSource(ctx, volume, *source.Image)
	case source.SnapshotRef != "":
		return r.snapshotSource(ctx, volume, source.SnapshotRef)
	case source.VolumeRef != "":
		return r.cloneSource(ctx, volume, source.VolumeRef)
	}
	return ClaimSource{}, nil, nil
}

func (r *VolumeReconciler) imageSource(ctx context.Context, volume bedrockstoragev1.Volume, ref commonv1.ImageRef) (ClaimSource, *Gate, error) {
	image, _, gate, err := lookupImage(ctx, r.Client, volume.Namespace, ref, computev1.ImageTypeDisk)
	if err != nil || gate != nil {
		return ClaimSource{}, sourceGate(gate), err
	}
	if volume.Spec.SizeGi < image.SizeGi {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the volume of %dGi is smaller than the image of %dGi", volume.Spec.SizeGi, image.SizeGi), nil
	}
	return ClaimSource{Image: &image}, nil, nil
}

func sourceGate(gate *Gate) *Gate {
	if gate == nil {
		return nil
	}
	return &Gate{Reason: ReasonSourceNotReady, Message: gate.Message}
}

func (r *VolumeReconciler) snapshotSource(ctx context.Context, volume bedrockstoragev1.Volume, name string) (ClaimSource, *Gate, error) {
	var snapshot bedrockstoragev1.VolumeSnapshot
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: volume.Namespace, Name: name}, &snapshot)
	if apierrors.IsNotFound(err) || (err == nil && snapshot.Status.Phase != computev1.VolumeSnapshotPhaseReady) {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the snapshot %q is not ready", name), nil
	}
	if err != nil {
		return ClaimSource{}, nil, err
	}
	if sizeGi := ceilGi(snapshot.Status.SizeBytes); volume.Spec.SizeGi < sizeGi {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the volume of %dGi is smaller than the snapshot of %dGi", volume.Spec.SizeGi, sizeGi), nil
	}
	return ClaimSource{SnapshotName: name}, nil, nil
}

func ceilGi(bytes int64) int32 {
	return int32((bytes + bytesPerGi - 1) / bytesPerGi)
}

func (r *VolumeReconciler) cloneSource(ctx context.Context, volume bedrockstoragev1.Volume, name string) (ClaimSource, *Gate, error) {
	var pvc corev1.PersistentVolumeClaim
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: volume.Namespace, Name: name}, &pvc)
	if apierrors.IsNotFound(err) {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the volume %q does not exist", name), nil
	}
	if err != nil {
		return ClaimSource{}, nil, err
	}
	block, err := r.isBlockClaim(ctx, pvc)
	if err != nil {
		return ClaimSource{}, nil, err
	}
	if !block {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the claim %q is not a block disk", name), nil
	}
	if sizeGi := ceilGi(pvc.Spec.Resources.Requests.Storage().Value()); volume.Spec.SizeGi < sizeGi {
		return ClaimSource{}, gateOf(ReasonSourceNotReady, "the volume of %dGi is smaller than the source of %dGi", volume.Spec.SizeGi, sizeGi), nil
	}
	return ClaimSource{VolumeName: name}, nil, nil
}

// fullCopy makes CDI copy every byte when the volume goes to other pools than
// its source, or between plain and encrypted, because a clone would keep its
// blocks in the pools and the encryption of the source.
// CDI copies only a source that nothing writes.
func (r *VolumeReconciler) fullCopy(ctx context.Context, volume bedrockstoragev1.Volume, source, class string, claim *unstructured.Unstructured) (*Gate, error) {
	if _, claimed, err := claimClass(ctx, r.Client, client.ObjectKeyFromObject(&volume)); err != nil || claimed {
		return nil, err
	}
	sourceClass, _, err := claimClass(ctx, r.Client, client.ObjectKey{Namespace: volume.Namespace, Name: source})
	if err != nil || sourceClass == class {
		return nil, err
	}
	var from, to storagev1.StorageClass
	if err := r.Client.Get(ctx, client.ObjectKey{Name: sourceClass}, &from); client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if err := r.Client.Get(ctx, client.ObjectKey{Name: class}, &to); client.IgnoreNotFound(err) != nil {
		return nil, err
	}
	if to.Name != "" && sameDisks(from, to) {
		return nil, nil
	}
	holders, err := listVolumeHolders(ctx, r.Client, volume.Namespace)
	if err != nil {
		return nil, err
	}
	if owner := holders.owner(source); owner != "" {
		return gateOf(ReasonSourceInUse, "detach the volume %q from %q to copy it to other pools", source, owner), nil
	}
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(volume.Namespace)); err != nil {
		return nil, err
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed && mountsClaim(pod, source) {
			return gateOf(ReasonSourceInUse, "the pod %q uses the volume %q, which must be detached to copy it to other pools", pod.Name, source), nil
		}
	}
	if encryptedClass(to) && !encryptedClass(from) {
		var original corev1.PersistentVolumeClaim
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: volume.Namespace, Name: source}, &original); err != nil {
			return nil, client.IgnoreNotFound(err)
		}
		if gate := roomForHeader(volume.Spec.SizeGi, ceilGi(original.Spec.Resources.Requests.Storage().Value())); gate != nil {
			return gate, nil
		}
	}
	annotations := claim.GetAnnotations()
	annotations[annotationUsePopulator] = "false"
	claim.SetAnnotations(annotations)
	return nil, nil
}

// sameDisks says whether a clone of a disk of from is a disk of to.
func sameDisks(from, to storagev1.StorageClass) bool {
	for _, parameter := range []string{"pool", "dataPool", "encrypted", "encryptionKMSID"} {
		if from.Parameters[parameter] != to.Parameters[parameter] {
			return false
		}
	}
	return true
}

func mountsClaim(pod corev1.Pod, claim string) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.PersistentVolumeClaim != nil && v.PersistentVolumeClaim.ClaimName == claim
	})
}

func (r *VolumeReconciler) resize(ctx context.Context, volume bedrockstoragev1.Volume, pvc corev1.PersistentVolumeClaim) (*Gate, error) {
	requested := ceilGi(pvc.Spec.Resources.Requests.Storage().Value())
	if volume.Spec.SizeGi <= requested {
		return nil, nil
	}
	expandable, err := r.expandable(ctx, pvc)
	if err != nil {
		return nil, err
	}
	if !expandable {
		return gateOf(ReasonExpansionUnsupported, "the storage class of the volume does not allow expansion"), nil
	}
	return nil, growClaim(ctx, r.Client, volume.Namespace, volume.Name, volume.Spec.SizeGi)
}

// classOf is the StorageClass of the claim, or a zero class when there is none.
func (r *VolumeReconciler) classOf(ctx context.Context, pvc corev1.PersistentVolumeClaim) (storagev1.StorageClass, error) {
	var class storagev1.StorageClass
	if pvc.Spec.StorageClassName == nil {
		return class, nil
	}
	err := r.Client.Get(ctx, client.ObjectKey{Name: *pvc.Spec.StorageClassName}, &class)
	return class, client.IgnoreNotFound(err)
}

func (r *VolumeReconciler) isBlockClaim(ctx context.Context, pvc corev1.PersistentVolumeClaim) (bool, error) {
	class, err := r.classOf(ctx, pvc)
	return strings.HasSuffix(class.Provisioner, ".rbd.csi.ceph.com"), err
}

func (r *VolumeReconciler) expandable(ctx context.Context, pvc corev1.PersistentVolumeClaim) (bool, error) {
	class, err := r.classOf(ctx, pvc)
	return class.AllowVolumeExpansion != nil && *class.AllowVolumeExpansion, err
}

func (r *VolumeReconciler) observe(ctx context.Context, volume bedrockstoragev1.Volume, owner string, pvc *corev1.PersistentVolumeClaim) (volumeOutcome, error) {
	claim := emptyOf(dataVolumeGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), claim)
	if err != nil && !notFound(err) {
		return volumeOutcome{}, err
	}
	phase, _, _ := unstructured.NestedString(claim.Object, "status", "phase")
	var capacity int32
	if pvc != nil && pvc.Status.Phase == corev1.ClaimBound {
		capacity = ActualSizeGi(pvc.Status.Capacity[corev1.ResourceStorage])
	}
	if err == nil {
		refused, err := storagequota.OfClaim(ctx, r.events(), claim)
		if err != nil {
			return volumeOutcome{}, err
		}
		if refused != "" {
			return volumeOutcome{Gate: gateOf(ReasonQuotaExceeded, "%s", refused), Phase: computev1.VolumePhasePending, DataVolumePhase: phase, AttachedTo: owner}, nil
		}
	}
	return volumeOutcome{
		Filling:         beingFilled(pvc, phase),
		Phase:           VolumePhaseOf(phase, owner, capacity, volume.Spec.SizeGi),
		DataVolumePhase: phase,
		AttachedTo:      owner,
		ActualGi:        capacity,
	}, nil
}

func volumeCondition(volume bedrockstoragev1.Volume, done volumeOutcome) metav1.Condition {
	cond := metav1.Condition{Type: commonv1.ConditionReady, ObservedGeneration: volume.Generation}
	switch {
	case done.Gate != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, done.Gate.Reason, done.Gate.Message
	case done.DataVolumePhase == "WaitForFirstConsumer":
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "WaitForFirstConsumer", "a workload can use the volume to start storage provisioning"
	case done.DataVolumePhase == "PendingPopulation":
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "PendingPopulation", "storage population is incomplete"
	case done.Phase == computev1.VolumePhaseAvailable || done.Phase == computev1.VolumePhaseInUse:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionTrue, "Bound", "the volume is ready"
	default:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, done.Phase, "the volume is "+done.Phase
	}
	if done.GrowthRefused != "" {
		cond.Reason, cond.Message = ReasonQuotaExceeded, done.GrowthRefused
	}
	return cond
}

func (r *VolumeReconciler) writeStatus(ctx context.Context, volume bedrockstoragev1.Volume, done volumeOutcome) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current bedrockstoragev1.Volume
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != volume.UID || current.Generation != volume.Generation {
			return nil
		}
		desired := current.DeepCopy()
		desired.Status.ObservedGeneration = current.Generation
		desired.Status.AttachedTo, desired.Status.ActualSizeGi = done.AttachedTo, done.ActualGi
		done.Phase = phaseOf(current, done)
		desired.Status.Type = cmp.Or(done.Type, current.Status.Type)
		desired.Status.Phase = done.Phase
		desired.Status.Conditions = mergeConditions(current.Status.Conditions, []metav1.Condition{volumeCondition(current, done)}, metav1.Now().Time)
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.ComputeFieldManager))
	})
}

func phaseOf(current bedrockstoragev1.Volume, done volumeOutcome) string {
	switch {
	case done.Phase != "":
		return done.Phase
	case current.Status.Phase != "":
		return current.Status.Phase
	default:
		return computev1.VolumePhasePending
	}
}

func (r *VolumeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("compute-volume").
		For(&bedrockstoragev1.Volume{}).
		Watches(emptyOf(dataVolumeGVK), handler.EnqueueRequestsFromMapFunc(sameName)).
		Watches(&corev1.PersistentVolumeClaim{}, handler.EnqueueRequestsFromMapFunc(sameName)).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(listedVolumes)).
		Watches(&bedrockstoragev1.VolumeType{}, handler.EnqueueRequestsFromMapFunc(r.untyped)).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(r.untyped), builder.WithPredicates(defaultVolumeTypeSetting)).
		Watches(&bedrockstoragev1.VolumeSnapshot{}, handler.EnqueueRequestsFromMapFunc(r.cloningFrom)).
		Watches(emptyOf(kubeVirtVMIGVK), handler.EnqueueRequestsFromMapFunc(mountedVolumes)).
		Complete(r)
}

// untyped lists the volumes that may still wait for a volume type.
func (r *VolumeReconciler) untyped(ctx context.Context, _ client.Object) []reconcile.Request {
	var volumes bedrockstoragev1.VolumeList
	if err := r.Client.List(ctx, &volumes); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for index := range volumes.Items {
		if volumes.Items[index].Status.Type == "" {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&volumes.Items[index])})
		}
	}
	return requests
}

func mountedVolumes(_ context.Context, obj client.Object) []reconcile.Request {
	instance, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	volumes, _, _ := unstructured.NestedSlice(instance.Object, "spec", "volumes")
	var requests []reconcile.Request
	for _, item := range volumes {
		entry, _ := item.(map[string]any)
		if name, _, _ := unstructured.NestedString(entry, "persistentVolumeClaim", "claimName"); name != "" {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: instance.GetNamespace(), Name: name}})
		}
	}
	return requests
}

func listedVolumes(_ context.Context, obj client.Object) []reconcile.Request {
	vm, ok := obj.(*computev1.VirtualMachine)
	if !ok {
		return nil
	}
	refs := computev1.VolumeRefs(*vm)
	requests := make([]reconcile.Request, 0, len(refs))
	for _, ref := range refs {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: vm.Namespace, Name: ref}})
	}
	return requests
}

func (r *VolumeReconciler) cloningFrom(ctx context.Context, obj client.Object) []reconcile.Request {
	var volumes bedrockstoragev1.VolumeList
	if err := r.Client.List(ctx, &volumes, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []reconcile.Request
	for index := range volumes.Items {
		source := volumes.Items[index].Spec.Source
		if source != nil && source.SnapshotRef == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&volumes.Items[index])})
		}
	}
	return requests
}
