package images

import (
	"cmp"
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

// reconcileSubject reads the events of claims with events, which has no cache.
func reconcileSubject(ctx context.Context, c client.Client, events client.Reader, s Subject, prev computev1.ImageStatus, now time.Time) (Plan, error) {
	if s.Kind == KindClusterImage {
		present, err := catalogNamespaceExists(ctx, c)
		if err != nil {
			return Plan{}, err
		}
		if !present {
			return pending(computev1.ImagePhasePending, ReasonCatalogNamespaceMissing, "namespace "+CatalogNamespace+" does not exist", 30*time.Second), nil
		}
	}
	pem, err := AdditionalCAPEM(ctx, c)
	if err != nil {
		return Plan{}, err
	}
	conflict, err := syncAdditionalCA(ctx, c, s.Namespace, pem)
	if err != nil {
		return Plan{}, err
	}
	s.ExtraCA = pem != "" && conflict == ""
	s.RegistryCA, err = syncRegistryCA(ctx, c, s)
	if errors.Is(err, ErrForeignConfigMap) {
		return pending(computev1.ImagePhasePending, ReasonApplyFailed, err.Error(), 30*time.Second), nil
	}
	if err != nil {
		return Plan{}, err
	}
	if s.Hosted, err = fromHostedRegistry(ctx, c, s.Spec); err != nil {
		return Plan{}, err
	}
	host, err := PlatformHost(ctx, c)
	if err != nil {
		return Plan{}, err
	}
	world, err := Observe(ctx, c, s, prev, host)
	if err != nil {
		return Plan{}, err
	}
	plan := Decide(s, world, now)
	if plan, err = heldByQuota(ctx, events, world, plan); err != nil {
		return Plan{}, err
	}
	plan.Result.AdditionalCAConflict = conflict
	if err := Execute(ctx, c, plan); err != nil {
		failure := Result{Phase: computev1.ImagePhaseFailed, Reason: ReasonApplyFailed, Message: err.Error(), AdditionalCAConflict: conflict}
		plan.Result = keepPrevious(failure, prev)
		return plan, err
	}
	for _, obj := range plan.Create {
		// The quota of the project can refuse the claim; the image stays usable
		// for plain disks.
		if err := c.Create(ctx, obj.DeepCopy()); client.IgnoreAlreadyExists(err) != nil {
			ctrl.LoggerFrom(ctx).Error(err, "create the source claim of encrypted disks", "claim", obj.GetName())
			plan.Requeue = cmp.Or(plan.Requeue, pruneRetry)
		}
	}
	return plan, nil
}

// heldByQuota says on the image that the quota of the project refuses a claim
// of its import.
func heldByQuota(ctx context.Context, events client.Reader, w World, plan Plan) (Plan, error) {
	unfinished := plan.Result.Phase == computev1.ImagePhasePending || plan.Result.Phase == computev1.ImagePhaseImporting
	if w.DataVolume == nil || len(plan.Delete) > 0 || !unfinished {
		return plan, nil
	}
	refused, err := storagequota.OfClaim(ctx, events, w.DataVolume)
	if err != nil || refused == "" {
		return plan, err
	}
	plan.Result.Phase, plan.Result.Reason, plan.Result.Message = computev1.ImagePhasePending, ReasonQuotaExceeded, refused
	plan.Requeue = cmp.Or(plan.Requeue, 30*time.Second)
	return plan, nil
}

func catalogNamespaceExists(ctx context.Context, c client.Reader) (bool, error) {
	var namespace corev1.Namespace
	err := c.Get(ctx, client.ObjectKey{Name: CatalogNamespace}, &namespace)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func tenantOf(ns corev1.Namespace) (tenant, project string) {
	return ns.Labels[commonv1.LabelTenant], ns.Labels[commonv1.LabelProject]
}

func writeStatus[T client.Object](ctx context.Context, c client.Client, obj T, statusOf func(T) *computev1.ImageStatus, result Result, now time.Time) error {
	key := client.ObjectKeyFromObject(obj)
	uid, generation := obj.GetUID(), obj.GetGeneration()
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := obj.DeepCopyObject().(T)
		if err := c.Get(ctx, key, current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.GetUID() != uid || current.GetGeneration() != generation || !current.GetDeletionTimestamp().IsZero() {
			return nil
		}
		status := statusOf(current)
		next := BuildStatus(*status, generation, result, metav1.NewTime(now))
		if equality.Semantic.DeepEqual(*status, next) {
			return nil
		}
		*status = next
		return c.Status().Update(ctx, current, client.FieldOwner(computev1.ImagesFieldManager))
	})
}
