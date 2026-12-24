package tenancy

import (
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

const (
	ManageVerb        = "manage"
	DefaultSubnetName = "default"
	DefaultPolicyName = "default"
	QuotaName         = "project-quota"
	GatingLabel       = "application-aware-quota/enable-gating"
	SubnetPrefixBits  = 24
	Interval          = 30 * time.Second
	// managedQuotaSuffix ends the name of the ResourceQuota that AAQ makes for
	// an ApplicationAwareResourceQuota: RQSuffix of its rq-controller.
	managedQuotaSuffix = "-non-schedulable-resources-managed-rq-x"
	// quotaInterval is how soon a project whose quota is not in force yet is
	// looked at again.
	quotaInterval = time.Second
)

var QuotaGVK = schema.GroupVersionKind{Group: "aaq.kubevirt.io", Version: "v1alpha1", Kind: "ApplicationAwareResourceQuota"}

func ProjectObjectLabels(project iamv1.Project) map[string]string {
	return commonv1.TenantLabels("Project", project.Name, project.Spec.TenantRef, project.Name)
}

func TenantObjectLabels(tenant iamv1.Tenant) map[string]string {
	return commonv1.TenantLabels("Tenant", tenant.Name, tenant.Name, "")
}
