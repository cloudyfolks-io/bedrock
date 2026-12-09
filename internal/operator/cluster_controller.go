package operator

import (
	"context"
	"fmt"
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

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

type ClusterReconciler struct {
	Client          client.Client
	APIReader       client.Reader
	Bundle          release.Bundle
	Gates           release.Gates
	Interval        time.Duration
	GroupTimeout    time.Duration
	UpgradeInterval time.Duration
	Exec            execFunc
	Dial            func(ctx context.Context, address string) error
	Recorder        record.EventRecorder
}

func (r *ClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Name != v1alpha1.ClusterName {
		return ctrl.Result{}, nil
	}
	if err := r.ensureRelease(ctx); err != nil {
		return ctrl.Result{}, err
	}
	var cluster v1alpha1.Cluster
	if err := r.APIReader.Get(ctx, req.NamespacedName, &cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	switch route(cluster, r.Bundle.Spec.Version) {
	case routeInstall:
		return r.reconcileInstall(ctx, cluster)
	case routeSteady:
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
	case routeOld:
		return runUpgrade(ctx, r.upgradeEnv(), cluster, oldRole())
	case routeNew:
		if err := ensureOperatorRole(ctx, r.Client, r.Bundle); err != nil {
			return ctrl.Result{}, err
		}
		return runUpgrade(ctx, r.upgradeEnv(), cluster, newRole())
	}
	return ctrl.Result{}, r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
		setCondition(s, v1alpha1.ConditionProgressing, metav1.ConditionFalse, "AwaitingUpgrade", fmt.Sprintf("desired %s, embedded %s", cluster.Spec.DesiredVersion, r.Bundle.Spec.Version), cluster.Generation)
	})
}

func (r *ClusterReconciler) upgradeEnv() upgradeEnv {
	return upgradeEnv{Client: r.Client, APIReader: r.APIReader, Bundle: r.Bundle, Interval: r.UpgradeInterval, Exec: r.Exec, Gates: r.Gates, PollInterval: r.Interval, GroupTimeout: r.GroupTimeout, Dial: r.Dial}
}

func (r *ClusterReconciler) reconcileSteady(ctx context.Context, cluster v1alpha1.Cluster) error {
	if err := r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
		*s = settle(*s, cluster.Generation)
	}); err != nil {
		return err
	}
	action := cluster.Spec.Upgrade.Action
	if action == "" {
		return nil
	}
	return answerAction(ctx, r.Client, cluster, func(s v1alpha1.ClusterStatus) v1alpha1.ClusterStatus {
		return ignoreAction(s, fmt.Sprintf("%s ignored: no upgrade in progress", action), cluster.Generation)
	})
}

func (r *ClusterReconciler) reconcileInstall(ctx context.Context, cluster v1alpha1.Cluster) (ctrl.Result, error) {
	if cluster.Status.Phase == v1alpha1.PhaseFailed && cluster.Spec.Upgrade.Action != v1alpha1.UpgradeActionResume {
		return ctrl.Result{}, nil
	}
	if cluster.Spec.Upgrade.Action == v1alpha1.UpgradeActionResume {
		if err := clearAction(ctx, r.Client, cluster); err != nil {
			return ctrl.Result{}, err
		}
	}
	vars, err := release.Vars(ctx, r.APIReader, cluster.Spec.API.VIP)
	if err != nil {
		return ctrl.Result{}, err
	}
	vars = release.WithPodMTU(vars, cluster.Spec.PodMTU)
	if release.Uses(r.Bundle, release.VarMasterIPs) && vars[release.VarMasterIPs] == "" {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
			setCondition(s, v1alpha1.ConditionProgressing, metav1.ConditionTrue, "WaitingForMasterNodes", fmt.Sprintf("no node carries %s=master yet", roles.FabricRoleLabel), cluster.Generation)
		})
	}
	return ctrl.Result{}, r.install(ctx, cluster.Generation, vars)
}

func (r *ClusterReconciler) install(ctx context.Context, generation int64, vars map[string]string) error {
	if err := r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
		s.Phase = v1alpha1.PhaseComponents
		s.Components = nil
		setCondition(s, v1alpha1.ConditionProgressing, metav1.ConditionTrue, "Installing", "", generation)
	}); err != nil {
		return err
	}
	report := func(group release.Group, groupErr error) {
		if err := r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
			s.Components = append(s.Components, componentStatus(r.Bundle, group, groupErr))
		}); err != nil {
			ctrl.LoggerFrom(ctx).Error(err, "write component status", "component", group.Name)
		}
	}
	err := release.InstallGroups(ctx, r.Client, r.Bundle, vars, r.Gates, r.Interval, r.GroupTimeout, report, beforeGroupHooks(r.Client), release.SkipHook)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
			s.Phase = v1alpha1.PhaseFailed
			setCondition(s, v1alpha1.ConditionDegraded, metav1.ConditionTrue, "GroupFailed", err.Error(), generation)
			setCondition(s, v1alpha1.ConditionProgressing, metav1.ConditionFalse, "GroupFailed", "", generation)
		})
	}
	return r.writeStatus(ctx, func(s *v1alpha1.ClusterStatus) {
		s.Version = r.Bundle.Spec.Version
		s.Phase = v1alpha1.PhaseIdle
		setCondition(s, v1alpha1.ConditionAvailable, metav1.ConditionTrue, "Installed", "", generation)
		setCondition(s, v1alpha1.ConditionProgressing, metav1.ConditionFalse, "Installed", "", generation)
		setCondition(s, v1alpha1.ConditionDegraded, metav1.ConditionFalse, "Installed", "", generation)
	})
}

func componentStatus(bundle release.Bundle, group release.Group, err error) v1alpha1.ComponentStatus {
	version := bundle.Spec.Version
	for _, component := range bundle.Spec.Components {
		if component.Name == group.Name && component.Version != "" {
			version = component.Version
		}
	}
	status := v1alpha1.ComponentStatus{Name: group.Name, Version: version, Available: err == nil, Degraded: err != nil}
	if err != nil {
		status.Message = err.Error()
	}
	return status
}

func (r *ClusterReconciler) ensureRelease(ctx context.Context) error {
	name := r.Bundle.Spec.Version
	var existing v1alpha1.Release
	err := r.Client.Get(ctx, client.ObjectKey{Name: name}, &existing)
	if errors.IsNotFound(err) {
		created := &v1alpha1.Release{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{v1alpha1.LabelKind: "Release", v1alpha1.LabelName: name}}, Spec: r.Bundle.Spec}
		if err := r.Client.Create(ctx, created); err != nil {
			return err
		}
		existing = *created
	} else if err != nil {
		return err
	}
	next := existing.Status
	next.ObservedGeneration = existing.Generation
	if equality.Semantic.DeepEqual(existing.Spec, r.Bundle.Spec) {
		v1alpha1.SetCondition(&next.Conditions, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionTrue, Reason: "Embedded", ObservedGeneration: existing.Generation})
	} else {
		v1alpha1.SetCondition(&next.Conditions, metav1.Condition{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "SpecMismatch", Message: "release object differs from the embedded release", ObservedGeneration: existing.Generation})
	}
	if equality.Semantic.DeepEqual(existing.Status, next) {
		return nil
	}
	existing.Status = next
	return r.Client.Status().Update(ctx, &existing)
}

func clearAction(ctx context.Context, c client.Client, cluster v1alpha1.Cluster) error {
	return retry.OnError(statusWriteBackoff, errors.IsConflict, func() error {
		var current v1alpha1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.ClusterName}, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.Spec.Upgrade.Action != cluster.Spec.Upgrade.Action {
			return nil
		}
		cleared := current.DeepCopy()
		cleared.Spec.Upgrade.Action = ""
		return c.Patch(ctx, cleared, client.MergeFromWithOptions(&current, client.MergeFromWithOptimisticLock{}))
	})
}

var statusWriteBackoff = wait.Backoff{Steps: 10, Duration: 20 * time.Millisecond, Factor: 1.5, Jitter: 0.1}

func (r *ClusterReconciler) writeStatus(ctx context.Context, mutate func(*v1alpha1.ClusterStatus)) error {
	return writeClusterStatus(ctx, r.Client, mutate)
}

func writeClusterStatus(ctx context.Context, c client.Client, mutate func(*v1alpha1.ClusterStatus)) error {
	return retry.OnError(statusWriteBackoff, errors.IsConflict, func() error {
		var current v1alpha1.Cluster
		if err := c.Get(ctx, client.ObjectKey{Name: v1alpha1.ClusterName}, &current); err != nil {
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
	adopted := meta.FindStatusCondition(live, v1alpha1.ConditionStorageAdopted)
	proposed := meta.FindStatusCondition(next, v1alpha1.ConditionStorageAdopted)
	if adopted == nil || adopted.Reason != v1alpha1.ReasonAdopted || proposed == nil || proposed.Reason == adopted.Reason {
		return next
	}
	kept := slices.Clone(next)
	meta.SetStatusCondition(&kept, *adopted)
	return kept
}

func setCondition(status *v1alpha1.ClusterStatus, conditionType string, value metav1.ConditionStatus, reason, message string, generation int64) {
	v1alpha1.SetCondition(&status.Conditions, metav1.Condition{Type: conditionType, Status: value, Reason: reason, Message: message, ObservedGeneration: generation})
}

func (r *ClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.Cluster{}).
		Watches(&v1alpha1.NodeUpgrade{}, enqueueCluster()).
		Watches(&v1alpha1.Host{}, enqueueCluster()).
		Watches(&v1alpha1.Setting{}, enqueueCluster()).
		Watches(&corev1.Node{}, enqueueCluster(), builder.WithPredicates(fabricMasterChange())).
		Complete(r)
}
