package tenancy

import (
	"context"
	"errors"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

func quotaStep(decision Decision, applyErr error) Step {
	switch {
	case !decision.QuotaAllowed:
		return Step{Reason: decision.Reason, Message: decision.Message}
	case applyErr != nil && isQuotaUnavailable(applyErr):
		return Step{Reason: ReasonQuotaUnavailable, Message: "the ApplicationAwareResourceQuota CRD is not installed yet"}
	case applyErr != nil:
		return failedStep(applyErr)
	}
	return Step{Ready: true, Reason: ReasonApplied}
}

func accessStep(missing []string, err error) Step {
	if err != nil {
		return failedStep(err)
	}
	if len(missing) > 0 {
		return Step{Reason: ReasonRoleNotFound, Message: "no Ready role of this tenant is named " + strings.Join(missing, ", ")}
	}
	return Step{Ready: true, Reason: ReasonBound}
}

func isQuotaUnavailable(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}

type quotaState int

const (
	quotaEnforced quotaState = iota
	// quotaPending: the API server does not refuse anything yet.
	quotaPending
	quotaAbsent
	quotaUnknown
)

func accessWithheld() Step {
	return Step{Reason: ReasonQuotaUnavailable, Message: "member access waits until the project quota is enforced"}
}

func (r *ProjectReconciler) ensureQuota(ctx context.Context, project iamv1.Project, decision Decision) (Step, corev1.ResourceList, quotaState) {
	var applyErr error
	if decision.QuotaAllowed {
		applyErr = ssa.Apply(ctx, r.Client, WithOwner(DesiredQuota(project), &project, projectGVK), iamv1.TenancyFieldManager)
	}
	used, state := r.usedQuota(ctx, project)
	return quotaStep(decision, applyErr), used, state
}

func (r *ProjectReconciler) usedQuota(ctx context.Context, project iamv1.Project) (corev1.ResourceList, quotaState) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(QuotaGVK)
	key := client.ObjectKey{Namespace: iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name), Name: QuotaName}
	err := r.Reader.Get(ctx, key, existing)
	switch {
	case err == nil:
		return parseUsed(existing), r.enforcement(ctx, existing)
	case isQuotaUnavailable(err):
		return nil, quotaAbsent
	}
	return nil, quotaUnknown
}

// enforcement says whether every limit of quota is in force. AAQ holds back the
// Pods itself and leaves the other limits to a ResourceQuota that it makes. The
// API server ignores a limit of that one until its status has it, and the status
// of quota does not say so.
func (r *ProjectReconciler) enforcement(ctx context.Context, quota *unstructured.Unstructured) quotaState {
	hard, _, _ := unstructured.NestedMap(quota.Object, "spec", "hard")
	var left []corev1.ResourceName
	for name := range hard {
		if !heldByAAQ(corev1.ResourceName(name)) {
			left = append(left, corev1.ResourceName(name))
		}
	}
	if len(left) == 0 {
		return quotaEnforced
	}
	var made corev1.ResourceQuota
	err := r.Reader.Get(ctx, client.ObjectKey{Namespace: quota.GetNamespace(), Name: quota.GetName() + managedQuotaSuffix}, &made)
	if client.IgnoreNotFound(err) != nil {
		return quotaUnknown
	}
	for _, name := range left {
		if _, enforced := made.Status.Hard[name]; !enforced {
			return quotaPending
		}
	}
	return quotaEnforced
}

// heldByAAQ says whether AAQ counts the resource with its scheduling gate, as
// isSchedulableResource of AAQ does.
func heldByAAQ(name corev1.ResourceName) bool {
	switch name {
	case corev1.ResourcePods, corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage:
		return true
	case corev1.ResourceRequestsStorage:
		return false
	}
	return strings.HasPrefix(string(name), "requests.") || strings.HasPrefix(string(name), "limits.")
}

func (r *ProjectReconciler) withholdAccess(ctx context.Context, project iamv1.Project) Step {
	if err := r.deleteStaleBindings(ctx, project, nil); err != nil {
		return failedStep(err)
	}
	return accessWithheld()
}

func parseUsed(quota *unstructured.Unstructured) corev1.ResourceList {
	raw, _, _ := unstructured.NestedStringMap(quota.Object, "status", "used")
	used := corev1.ResourceList{}
	for name, text := range raw {
		if value, err := resource.ParseQuantity(text); err == nil {
			used[corev1.ResourceName(name)] = value
		}
	}
	return used
}

func (r *ProjectReconciler) ensureAccess(ctx context.Context, project iamv1.Project, tenant iamv1.Tenant) Step {
	var roles iamv1.RoleList
	if err := r.Client.List(ctx, &roles); err != nil {
		return failedStep(err)
	}
	desired := DesiredRoleBindings(project, tenant.Spec.Owners, roles.Items)
	applyErrs := make([]error, 0, len(desired))
	for _, binding := range desired {
		applyErrs = append(applyErrs, ssa.Apply(ctx, r.Client, WithOwner(&binding, &project, projectGVK), iamv1.TenancyFieldManager))
	}
	return accessStep(missingRoles(project, roles.Items), errors.Join(append(applyErrs, r.deleteStaleBindings(ctx, project, desired))...))
}

func (r *ProjectReconciler) deleteStaleBindings(ctx context.Context, project iamv1.Project, desired []rbacv1.RoleBinding) error {
	var existing rbacv1.RoleBindingList
	selector := client.MatchingLabels{commonv1.LabelKind: projectGVK.Kind, commonv1.LabelName: project.Name}
	if err := r.Reader.List(ctx, &existing, client.InNamespace(iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name)), selector); err != nil {
		return err
	}
	wanted := make([]string, 0, len(desired))
	for _, binding := range desired {
		wanted = append(wanted, binding.Name)
	}
	deleteErrs := []error{}
	for _, binding := range existing.Items {
		if !slices.Contains(wanted, binding.Name) {
			deleteErrs = append(deleteErrs, client.IgnoreNotFound(r.Client.Delete(ctx, &binding)))
		}
	}
	return errors.Join(deleteErrs...)
}
