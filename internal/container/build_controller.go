package container

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	buildObserveInterval = 15 * time.Second
	buildGateRetry       = 30 * time.Second
)

type BuildReconciler struct {
	Client  client.Client
	Secrets client.Reader
	Scheme  *runtime.Scheme
	Now     func() time.Time
}

func (r *BuildReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *BuildReconciler) resolver() BuildResolver {
	return BuildResolver{Client: r.Client, Secrets: r.Secrets}
}

func (r *BuildReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var b computev1.Build
	if err := r.Client.Get(ctx, req.NamespacedName, &b); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if IsTerminalBuildPhase(b.Status.Phase) {
		return ctrl.Result{}, nil
	}
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: b.Namespace}, &ns); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !b.DeletionTimestamp.IsZero() {
		// A finalizer of a user keeps the object, and the Job runs on.
		if !commonv1.Suspended(&ns) {
			return ctrl.Result{}, nil
		}
		job, err := r.jobOf(ctx, b)
		if errors.As(err, new(nameConflict)) {
			return ctrl.Result{}, nil
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.stopJob(ctx, job)
	}
	job, err := r.jobOf(ctx, b)
	var conflict nameConflict
	if errors.As(err, &conflict) {
		return r.report(ctx, b, gateOf(ReasonNameConflict, "%s", conflict.Error()), BuildDecision{}, "", false, buildGateRetry, nil)
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	if commonv1.Suspended(&ns) && (job == nil || !jobFinished(*job)) {
		return r.halt(ctx, b, job)
	}
	if job == nil && b.Status.JobName == "" {
		gate, created, problems, err := r.start(ctx, b)
		if err != nil {
			return ctrl.Result{}, err
		}
		if gate != nil {
			return r.report(ctx, b, gate, BuildDecision{}, "", false, buildGateRetry, problems)
		}
		return r.observe(ctx, b, created, created != nil, problems)
	}
	return r.observe(ctx, b, job, job != nil, nil)
}

// halt fails a Build of a suspended project. A Job cannot pause and start again
// where it was.
func (r *BuildReconciler) halt(ctx context.Context, b computev1.Build, job *batchv1.Job) (ctrl.Result, error) {
	if err := r.stopJob(ctx, job); err != nil {
		logf.FromContext(ctx).Error(err, "cannot stop the job of the build", "build", client.ObjectKeyFromObject(&b))
		return r.report(ctx, b, gateOf(ReasonApplyFailed, "the job of the build of the suspended project cannot be stopped"), BuildDecision{}, "", job != nil, buildGateRetry, nil)
	}
	now := r.now()
	decision := BuildDecision{Phase: computev1.BuildPhaseFailed, Reason: commonv1.ReasonProjectSuspended, Message: "the project is suspended", FinishedAt: &now}
	if job != nil {
		decision.StartedAt = timeOf(job.Status.StartTime)
	}
	return r.report(ctx, b, nil, decision, b.Status.JobName, job != nil, 0, nil)
}

func (r *BuildReconciler) jobOf(ctx context.Context, b computev1.Build) (*batchv1.Job, error) {
	var job batchv1.Job
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: b.Namespace, Name: b.Name}, &job)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !metav1.IsControlledBy(&job, &b) {
		return nil, nameConflict{Kind: "Job", Name: job.Name}
	}
	return &job, nil
}

func (r *BuildReconciler) start(ctx context.Context, b computev1.Build) (*Gate, *batchv1.Job, []string, error) {
	var ns corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: b.Namespace}, &ns); err != nil {
		return nil, nil, nil, err
	}
	labels, ok := BuildOwnerLabels(b.Name, ns)
	if !ok {
		return gateOf(ReasonNotInProject, "the namespace is not a project namespace"), nil, nil, nil
	}
	in, gate, err := r.resolver().Resolve(ctx, b, labels)
	if err != nil || gate != nil {
		return gate, nil, in.MirrorProblems, err
	}
	rendered, err := RenderBuild(in)
	if err != nil {
		return gateOf(ReasonInvalidSpec, "%s", err.Error()), nil, in.MirrorProblems, nil
	}
	job, gate, err := r.create(ctx, rendered)
	return gate, job, in.MirrorProblems, err
}

func (r *BuildReconciler) create(ctx context.Context, rendered Rendered) (*batchv1.Job, *Gate, error) {
	err := r.applyRendered(ctx, rendered)
	var conflict nameConflict
	switch {
	case errors.As(err, &conflict):
		return nil, gateOf(ReasonNameConflict, "%s", conflict.Error()), nil
	case apierrors.IsInvalid(err) || apierrors.IsForbidden(err):
		logf.FromContext(ctx).Error(err, "the cluster refused an object of the build", "object", rendered.Job.GetName())
		return nil, gateOf(ReasonApplyFailed, "the cluster refused an object of the build"), nil
	case err != nil:
		return nil, nil, err
	}
	var job batchv1.Job
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(rendered.Job.Object, &job); err != nil {
		return nil, nil, err
	}
	return &job, nil, nil
}

func (r *BuildReconciler) applyRendered(ctx context.Context, rendered Rendered) error {
	if rendered.ConfigMap != nil {
		if err := r.applyOwnedConfigMap(ctx, rendered.ConfigMap); err != nil {
			return fmt.Errorf("apply the build config: %w", err)
		}
	}
	err := r.Client.Create(ctx, rendered.Job.DeepCopy(), client.FieldOwner(computev1.ContainerFieldManager))
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func (r *BuildReconciler) applyOwnedConfigMap(ctx context.Context, desired *unstructured.Unstructured) error {
	reader := r.Secrets
	if reader == nil {
		reader = r.Client
	}
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(desired.GroupVersionKind())
	err := reader.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if err == nil && !controlledBy(existing, desired) {
		return nameConflict{Kind: desired.GetKind(), Name: desired.GetName()}
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return ssa.Apply(ctx, r.Client, desired, computev1.ContainerFieldManager)
}

func (r *BuildReconciler) observe(ctx context.Context, b computev1.Build, job *batchv1.Job, jobExists bool, problems []string) (ctrl.Result, error) {
	pods, err := r.podsOf(ctx, b, job)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := r.now()
	decision := DecideBuild(BuildObservation{Job: job, Pods: pods, Now: now, JobMissingSince: JobMissingSince(b)})
	if decision.Phase == computev1.BuildPhaseSucceeded && decision.Digest == "" && r.Secrets != nil {
		// The status of a finished Build is final, so read the pods once
		// more without the cache before the digest is given up.
		if live, err := r.podsFrom(ctx, r.Secrets, b, job); err == nil {
			decision.Digest, decision.Commit = ReportedDigest(live), cmp.Or(decision.Commit, ReportedCommit(live))
		}
	}
	if err := r.writeStatus(ctx, b, nil, decision, b.Name, jobExists, problems); err != nil {
		return ctrl.Result{}, fmt.Errorf("write the build status: %w", err)
	}
	if decision.Terminal() {
		return ctrl.Result{}, r.stopJob(ctx, job)
	}
	return ctrl.Result{RequeueAfter: buildObserveInterval}, nil
}

func (r *BuildReconciler) report(ctx context.Context, b computev1.Build, gate *Gate, decision BuildDecision, jobName string, jobExists bool, after time.Duration, problems []string) (ctrl.Result, error) {
	if err := r.writeStatus(ctx, b, gate, decision, jobName, jobExists, problems); err != nil {
		return ctrl.Result{}, fmt.Errorf("write the build status: %w", err)
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

func (r *BuildReconciler) podsOf(ctx context.Context, b computev1.Build, job *batchv1.Job) ([]corev1.Pod, error) {
	if job == nil {
		return nil, nil
	}
	return r.podsFrom(ctx, r.Client, b, job)
}

func (r *BuildReconciler) podsFrom(ctx context.Context, reader client.Reader, b computev1.Build, job *batchv1.Job) ([]corev1.Pod, error) {
	var list corev1.PodList
	if err := reader.List(ctx, &list, client.InNamespace(b.Namespace), client.MatchingLabels(BuildSelectorLabels(b.Name))); err != nil {
		return nil, err
	}
	return slices.DeleteFunc(list.Items, func(pod corev1.Pod) bool { return !metav1.IsControlledBy(&pod, job) }), nil
}

func (r *BuildReconciler) stopJob(ctx context.Context, job *batchv1.Job) error {
	if job == nil || jobFinished(*job) {
		return nil
	}
	err := r.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
	return client.IgnoreNotFound(err)
}

func jobFinished(job batchv1.Job) bool {
	for _, condition := range job.Status.Conditions {
		if (condition.Type == batchv1.JobComplete || condition.Type == batchv1.JobFailed) && condition.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

func (r *BuildReconciler) writeStatus(ctx context.Context, b computev1.Build, gate *Gate, decision BuildDecision, jobName string, jobExists bool, problems []string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current computev1.Build
		if err := r.Client.Get(ctx, client.ObjectKeyFromObject(&b), &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if IsTerminalBuildPhase(current.Status.Phase) {
			return nil
		}
		desired := current.DeepCopy()
		desired.Status = BuildStatusOf(current, gate, decision, jobNameOf(current, jobName), jobExists, r.now())
		if len(problems) > 0 {
			desired.Status.Conditions = withMirrorCondition(desired.Status.Conditions, MirrorCondition(problems, current.Generation, r.now()))
		}
		if equality.Semantic.DeepEqual(current.Status, desired.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, desired, client.FieldOwner(computev1.ContainerFieldManager))
	})
}

func jobNameOf(current computev1.Build, proposed string) string {
	if current.Status.JobName != "" {
		return current.Status.JobName
	}
	return proposed
}

func withMirrorCondition(conditions []metav1.Condition, mirror metav1.Condition) []metav1.Condition {
	kept := slices.DeleteFunc(slices.Clone(conditions), func(c metav1.Condition) bool { return c.Type == ConditionRegistryMirrors })
	return append(kept, mirror)
}
