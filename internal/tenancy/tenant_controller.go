package tenancy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

var tenantGVK = iamv1.GroupVersion.WithKind("Tenant")

const (
	tenantFinalizer  = "bedrock.cloudyfolks.io/tenancy"
	teardownInterval = 2 * time.Second
)

type TenantReconciler struct {
	Client client.Client
	Reader client.Reader
}

func (r *TenantReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var tenant iamv1.Tenant
	if err := r.Client.Get(ctx, req.NamespacedName, &tenant); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !tenant.DeletionTimestamp.IsZero() {
		return r.teardown(ctx, tenant)
	}
	tenant, err := r.holdFinalizer(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	projects, networks, listErr := r.listOfTenant(ctx, tenant.Name)
	if listErr != nil {
		return ctrl.Result{}, listErr
	}
	elasticIPs, countErr := countElasticIPs(ctx, r.Reader, projectNamespaces(tenant.Name, projects))
	if countErr != nil {
		return ctrl.Result{}, countErr
	}
	providers, providersErr := r.providerNetworks(ctx, tenant)
	networkErr := r.applyNetwork(ctx, tenant, networks)
	ownersErr := r.applyOwners(ctx, tenant, projects, networks)
	observation := TenantObservation{
		Tenant:              tenant,
		Network:             r.observeNetwork(ctx, tenant),
		Projects:            projects,
		ElasticIPs:          elasticIPs,
		ProviderNetworks:    providers,
		ProviderNetworksErr: providersErr,
		NetworkErr:          networkErr,
		OwnersErr:           ownersErr,
	}
	r.writeStatus(ctx, tenant, TenantStatus(observation))
	return ctrl.Result{RequeueAfter: Interval}, errors.Join(networkErr, ownersErr)
}

func (r *TenantReconciler) providerNetworks(ctx context.Context, tenant iamv1.Tenant) ([]string, error) {
	cfg, err := network.LoadConfig(ctx, r.Reader)
	if err != nil {
		return tenant.Status.ProviderNetworks, err
	}
	return TenantProviderNetworks(cfg.ProviderNetworks), nil
}

func (r *TenantReconciler) allTenants(ctx context.Context, _ client.Object) []reconcile.Request {
	var tenants iamv1.TenantList
	if err := r.Client.List(ctx, &tenants); err != nil {
		logf.FromContext(ctx).Error(err, "list the tenants")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(tenants.Items))
	for _, tenant := range tenants.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: tenant.Name}})
	}
	return requests
}

func (r *TenantReconciler) tenantsOfRole(ctx context.Context, obj client.Object) []reconcile.Request {
	role, ok := obj.(*iamv1.Role)
	if !ok {
		return nil
	}
	if role.Spec.TenantRef == "" {
		return r.allTenants(ctx, obj)
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: role.Spec.TenantRef}}}
}

func isProviderNetworksSetting(obj client.Object) bool {
	return obj.GetName() == network.SettingProviderNetworks
}

func (r *TenantReconciler) listOfTenant(ctx context.Context, tenant string) ([]iamv1.Project, []networkv1.Network, error) {
	var projects iamv1.ProjectList
	if err := r.Client.List(ctx, &projects); err != nil {
		return nil, nil, err
	}
	var networks networkv1.NetworkList
	if err := r.Client.List(ctx, &networks); err != nil {
		return nil, nil, err
	}
	return projectsOfTenant(tenant, projects.Items), networksOfTenant(tenant, networks.Items), nil
}

func (r *TenantReconciler) applyNetwork(ctx context.Context, tenant iamv1.Tenant, networks []networkv1.Network) error {
	desired := DesiredNetwork(tenant, defaultNetworkOf(tenant.Name, networks))
	return ssa.Apply(ctx, r.Client, WithOwner(&desired, &tenant, tenantGVK), iamv1.TenancyFieldManager)
}

func (r *TenantReconciler) applyOwners(ctx context.Context, tenant iamv1.Tenant, projects []iamv1.Project, networks []networkv1.Network) error {
	projectNames := objectNames(projects, func(project iamv1.Project) string { return project.Name })
	networkNames := objectNames(networks, func(network networkv1.Network) string { return network.Name })
	var roles iamv1.RoleList
	if err := r.Client.List(ctx, &roles); err != nil {
		return err
	}
	usable := slices.DeleteFunc(roles.Items, func(role iamv1.Role) bool { return !roleOfTenant(role, tenant.Name) })
	roleNames := objectNames(usable, func(role iamv1.Role) string { return role.Name })
	role, binding := OwnerRole(tenant, projectNames, networkNames, roleNames), OwnerBinding(tenant)
	return errors.Join(
		ssa.Apply(ctx, r.Client, WithOwner(&role, &tenant, tenantGVK), iamv1.TenancyFieldManager),
		ssa.Apply(ctx, r.Client, WithOwner(&binding, &tenant, tenantGVK), iamv1.TenancyFieldManager),
	)
}

func (r *TenantReconciler) observeNetwork(ctx context.Context, tenant iamv1.Tenant) *networkv1.Network {
	var network networkv1.Network
	if err := r.Client.Get(ctx, client.ObjectKey{Name: iamv1.DefaultNetworkName(tenant.Name)}, &network); err != nil {
		return nil
	}
	return &network
}

func (r *TenantReconciler) writeStatus(ctx context.Context, tenant iamv1.Tenant, status iamv1.TenantStatus) {
	body := iamv1.Tenant{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "Tenant"},
		ObjectMeta: metav1.ObjectMeta{Name: tenant.Name},
		Status:     status,
	}
	if err := ssa.ApplyStatus(ctx, r.Client, &body, iamv1.TenancyFieldManager); err != nil && !apierrors.IsNotFound(err) {
		logf.FromContext(ctx).Error(err, "write the tenant status", "tenant", tenant.Name)
	}
}

func (r *TenantReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("tenant").
		For(&iamv1.Tenant{}).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(tenantOfNetwork)).
		Watches(&iamv1.Project{}, handler.EnqueueRequestsFromMapFunc(tenantOfProject)).
		Watches(&iamv1.Role{}, handler.EnqueueRequestsFromMapFunc(r.tenantsOfRole)).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(r.allTenants), builder.WithPredicates(predicate.NewPredicateFuncs(isProviderNetworksSetting))).
		Owns(&rbacv1.ClusterRole{}).
		Owns(&rbacv1.ClusterRoleBinding{}).
		Complete(r)
}

func (r *TenantReconciler) holdFinalizer(ctx context.Context, tenant iamv1.Tenant) (iamv1.Tenant, error) {
	if controllerutil.ContainsFinalizer(&tenant, tenantFinalizer) {
		return tenant, nil
	}
	var fresh iamv1.Tenant
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		fresh = iamv1.Tenant{}
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(&tenant), &fresh); err != nil {
			return err
		}
		base := fresh.DeepCopy()
		if !controllerutil.AddFinalizer(&fresh, tenantFinalizer) {
			return nil
		}
		return r.Client.Patch(ctx, &fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(iamv1.TenancyFieldManager))
	})
	return fresh, err
}

func (r *TenantReconciler) releaseFinalizer(ctx context.Context, tenant iamv1.Tenant) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var fresh iamv1.Tenant
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(&tenant), &fresh); err != nil {
			return client.IgnoreNotFound(err)
		}
		base := fresh.DeepCopy()
		if !controllerutil.RemoveFinalizer(&fresh, tenantFinalizer) {
			return nil
		}
		return r.Client.Patch(ctx, &fresh, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}), client.FieldOwner(iamv1.TenancyFieldManager))
	})
}

func (r *TenantReconciler) teardown(ctx context.Context, tenant iamv1.Tenant) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(&tenant, tenantFinalizer) {
		return ctrl.Result{}, nil
	}
	projects, namespaces, err := r.removeProjects(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if projects > 0 {
		return r.waiting(ctx, tenant, ReasonWaitingForProjects, fmt.Sprintf("%d projects remain", projects))
	}
	if namespaces > 0 {
		return r.waiting(ctx, tenant, ReasonWaitingForNamespaces, fmt.Sprintf("%d project namespaces remain", namespaces))
	}
	networks, err := r.removeNetworks(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if networks > 0 {
		return r.waiting(ctx, tenant, ReasonWaitingForNetwork, fmt.Sprintf("%d networks remain", networks))
	}
	// The owner access goes first, so that no owner makes a role behind the list.
	if err := r.removeOwnerAccess(ctx, tenant); err != nil {
		return ctrl.Result{}, err
	}
	roles, err := r.removeRoles(ctx, tenant)
	if err != nil {
		return ctrl.Result{}, err
	}
	if roles > 0 {
		return r.waiting(ctx, tenant, ReasonWaitingForRoles, fmt.Sprintf("%d roles remain", roles))
	}
	return ctrl.Result{}, r.releaseFinalizer(ctx, tenant)
}

func (r *TenantReconciler) waiting(ctx context.Context, tenant iamv1.Tenant, reason, message string) (ctrl.Result, error) {
	r.writeStatus(ctx, tenant, TerminatingStatus(tenant, reason, message))
	return ctrl.Result{RequeueAfter: teardownInterval}, nil
}

func (r *TenantReconciler) removeProjects(ctx context.Context, tenant iamv1.Tenant) (int, int, error) {
	var projects iamv1.ProjectList
	if err := r.Reader.List(ctx, &projects); err != nil {
		return 0, 0, err
	}
	owned := projectsOfTenant(tenant.Name, projects.Items)
	deleteErrs := []error{}
	for _, project := range owned {
		if project.DeletionTimestamp.IsZero() {
			deleteErrs = append(deleteErrs, client.IgnoreNotFound(r.Client.Delete(ctx, &project)))
		}
	}
	var namespaces corev1.NamespaceList
	listErr := r.Reader.List(ctx, &namespaces, client.MatchingLabels{commonv1.LabelTenant: tenant.Name})
	return len(owned), len(namespaces.Items), errors.Join(append(deleteErrs, listErr)...)
}

func (r *TenantReconciler) removeNetworks(ctx context.Context, tenant iamv1.Tenant) (int, error) {
	var networks networkv1.NetworkList
	if err := r.Reader.List(ctx, &networks); err != nil {
		return 0, err
	}
	owned := networksOfTenant(tenant.Name, networks.Items)
	deleteErrs := []error{}
	for _, network := range owned {
		if network.DeletionTimestamp.IsZero() {
			deleteErrs = append(deleteErrs, client.IgnoreNotFound(r.Client.Delete(ctx, &network)))
		}
	}
	return len(owned), errors.Join(deleteErrs...)
}

// removeRoles deletes the roles of the tenant, so that a later tenant of the
// same name does not get them. It returns how many it found.
func (r *TenantReconciler) removeRoles(ctx context.Context, tenant iamv1.Tenant) (int, error) {
	var roles iamv1.RoleList
	if err := r.Reader.List(ctx, &roles); err != nil {
		return 0, err
	}
	found := 0
	deleteErrs := []error{}
	for _, role := range roles.Items {
		if role.Spec.TenantRef != tenant.Name {
			continue
		}
		found++
		if role.DeletionTimestamp.IsZero() {
			deleteErrs = append(deleteErrs, client.IgnoreNotFound(r.Client.Delete(ctx, &role)))
		}
	}
	return found, errors.Join(deleteErrs...)
}

func (r *TenantReconciler) removeOwnerAccess(ctx context.Context, tenant iamv1.Tenant) error {
	role, binding := OwnerRole(tenant, nil, nil, nil), OwnerBinding(tenant)
	return errors.Join(
		client.IgnoreNotFound(r.Client.Delete(ctx, &role)),
		client.IgnoreNotFound(r.Client.Delete(ctx, &binding)),
	)
}
