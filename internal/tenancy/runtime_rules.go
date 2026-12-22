package tenancy

import (
	"context"

	corev1 "k8s.io/api/core/v1"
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
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	// SettingRuntimeClass mirrors container.RuntimeSetting; the container package imports tenancy through proxy.
	SettingRuntimeClass       = "container.runtime-class"
	RuntimeRulesConfigMapName = "tenant-runtime-rules"
	systemNamespace           = "bedrock-system"
)

// RequiredRuntimeClass is the RuntimeClass that a tenant pod must use. The value none requires none.
func RequiredRuntimeClass(value string) string {
	if value == "none" {
		return ""
	}
	return value
}

// RuntimeRulesReconciler writes the parameter of the tenant runtime policies in 40-workload-policies.yaml.
type RuntimeRulesReconciler struct {
	Client client.Client
}

func (r *RuntimeRulesReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return reconcile.Result{}, err
	}
	config := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      RuntimeRulesConfigMapName,
			Namespace: systemNamespace,
			Labels:    map[string]string{commonv1.LabelKind: "ConfigMap", commonv1.LabelName: RuntimeRulesConfigMapName},
		},
		Data: map[string]string{"runtimeClass": RequiredRuntimeClass(values[SettingRuntimeClass])},
	}
	return reconcile.Result{}, ssa.Apply(ctx, r.Client, config, iamv1.TenancyFieldManager)
}

func toRuntimeRules(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: systemNamespace, Name: RuntimeRulesConfigMapName}}}
}

func (r *RuntimeRulesReconciler) SetupWithManager(mgr ctrl.Manager) error {
	setting := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == SettingRuntimeClass })
	ours := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetNamespace() == systemNamespace && obj.GetName() == RuntimeRulesConfigMapName
	})
	// The policies allow every pod while the ConfigMap is missing, and a fresh cluster has neither the
	// Setting nor the ConfigMap, so no watch event would ever write it: reconcile once at start.
	start := make(chan event.GenericEvent, 1)
	start <- event.GenericEvent{Object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: systemNamespace, Name: RuntimeRulesConfigMapName}}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenancy-runtime-rules").
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(toRuntimeRules), builder.WithPredicates(setting)).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(toRuntimeRules), builder.WithPredicates(ours)).
		WatchesRawSource(source.Channel(start, handler.EnqueueRequestsFromMapFunc(toRuntimeRules))).
		Complete(r)
}
