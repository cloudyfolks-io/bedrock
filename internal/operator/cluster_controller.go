package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

type ClusterReconciler struct {
	Client       client.Client
	APIReader    client.Reader
	Bundle       release.Bundle
	Gates        release.Gates
	Interval     time.Duration
	GroupTimeout time.Duration
	Exec         execFunc
	Recorder     record.EventRecorder
}

const (
	routeInstall = "install"
	routeSteady  = "steady"
	routeApply   = "apply"
	routeOlder   = "older"

	reasonInstalled = "Installed"
)

// route decides what the operator does with the cluster. A cluster that
// records no version gets the embedded release installed. One that records
// the embedded version is steady. One that records another version gets the
// embedded release applied, unless the embedded release is the older one.
func route(cluster platformv1.Cluster, embedded string) string {
	running := cluster.Status.Version
	switch {
	case running == "":
		return routeInstall
	case running == embedded:
		return routeSteady
	case release.IsDowngrade(running, embedded):
		return routeOlder
	}
	return routeApply
}

func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != platformv1.ClusterName {
		return ctrl.Result{}, nil
	}
	var cluster platformv1.Cluster
	if err := r.APIReader.Get(ctx, req.NamespacedName, &cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	switch route(cluster, r.Bundle.Spec.Version) {
	case routeInstall:
		return r.reconcileRelease(ctx, cluster, "")
	case routeApply:
		if err := ensureOperatorRole(ctx, r.Client, r.Bundle); err != nil {
			return ctrl.Result{}, err
		}
		return r.reconcileRelease(ctx, cluster, cluster.Status.Version)
	case routeOlder:
		return ctrl.Result{}, r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
			setCondition(s, commonv1.ConditionProgressing, metav1.ConditionFalse, platformv1.ReasonOlderOperator, fmt.Sprintf("this operator carries release %s, older than the cluster version %s: nothing is applied; run an operator of %s or newer", r.Bundle.Spec.Version, cluster.Status.Version, cluster.Status.Version), cluster.Generation)
		})
	}
	if err := r.reconcileSteady(ctx, cluster); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileOperational(ctx, cluster); err != nil {
		return ctrl.Result{}, err
	}
	if err := reconcileControlReplicas(ctx, r.Client); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileFabricMasters(ctx); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileTenantLegs(ctx); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileNodePorts(ctx); err != nil {
		return ctrl.Result{}, err
	}
	wait, err := r.reconcileEncryption(ctx)
	return ctrl.Result{RequeueAfter: wait}, err
}

func (r *ClusterReconciler) rolloutEnv() rolloutEnv {
	return rolloutEnv{Client: r.Client, Bundle: r.Bundle, Gates: r.Gates, PollInterval: r.Interval}
}

func (r *ClusterReconciler) reconcileSteady(ctx context.Context, cluster platformv1.Cluster) error {
	return r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
		*s = settle(*s, cluster.Generation)
		s.Release = releaseOf(r.Bundle)
	})
}

// settle keeps the Available and Progressing conditions of a steady cluster
// current with its generation.
func settle(status platformv1.ClusterStatus, generation int64) platformv1.ClusterStatus {
	next := *status.DeepCopy()
	available := lastCondition(status.Conditions, platformv1.ConditionAvailable, metav1.ConditionTrue)
	progressing := lastCondition(status.Conditions, commonv1.ConditionProgressing, metav1.ConditionFalse)
	if progressing.Reason == platformv1.ReasonOlderOperator {
		progressing = metav1.Condition{Reason: reasonInstalled}
	}
	setCondition(&next, platformv1.ConditionAvailable, metav1.ConditionTrue, available.Reason, available.Message, generation)
	setCondition(&next, commonv1.ConditionProgressing, metav1.ConditionFalse, progressing.Reason, progressing.Message, generation)
	return next
}

func lastCondition(conditions []metav1.Condition, conditionType string, value metav1.ConditionStatus) metav1.Condition {
	current := meta.FindStatusCondition(conditions, conditionType)
	if current == nil || current.Status != value {
		return metav1.Condition{Type: conditionType, Status: value, Reason: reasonInstalled}
	}
	return *current
}

// reconcileRelease applies the embedded release: every group, with its
// hooks, then the inventory prune. running is the version the cluster
// records, "" for the install. Nothing but the final status write records the
// embedded version, so an operator that restarts mid-apply starts the apply
// again; applying a group twice changes nothing.
func (r *ClusterReconciler) reconcileRelease(ctx context.Context, cluster platformv1.Cluster, running string) (ctrl.Result, error) {
	vars, err := release.ClusterVars(ctx, r.APIReader, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if release.Uses(r.Bundle, release.VarMasterIPs) && vars[release.VarMasterIPs] == "" {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
			setCondition(s, commonv1.ConditionProgressing, metav1.ConditionTrue, "WaitingForMasterNodes", fmt.Sprintf("no node carries %s=master yet", roles.FabricRoleLabel), cluster.Generation)
		})
	}
	return r.applyRelease(ctx, cluster, running, vars)
}

// applyRelease applies every group of the embedded release with its hooks,
// prunes what the release no longer carries and records the version.
func (r *ClusterReconciler) applyRelease(ctx context.Context, cluster platformv1.Cluster, running string, vars map[string]string) (ctrl.Result, error) {
	installing := running == ""
	reason, message := "Installing", ""
	if !installing {
		reason, message = platformv1.ReasonApplyingRelease, fmt.Sprintf("applying release %s over %s", r.Bundle.Spec.Version, running)
	}
	if err := r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
		setCondition(s, commonv1.ConditionProgressing, metav1.ConditionTrue, reason, message, cluster.Generation)
	}); err != nil {
		return ctrl.Result{}, err
	}
	// The components are written once per attempt: a status write enqueues
	// the cluster again, so an apply that keeps failing the same way must
	// leave the status unchanged and be retried with the error backoff.
	var components []platformv1.ComponentStatus
	report := func(group release.Group, groupErr error) {
		components = append(components, componentStatus(r.Bundle, group, groupErr))
	}
	var err error
	if installing {
		err = release.InstallGroups(ctx, r.Client, r.Bundle, vars, r.Gates, r.Interval, r.GroupTimeout, report, beforeGroupHooks(r.Client), release.SkipHook)
	} else {
		env := r.rolloutEnv()
		err = release.UpgradeGroups(ctx, r.Client, r.Bundle, vars, r.Gates, r.Interval, r.GroupTimeout, report, beforeGroupHooks(r.Client), prepareComponentRollout(env), componentHook(env, cluster))
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctrl.Result{}, err
		}
		if writeErr := r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
			s.Components = components
			setCondition(s, commonv1.ConditionDegraded, metav1.ConditionTrue, "GroupFailed", err.Error(), cluster.Generation)
		}); writeErr != nil {
			return ctrl.Result{}, writeErr
		}
		// The error requeues the cluster with a backoff: the release is
		// applied again until every group is ready.
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.writeStatus(ctx, func(s *platformv1.ClusterStatus) {
		s.Components = components
		s.Version = r.Bundle.Spec.Version
		s.Release = releaseOf(r.Bundle)
		setCondition(s, platformv1.ConditionAvailable, metav1.ConditionTrue, reasonInstalled, "", cluster.Generation)
		setCondition(s, commonv1.ConditionProgressing, metav1.ConditionFalse, reasonInstalled, "", cluster.Generation)
		setCondition(s, commonv1.ConditionDegraded, metav1.ConditionFalse, reasonInstalled, "", cluster.Generation)
	})
}

// releaseOf is what the operator publishes of the release it recorded.
func releaseOf(bundle release.Bundle) *platformv1.ClusterRelease {
	return &platformv1.ClusterRelease{Version: bundle.Spec.Version, K0sVersion: bundle.Spec.K0sVersion, K0sChecksums: maps.Clone(bundle.Spec.K0sChecksums), SupportedOS: slices.Clone(bundle.Spec.SupportedOS)}
}

func componentStatus(bundle release.Bundle, group release.Group, err error) platformv1.ComponentStatus {
	version := bundle.Spec.Version
	for _, component := range bundle.Spec.Components {
		if component.Name == group.Name && component.Version != "" {
			version = component.Version
		}
	}
	status := platformv1.ComponentStatus{Name: group.Name, Version: version, Available: err == nil, Degraded: err != nil}
	if err != nil {
		status.Message = err.Error()
	}
	return status
}

var statusWriteBackoff = wait.Backoff{Steps: 10, Duration: 20 * time.Millisecond, Factor: 1.5, Jitter: 0.1}

func (r *ClusterReconciler) writeStatus(ctx context.Context, mutate func(*platformv1.ClusterStatus)) error {
	return writeClusterStatus(ctx, r.Client, mutate)
}

func writeClusterStatus(ctx context.Context, c client.Client, mutate func(*platformv1.ClusterStatus)) error {
	return retry.OnError(statusWriteBackoff, errors.IsConflict, func() error {
		var current platformv1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		next := *current.Status.DeepCopy()
		next.ObservedGeneration = current.Generation
		mutate(&next)
		next.Conditions = keepAdopted(current.Status.Conditions, next.Conditions)
		if equality.Semantic.DeepEqual(current.Status, next) {
			return nil
		}
		current.Status = next
		return c.Status().Update(ctx, &current)
	})
}

func keepAdopted(live, next []metav1.Condition) []metav1.Condition {
	adopted := meta.FindStatusCondition(live, platformv1.ConditionStorageAdopted)
	proposed := meta.FindStatusCondition(next, platformv1.ConditionStorageAdopted)
	if adopted == nil || adopted.Reason != platformv1.ReasonAdopted || proposed == nil || proposed.Reason == adopted.Reason {
		return next
	}
	kept := slices.Clone(next)
	meta.SetStatusCondition(&kept, *adopted)
	return kept
}

func setCondition(status *platformv1.ClusterStatus, conditionType string, value metav1.ConditionStatus, reason, message string, generation int64) {
	commonv1.SetCondition(&status.Conditions, metav1.Condition{Type: conditionType, Status: value, Reason: reason, Message: message, ObservedGeneration: generation})
}

func (r *ClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&platformv1.Cluster{}).
		Watches(&platformv1.Host{}, enqueueCluster()).
		Watches(&platformv1.Setting{}, enqueueCluster()).
		Watches(&corev1.Node{}, enqueueCluster(), builder.WithPredicates(fabricMasterChange())).
		Complete(r)
}
