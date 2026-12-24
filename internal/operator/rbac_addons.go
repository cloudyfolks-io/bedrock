package operator

import (
	rbacv1 "k8s.io/api/rbac/v1"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func addonsRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"serviceaccounts", "services", "configmaps"}, Verbs: standardVerbs()},
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "create", "patch"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create", "delete", "get", "patch", "update"}},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: standardVerbs()},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"roles", "rolebindings"}, Verbs: standardVerbs()},
		{APIGroups: []string{"cert-manager.io"}, Resources: []string{"certificates", "issuers", "clusterissuers"}, Verbs: standardVerbs()},
		{APIGroups: []string{"admissionregistration.k8s.io"}, Resources: []string{"mutatingwebhookconfigurations", "validatingwebhookconfigurations"}, Verbs: standardVerbs()},
		{APIGroups: []string{"apps"}, Resources: []string{"daemonsets", "statefulsets"}, Verbs: standardVerbs()},
		{APIGroups: []string{"csi.ceph.io"}, Resources: []string{"drivers", "operatorconfigs"}, Verbs: standardVerbs()},
		{APIGroups: []string{"aaq.kubevirt.io"}, Resources: []string{"aaqs"}, Verbs: standardVerbs()},
		{APIGroups: []string{"scheduling.k8s.io"}, Resources: []string{"priorityclasses"}, Verbs: standardVerbs()},
		{APIGroups: []string{"batch"}, Resources: []string{"cronjobs"}, Verbs: standardVerbs()},
		{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: standardVerbs()},
		{APIGroups: []string{"traefik.io"}, Resources: []string{"ingressroutes", "middlewares", "serverstransports"}, Verbs: standardVerbs()},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: standardVerbs()},
		{APIGroups: []string{rbacv1.GroupName}, Resources: []string{"clusterroles", "clusterrolebindings"}, Verbs: standardVerbs()},
		{APIGroups: []string{"monitoring.coreos.com"}, Resources: []string{"servicemonitors", "prometheusrules"}, Verbs: standardVerbs()},
		{APIGroups: []string{"node.k8s.io"}, Resources: []string{"runtimeclasses"}, Verbs: standardVerbs()},
		{APIGroups: []string{"monitoring.coreos.com"}, Resources: []string{"alertmanagers", "podmonitors", "prometheuses"}, Verbs: standardVerbs()},
		{APIGroups: []string{"apiregistration.k8s.io"}, Resources: []string{"apiservices"}, Verbs: standardVerbs()},
		{APIGroups: []string{"monitoring.coreos.com"}, Resources: []string{"prometheusrules"}, Verbs: standardVerbs()},
		{APIGroups: []string{platformv1.GroupVersion.Group}, Resources: []string{"addons", "addons/status", "addons/finalizers"}, Verbs: standardVerbs()},
		{APIGroups: []string{databasev1.GroupVersion.Group}, Resources: []string{"databaseversions", "databaseclasses"}, Verbs: standardVerbs()},
	}
}
