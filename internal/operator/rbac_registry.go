package operator

import (
	rbacv1 "k8s.io/api/rbac/v1"

	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

func registryRules() []rbacv1.PolicyRule {
	applied := []string{"create", "delete", "get", "patch"}
	return []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create", "get", "patch"}},
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"create", "get", "patch"}},
		// The workloads of the registry.
		{APIGroups: []string{""}, Resources: []string{"configmaps", "services"}, Verbs: applied},
		{APIGroups: []string{"apps"}, Resources: []string{"deployments"}, Verbs: []string{"create", "delete", "get", "list", "patch", "watch"}},
		{APIGroups: []string{"policy"}, Resources: []string{"poddisruptionbudgets"}, Verbs: applied},
		// The garbage collection, and the pods that it waits for.
		{APIGroups: []string{"batch"}, Resources: []string{"jobs"}, Verbs: []string{"create", "delete", "get"}},
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"list"}},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: applied},
		{APIGroups: []string{"cert-manager.io"}, Resources: []string{"certificates"}, Verbs: applied},
		{APIGroups: []string{"traefik.io"}, Resources: []string{"ingressroutes"}, Verbs: applied},
		{APIGroups: []string{registryv1.GroupVersion.Group}, Resources: []string{"registries", "registries/finalizers", "registrycredentials", "registrycredentials/finalizers", "registrymirrors", "registrymirrors/finalizers"}, Verbs: standardVerbs()},
	}
}
