package tenancy

import (
	"context"
	"fmt"
	"strings"

	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/component-helpers/auth/rbac/validation"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

var roleGVK = iamv1.GroupVersion.WithKind("Role")

const (
	listedRefusals = 5
	// The check holds one part in memory for each apiGroup, resource, verb
	// and resourceName of a rule together.
	maxRuleParts      = 4096
	maxRefusalMessage = 1024
)

// RoleReconciler makes the ClusterRole of a custom role. The operator may
// write any rule, so this check is the limit of what a tenant can grant.
type RoleReconciler struct {
	Client client.Client
	Reader client.Reader
}

func (r *RoleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var role iamv1.Role
	if err := r.Reader.Get(ctx, req.NamespacedName, &role); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !role.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var ceiling rbacv1.ClusterRole
	if err := r.Client.Get(ctx, client.ObjectKey{Name: iamv1.RoleProjectEditor}, &ceiling); client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	ready, err := r.ensureClusterRole(ctx, role, ceiling.Rules)
	r.writeStatus(ctx, role, ready)
	return ctrl.Result{}, err
}

func (r *RoleReconciler) ensureClusterRole(ctx context.Context, role iamv1.Role, ceiling []rbacv1.PolicyRule) (metav1.Condition, error) {
	condition := func(status metav1.ConditionStatus, reason, message string) metav1.Condition {
		return conditionOn(role.Generation, commonv1.ConditionReady, status, reason, message)
	}
	desired := DesiredClusterRole(role)
	if refusal := refusal(ceiling, role.Spec.Rules); refusal != "" {
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, &desired)); err != nil {
			return condition(metav1.ConditionFalse, ReasonApplyFailed, err.Error()), err
		}
		return condition(metav1.ConditionFalse, ReasonRuleNotAllowed, refusal), nil
	}
	if err := ssa.Apply(ctx, r.Client, WithOwner(&desired, &role, roleGVK), iamv1.TenancyFieldManager); err != nil {
		return condition(metav1.ConditionFalse, ReasonApplyFailed, err.Error()), err
	}
	return condition(metav1.ConditionTrue, ReasonApplied, ""), nil
}

// DesiredClusterRole holds the rules of a custom role. It has no label of the
// Role, so that no label of a tenant aggregates it into another ClusterRole.
func DesiredClusterRole(role iamv1.Role) rbacv1.ClusterRole {
	return rbacv1.ClusterRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.CustomClusterRole(role.Name), Labels: map[string]string{commonv1.LabelKind: roleGVK.Kind, commonv1.LabelName: role.Name}},
		Rules:      role.Spec.Rules,
	}
}

// refusal says why the rules are not allowed. It is empty for allowed rules.
func refusal(ceiling, rules []rbacv1.PolicyRule) string {
	if parts := ruleParts(rules); parts > maxRuleParts {
		return fmt.Sprintf("the rules name %d combinations of apiGroup, resource, verb and resourceName, the limit is %d", parts, maxRuleParts)
	}
	if refused := refusedRules(ceiling, rules); len(refused) > 0 {
		return refusalMessage(refused)
	}
	return ""
}

func ruleParts(rules []rbacv1.PolicyRule) int {
	parts := 0
	for _, rule := range rules {
		parts += len(rule.APIGroups) * len(rule.Resources) * len(rule.Verbs) * max(1, len(rule.ResourceNames))
	}
	return parts
}

// refusedRules returns the parts of the rules that the ceiling does not have.
func refusedRules(ceiling, rules []rbacv1.PolicyRule) []rbacv1.PolicyRule {
	_, refused := validation.Covers(ceiling, rules)
	return refused
}

func refusalMessage(refused []rbacv1.PolicyRule) string {
	named := []string{}
	for _, rule := range refused[:min(len(refused), listedRefusals)] {
		text := strings.Join(rule.Verbs, ",") + " " + strings.Join(rule.Resources, ",")
		if group := strings.Join(rule.APIGroups, ","); group != "" {
			text += "." + group
		}
		named = append(named, text)
	}
	message := "the project role editor does not have: " + strings.Join(named, "; ")
	if rest := len(refused) - len(named); rest > 0 {
		message += fmt.Sprintf("; and %d more", rest)
	}
	// A status with a longer message than the API allows is not written.
	return strings.ToValidUTF8(message[:min(len(message), maxRefusalMessage)], "")
}

func (r *RoleReconciler) writeStatus(ctx context.Context, role iamv1.Role, ready metav1.Condition) {
	body := iamv1.Role{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: roleGVK.Kind},
		ObjectMeta: metav1.ObjectMeta{Name: role.Name},
		Status: iamv1.RoleStatus{CommonStatus: commonv1.CommonStatus{
			ObservedGeneration: role.Generation,
			Conditions:         withConditions(role.Status.Conditions, ready),
		}},
	}
	if err := ssa.ApplyStatus(ctx, r.Client, &body, iamv1.TenancyFieldManager); err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "write the role status", "role", role.Name)
	}
}

func (r *RoleReconciler) allRoles(ctx context.Context, _ client.Object) []reconcile.Request {
	var roles iamv1.RoleList
	if err := r.Client.List(ctx, &roles); err != nil {
		logf.FromContext(ctx).Error(err, "list the roles")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(roles.Items))
	for _, role := range roles.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&role)})
	}
	return requests
}

func isCeiling(obj client.Object) bool {
	return obj.GetName() == iamv1.RoleProjectEditor
}

func (r *RoleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("role").
		For(&iamv1.Role{}).
		Owns(&rbacv1.ClusterRole{}).
		Watches(&rbacv1.ClusterRole{}, handler.EnqueueRequestsFromMapFunc(r.allRoles), builder.WithPredicates(predicate.NewPredicateFuncs(isCeiling))).
		Complete(r)
}
