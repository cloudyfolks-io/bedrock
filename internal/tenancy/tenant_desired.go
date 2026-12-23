package tenancy

import (
	"fmt"
	"slices"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

type TenantObservation struct {
	Tenant              iamv1.Tenant
	Network             *networkv1.Network
	Projects            []iamv1.Project
	ElasticIPs          int
	ProviderNetworks    []string
	ProviderNetworksErr error
	NetworkErr          error
	OwnersErr           error
}

func DesiredNetwork(tenant iamv1.Tenant, existing *networkv1.Network) networkv1.Network {
	return networkv1.Network{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "Network"},
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.DefaultNetworkName(tenant.Name), Labels: TenantObjectLabels(tenant)},
		Spec:       networkSpec(tenant, existing),
	}
}

func networkSpec(tenant iamv1.Tenant, existing *networkv1.Network) networkv1.NetworkSpec {
	vpcCIDR := tenant.Spec.Network.VPCCIDR
	spec := networkv1.NetworkSpec{TenantRef: tenant.Name, EnableExternal: existing == nil || existing.Spec.EnableExternal}
	spec.VrfID = vrfIDOf(tenant, existing)
	if existing != nil && existing.Spec.CIDR != "" {
		spec.CIDR = vpcCIDR
		return spec
	}
	spec.CIDRs = []string{vpcCIDR}
	return spec
}

func vrfIDOf(tenant iamv1.Tenant, existing *networkv1.Network) *int32 {
	if existing != nil {
		return existing.Spec.VrfID
	}
	return tenant.Spec.Network.VrfID
}

func defaultNetworkOf(tenant string, networks []networkv1.Network) *networkv1.Network {
	index := slices.IndexFunc(networks, func(n networkv1.Network) bool { return n.Name == iamv1.DefaultNetworkName(tenant) })
	if index < 0 {
		return nil
	}
	return &networks[index]
}

// OwnerRole is what the owners of the tenant may do. A suspended tenant leaves
// them only what they may read.
func OwnerRole(tenant iamv1.Tenant, projectNames, networkNames, roleNames []string) rbacv1.ClusterRole {
	own := rbacv1.PolicyRule{APIGroups: []string{iamv1.GroupVersion.Group}, Resources: []string{"tenants"}, ResourceNames: []string{tenant.Name}, Verbs: []string{"get", "list", "watch"}}
	rules := []rbacv1.PolicyRule{own}
	if !tenant.Spec.Suspended {
		rules[0].Verbs = append(rules[0].Verbs, ManageVerb)
		rules = append(rules,
			rbacv1.PolicyRule{APIGroups: []string{iamv1.GroupVersion.Group}, Resources: []string{"projects"}, Verbs: []string{"create", "update", "patch", "delete"}},
			rbacv1.PolicyRule{APIGroups: []string{networkv1.GroupVersion.Group}, Resources: []string{"networks"}, Verbs: []string{"create", "update", "patch", "delete"}},
			rbacv1.PolicyRule{APIGroups: []string{iamv1.GroupVersion.Group}, Resources: []string{"roles"}, Verbs: []string{"create", "update", "patch", "delete"}},
		)
	}
	rules = append(rules, readNamed("projects", projectNames)...)
	rules = append(rules, readNamed("networks", networkNames)...)
	rules = append(rules, readNamed("roles", roleNames)...)
	return rbacv1.ClusterRole{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.TenantOwnerClusterRole(tenant.Name), Labels: TenantObjectLabels(tenant)},
		Rules:      rules,
	}
}

func OwnerBinding(tenant iamv1.Tenant) rbacv1.ClusterRoleBinding {
	return rbacv1.ClusterRoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRoleBinding"},
		ObjectMeta: metav1.ObjectMeta{Name: iamv1.TenantOwnerClusterRole(tenant.Name), Labels: TenantObjectLabels(tenant)},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: iamv1.TenantOwnerClusterRole(tenant.Name)},
		Subjects:   subjectsOf(tenant.Spec.Owners),
	}
}

func TenantStatus(in TenantObservation) iamv1.TenantStatus {
	generation := in.Tenant.Generation
	network := networkCondition(generation, in)
	owners := ownersCondition(generation, in.OwnersErr)
	quota := tenantQuotaCondition(generation, in.Tenant, in.Projects)
	ready := firstNotTrue(generation, network, owners)
	suspended := suspendedCondition(generation, false, in.Tenant.Spec.Suspended)
	checked := []metav1.Condition{network, owners, quota, ready}
	progressing := flagged(generation, commonv1.ConditionProgressing, ReasonSettled, checked, ReasonWaitingForNetwork)
	degraded := flagged(generation, commonv1.ConditionDegraded, ReasonHealthy, checked, ReasonApplyFailed)
	status := iamv1.TenantStatus{
		Usage:            TenantUsage(in.Projects, in.ElasticIPs),
		ProviderNetworks: in.ProviderNetworks,
		CommonStatus: commonv1.CommonStatus{
			ObservedGeneration: generation,
			Conditions:         withConditions(in.Tenant.Status.Conditions, network, owners, quota, providerNetworksCondition(generation, in.ProviderNetworksErr), suspended, ready, progressing, degraded),
		},
	}
	if in.Network != nil {
		status.VPC = in.Network.Status.VPC
	}
	return status
}

func TenantProviderNetworks(pools []platformv1.ProviderNetworkSpec) []string {
	var names []string
	for _, pool := range pools {
		if network.IsTenantPool(pool) {
			names = append(names, pool.Name)
		}
	}
	slices.Sort(names)
	return names
}

func providerNetworksCondition(generation int64, err error) metav1.Condition {
	if err != nil {
		return conditionOn(generation, ConditionProviderNetworksKnown, metav1.ConditionFalse, ReasonSettingInvalid, err.Error())
	}
	return conditionOn(generation, ConditionProviderNetworksKnown, metav1.ConditionTrue, ReasonAvailable, "")
}

func readNamed(resource string, names []string) []rbacv1.PolicyRule {
	if len(names) == 0 {
		return nil
	}
	return []rbacv1.PolicyRule{{
		APIGroups:     []string{bedrockapi.GroupVersionOfResource(resource).Group},
		Resources:     []string{resource},
		ResourceNames: slices.Compact(slices.Sorted(slices.Values(names))),
		Verbs:         []string{"get", "list", "watch"},
	}}
}

func subjectsOf(refs []iamv1.SubjectRef) []rbacv1.Subject {
	subjects := []rbacv1.Subject{}
	for _, ref := range refs {
		if subject, ok := Subject(ref.Kind, ref.Name); ok {
			subjects = append(subjects, subject)
		}
	}
	return SortedSubjects(subjects)
}

func networkCondition(generation int64, in TenantObservation) metav1.Condition {
	const conditionType = ConditionNetworkReady
	switch {
	case in.NetworkErr != nil:
		return conditionOn(generation, conditionType, metav1.ConditionFalse, ReasonApplyFailed, in.NetworkErr.Error())
	case in.Network == nil:
		return conditionOn(generation, conditionType, metav1.ConditionFalse, ReasonWaitingForNetwork, "network not found yet")
	case in.Network.Status.VPC != "" && commonv1.IsConditionTrue(in.Network.Status.Conditions, commonv1.ConditionReady):
		return conditionOn(generation, conditionType, metav1.ConditionTrue, ReasonAvailable, "")
	}
	return conditionOn(generation, conditionType, metav1.ConditionFalse, ReasonWaitingForNetwork, networkWaitMessage(*in.Network))
}

func networkWaitMessage(network networkv1.Network) string {
	if ready := meta.FindStatusCondition(network.Status.Conditions, commonv1.ConditionReady); ready != nil && ready.Message != "" {
		return ready.Message
	}
	return "network is not ready yet"
}

func ownersCondition(generation int64, err error) metav1.Condition {
	if err != nil {
		return conditionOn(generation, ConditionOwnersBound, metav1.ConditionFalse, ReasonApplyFailed, err.Error())
	}
	return conditionOn(generation, ConditionOwnersBound, metav1.ConditionTrue, ReasonBound, "")
}

func tenantQuotaCondition(generation int64, tenant iamv1.Tenant, projects []iamv1.Project) metav1.Condition {
	ceiling := tenant.Spec.Quota
	if ceiling.Projects != nil && int32(len(projects)) > *ceiling.Projects {
		message := fmt.Sprintf("tenant %s has %d projects and allows %d", tenant.Name, len(projects), *ceiling.Projects)
		return conditionOn(generation, ConditionWithinQuota, metav1.ConditionFalse, ReasonProjectsOverQuota, message)
	}
	total := allocation{}
	for _, project := range projects {
		total = total.with(project.Spec.Quota)
	}
	if over := overAllocated(ceiling, total); over != "" {
		message := fmt.Sprintf("the projects of tenant %s allocate more %s than the tenant allows", tenant.Name, over)
		return conditionOn(generation, ConditionWithinQuota, metav1.ConditionFalse, ReasonAllocationOverQuota, message)
	}
	return conditionOn(generation, ConditionWithinQuota, metav1.ConditionTrue, ReasonWithinQuota, "")
}

func TerminatingStatus(tenant iamv1.Tenant, reason, message string) iamv1.TenantStatus {
	generation := tenant.Generation
	status := *tenant.Status.DeepCopy()
	status.ObservedGeneration = generation
	status.Conditions = withConditions(status.Conditions,
		conditionOn(generation, commonv1.ConditionReady, metav1.ConditionFalse, reason, message),
		conditionOn(generation, commonv1.ConditionProgressing, metav1.ConditionTrue, reason, message),
	)
	return status
}
