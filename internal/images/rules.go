package images

import (
	rbacv1 "k8s.io/api/rbac/v1"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func UploadHandlerRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{APIGroups: []string{"upload.cdi.kubevirt.io"}, Resources: []string{"uploadtokenrequests"}, Verbs: []string{"create"}},
		{APIGroups: []string{computev1.GroupVersion.Group}, Resources: []string{"images"}, Verbs: []string{"get"}},
		{APIGroups: []string{platformv1.GroupVersion.Group}, Resources: []string{"settings"}, Verbs: []string{"get", "list"}},
	}
}
