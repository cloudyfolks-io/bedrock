package operator

import (
	rbacv1 "k8s.io/api/rbac/v1"
)

func tenancyRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{"iam.cloudyfolks.io"}, Resources: []string{"tenants", "tenants/status", "projects", "projects/status", "roles", "roles/status"}, Verbs: standardVerbs()},
		{APIGroups: []string{"network.cloudyfolks.io"}, Resources: []string{"networks", "networks/status", "subnets", "subnets/status"}, Verbs: standardVerbs()},
		{APIGroups: []string{"network.cloudyfolks.io"}, Resources: []string{"elasticips"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: standardVerbsWithoutDelete()},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: standardVerbs()},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles", "clusterrolebindings", "rolebindings"}, Verbs: standardVerbs()},
		{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"validatingadmissionpolicybindings"}, Verbs: standardVerbs()},
		// The bare workloads of a suspended project.
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"delete", "get", "list", "watch"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments", "replicasets"}, Verbs: []string{"get", "list", "patch", "watch"}},
		{APIGroups: []string{"kubevirt.io"}, Resources: []string{"virtualmachines"}, Verbs: []string{"get", "list", "patch"}},
		{APIGroups: []string{"aaq.kubevirt.io"}, Resources: []string{"applicationawareresourcequotas"}, Verbs: standardVerbs()},
		// Members get their access when the ResourceQuota of AAQ is in force.
		{APIGroups: []string{""}, Resources: []string{"resourcequotas"}, Verbs: []string{"get"}},
	}
}
