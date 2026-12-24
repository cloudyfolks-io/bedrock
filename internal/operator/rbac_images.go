package operator

import (
	rbacv1 "k8s.io/api/rbac/v1"
)

func imagesRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{"cdi.kubevirt.io"}, Resources: []string{"datavolumes", "datasources", "dataimportcrons"}, Verbs: standardVerbs()},
		{APIGroups: []string{"snapshot.storage.k8s.io"}, Resources: []string{"volumesnapshots"}, Verbs: standardVerbs()},
		// The source claims of encrypted disks.
		{APIGroups: []string{""}, Resources: []string{"persistentvolumeclaims"}, Verbs: []string{"create", "delete", "get", "list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"namespaces"}, Verbs: []string{"get", "list", "watch"}},
		{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: standardVerbs()},
		{APIGroups: []string{"traefik.io"}, Resources: []string{"ingressroutes", "middlewares", "serverstransports"}, Verbs: standardVerbs()},
	}
}
