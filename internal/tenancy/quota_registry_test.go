package tenancy

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
)

func registryQuota(size string) iamv1.ProjectQuota {
	return iamv1.ProjectQuota{RegistryStorage: quantity(size)}
}

func TestRegistryStorageIsNoKeyOfTheResourceQuota(t *testing.T) {
	hard := QuotaHard(iamv1.ProjectQuota{RegistryStorage: quantity("1Gi"), Storage: quantity("2Gi")})
	if len(hard) != 1 {
		t.Fatalf("hard %v", hard)
	}
	if usage := ProjectUsage(corev1.ResourceList{"": resource.MustParse("1")}); usage.RegistryStorage != nil {
		t.Fatalf("usage %+v", usage)
	}
}

func TestRegistryStorageCeilingIsSplitOverTheProjects(t *testing.T) {
	ceiling := iamv1.TenantQuota{RegistryStorage: quantity("10Gi"), CPU: quantity("1"), Projects: nil}
	projects := []iamv1.Project{
		projectAt("first", 0, registryQuota("6Gi"), "acme-first"),
		projectAt("second", time.Second, registryQuota("5Gi"), "acme-second"),
		projectAt("third", 2*time.Second, iamv1.ProjectQuota{}, "acme-third"),
		projectAt("fourth", 3*time.Second, registryQuota("4Gi"), "acme-fourth"),
	}
	other := projectAt("other", 0, registryQuota("1Gi"), "globex-other")
	other.Spec.TenantRef = "globex"
	projects = append(projects, other)
	// A missing CPU value does not stop a push: only this dimension counts.
	for name, want := range map[string]struct{ limit, refusal string }{
		"first":  {limit: "6Gi"},
		"second": {refusal: "tenant acme has no registryStorage left to allocate"},
		"third":  {refusal: "the project must set registryStorage because tenant acme limits it"},
		"fourth": {limit: "4Gi"},
	} {
		limit, refusal := RegistryLimit(ceiling, projects, name)
		if refusal != want.refusal || (want.limit == "") != (limit == nil) || limit != nil && limit.Cmp(resource.MustParse(want.limit)) != 0 {
			t.Errorf("%s: limit %v, refusal %q", name, limit, refusal)
		}
	}
	// Without a ceiling a project is as limited as it says.
	if limit, refusal := RegistryLimit(iamv1.TenantQuota{CPU: quantity("1")}, projects, "third"); limit != nil || refusal != "" {
		t.Errorf("third without a ceiling: %v %q", limit, refusal)
	}
	if limit, refusal := RegistryLimit(iamv1.TenantQuota{}, projects, "second"); refusal != "" || limit == nil {
		t.Errorf("second without a ceiling: %v %q", limit, refusal)
	}
}

func TestRegistryStorageCeilingIsAppliedAsForStorage(t *testing.T) {
	ceiling := iamv1.TenantQuota{RegistryStorage: quantity("10Gi")}
	projects := []iamv1.Project{projectAt("first", 0, iamv1.ProjectQuota{}, "")}
	if got := Decide(ceiling, projects, "first"); got.Admitted || got.Reason != ReasonQuotaRequired {
		t.Fatalf("a new project without a value: %+v", got)
	}
	usage := TenantUsage([]iamv1.Project{
		{Status: iamv1.ProjectStatus{Usage: registryQuota("1Gi")}},
		{Status: iamv1.ProjectStatus{Usage: registryQuota("2Gi")}},
	}, 0)
	if usage.RegistryStorage.Cmp(resource.MustParse("3Gi")) != 0 {
		t.Fatalf("usage %v", usage.RegistryStorage)
	}
}

func TestRegistryUsageOfAProjectIsTheSumOfItsRegistries(t *testing.T) {
	bytes := func(n int64) *int64 { return &n }
	registries := []registryv1.Registry{
		{Status: registryv1.RegistryStatus{UsedBytes: bytes(1 << 30)}},
		{Status: registryv1.RegistryStatus{UsedBytes: bytes(5)}},
		{},
	}
	if got := RegistryBytes(registries); got.Value() != 1<<30+5 {
		t.Fatalf("sum %s", got.String())
	}
}
