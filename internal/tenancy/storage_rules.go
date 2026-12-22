package tenancy

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const StorageRulesConfigMapName = "tenant-storage-rules"

// StorageRulesReconciler writes the parameter of the policy in 45-storage-class-policy.yaml.
type StorageRulesReconciler struct {
	Client client.Client
}

func openClasses(classes []storagev1.StorageClass) string {
	var names []string
	for _, class := range classes {
		if class.Labels[bedrockstoragev1.LabelOpenStorageClass] == "true" {
			names = append(names, class.Name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

func (r *StorageRulesReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	var classes storagev1.StorageClassList
	if err := r.Client.List(ctx, &classes); err != nil {
		return reconcile.Result{}, err
	}
	config := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      StorageRulesConfigMapName,
			Namespace: systemNamespace,
			Labels:    map[string]string{commonv1.LabelKind: "ConfigMap", commonv1.LabelName: StorageRulesConfigMapName},
		},
		Data: map[string]string{"openClasses": openClasses(classes.Items)},
	}
	return reconcile.Result{}, ssa.Apply(ctx, r.Client, config, iamv1.TenancyFieldManager)
}

func toStorageRules(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: systemNamespace, Name: StorageRulesConfigMapName}}}
}

func (r *StorageRulesReconciler) SetupWithManager(mgr ctrl.Manager) error {
	ours := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == systemNamespace && obj.GetName() == StorageRulesConfigMapName
	})
	// A cluster with no StorageClass sends no event, and the policy refuses
	// while the ConfigMap is missing: reconcile once at start.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: systemNamespace, Name: StorageRulesConfigMapName}}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenancy-storage-rules").
		Watches(&storagev1.StorageClass{}, handler.EnqueueRequestsFromMapFunc(toStorageRules)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(toStorageRules), builder.WithPredicates(ours)).
		WatchesRawSource(source.Channel(start, handler.EnqueueRequestsFromMapFunc(toStorageRules))).
		Complete(r)
}
