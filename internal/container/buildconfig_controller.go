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

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// BuildConfigReconciler keeps the history of a BuildConfig inside its limits.
// It deletes only finished Builds that carry the name and the UID of the
// BuildConfig. A Build that still runs is never deleted.
type BuildConfigReconciler struct {
	Client client.Client
}

func (r *BuildConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var config v1alpha1.BuildConfig
	if err := r.Client.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var builds v1alpha1.BuildList
	if err := r.Client.List(ctx, &builds, client.InNamespace(config.Namespace), client.MatchingLabels{v1alpha1.LabelBuildConfig: config.Name}); err != nil {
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
func BuildsBeyondHistory(config v1alpha1.BuildConfig, builds []v1alpha1.Build) []v1alpha1.Build {
	limits := map[string]int32{
		v1alpha1.BuildPhaseSucceeded: historyLimit(config.Spec.SuccessfulBuildsHistoryLimit, v1alpha1.DefaultSuccessfulBuildsHistoryLimit),
		v1alpha1.BuildPhaseFailed:    historyLimit(config.Spec.FailedBuildsHistoryLimit, v1alpha1.DefaultFailedBuildsHistoryLimit),
	}
	byPhase := map[string][]v1alpha1.Build{}
	for _, build := range builds {
		if !ownedByConfig(build, config) || !build.DeletionTimestamp.IsZero() || !IsTerminalBuildPhase(build.Status.Phase) {
			continue
		}
		byPhase[build.Status.Phase] = append(byPhase[build.Status.Phase], build)
	}
	var beyond []v1alpha1.Build
	for _, phase := range []string{v1alpha1.BuildPhaseSucceeded, v1alpha1.BuildPhaseFailed} {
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

func ownedByConfig(build v1alpha1.Build, config v1alpha1.BuildConfig) bool {
	return build.Namespace == config.Namespace &&
		build.Labels[v1alpha1.LabelBuildConfig] == config.Name &&
		build.Annotations[v1alpha1.AnnotationBuildConfigUID] == string(config.UID)
}

func newestFirst(a, b v1alpha1.Build) int {
	if order := b.CreationTimestamp.Compare(a.CreationTimestamp.Time); order != 0 {
		return order
	}
	return cmp.Compare(b.Name, a.Name)
}

func (r *BuildConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("buildconfig").
		For(&v1alpha1.BuildConfig{}).
		Watches(&v1alpha1.Build{}, handler.EnqueueRequestsFromMapFunc(configOfBuild)).
		Complete(r)
}

func configOfBuild(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[v1alpha1.LabelBuildConfig]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}
