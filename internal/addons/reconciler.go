package addons

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	conditionReady = "Ready"
	pruneInterval  = 5 * time.Second
)

type Reconciler struct {
	Client client.Client
	// Reader reads past the cache: a status write keeps what the live object
	// holds.
	Reader        client.Reader
	Bundle        release.Bundle
	Interval      time.Duration
	ReadyInterval time.Duration
	// Definitions are the addons that the reconciler knows. Nil is Known.
	Definitions []Definition
}

func (r *Reconciler) definitions() []Definition {
	if r.Definitions != nil {
		return r.Definitions
	}
	return Known()
}

type outcome struct {
	ready   metav1.Condition
	waiting bool
	// done says that the version is applied and all its workloads are ready.
	done    bool
	version string
	// pruned says that the objects are gone.
	pruned bool
	// applied is the version that Applied of the addon passed for.
	applied string
}

func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var addon platformv1.Addon
	// The cache can lack the roll that the last reconcile recorded.
	if err := r.Reader.Get(ctx, req.NamespacedName, &addon); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	def, known := findDefinition(r.definitions(), addon.Name)
	if !addon.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, addon, def)
	}
	if known && !def.Required && !controllerutil.ContainsFinalizer(&addon, Finalizer) {
		if err := r.addFinalizer(ctx, addon.Name); err != nil {
			return ctrl.Result{}, err
		}
	}
	input, err := r.gather(ctx, addon, def, known)
	if err != nil {
		return ctrl.Result{}, err
	}
	decision := Decide(input.decision)
	listed := r.Bundle.AddonVersions(addon.Name)
	choice := chooseVersion(listed, addon.Spec.Version, currentVersion(addon.Status), locked(addon.Status, r.Bundle.Spec.Version, time.Now()), def.Required)
	var plan rollPlan
	if decision.Action == ActionApply {
		if plan, err = r.planRoll(ctx, def, addon.Status, choice); err != nil {
			return ctrl.Result{}, err
		}
		if plan.start {
			if plan, err = r.startRoll(ctx, addon, plan); err != nil {
				return ctrl.Result{}, fmt.Errorf("record the roll of addon %s: %w", addon.Name, err)
			}
		}
	}
	result := r.act(ctx, addon, def, input, decision, choice, plan)
	err = r.writeStatus(ctx, addon.Name, func(status *platformv1.AddonStatus) {
		status.ObservedGeneration = addon.Generation
		setCondition(status, result.ready, addon.Generation)
		if preflight, ok := preflightCondition(def, input, addon.Generation); ok {
			setCondition(status, preflight, addon.Generation)
		}
		if result.applied != "" {
			status.AppliedVersion = result.applied
		}
		if result.done {
			status.Version = result.version
			status.TargetVersion = ""
			status.RollStartedAt = nil
		}
		if result.pruned && !addon.Spec.Enabled {
			status.Version, status.TargetVersion, status.ReleaseVersion, status.AppliedVersion = "", "", "", ""
			status.RollStartedAt = nil
		}
		if !known {
			return
		}
		current := currentVersion(*status)
		held := locked(*status, r.Bundle.Spec.Version, time.Now())
		status.AvailableVersions = availableVersions(listed, current, held)
		// A prune can have ended what was wrong with the installed version.
		left := chooseVersion(listed, addon.Spec.Version, current, held, def.Required)
		switch {
		case plan.reason != "":
			setCondition(status, versionCurrent(metav1.ConditionFalse, plan.reason, plan.message), addon.Generation)
		case len(listed) > 0 && !result.pruned && stalled(*status, time.Now()):
			setCondition(status, versionCurrent(metav1.ConditionFalse, reasonStalled, stalledMessage(current, status.AvailableVersions, left)), addon.Generation)
		case left.reason != "":
			setCondition(status, versionCurrent(metav1.ConditionFalse, left.reason, left.message), addon.Generation)
		case result.pruned || len(listed) == 0:
			meta.RemoveStatusCondition(&status.Conditions, ConditionVersionCurrent)
		case decision.Action != ActionApply:
			// What was wrong with the version is not wrong any more.
			if last := meta.FindStatusCondition(status.Conditions, ConditionVersionCurrent); last != nil && !slices.Contains([]string{"Current", reasonUpgrading, reasonStalled}, last.Reason) {
				meta.RemoveStatusCondition(&status.Conditions, ConditionVersionCurrent)
			}
		case !rolling(*status) && status.Version == left.target:
			setCondition(status, versionCurrent(metav1.ConditionTrue, "Current", "version "+left.target+" is installed"), addon.Generation)
		default:
			setCondition(status, versionCurrent(metav1.ConditionFalse, reasonUpgrading, "version "+current+" is not ready yet"), addon.Generation)
		}
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "write addon status", "addon", addon.Name)
	}
	if plan.reason != "" {
		// A gate opens without an event that this controller watches.
		return ctrl.Result{RequeueAfter: r.Interval}, nil
	}
	return ctrl.Result{RequeueAfter: r.requeueAfter(result)}, nil
}

// stalledMessage names what ends a stalled roll, and why an edit of
// spec.version does not.
func stalledMessage(current string, available []string, left versionChoice) string {
	message := fmt.Sprintf("version %s is not ready after %s; a newer Bedrock release repairs it", current, StallAfter)
	if others := slices.DeleteFunc(slices.Clone(available), func(v string) bool { return v == current }); len(others) > 0 {
		message += ", or set spec.version to " + strings.Join(others, " or ")
	}
	if left.reason != "" {
		message += "; " + left.message
	}
	return message
}

func versionCurrent(status metav1.ConditionStatus, reason, message string) metav1.Condition {
	return metav1.Condition{Type: ConditionVersionCurrent, Status: status, Reason: reason, Message: message}
}

func setCondition(status *platformv1.AddonStatus, condition metav1.Condition, generation int64) {
	condition.ObservedGeneration = generation
	commonv1.SetCondition(&status.Conditions, condition)
}

type gathered struct {
	decision DecisionInput
	values   map[string]string
	settings map[string]string
	hosts    []platformv1.Host
	networks config.Networks
}

func (r *Reconciler) facts(ctx context.Context, settings map[string]string) (Facts, error) {
	var addons platformv1.AddonList
	if err := r.Client.List(ctx, &addons); err != nil {
		return Facts{}, err
	}
	enabled := map[string]bool{}
	for _, addon := range addons.Items {
		enabled[addon.Name] = addon.Spec.Enabled
	}
	return Facts{Settings: settings, EnabledAddons: enabled, CertManagerReady: r.certManagerReady(ctx)}, nil
}

func (r *Reconciler) certManagerReady(ctx context.Context) bool {
	for _, name := range []string{"cert-manager", "cert-manager-webhook"} {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(appsv1.SchemeGroupVersion.WithKind("Deployment"))
		if err := r.Client.Get(ctx, client.ObjectKey{Namespace: "cert-manager", Name: name}, live); err != nil {
			return false
		}
		if !release.DefaultGate(live).Ready {
			return false
		}
	}
	return true
}

func (r *Reconciler) gather(ctx context.Context, addon platformv1.Addon, def Definition, known bool) (gathered, error) {
	input := gathered{decision: DecisionInput{Known: known, Enabled: addon.Spec.Enabled || def.Required}}
	if !known {
		return input, nil
	}
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
		return input, err
	}
	input.decision.ClusterSettled = release.Settled(cluster, r.Bundle.Spec.Version)
	input.networks = config.ClusterNetworksOf(cluster.Spec)
	var err error
	if input.settings, err = settingValues(ctx, r.Client); err != nil {
		return input, err
	}
	var hosts platformv1.HostList
	if err := r.Client.List(ctx, &hosts); err != nil {
		return input, err
	}
	input.hosts = hosts.Items
	given, err := valuesOf(addon)
	if err == nil {
		input.values, err = ResolveValues(def, given)
	}
	input.decision.ValuesErr = err
	if def.Preflight != nil {
		input.decision.Verdict = def.Preflight(input.hosts)
	}
	if def.Check != nil {
		facts, err := r.facts(ctx, input.settings)
		if err != nil {
			return input, err
		}
		input.decision.Verdict = def.Check(facts)
	}
	return input, nil
}

func (r *Reconciler) act(ctx context.Context, addon platformv1.Addon, def Definition, input gathered, decision Decision, choice versionChoice, plan rollPlan) outcome {
	switch decision.Action {
	case ActionApply:
		if choice.hold {
			return outcome{ready: notReady(choice.reason, choice.message)}
		}
		if plan.hold {
			if ready, ok := r.liveReady(ctx, addon.Name); ok {
				return outcome{ready: ready}
			}
			return outcome{ready: notReady(plan.reason, plan.message)}
		}
		// A roll that was just recorded has applied nothing yet.
		applied := addon.Status.AppliedVersion
		if plan.start {
			applied = ""
		}
		installed := addon.Status.Version != ""
		return r.apply(ctx, def, input, plan.version, progress{applied: applied == plan.version, upgrading: installed && (plan.start || rolling(addon.Status))})
	case ActionPrune:
		return r.prune(ctx, addon.Name, decision)
	}
	return outcome{ready: notReady(decision.Reason, decision.Message)}
}

func notReady(reason, message string) metav1.Condition {
	return metav1.Condition{Type: conditionReady, Status: metav1.ConditionFalse, Reason: reason, Message: message}
}

// progress says how far the version that is applied has come.
type progress struct {
	// applied says that Applied has passed for it in this roll.
	applied bool
	// upgrading says that a roll of an installed addon runs.
	upgrading bool
}

func (r *Reconciler) apply(ctx context.Context, def Definition, input gathered, version string, at progress) outcome {
	objects, ok := r.Bundle.Addons[def.Name][version]
	if !ok {
		return outcome{ready: notReady("RenderFailed", "the release has no manifests for addon "+def.Name)}
	}
	vars := release.WithNetworks(nil, input.networks)
	if def.Vars != nil {
		own, err := def.Vars(input.values, input.settings)
		if err != nil {
			return outcome{ready: notReady("RenderFailed", err.Error())}
		}
		maps.Copy(vars, own)
	}
	rendered, err := Render(def.Name, objects, vars)
	if err != nil {
		return outcome{ready: notReady("RenderFailed", err.Error())}
	}
	if def.Adjust != nil {
		rendered = def.Adjust(input.settings, rendered)
	}
	if def.Complete != nil {
		listed := r.Bundle.AddonVersions(def.Name)
		i := slices.IndexFunc(listed, func(v platformv1.ReleaseAddonVersion) bool { return v.Version == version })
		if i < 0 {
			return outcome{ready: notReady("RenderFailed", "the release does not list version "+version+" of addon "+def.Name)}
		}
		if err := def.Complete(listed[i], rendered); err != nil {
			return outcome{ready: notReady("RenderFailed", err.Error())}
		}
	}
	if rendered, err = r.setControlReplicas(ctx, rendered); err != nil {
		return outcome{ready: notReady("ApplyFailed", "control replicas: "+err.Error())}
	}
	previous, err := readInventory(ctx, r.Client, def.Name)
	if err != nil {
		return outcome{ready: notReady("ApplyFailed", "inventory: "+err.Error())}
	}
	if def.Prepare != nil {
		if err := def.Prepare(ctx, r.Client); err != nil {
			return outcome{ready: notReady("ApplyFailed", err.Error())}
		}
	}
	current := inventoryOf(rendered)
	recorded := unionOf(previous, current)
	if !maps.Equal(recorded, previous) {
		if err := writeInventory(ctx, r.Client, def.Name, recorded); err != nil {
			return outcome{ready: notReady("ApplyFailed", "inventory: "+err.Error())}
		}
	}
	crds, rest := splitCRDs(rendered)
	if failed, ok := r.applyObjects(ctx, crds); !ok {
		return outcome{ready: failed}
	}
	// The other objects can hold kinds of these CRDs.
	if pending := r.pending(ctx, crds); len(pending) > 0 {
		return outcome{ready: notReady("Progressing", "CustomResourceDefinitions are not established: "+strings.Join(pending, "; "))}
	}
	if failed, ok := r.applyObjects(ctx, rest); !ok {
		return outcome{ready: failed}
	}
	if err := r.settle(ctx, def.Name, recorded, current); err != nil {
		return outcome{ready: notReady("ApplyFailed", "inventory: "+err.Error())}
	}
	ready := r.readyOf(ctx, rendered)
	if ready.Status == metav1.ConditionTrue && def.Done != nil {
		done, message, err := def.Done(ctx, r.Reader, rendered)
		if err != nil {
			message = err.Error()
		}
		if !done || err != nil {
			ready = notReady("Progressing", message)
		}
	}
	result := outcome{ready: ready, version: version}
	if ready.Status == metav1.ConditionTrue {
		r.converge(ctx, def, at, &result)
	}
	result.done = result.ready.Status == metav1.ConditionTrue
	return result
}

// setControlReplicas gives the control components the count that the operator
// scales them to, so the two do not undo each other.
func (r *Reconciler) setControlReplicas(ctx context.Context, objects []*unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	if !slices.ContainsFunc(objects, release.IsControlComponent) {
		return objects, nil
	}
	controllers, err := release.ControlPlaneNodes(ctx, r.Client)
	if err != nil || controllers == 0 {
		return objects, err
	}
	vars := map[string]string{release.VarControlReplicas: strconv.Itoa(release.ControlReplicas(controllers))}
	bundle := release.SetControlReplicas(release.Bundle{Groups: []release.Group{{Objects: objects}}}, vars)
	return bundle.Groups[0].Objects, nil
}

// converge asks, after the workloads are ready, what the addon still waits
// for. Both questions are about a version of the release.
func (r *Reconciler) converge(ctx context.Context, def Definition, at progress, result *outcome) {
	listed := r.Bundle.AddonVersions(def.Name)
	i := slices.IndexFunc(listed, func(v platformv1.ReleaseAddonVersion) bool { return v.Version == result.version })
	if i < 0 {
		return
	}
	pending := func(check func(context.Context, client.Reader, platformv1.ReleaseAddonVersion) (bool, string, error)) bool {
		ok, message, err := check(ctx, r.Reader, listed[i])
		if err != nil {
			message = err.Error()
		}
		if !ok || err != nil {
			result.ready = notReady("Progressing", message)
			return true
		}
		return false
	}
	if def.Applied != nil && !at.applied {
		if pending(def.Applied) {
			return
		}
		result.applied = result.version
	}
	if def.Upgraded != nil && at.upgrading {
		pending(def.Upgraded)
	}
}

func (r *Reconciler) applyObjects(ctx context.Context, objects []*unstructured.Unstructured) (metav1.Condition, bool) {
	for _, obj := range objects {
		if err := ssa.Apply(ctx, r.Client, obj, platformv1.AddonsFieldManager); err != nil {
			return notReady(applyReason(err), fmt.Sprintf("apply %s %s: %v", obj.GetKind(), obj.GetName(), err)), false
		}
	}
	return metav1.Condition{}, true
}

func splitCRDs(objects []*unstructured.Unstructured) (crds, rest []*unstructured.Unstructured) {
	for _, obj := range objects {
		if obj.GetKind() == "CustomResourceDefinition" {
			crds = append(crds, obj)
		} else {
			rest = append(rest, obj)
		}
	}
	return crds, rest
}

func (r *Reconciler) readyOf(ctx context.Context, objects []*unstructured.Unstructured) metav1.Condition {
	var workloads []*unstructured.Unstructured
	for _, obj := range objects {
		if workloadKinds[obj.GetKind()] {
			workloads = append(workloads, obj)
		}
	}
	if pending := r.pending(ctx, workloads); len(pending) > 0 {
		return notReady("Progressing", strings.Join(pending, "; "))
	}
	return metav1.Condition{Type: conditionReady, Status: metav1.ConditionTrue, Reason: "Ready", Message: "all workloads are ready"}
}

func applyReason(err error) string {
	if meta.IsNoMatchError(err) {
		return "MissingCRD"
	}
	return "ApplyFailed"
}

func unionOf(a, b release.Inventory) release.Inventory {
	union := release.Inventory{}
	maps.Copy(union, a)
	maps.Copy(union, b)
	return union
}

func (r *Reconciler) settle(ctx context.Context, addon string, recorded, current release.Inventory) error {
	if err := (release.Applier{Client: r.Client}).Prune(ctx, recorded, current); err != nil {
		return err
	}
	if maps.Equal(recorded, current) {
		return nil
	}
	return writeInventory(ctx, r.Client, addon, current)
}

func (r *Reconciler) pending(ctx context.Context, objects []*unstructured.Unstructured) []string {
	var pending []string
	for _, obj := range objects {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(obj), live); err != nil {
			pending = append(pending, fmt.Sprintf("%s %s: %v", obj.GetKind(), obj.GetName(), err))
			continue
		}
		if readiness := release.DefaultGate(live); !readiness.Ready {
			pending = append(pending, readiness.Message)
		}
	}
	return pending
}

func (r *Reconciler) prune(ctx context.Context, addon string, decision Decision) outcome {
	done, waiting, err := r.pruneOnce(ctx, addon)
	switch {
	case err != nil:
		return outcome{ready: notReady("ApplyFailed", "prune: "+err.Error()), waiting: true}
	case !done:
		return outcome{ready: notReady("Pruning", "waiting for pods: "+strings.Join(waiting, ", ")), waiting: true}
	}
	return outcome{ready: notReady(decision.Reason, decision.Message), pruned: true}
}

func (r *Reconciler) pruneOnce(ctx context.Context, addon string) (bool, []string, error) {
	previous, err := readInventory(ctx, r.Client, addon)
	if err != nil {
		return false, nil, err
	}
	done, waiting, err := pruneStep(ctx, r.Client, previous, selectorsOf(r.Bundle.AddonObjects(addon)))
	if err != nil || !done {
		return false, waiting, err
	}
	return true, nil, deleteInventory(ctx, r.Client, addon)
}

func (r *Reconciler) finalize(ctx context.Context, addon platformv1.Addon, def Definition) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(&addon, Finalizer) {
		return ctrl.Result{}, nil
	}
	// What is part of the platform is never removed: the data lives behind it.
	if def.Required {
		return ctrl.Result{}, r.removeFinalizer(ctx, addon.Name)
	}
	done, waiting, err := r.pruneOnce(ctx, addon.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !done {
		if err := r.writeStatus(ctx, addon.Name, func(status *platformv1.AddonStatus) {
			status.ObservedGeneration = addon.Generation
			setCondition(status, notReady("Pruning", "waiting for pods: "+strings.Join(waiting, ", ")), addon.Generation)
		}); err != nil {
			log.FromContext(ctx).Error(err, "write addon status", "addon", addon.Name)
		}
		return ctrl.Result{RequeueAfter: pruneInterval}, nil
	}
	return ctrl.Result{}, r.removeFinalizer(ctx, addon.Name)
}

func (r *Reconciler) addFinalizer(ctx context.Context, name string) error {
	return r.updateFinalizers(ctx, name, controllerutil.AddFinalizer)
}

func (r *Reconciler) removeFinalizer(ctx context.Context, name string) error {
	return r.updateFinalizers(ctx, name, controllerutil.RemoveFinalizer)
}

func (r *Reconciler) updateFinalizers(ctx context.Context, name string, change func(client.Object, string) bool) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current platformv1.Addon
		if err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if !change(&current, Finalizer) {
			return nil
		}
		return r.Client.Update(ctx, &current, client.FieldOwner(platformv1.AddonsFieldManager))
	})
}

// writeStatus changes the fields that this controller owns and keeps the rest,
// such as the conditions of other writers.
func (r *Reconciler) writeStatus(ctx context.Context, name string, change func(*platformv1.AddonStatus)) error {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current platformv1.Addon
		if err := r.Reader.Get(ctx, client.ObjectKey{Name: name}, &current); err != nil {
			return err
		}
		change(&current.Status)
		return r.Client.Status().Update(ctx, &current, client.FieldOwner(platformv1.AddonsFieldManager))
	})
	return client.IgnoreNotFound(err)
}

func preflightCondition(def Definition, input gathered, generation int64) (metav1.Condition, bool) {
	if (def.Preflight == nil && def.Check == nil) || !input.decision.Known {
		return metav1.Condition{}, false
	}
	verdict := input.decision.Verdict
	status := map[VerdictState]metav1.ConditionStatus{VerdictPassed: metav1.ConditionTrue, VerdictFailed: metav1.ConditionFalse, VerdictUnknown: metav1.ConditionUnknown}[verdict.State]
	return metav1.Condition{Type: ConditionPreflight, Status: status, Reason: verdict.Reason, Message: verdict.Message, ObservedGeneration: generation}, true
}

func (r *Reconciler) requeueAfter(result outcome) time.Duration {
	switch {
	case result.waiting:
		return pruneInterval
	case result.ready.Status == metav1.ConditionTrue:
		return r.ReadyInterval
	}
	return r.Interval
}

func (r *Reconciler) allAddons(ctx context.Context, _ client.Object) []reconcile.Request {
	var addons platformv1.AddonList
	if err := r.Client.List(ctx, &addons); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(addons.Items))
	for _, addon := range addons.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: addon.Name}})
	}
	return requests
}

func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	everyAddon := handler.EnqueueRequestsFromMapFunc(r.allAddons)
	return ctrl.NewControllerManagedBy(mgr).
		Named("addon").
		For(&platformv1.Addon{}).
		Watches(&platformv1.Host{}, everyAddon, builder.WithPredicates(hostPreflightPredicate())).
		Watches(&platformv1.Setting{}, everyAddon, builder.WithPredicates(readSettingPredicate())).
		Watches(&platformv1.Addon{}, everyAddon, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&appsv1.Deployment{}, ownerAddon(), builder.WithPredicates(addonWorkloadPredicate())).
		Watches(&appsv1.DaemonSet{}, ownerAddon(), builder.WithPredicates(addonWorkloadPredicate())).
		Watches(&appsv1.StatefulSet{}, ownerAddon(), builder.WithPredicates(addonWorkloadPredicate())).
		Complete(r)
}

// ownerAddon maps a workload that an addon applied to that addon, so a
// deleted or unready workload turns Ready false at once instead of at the
// next ReadyInterval.
func ownerAddon() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		name, ok := addonOf(obj)
		if !ok {
			return nil
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
	})
}

func addonOf(obj client.Object) (string, bool) {
	labels := obj.GetLabels()
	name := labels[commonv1.LabelName]
	return name, labels[commonv1.LabelKind] == "Addon" && name != ""
}

func addonWorkloadPredicate() predicate.Predicate {
	owned := func(obj client.Object) bool { _, ok := addonOf(obj); return ok }
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
		DeleteFunc:  func(e event.DeleteEvent) bool { return owned(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return owned(e.ObjectNew) && e.ObjectOld.GetResourceVersion() != e.ObjectNew.GetResourceVersion()
		},
	}
}
