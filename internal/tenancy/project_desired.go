package tenancy

import (
	"errors"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

type Step struct {
	Ready   bool
	Reason  string
	Message string
}

type ProjectObservation struct {
	Project         iamv1.Project
	TenantFound     bool
	TenantSuspended bool
	Decision        Decision
	Namespace       Step
	Subnet          Step
	Quota           Step
	Access          Step
	// Workloads says why a bare workload is not stopped or not restored.
	Workloads  error
	SubnetCIDR string
	Used       corev1.ResourceList
	// RegistryUsed is nil while the project has no Registry.
	RegistryUsed *resource.Quantity
}

func DesiredNamespace(project iamv1.Project, suspended bool) corev1.Namespace {
	labels := ProjectObjectLabels(project)
	labels[GatingLabel] = ""
	if suspended {
		labels[commonv1.LabelSuspended] = "true"
	}
	return corev1.Namespace{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
		ObjectMeta: metav1.ObjectMeta{Name: projectNamespace(project), Labels: labels},
	}
}

const (
	uploadProxyNamespace = "cdi"
	uploadProxyLabel     = "cdi.kubevirt.io"
	uploadProxyName      = "cdi-uploadproxy"
	cloneSourceName      = "cdi-clone-source"
	// catalogNamespace is images.CatalogNamespace, and images imports tenancy.
	catalogNamespace = "bedrock-images"
)

func DesiredNetworkPolicy(project iamv1.Project) networkingv1.NetworkPolicy {
	return networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1.SchemeGroupVersion.String(), Kind: "NetworkPolicy"},
		ObjectMeta: inProject(project, DefaultPolicyName),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "kubevirt.io", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"virt-launcher"}},
			}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{From: []networkingv1.NetworkPolicyPeer{
				{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{commonv1.LabelTenant: project.Spec.TenantRef}}},
				{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: uploadProxyNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{uploadProxyLabel: uploadProxyName}},
				},
				// CDI copies a cluster image into an encrypted disk from a pod here.
				{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelMetadataName: catalogNamespace}},
					PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{uploadProxyLabel: cloneSourceName}},
				},
			}}},
		},
	}
}

func DesiredSubnet(project iamv1.Project, cidr netip.Prefix) networkv1.Subnet {
	return networkv1.Subnet{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "Subnet"},
		ObjectMeta: inProject(project, DefaultSubnetName),
		Spec: networkv1.SubnetSpec{
			NetworkRef: iamv1.DefaultNetworkName(project.Spec.TenantRef),
			CIDR:       cidr.String(),
			DHCP:       true,
		},
	}
}

type projectGrant struct {
	member      string
	clusterRole string
}

var builtInGrants = []projectGrant{
	{iamv1.MemberRoleOwner, iamv1.RoleProjectOwner},
	{iamv1.MemberRoleEditor, iamv1.RoleProjectEditor},
	{iamv1.MemberRoleViewer, iamv1.RoleProjectViewer},
}

// DesiredRoleBindings binds each role of the project to its members and its
// scope group, and all of them to the role that lets them see the project.
func DesiredRoleBindings(project iamv1.Project, tenantOwners []iamv1.SubjectRef, roles []iamv1.Role) []rbacv1.RoleBinding {
	members := map[string][]iamv1.SubjectRef{iamv1.MemberRoleOwner: slices.Clone(tenantOwners)}
	for _, member := range project.Spec.Members {
		members[member.Role] = append(members[member.Role], member.Ref)
	}
	grants := slices.Clone(builtInGrants)
	for _, name := range usableRoles(project, roles) {
		grants = append(grants, projectGrant{name, iamv1.CustomClusterRole(name)})
	}
	bindings := []rbacv1.RoleBinding{}
	everyone := []rbacv1.Subject{}
	for _, grant := range grants {
		scope := rbacv1.Subject{APIGroup: rbacv1.GroupName, Kind: iamv1.SubjectKindGroup, Name: iamv1.ScopeGroup(projectNamespace(project), grant.member)}
		subjects := SortedSubjects(append(subjectsOf(members[grant.member]), scope))
		everyone = append(everyone, subjects...)
		bindings = append(bindings, roleBinding(project, grant.clusterRole, subjects))
	}
	return append(bindings, roleBinding(project, iamv1.RoleProjectMember, SortedSubjects(everyone)))
}

func roleBinding(project iamv1.Project, clusterRole string, subjects []rbacv1.Subject) rbacv1.RoleBinding {
	return rbacv1.RoleBinding{
		TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"},
		ObjectMeta: inProject(project, clusterRole),
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: clusterRole},
		Subjects:   subjects,
	}
}

// usableRoles names the Ready roles that the tenant of the project may use.
func usableRoles(project iamv1.Project, roles []iamv1.Role) []string {
	names := []string{}
	for _, role := range roles {
		if roleOfTenant(role, project.Spec.TenantRef) && role.DeletionTimestamp.IsZero() && commonv1.IsConditionTrue(role.Status.Conditions, commonv1.ConditionReady) {
			names = append(names, role.Name)
		}
	}
	slices.Sort(names)
	return names
}

func roleOfTenant(role iamv1.Role, tenant string) bool {
	return role.Spec.TenantRef == "" || role.Spec.TenantRef == tenant
}

func missingRoles(project iamv1.Project, roles []iamv1.Role) []string {
	usable := usableRoles(project, roles)
	missing := []string{}
	for _, member := range project.Spec.Members {
		builtIn := slices.ContainsFunc(builtInGrants, func(grant projectGrant) bool { return grant.member == member.Role })
		if !builtIn && !slices.Contains(usable, member.Role) {
			missing = append(missing, member.Role)
		}
	}
	slices.Sort(missing)
	return slices.Compact(missing)
}

func DesiredQuota(project iamv1.Project) *unstructured.Unstructured {
	hard := map[string]any{}
	for name, value := range QuotaHard(project.Spec.Quota) {
		hard[string(name)] = value.String()
	}
	quota := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"hard": hard}}}
	quota.SetGroupVersionKind(QuotaGVK)
	quota.SetName(QuotaName)
	quota.SetNamespace(projectNamespace(project))
	quota.SetLabels(ProjectObjectLabels(project))
	return quota
}

func ProjectStatus(in ProjectObservation) iamv1.ProjectStatus {
	generation := in.Project.Generation
	admitted := admittedCondition(generation, in)
	steps := stepConditions(generation, in, admitted)
	ready := firstNotTrue(generation, readinessChain(generation, admitted, steps)...)
	observed := append(append([]metav1.Condition{admitted}, steps...), ready)
	progressing := flagged(generation, commonv1.ConditionProgressing, ReasonSettled, observed, ReasonWaitingForSubnet, ReasonNamespaceTerminating, ReasonQuotaUnavailable)
	degraded := flagged(generation, commonv1.ConditionDegraded, ReasonHealthy, observed, ReasonApplyFailed, ReasonNamespaceConflict, ReasonCIDRExhausted, ReasonTenantQuotaExceeded, ReasonRoleNotFound)
	suspended := suspendedCondition(generation, in.Project.Spec.Suspended, in.TenantSuspended)
	if in.Workloads != nil {
		suspended.Message = in.Workloads.Error()
	}
	return iamv1.ProjectStatus{
		CommonStatus: commonv1.CommonStatus{
			ObservedGeneration: generation,
			Conditions:         withConditions(in.Project.Status.Conditions, append(observed, suspended, progressing, degraded)...),
		},
		Namespace: statusNamespace(in),
		Subnet:    in.SubnetCIDR,
		Usage:     projectUsage(in),
	}
}

func projectUsage(in ProjectObservation) iamv1.ProjectQuota {
	usage := ProjectUsage(in.Used)
	usage.RegistryStorage = in.RegistryUsed
	return usage
}

func projectNamespace(project iamv1.Project) string {
	return iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name)
}

func inProject(project iamv1.Project, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: name, Namespace: projectNamespace(project), Labels: ProjectObjectLabels(project)}
}

func statusNamespace(in ProjectObservation) string {
	if in.Project.Status.Namespace != "" {
		return in.Project.Status.Namespace
	}
	if in.Namespace.Ready {
		return projectNamespace(in.Project)
	}
	return ""
}

func admittedCondition(generation int64, in ProjectObservation) metav1.Condition {
	switch {
	case !in.TenantFound:
		return conditionOn(generation, ConditionAdmitted, metav1.ConditionFalse, ReasonTenantNotFound, "tenant "+in.Project.Spec.TenantRef+" not found")
	case !in.Decision.Admitted:
		return conditionOn(generation, ConditionAdmitted, metav1.ConditionFalse, in.Decision.Reason, in.Decision.Message)
	}
	return conditionOn(generation, ConditionAdmitted, metav1.ConditionTrue, ReasonAdmitted, "")
}

func stepConditions(generation int64, in ProjectObservation, admitted metav1.Condition) []metav1.Condition {
	if admitted.Status != metav1.ConditionTrue && in.Project.Status.Namespace == "" {
		return nil
	}
	named := []struct {
		conditionType string
		step          Step
	}{
		{ConditionNamespaceReady, in.Namespace},
		{ConditionSubnetReady, in.Subnet},
		{ConditionQuotaReady, in.Quota},
		{ConditionAccessReady, in.Access},
	}
	conditions := []metav1.Condition{}
	for _, entry := range named {
		if entry.step.Reason == "" {
			continue
		}
		status := metav1.ConditionFalse
		if entry.step.Ready {
			status = metav1.ConditionTrue
		}
		conditions = append(conditions, conditionOn(generation, entry.conditionType, status, entry.step.Reason, entry.step.Message))
	}
	return conditions
}

func readinessChain(generation int64, admitted metav1.Condition, steps []metav1.Condition) []metav1.Condition {
	if admitted.Status != metav1.ConditionTrue {
		return []metav1.Condition{admitted}
	}
	chain := []metav1.Condition{admitted}
	for _, conditionType := range []string{ConditionNamespaceReady, ConditionSubnetReady, ConditionQuotaReady, ConditionAccessReady} {
		chain = append(chain, stepOrPending(generation, conditionType, steps))
	}
	return chain
}

func stepOrPending(generation int64, conditionType string, steps []metav1.Condition) metav1.Condition {
	for _, step := range steps {
		if step.Type == conditionType {
			return step
		}
	}
	return conditionOn(generation, conditionType, metav1.ConditionFalse, ReasonPending, "step not evaluated yet")
}

func applyFailures(in ProjectObservation) error {
	failed := []error{}
	for _, step := range []Step{in.Namespace, in.Subnet, in.Quota, in.Access} {
		if step.Reason == ReasonApplyFailed {
			failed = append(failed, errors.New(step.Message))
		}
	}
	return errors.Join(failed...)
}
