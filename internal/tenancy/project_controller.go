package tenancy

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

var projectGVK = iamv1.GroupVersion.WithKind("Project")

const (
	namespaceFree        = "free"
	namespaceOwned       = "owned"
	namespaceTerminating = "terminating"
	namespaceForeign     = "foreign"
)

type ProjectReconciler struct {
	Client client.Client
	Reader client.Reader
}

func (r *ProjectReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var project iamv1.Project
	if err := r.Reader.Get(ctx, req.NamespacedName, &project); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !project.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	tenant, err := r.tenantOf(ctx, project)
	if apierrors.IsNotFound(err) || (err == nil && !tenant.DeletionTimestamp.IsZero()) {
		r.writeStatus(ctx, ProjectObservation{Project: project, SubnetCIDR: project.Status.Subnet})
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	project, err = r.referenceTenant(ctx, project, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	decision, err := r.decide(ctx, tenant, project)
	if err != nil {
		return ctrl.Result{}, err
	}
	observation := ProjectObservation{Project: project, TenantFound: true, TenantSuspended: tenant.Spec.Suspended, Decision: decision, SubnetCIDR: project.Status.Subnet}
	if !decision.Admitted && project.Status.Namespace == "" {
		r.writeStatus(ctx, observation)
		return ctrl.Result{}, nil
	}
	again := Interval
	suspended := project.Spec.Suspended || tenant.Spec.Suspended
	observation.Namespace = r.ensureNamespace(ctx, project, suspended)
	if observation.Namespace.Ready {
		observation.Workloads = r.ensureWorkloads(ctx, projectNamespace(project), suspended)
		observation.SubnetCIDR, observation.Subnet = r.ensureSubnet(ctx, project, tenant)
		var state quotaState
		observation.Quota, observation.Used, state = r.ensureQuota(ctx, project, decision)
		observation.Access = r.accessFor(ctx, project, tenant, state)
		if state == quotaPending && !observation.Access.Ready {
			again = quotaRetry(time.Since(project.CreationTimestamp.Time))
		}
		observation.RegistryUsed, err = r.registryUsage(ctx, projectNamespace(project))
	}
	r.writeStatus(ctx, observation)
	return ctrl.Result{RequeueAfter: again}, errors.Join(applyFailures(observation), observation.Workloads, err)
}

func (r *ProjectReconciler) registryUsage(ctx context.Context, namespace string) (*resource.Quantity, error) {
	var registries registryv1.RegistryList
	if err := r.Client.List(ctx, &registries, client.InNamespace(namespace)); err != nil || len(registries.Items) == 0 {
		return nil, err
	}
	total := RegistryBytes(registries.Items)
	return &total, nil
}

// projectOfRegistry maps a Registry to the project that shows what it stores.
func (r *ProjectReconciler) projectOfRegistry(ctx context.Context, obj client.Object) []reconcile.Request {
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, &namespace); err != nil || namespace.Labels[commonv1.LabelProject] == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: namespace.Labels[commonv1.LabelProject]}}}
}

// The registry writes its status at every scan: only a change of what it
// stores concerns the project.
var storedChanged = predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
	before, okBefore := e.ObjectOld.(*registryv1.Registry)
	after, okAfter := e.ObjectNew.(*registryv1.Registry)
	return okBefore && okAfter && !reflect.DeepEqual(before.Status.UsedBytes, after.Status.UsedBytes)
}}

func (r *ProjectReconciler) tenantOf(ctx context.Context, project iamv1.Project) (iamv1.Tenant, error) {
	var tenant iamv1.Tenant
	err := r.Client.Get(ctx, client.ObjectKey{Name: project.Spec.TenantRef}, &tenant)
	return tenant, err
}

func (r *ProjectReconciler) referenceTenant(ctx context.Context, project iamv1.Project, tenant iamv1.Tenant) (iamv1.Project, error) {
	if hasReferenceTo(project.OwnerReferences, tenant.UID) {
		return project, nil
	}
	var fresh iamv1.Project
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh = iamv1.Project{}
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(&project), &fresh); err != nil {
			return err
		}
		if hasReferenceTo(fresh.OwnerReferences, tenant.UID) {
			return nil
		}
		base := fresh.DeepCopy()
		fresh.OwnerReferences = append(fresh.OwnerReferences, metav1.OwnerReference{
			APIVersion: tenantGVK.GroupVersion().String(),
			Kind:       tenantGVK.Kind,
			Name:       tenant.Name,
			UID:        tenant.UID,
		})
		return r.Client.Patch(ctx, &fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(iamv1.TenancyFieldManager))
	})
	return fresh, err
}

func hasReferenceTo(references []metav1.OwnerReference, uid types.UID) bool {
	return slices.ContainsFunc(references, func(reference metav1.OwnerReference) bool { return reference.UID == uid })
}

func (r *ProjectReconciler) decide(ctx context.Context, tenant iamv1.Tenant, project iamv1.Project) (Decision, error) {
	var projects iamv1.ProjectList
	if err := r.Reader.List(ctx, &projects); err != nil {
		return Decision{}, err
	}
	return Decide(tenant.Spec.Quota, projectsOfTenant(tenant.Name, projects.Items), project.Name), nil
}

func (r *ProjectReconciler) ensureNamespace(ctx context.Context, project iamv1.Project, suspended bool) Step {
	var existing corev1.Namespace
	err := r.Reader.Get(ctx, client.ObjectKey{Name: iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name)}, &existing)
	if apierrors.IsNotFound(err) {
		return r.applyNamespace(ctx, project, suspended)
	}
	if err != nil {
		return failedStep(err)
	}
	switch classifyNamespace(&existing, project) {
	case namespaceOwned:
		return r.applyNamespace(ctx, project, suspended)
	case namespaceTerminating:
		return Step{Reason: ReasonNamespaceTerminating, Message: "namespace " + existing.Name + " is terminating"}
	}
	return Step{Reason: ReasonNamespaceConflict, Message: "namespace " + existing.Name + " exists and the project does not own it"}
}

func (r *ProjectReconciler) applyNamespace(ctx context.Context, project iamv1.Project, suspended bool) Step {
	namespace, policy := DesiredNamespace(project, suspended), DesiredNetworkPolicy(project)
	err := errors.Join(
		ssa.Apply(ctx, r.Client, WithOwner(&namespace, &project, projectGVK), iamv1.TenancyFieldManager),
		ssa.Apply(ctx, r.Client, WithOwner(&policy, &project, projectGVK), iamv1.TenancyFieldManager),
	)
	if err != nil {
		return failedStep(err)
	}
	return Step{Ready: true, Reason: ReasonCreated}
}

func failedStep(err error) Step {
	return Step{Reason: ReasonApplyFailed, Message: err.Error()}
}

func classifyNamespace(existing *corev1.Namespace, project iamv1.Project) string {
	if existing == nil {
		return namespaceFree
	}
	owned := slices.ContainsFunc(existing.OwnerReferences, func(reference metav1.OwnerReference) bool {
		return reference.Kind == projectGVK.Kind && reference.UID == project.UID && reference.Controller != nil && *reference.Controller
	})
	switch {
	case !owned:
		return namespaceForeign
	case !existing.DeletionTimestamp.IsZero():
		return namespaceTerminating
	}
	return namespaceOwned
}

func (r *ProjectReconciler) writeStatus(ctx context.Context, observation ProjectObservation) {
	project := observation.Project
	body := iamv1.Project{
		TypeMeta:   metav1.TypeMeta{APIVersion: bedrockapi.GroupVersionOf(projectGVK.Kind).String(), Kind: projectGVK.Kind},
		ObjectMeta: metav1.ObjectMeta{Name: project.Name},
		Status:     ProjectStatus(observation),
	}
	if err := ssa.ApplyStatus(ctx, r.Client, &body, iamv1.TenancyFieldManager); err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "write the project status", "project", project.Name)
	}
}

func (r *ProjectReconciler) projectsOfTenantObject(ctx context.Context, obj client.Object) []reconcile.Request {
	var projects iamv1.ProjectList
	if err := r.Client.List(ctx, &projects); err != nil {
		return nil
	}
	return requestsFor(projectsOfTenant(obj.GetName(), projects.Items))
}

func (r *ProjectReconciler) waitingSiblingsOf(ctx context.Context, obj client.Object) []reconcile.Request {
	changed, ok := obj.(*iamv1.Project)
	if !ok {
		return nil
	}
	var projects iamv1.ProjectList
	if err := r.Client.List(ctx, &projects); err != nil {
		return nil
	}
	waiting := slices.DeleteFunc(projectsOfTenant(changed.Spec.TenantRef, projects.Items), func(project iamv1.Project) bool {
		return project.Name == changed.Name || project.Status.Namespace != ""
	})
	return requestsFor(waiting)
}

func (r *ProjectReconciler) projectsOfRole(ctx context.Context, obj client.Object) []reconcile.Request {
	role, ok := obj.(*iamv1.Role)
	if !ok {
		return nil
	}
	var projects iamv1.ProjectList
	if err := r.Client.List(ctx, &projects); err != nil {
		return nil
	}
	return requestsFor(slices.DeleteFunc(projects.Items, func(project iamv1.Project) bool { return !roleOfTenant(*role, project.Spec.TenantRef) }))
}

func requestsFor(projects []iamv1.Project) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(projects))
	for _, project := range projects {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&project)})
	}
	return requests
}

func (r *ProjectReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("project").
		WithOptions(controller.Options{MaxConcurrentReconciles: 1}).
		For(&iamv1.Project{}).
		Owns(&corev1.Namespace{}).
		Owns(&networkingv1.NetworkPolicy{}).
		Owns(&networkv1.Subnet{}).
		Owns(&rbacv1.RoleBinding{}).
		Watches(&iamv1.Tenant{}, handler.EnqueueRequestsFromMapFunc(r.projectsOfTenantObject)).
		Watches(&iamv1.Project{}, handler.EnqueueRequestsFromMapFunc(r.waitingSiblingsOf)).
		Watches(&iamv1.Role{}, handler.EnqueueRequestsFromMapFunc(r.projectsOfRole)).
		Watches(&registryv1.Registry{}, handler.EnqueueRequestsFromMapFunc(r.projectOfRegistry), builder.WithPredicates(storedChanged)).
		Watches(&appsv1.Deployment{}, handler.EnqueueRequestsFromMapFunc(r.projectOfWorkload), builder.WithPredicates(bare)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.projectOfWorkload), builder.WithPredicates(bare)).
		Complete(r)
}

func (r *ProjectReconciler) accessFor(ctx context.Context, project iamv1.Project, tenant iamv1.Tenant, state quotaState) Step {
	switch state {
	case quotaEnforced:
		return r.ensureAccess(ctx, project, tenant)
	case quotaAbsent:
		return r.withholdAccess(ctx, project)
	}
	// A project that has its bindings keeps them in step with its members, so
	// that somebody who is removed does not wait for a new limit.
	bindings, err := r.bindingsOf(ctx, project)
	if err != nil {
		return failedStep(err)
	}
	if len(bindings) > 0 {
		return r.ensureAccess(ctx, project, tenant)
	}
	return accessWithheld()
}
