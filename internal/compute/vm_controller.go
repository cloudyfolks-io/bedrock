package compute

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	catalogRetry      = time.Minute
	applyFailureRetry = 30 * time.Second
	launcherPodLabel  = "vm.kubevirt.io/name"
)

type GuestInfoFunc func(ctx context.Context, namespace, name string) (computev1.VMGuestAgent, error)

type VirtualMachineReconciler struct {
	Client  client.Client
	Secrets client.Reader
	// Events reads the events of claims without a cache; nil reads with Client.
	Events    client.Reader
	FabricIPs client.Reader
	Scheme    *runtime.Scheme
	GuestInfo GuestInfoFunc
	Now       func() time.Time
}

type outcome struct {
	Gate         *Gate
	RequeueAfter time.Duration
}

func (r *VirtualMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var vm computev1.VirtualMachine
	if err := r.Client.Get(ctx, req.NamespacedName, &vm); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: vm.Namespace}, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	suspended := commonv1.Suspended(&ns)
	if !vm.DeletionTimestamp.IsZero() {
		// A finalizer of a user keeps the object, and the guest runs on.
		labels, ok := OwnerLabels("VirtualMachine", vm.Name, ns)
		if !suspended || !ok {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, r.halt(ctx, vm, labels)
	}
	vm = effective(vm, suspended)
	done, err := r.converge(ctx, vm, ns, suspended)
	if err != nil {
		return ctrl.Result{}, err
	}
	obs, err := r.observe(ctx, vm)
	if err != nil {
		return ctrl.Result{}, err
	}
	expiring := false
	if _, held := commonv1.RestoreHolder(&vm); !held {
		expiring, err = r.pruneSnapshots(ctx, vm)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	if done.Gate == nil {
		filling := done.RequeueAfter
		done, err = r.awaitDedicatedCPUHost(ctx, vm, obs.Phase)
		if err != nil {
			return ctrl.Result{}, err
		}
		done.RequeueAfter = cmp.Or(done.RequeueAfter, filling)
	}
	if err := r.writeStatus(ctx, vm, done.Gate, obs, suspended); err != nil {
		return ctrl.Result{}, fmt.Errorf("write the virtual machine status: %w", err)
	}
	return ctrl.Result{RequeueAfter: requeueAfter(vm, done, obs, expiring)}, nil
}

func requeueAfter(vm computev1.VirtualMachine, done outcome, obs observation, expiring bool) time.Duration {
	if done.RequeueAfter > 0 {
		return done.RequeueAfter
	}
	if awaitsPinnedAddress(vm, obs) || obs.Gated && obs.KubeVirt.Unplaced == nil && obs.Phase == computev1.VMPhaseStarting {
		return applyFailureRetry
	}
	if expiring || obs.Phase == computev1.VMPhaseRunning || obs.Phase == computev1.VMPhaseMigrating {
		return observeInterval
	}
	return 0
}

// effective is the VM that the controller works with. A suspended project runs
// nothing, and spec.running stays as the user wrote it.
func effective(vm computev1.VirtualMachine, suspended bool) computev1.VirtualMachine {
	vm.Spec.Running = vm.Spec.Running && !suspended
	return vm
}

func (r *VirtualMachineReconciler) converge(ctx context.Context, vm computev1.VirtualMachine, ns corev1.Namespace, suspended bool) (outcome, error) {
	labels, ok := OwnerLabels("VirtualMachine", vm.Name, ns)
	if !ok {
		return outcome{Gate: gateOf(ReasonNotInProject, "the namespace is not a project namespace")}, nil
	}
	// The stop comes before every gate: a VM that no longer renders, or that a
	// restore holds, must not keep running.
	if suspended {
		if err := r.halt(ctx, vm, labels); err != nil {
			logf.FromContext(ctx).Error(err, "cannot stop the virtual machine", "virtualMachine", client.ObjectKeyFromObject(&vm))
			return outcome{Gate: gateOf(ReasonApplyFailed, "the virtual machine of the suspended project cannot be stopped"), RequeueAfter: applyFailureRetry}, nil
		}
	}
	if holder, held := commonv1.RestoreHolder(&vm); held {
		return outcome{Gate: gateOf(ReasonRestoreInProgress, "the restore %q holds the virtual machine", holder)}, nil
	}
	// A gate keeps converge from the apply, so the start cannot wait for it.
	if !suspended {
		if err := r.resume(ctx, vm, labels); err != nil {
			logf.FromContext(ctx).Error(err, "cannot start the virtual machine", "virtualMachine", client.ObjectKeyFromObject(&vm))
			return outcome{Gate: gateOf(ReasonApplyFailed, "the virtual machine of the resumed project cannot be started"), RequeueAfter: applyFailureRetry}, nil
		}
	}
	if issues := ValidateVirtualMachine(vm); len(issues) > 0 {
		return outcome{Gate: gateOf(ReasonInvalidSpec, "%s", issueMessage(issues))}, nil
	}
	in, gate, err := r.resolve(ctx, vm, labels)
	if err != nil || gate != nil {
		return outcome{Gate: gate, RequeueAfter: retryFor(gate)}, err
	}
	return r.apply(ctx, in)
}

// halt sets the KubeVirt VM of vm to Halted and marks it for the resume.
func (r *VirtualMachineReconciler) halt(ctx context.Context, vm computev1.VirtualMachine, labels map[string]string) error {
	existing, err := r.ownedKubeVirtVM(ctx, vm, labels)
	if err != nil || existing == nil {
		return err
	}
	if strategy, _, _ := unstructured.NestedString(existing.Object, "spec", "runStrategy"); strategy == runStrategyOf(false) {
		return nil
	}
	return r.setRunStrategy(ctx, existing, false, "true")
}

// resume gives the KubeVirt VM that halt stopped the run strategy of the spec.
func (r *VirtualMachineReconciler) resume(ctx context.Context, vm computev1.VirtualMachine, labels map[string]string) error {
	existing, err := r.ownedKubeVirtVM(ctx, vm, labels)
	if err != nil || existing == nil {
		return err
	}
	if _, stopped := existing.GetAnnotations()[commonv1.AnnotationStoppedBySuspension]; !stopped {
		return nil
	}
	return r.setRunStrategy(ctx, existing, vm.Spec.Running, nil)
}

// ownedKubeVirtVM is nil when vm has no KubeVirt VM of its own.
func (r *VirtualMachineReconciler) ownedKubeVirtVM(ctx context.Context, vm computev1.VirtualMachine, labels map[string]string) (*unstructured.Unstructured, error) {
	existing := emptyOf(kubeVirtVMGVK)
	if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&vm), existing); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	mine := &metav1.ObjectMeta{Name: vm.Name, Labels: labels, OwnerReferences: []metav1.OwnerReference{OwnerRef(vm)}}
	if ensureOwned(existing, mine, kubeVirtVMGVK.Kind) != nil {
		return nil, nil
	}
	return existing, nil
}

// setRunStrategy writes the run strategy and the mark of the suspension, which
// a nil stopped removes.
func (r *VirtualMachineReconciler) setRunStrategy(ctx context.Context, existing *unstructured.Unstructured, running bool, stopped any) error {
	patch, err := rawMergePatch(map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{commonv1.AnnotationStoppedBySuspension: stopped}},
		"spec":     map[string]any{"runStrategy": runStrategyOf(running)},
	})
	if err != nil {
		return err
	}
	return r.Client.Patch(ctx, existing, patch, client.FieldOwner(computev1.ComputeFieldManager))
}

func (r *VirtualMachineReconciler) events() client.Reader {
	if r.Events != nil {
		return r.Events
	}
	return r.Client
}

func (r *VirtualMachineReconciler) secretReader() client.Reader {
	if r.Secrets != nil {
		return r.Secrets
	}
	return r.Client
}

func retryFor(gate *Gate) time.Duration {
	if gate == nil {
		return 0
	}
	switch gate.Reason {
	case ReasonInstanceTypeNotFound, ReasonPreferenceNotFound:
		return catalogRetry
	// The source claim of an encrypted disk changes no image.
	case ReasonWaitingForDefaultGroup, ReasonAddressInUse, ReasonImageNotReady:
		return applyFailureRetry
	}
	return 0
}

func (r *VirtualMachineReconciler) apply(ctx context.Context, in RenderInput) (outcome, error) {
	rendered, err := Render(in)
	if err != nil {
		return outcome{Gate: gateOf(ReasonInvalidSpec, "%s", err.Error())}, nil
	}
	err = r.applyRendered(ctx, in, rendered)
	var grown refusedGrowth
	if errors.As(err, &grown) {
		gate := gateOf(ReasonQuotaExceeded, "%s", grown.message)
		gate.KeepsReady = true
		return outcome{Gate: gate, RequeueAfter: applyFailureRetry}, nil
	}
	if err == nil && in.PendingRootVolume != "" {
		return outcome{Gate: gateOf(ReasonRootVolumeSwapPending, "the virtual machine boots from %q until it is stopped, then it boots from %q", in.RootVolume.Name, in.PendingRootVolume)}, nil
	}
	var conflict nameConflict
	if errors.As(err, &conflict) {
		return outcome{Gate: gateOf(ReasonNameConflict, "%s", conflict.Error()), RequeueAfter: applyFailureRetry}, nil
	}
	if apierrors.IsInvalid(err) || apierrors.IsForbidden(err) {
		logf.FromContext(ctx).Error(err, "the cluster refused an object of the virtual machine", "virtualMachine", client.ObjectKeyFromObject(&in.VirtualMachine))
		return outcome{Gate: gateOf(ReasonApplyFailed, "the cluster refused an object of the virtual machine"), RequeueAfter: applyFailureRetry}, nil
	}
	if err != nil {
		return outcome{}, err
	}
	return r.claimsOutcome(ctx, claimsOf(rendered))
}

func claimsOf(rendered Rendered) []*unstructured.Unstructured {
	claims := slices.Clone(rendered.CDROMClaims)
	if rendered.RootClaim != nil {
		claims = append([]*unstructured.Unstructured{rendered.RootClaim}, claims...)
	}
	return claims
}

func (r *VirtualMachineReconciler) applyRendered(ctx context.Context, in RenderInput, rendered Rendered) error {
	vm := in.VirtualMachine
	if err := guardOwnership(ctx, r.Client, schema.GroupVersionKind{Version: "v1", Kind: "Secret"}, rendered.Secret); err != nil {
		return err
	}
	if err := ssa.Apply(ctx, r.Client, rendered.Secret, computev1.ComputeFieldManager); err != nil {
		return fmt.Errorf("apply the cloud-init secret: %w", err)
	}
	claims := claimsOf(rendered)
	for _, claim := range claims {
		if err := createIfAbsent(ctx, r.Client, claim); err != nil {
			return fmt.Errorf("create the claim %s: %w", claim.GetName(), err)
		}
	}
	// A refused growth holds back nothing else of the VM.
	var refusedRoot error
	if rendered.RootClaim != nil {
		err := growClaim(ctx, r.Client, vm.Namespace, RootClaimName(vm.Name), vm.Spec.RootDisk.SizeGi)
		if refused, byQuota := growthRefusal(err); byQuota {
			refusedRoot = refusedGrowth{refused}
		} else if err != nil {
			return fmt.Errorf("grow the root claim: %w", err)
		}
	}
	if err := guardOwnership(ctx, r.Client, kubeVirtVMGVK, rendered.VirtualMachine); err != nil {
		return err
	}
	if err := ssa.Apply(ctx, r.Client, rendered.VirtualMachine, computev1.ComputeFieldManager); err != nil {
		return fmt.Errorf("apply the KubeVirt virtual machine: %w", err)
	}
	for _, claim := range claims {
		if err := labelClaim(ctx, r.Client, vm.Namespace, claim.GetName(), in.Labels); err != nil {
			return fmt.Errorf("label the claim %s: %w", claim.GetName(), err)
		}
	}
	return errors.Join(r.syncLauncherPods(ctx, vm, in.NICs), refusedRoot)
}

type nameConflict struct {
	Kind, Name string
	Deleting   bool
}

func (e nameConflict) Error() string {
	if e.Deleting {
		return fmt.Sprintf("the %s %q is being deleted", e.Kind, e.Name)
	}
	return fmt.Sprintf("the name of the %s %q is used by an object that this resource does not own", e.Kind, e.Name)
}

func controllerUID(obj metav1.Object) types.UID {
	if ref := metav1.GetControllerOf(obj); ref != nil {
		return ref.UID
	}
	return ""
}

var identityLabels = []string{commonv1.LabelKind, commonv1.LabelName, commonv1.LabelTenant, commonv1.LabelProject}

func isOrphanOf(existing, desired metav1.Object) bool {
	want := desired.GetLabels()
	if want[commonv1.LabelKind] == "" || controllerUID(existing) != "" {
		return false
	}
	for _, key := range identityLabels {
		if existing.GetLabels()[key] != want[key] {
			return false
		}
	}
	return true
}

// ensureOwned accepts an object that the desired one controls, or one without a
// controller that carries its identity labels. A desired object without a
// controller does not take one that is being deleted: its data goes away.
func ensureOwned(existing, desired metav1.Object, kind string) error {
	want := controllerUID(desired)
	if want != "" && controllerUID(existing) == want {
		return nil
	}
	if !isOrphanOf(existing, desired) {
		return nameConflict{Kind: kind, Name: desired.GetName()}
	}
	if want == "" && !existing.GetDeletionTimestamp().IsZero() {
		return nameConflict{Kind: kind, Name: desired.GetName(), Deleting: true}
	}
	return nil
}

func adoptOrphan(ctx context.Context, c client.Client, existing, desired *unstructured.Unstructured) error {
	if len(desired.GetOwnerReferences()) == 0 || !isOrphanOf(existing, desired) {
		return nil
	}
	patch, err := rawMergePatch(map[string]any{"metadata": map[string]any{"ownerReferences": desired.GetOwnerReferences()}})
	if err != nil {
		return err
	}
	return c.Patch(ctx, existing, patch, client.FieldOwner(computev1.ComputeFieldManager))
}

func guardOwnership(ctx context.Context, c client.Client, gvk schema.GroupVersionKind, desired metav1.Object) error {
	existing := emptyOf(gvk)
	err := c.Get(ctx, client.ObjectKey{Namespace: desired.GetNamespace(), Name: desired.GetName()}, existing)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return ensureOwned(existing, desired, gvk.Kind)
}

// guardClaim refuses a DataVolume with the name of a claim that it must not
// take: CDI would adopt the claim of a file share, and the claim of a deleted
// Volume goes away with its data.
func guardClaim(ctx context.Context, c client.Client, desired *unstructured.Unstructured) error {
	var pvc corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), &pvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	deleting := controllerUID(desired) == "" && !pvc.DeletionTimestamp.IsZero()
	if pvc.Labels[commonv1.LabelKind] != "FileShare" && !deleting {
		return nil
	}
	return nameConflict{Kind: "PersistentVolumeClaim", Name: pvc.Name, Deleting: deleting}
}

func createIfAbsent(ctx context.Context, c client.Client, obj *unstructured.Unstructured) error {
	if obj.GroupVersionKind() == dataVolumeGVK {
		if err := guardClaim(ctx, c, obj); err != nil {
			return err
		}
	}
	existing := emptyOf(obj.GroupVersionKind())
	err := c.Get(ctx, client.ObjectKeyFromObject(obj), existing)
	if err == nil {
		if err := ensureOwned(existing, obj, obj.GetKind()); err != nil {
			return err
		}
		return adoptOrphan(ctx, c, existing, obj)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	err = c.Create(ctx, obj.DeepCopy(), client.FieldOwner(computev1.ComputeFieldManager))
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	raced := emptyOf(obj.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), raced); err != nil {
		return err
	}
	if err := ensureOwned(raced, obj, obj.GetKind()); err != nil {
		return err
	}
	return adoptOrphan(ctx, c, raced, obj)
}

func rawMergePatch(body map[string]any) (client.Patch, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return client.RawPatch(types.MergePatchType, data), nil
}

func growClaim(ctx context.Context, c client.Client, namespace, name string, sizeGi int32) error {
	var pvc corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	desired := resource.MustParse(fmt.Sprintf("%dGi", sizeGi))
	if desired.Cmp(requested) <= 0 {
		return nil
	}
	patch, err := rawMergePatch(map[string]any{"spec": map[string]any{"resources": map[string]any{"requests": map[string]any{"storage": desired.String()}}}})
	if err != nil {
		return err
	}
	return c.Patch(ctx, &pvc, patch, client.FieldOwner(computev1.ComputeFieldManager))
}

func missingLabels(have, want map[string]string) map[string]any {
	missing := map[string]any{}
	for key, value := range want {
		if have[key] != value {
			missing[key] = value
		}
	}
	return missing
}

func labelClaim(ctx context.Context, c client.Client, namespace, name string, labels map[string]string) error {
	var pvc corev1.PersistentVolumeClaim
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &pvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	missing := missingLabels(pvc.Labels, labels)
	if len(missing) == 0 {
		return nil
	}
	patch, err := rawMergePatch(map[string]any{"metadata": map[string]any{"labels": missing}})
	if err != nil {
		return err
	}
	return c.Patch(ctx, &pvc, patch, client.FieldOwner(computev1.ComputeFieldManager))
}

func (r *VirtualMachineReconciler) syncLauncherPods(ctx context.Context, vm computev1.VirtualMachine, nics []NIC) error {
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(vm.Namespace), client.MatchingLabels{launcherPodLabel: vm.Name}); err != nil {
		return err
	}
	annotations, labels := network.PodNetworkMetadata(nics)
	maps.DeleteFunc(annotations, func(key, _ string) bool { return network.IsAddressAnnotation(key) })
	for index := range pods.Items {
		pod := &pods.Items[index]
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}
		body := podMetadataPatch(*pod, annotations, labels)
		if body == nil {
			continue
		}
		patch, err := rawMergePatch(body)
		if err != nil {
			return err
		}
		if err := r.Client.Patch(ctx, pod, patch, client.FieldOwner(computev1.ComputeFieldManager)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

func podMetadataPatch(pod corev1.Pod, annotations, labels map[string]string) map[string]any {
	changedAnnotations := missingLabels(pod.Annotations, annotations)
	changedLabels := missingLabels(pod.Labels, labels)
	for key := range pod.Labels {
		if _, wanted := labels[key]; !wanted && strings.HasPrefix(key, network.SecurityGroupLabel("")) {
			changedLabels[key] = nil
		}
	}
	metadata := map[string]any{}
	if len(changedAnnotations) > 0 {
		metadata["annotations"] = changedAnnotations
	}
	if len(changedLabels) > 0 {
		metadata["labels"] = changedLabels
	}
	if len(metadata) == 0 {
		return nil
	}
	return map[string]any{"metadata": metadata}
}

func (r *VirtualMachineReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func mergeConditions(old, desired []metav1.Condition, now time.Time) []metav1.Condition {
	out := make([]metav1.Condition, 0, len(desired))
	for _, cond := range desired {
		cond.LastTransitionTime = metav1.NewTime(now)
		for _, previous := range old {
			if previous.Type == cond.Type && previous.Status == cond.Status {
				cond.LastTransitionTime = previous.LastTransitionTime
			}
		}
		out = append(out, cond)
	}
	return out
}

func (r *VirtualMachineReconciler) writeStatus(ctx context.Context, vm computev1.VirtualMachine, gate *Gate, obs observation, suspended bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.VirtualMachine
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&vm), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		desired := current.DeepCopy()
		desired.Status = statusOf(effective(current, suspended), gate, obs, r.now())
		if suspended && gate == nil {
			markSuspended(desired.Status.Conditions)
		}
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.ComputeFieldManager))
	})
}

// markSuspended says on the Ready condition why the virtual machine is stopped.
func markSuspended(conditions []metav1.Condition) {
	for index := range conditions {
		if conditions[index].Type == commonv1.ConditionReady {
			conditions[index].Reason, conditions[index].Message = commonv1.ReasonProjectSuspended, "the project is suspended"
		}
	}
}

func statusOf(vm computev1.VirtualMachine, gate *Gate, obs observation, now time.Time) computev1.VirtualMachineStatus {
	status := computev1.VirtualMachineStatus{
		CommonStatus: commonv1.CommonStatus{ObservedGeneration: vm.Generation},
		Phase:        obs.Phase,
		Node:         obs.Node,
		Addresses:    obs.Addresses,
		ElasticIP:    obs.ElasticIP,
		GuestAgent:   obs.GuestAgent,
		Console:      ConsoleFor(obs.Phase, vm.Namespace, vm.Name),
		Migration:    obs.Migration,
	}
	conditions := Conditions(vm.Generation, obs.Phase, vm.Spec.Running, gate, obs.KubeVirt)
	status.Conditions = mergeConditions(vm.Status.Conditions, conditions, now)
	return status
}
