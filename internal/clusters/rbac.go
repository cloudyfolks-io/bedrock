package clusters

import (
	rbacv1 "k8s.io/api/rbac/v1"
)

func rule(group string, resources []string, verbs ...string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: resources, Verbs: verbs}
}

func OperatorRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		rule("k0smotron.io", []string{"clusters", "jointokenrequests"}, "create", "delete", "get", "list", "patch", "watch"),
		// The certificate renewal annotates the etcd StatefulSet, so k0smotron
		// reconciles and signs the etcd Secrets again.
		rule("apps", []string{"statefulsets"}, "get", "list", "patch", "watch"),
		// The certificate renewal reads the k0smotron controller.
		rule("apps", []string{"deployments"}, "get"),
		rule("", []string{"persistentvolumeclaims"}, "get", "list", "watch"),
		rule("", []string{"resourcequotas"}, "list"),
		rule("", []string{"secrets"}, "create", "delete", "get", "patch"),
		// The certificate renewal replaces the etcd and control plane pods
		// through the eviction API, so the disruption budgets hold.
		rule("", []string{"pods/eviction"}, "create"),
		rule("compute.cloudyfolks.io", []string{"kubernetesclusters/finalizers"}, "update"),
	}
}
