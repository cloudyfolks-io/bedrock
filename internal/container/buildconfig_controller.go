package container

import (
	"cmp"
	"context"
	"slices"

	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

// BuildConfigReconciler keeps the history of a BuildConfig inside its limits.
// It deletes only finished Builds that carry the name and the UID of the
// BuildConfig. A Build that still runs is never deleted.
type BuildConfigReconciler struct {
	Client client.Client
}

func (r *BuildConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var config computev1.BuildConfig
	if err := r.Client.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var builds computev1.BuildList
	if err := r.Client.List(ctx, &builds, client.InNamespace(config.Namespace), client.MatchingLabels{computev1.LabelBuildConfig: config.Name}); err != nil {
		return ctrl.Result{}, err
	}
	for _, build := range BuildsBeyondHistory(config, builds.Items) {
		// The UID precondition keeps a Build of the same name that was
		// made after the list.
		err := r.Client.Delete(ctx, &build, client.Preconditions{UID: &build.UID})
		if client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

// BuildsBeyondHistory returns the finished Builds of the BuildConfig that are
// older than its history limits, oldest last.
func BuildsBeyondHistory(config computev1.BuildConfig, builds []computev1.Build) []computev1.Build {
	limits := map[string]int32{
		computev1.BuildPhaseSucceeded: historyLimit(config.Spec.SuccessfulBuildsHistoryLimit, computev1.DefaultSuccessfulBuildsHistoryLimit),
		computev1.BuildPhaseFailed:    historyLimit(config.Spec.FailedBuildsHistoryLimit, computev1.DefaultFailedBuildsHistoryLimit),
	}
	byPhase := map[string][]computev1.Build{}
	for _, build := range builds {
		if !ownedByConfig(build, config) || !build.DeletionTimestamp.IsZero() || !IsTerminalBuildPhase(build.Status.Phase) {
			continue
		}
		byPhase[build.Status.Phase] = append(byPhase[build.Status.Phase], build)
	}
	var beyond []computev1.Build
	for _, phase := range []string{computev1.BuildPhaseSucceeded, computev1.BuildPhaseFailed} {
		finished := byPhase[phase]
		slices.SortFunc(finished, newestFirst)
		if limit := int(limits[phase]); len(finished) > limit {
			beyond = append(beyond, finished[limit:]...)
		}
	}
	return beyond
}

func historyLimit(value *int32, fallback int32) int32 {
	if value == nil {
		return fallback
	}
	return max(*value, 0)
}

func ownedByConfig(build computev1.Build, config computev1.BuildConfig) bool {
	return build.Namespace == config.Namespace &&
		build.Labels[computev1.LabelBuildConfig] == config.Name &&
		build.Annotations[computev1.AnnotationBuildConfigUID] == string(config.UID)
}

func newestFirst(a, b computev1.Build) int {
	if order := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); order != 0 {
		return order
	}
	return cmp.Compare(b.Name, a.Name)
}

func (r *BuildConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("buildconfig").
		For(&computev1.BuildConfig{}).
		Watches(&computev1.Build{}, handler.EnqueueRequestsFromMapFunc(configOfBuild)).
		Complete(r)
}

func configOfBuild(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[computev1.LabelBuildConfig]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}
