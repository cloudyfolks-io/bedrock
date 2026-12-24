package tenancy

import (
	"fmt"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
)

var epoch = time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)

func quantity(text string) *resource.Quantity {
	parsed := resource.MustParse(text)
	return &parsed
}

func projectAt(name string, offset time.Duration, quota iamv1.ProjectQuota, namespace string) iamv1.Project {
	return iamv1.Project{
		ObjectMeta: metav1.ObjectMeta{Name: name, CreationTimestamp: metav1.NewTime(epoch.Add(offset))},
		Spec:       iamv1.ProjectSpec{TenantRef: "acme", Quota: quota},
		Status:     iamv1.ProjectStatus{Namespace: namespace},
	}
}

func cpuQuota(cpu string) iamv1.ProjectQuota {
	return iamv1.ProjectQuota{CPU: quantity(cpu)}
}

func shuffles(projects []iamv1.Project) [][]iamv1.Project {
	n := len(projects)
	out := make([][]iamv1.Project, 0, n)
	for shift := 0; shift < n; shift++ {
		rotated := append(append([]iamv1.Project{}, projects[shift:]...), projects[:shift]...)
		out = append(out, rotated)
	}
	return out
}

func TestDecideAdmitsInCreationOrder(t *testing.T) {
	ceiling := iamv1.TenantQuota{Projects: ptr.To(int32(2))}
	projects := []iamv1.Project{
		projectAt("first", 0, iamv1.ProjectQuota{}, ""),
		projectAt("second", time.Second, iamv1.ProjectQuota{}, ""),
		projectAt("third", 2*time.Second, iamv1.ProjectQuota{}, ""),
	}
	for _, order := range shuffles(projects) {
		if got := Decide(ceiling, order, "first"); !got.Admitted {
			t.Fatalf("first: %+v", got)
		}
		if got := Decide(ceiling, order, "second"); !got.Admitted {
			t.Fatalf("second: %+v", got)
		}
		got := Decide(ceiling, order, "third")
		if got.Admitted || got.QuotaAllowed || got.Reason != ReasonProjectQuotaExceeded {
			t.Fatalf("third: %+v", got)
		}
	}
}

func TestDecideTieBreaksByName(t *testing.T) {
	ceiling := iamv1.TenantQuota{Projects: ptr.To(int32(1))}
	projects := []iamv1.Project{projectAt("b", 0, iamv1.ProjectQuota{}, ""), projectAt("a", 0, iamv1.ProjectQuota{}, "")}
	if got := Decide(ceiling, projects, "a"); !got.Admitted {
		t.Fatalf("a: %+v", got)
	}
	if got := Decide(ceiling, projects, "b"); got.Admitted {
		t.Fatalf("b: %+v", got)
	}
}

func TestDecideProjectCountCeiling(t *testing.T) {
	ceiling := iamv1.TenantQuota{Projects: ptr.To(int32(0))}
	got := Decide(ceiling, []iamv1.Project{projectAt("a", 0, iamv1.ProjectQuota{}, "")}, "a")
	if got.Admitted || got.Message != "tenant acme allows 0 projects" {
		t.Fatalf("got %+v", got)
	}
}

func TestDecideAllocationCeiling(t *testing.T) {
	ceiling := iamv1.TenantQuota{CPU: quantity("8")}
	projects := []iamv1.Project{projectAt("older", 0, cpuQuota("5"), ""), projectAt("newer", time.Second, cpuQuota("4"), "")}
	got := Decide(ceiling, projects, "newer")
	if got.Admitted || got.QuotaAllowed || got.Reason != ReasonTenantQuotaExceeded || !strings.Contains(got.Message, "cpu") {
		t.Fatalf("got %+v", got)
	}
	if older := Decide(ceiling, projects, "older"); !older.Admitted || !older.QuotaAllowed {
		t.Fatalf("older: %+v", older)
	}
}

func TestDecideChecksEveryAllocatedResource(t *testing.T) {
	ceiling := iamv1.TenantQuota{Memory: quantity("16Gi"), Storage: quantity("200Gi"), FileStorage: quantity("50Gi")}
	cases := []struct {
		name     string
		first    iamv1.ProjectQuota
		second   iamv1.ProjectQuota
		resource string
	}{
		{"memory", iamv1.ProjectQuota{Memory: quantity("10Gi"), Storage: quantity("150Gi"), FileStorage: quantity("1Gi")}, iamv1.ProjectQuota{Memory: quantity("10Gi"), Storage: quantity("10Gi"), FileStorage: quantity("1Gi")}, "memory"},
		{"storage", iamv1.ProjectQuota{Memory: quantity("4Gi"), Storage: quantity("150Gi"), FileStorage: quantity("1Gi")}, iamv1.ProjectQuota{Memory: quantity("4Gi"), Storage: quantity("60Gi"), FileStorage: quantity("1Gi")}, "storage"},
		{"file storage", iamv1.ProjectQuota{Memory: quantity("4Gi"), Storage: quantity("50Gi"), FileStorage: quantity("40Gi")}, iamv1.ProjectQuota{Memory: quantity("4Gi"), Storage: quantity("20Gi"), FileStorage: quantity("20Gi")}, "fileStorage"},
	}
	for _, c := range cases {
		projects := []iamv1.Project{projectAt("a", 0, c.first, ""), projectAt("b", time.Second, c.second, "")}
		got := Decide(ceiling, projects, "b")
		if got.Admitted || got.Reason != ReasonTenantQuotaExceeded || !strings.Contains(got.Message, c.resource) {
			t.Fatalf("%s: %+v", c.name, got)
		}
	}
}

func TestDecideKeepsProvisionedProjects(t *testing.T) {
	ceiling := iamv1.TenantQuota{Projects: ptr.To(int32(1))}
	projects := []iamv1.Project{
		projectAt("newer", time.Second, iamv1.ProjectQuota{}, "acme-newer"),
		projectAt("older", 0, iamv1.ProjectQuota{}, "acme-older"),
		projectAt("fresh", 2*time.Second, iamv1.ProjectQuota{}, ""),
	}
	for _, name := range []string{"newer", "older"} {
		if got := Decide(ceiling, projects, name); !got.Admitted {
			t.Fatalf("%s: %+v", name, got)
		}
	}
	if got := Decide(ceiling, projects, "fresh"); got.Admitted {
		t.Fatalf("fresh: %+v", got)
	}
}

func TestDecideProvisionedOverAllocationLosesOnlyTheQuota(t *testing.T) {
	ceiling := iamv1.TenantQuota{CPU: quantity("8")}
	projects := []iamv1.Project{projectAt("a-data", 0, cpuQuota("4"), "acme-a-data"), projectAt("b-web", time.Second, cpuQuota("6"), "acme-b-web")}
	got := Decide(ceiling, projects, "b-web")
	if !got.Admitted || got.QuotaAllowed || got.Reason != ReasonTenantQuotaExceeded {
		t.Fatalf("got %+v", got)
	}
	if first := Decide(ceiling, projects, "a-data"); !first.Admitted || !first.QuotaAllowed {
		t.Fatalf("a-data: %+v", first)
	}
}

func TestDecideUnsetCeilingIsUnlimited(t *testing.T) {
	projects := []iamv1.Project{projectAt("a", 0, cpuQuota("1000"), ""), projectAt("b", time.Second, cpuQuota("1000"), "")}
	for _, name := range []string{"a", "b"} {
		if got := Decide(iamv1.TenantQuota{}, projects, name); !got.Admitted || !got.QuotaAllowed {
			t.Fatalf("%s: %+v", name, got)
		}
	}
}

func TestDecideUnknownProjectIsTheZeroDecision(t *testing.T) {
	if got := Decide(iamv1.TenantQuota{}, nil, "ghost"); got != (Decision{}) {
		t.Fatalf("got %+v", got)
	}
}

func TestQuotaHardMapsEveryResource(t *testing.T) {
	got := QuotaHard(iamv1.ProjectQuota{CPU: quantity("8"), Memory: quantity("16Gi"), Storage: quantity("200Gi"), FileStorage: quantity("50Gi"), VMs: ptr.To(int32(5)), Containers: ptr.To(int32(12)), KubernetesClusters: ptr.To(int32(2)), Databases: ptr.To(int32(5)), Registries: ptr.To(int32(3))})
	want := map[corev1.ResourceName]string{
		"requests.cpu":     "8",
		"requests.memory":  "16Gi",
		"requests.storage": "200Gi",
		"filesystem.storageclass.storage.k8s.io/requests.storage": "50Gi",
		"count/virtualmachines.compute.cloudyfolks.io":            "5",
		"count/containers.compute.cloudyfolks.io":                 "12",
		"count/kubernetesclusters.compute.cloudyfolks.io":         "2",
		"count/databases.database.cloudyfolks.io":                 "5",
		"count/registries.registry.cloudyfolks.io":                "3",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for name, text := range want {
		value := got[name]
		if value.String() != text {
			t.Fatalf("%s = %s, want %s", name, value.String(), text)
		}
	}
}

func TestQuotaHardOmitsUnsetResources(t *testing.T) {
	if got := QuotaHard(cpuQuota("2")); len(got) != 1 {
		t.Fatalf("got %v", got)
	}
	if got := QuotaHard(iamv1.ProjectQuota{}); got == nil || len(got) != 0 {
		t.Fatalf("got %#v", got)
	}
}

func TestProjectUsageMapsBack(t *testing.T) {
	used := corev1.ResourceList{
		"requests.cpu":     resource.MustParse("2"),
		"requests.memory":  resource.MustParse("4Gi"),
		"requests.storage": resource.MustParse("10Gi"),
		"filesystem.storageclass.storage.k8s.io/requests.storage": resource.MustParse("6Gi"),
		"count/virtualmachines.compute.cloudyfolks.io":            resource.MustParse("3"),
		"count/containers.compute.cloudyfolks.io":                 resource.MustParse("4"),
		"count/kubernetesclusters.compute.cloudyfolks.io":         resource.MustParse("1"),
		"count/databases.database.cloudyfolks.io":                 resource.MustParse("2"),
		"count/registries.registry.cloudyfolks.io":                resource.MustParse("2"),
		"pods": resource.MustParse("9"),
	}
	got := ProjectUsage(used)
	if got.CPU.String() != "2" || got.Memory.String() != "4Gi" || got.Storage.String() != "10Gi" || got.FileStorage.String() != "6Gi" || *got.VMs != 3 || *got.Containers != 4 || *got.KubernetesClusters != 1 || *got.Databases != 2 || *got.Registries != 2 {
		t.Fatalf("got %+v", got)
	}
	partial := ProjectUsage(corev1.ResourceList{"requests.cpu": resource.MustParse("1")})
	if partial.Memory != nil || partial.Storage != nil || partial.FileStorage != nil || partial.VMs != nil || partial.Containers != nil || partial.KubernetesClusters != nil || partial.Databases != nil || partial.Registries != nil {
		t.Fatalf("partial %+v", partial)
	}
}

func TestTenantUsageSumsProjects(t *testing.T) {
	first := projectAt("a", 0, iamv1.ProjectQuota{}, "")
	first.Status.Usage = iamv1.ProjectQuota{CPU: quantity("2"), Memory: quantity("4Gi")}
	second := projectAt("b", 0, iamv1.ProjectQuota{}, "")
	second.Status.Usage = iamv1.ProjectQuota{CPU: quantity("3"), Storage: quantity("10Gi"), FileStorage: quantity("6Gi")}
	got := TenantUsage([]iamv1.Project{first, second}, 2)
	if fmt.Sprintf("%s %s %s %s %d %d", got.CPU, got.Memory, got.Storage, got.FileStorage, *got.Projects, *got.ElasticIPs) != "5 4Gi 10Gi 6Gi 2 2" {
		t.Fatalf("got %+v", got)
	}
}

func TestTenantUsageWithoutProjects(t *testing.T) {
	got := TenantUsage(nil, 0)
	if !got.CPU.IsZero() || !got.Memory.IsZero() || !got.Storage.IsZero() || !got.FileStorage.IsZero() || *got.Projects != 0 || *got.ElasticIPs != 0 {
		t.Fatalf("got %+v", got)
	}
}

func TestDecideRequiresEveryCeilingedResource(t *testing.T) {
	full := iamv1.ProjectQuota{CPU: quantity("1"), Memory: quantity("1Gi"), Storage: quantity("1Gi"), FileStorage: quantity("1Gi")}
	cases := []struct {
		name     string
		ceiling  iamv1.TenantQuota
		without  func(iamv1.ProjectQuota) iamv1.ProjectQuota
		resource string
	}{
		{"cpu", iamv1.TenantQuota{CPU: quantity("8")}, func(q iamv1.ProjectQuota) iamv1.ProjectQuota { q.CPU = nil; return q }, "cpu"},
		{"memory", iamv1.TenantQuota{Memory: quantity("16Gi")}, func(q iamv1.ProjectQuota) iamv1.ProjectQuota { q.Memory = nil; return q }, "memory"},
		{"storage", iamv1.TenantQuota{Storage: quantity("200Gi")}, func(q iamv1.ProjectQuota) iamv1.ProjectQuota { q.Storage = nil; return q }, "storage"},
		{"file storage", iamv1.TenantQuota{FileStorage: quantity("50Gi")}, func(q iamv1.ProjectQuota) iamv1.ProjectQuota { q.FileStorage = nil; return q }, "fileStorage"},
	}
	for _, c := range cases {
		missing := []iamv1.Project{projectAt("a", 0, c.without(full), "")}
		got := Decide(c.ceiling, missing, "a")
		if got.Admitted || got.QuotaAllowed || got.Reason != ReasonQuotaRequired || !strings.Contains(got.Message, c.resource) {
			t.Fatalf("%s unprovisioned: %+v", c.name, got)
		}
		kept := []iamv1.Project{projectAt("a", 0, c.without(full), "acme-a")}
		got = Decide(c.ceiling, kept, "a")
		if !got.Admitted || got.QuotaAllowed || got.Reason != ReasonQuotaRequired {
			t.Fatalf("%s provisioned: %+v", c.name, got)
		}
		complete := []iamv1.Project{projectAt("a", 0, full, "")}
		if got := Decide(c.ceiling, complete, "a"); !got.Admitted || !got.QuotaAllowed {
			t.Fatalf("%s complete: %+v", c.name, got)
		}
	}
}

func TestDecideAcceptsUnsetResourcesWithoutCeiling(t *testing.T) {
	ceiling := iamv1.TenantQuota{CPU: quantity("8")}
	projects := []iamv1.Project{projectAt("a", 0, cpuQuota("1"), "")}
	if got := Decide(ceiling, projects, "a"); !got.Admitted || !got.QuotaAllowed {
		t.Fatalf("got %+v", got)
	}
}

func TestDecideConflictedProjectHoldsNoSlot(t *testing.T) {
	ceiling := iamv1.TenantQuota{Projects: ptr.To(int32(1))}
	stuck := projectAt("a-stuck", 0, iamv1.ProjectQuota{}, "")
	stuck.Status.Conditions = []metav1.Condition{{Type: ConditionNamespaceReady, Status: metav1.ConditionFalse, Reason: ReasonNamespaceConflict}}
	projects := []iamv1.Project{stuck, projectAt("b-free", time.Second, iamv1.ProjectQuota{}, "")}
	if got := Decide(ceiling, projects, "b-free"); !got.Admitted {
		t.Fatalf("b-free: %+v", got)
	}
}

func TestDecideDeniedProvisionedProjectDoesNotPoisonLaterOnes(t *testing.T) {
	ceiling := iamv1.TenantQuota{CPU: quantity("8")}
	projects := []iamv1.Project{
		projectAt("a", 0, cpuQuota("4"), "acme-a"),
		projectAt("b", time.Second, cpuQuota("6"), "acme-b"),
		projectAt("c", 2*time.Second, cpuQuota("3"), "acme-c"),
	}
	if got := Decide(ceiling, projects, "b"); got.QuotaAllowed {
		t.Fatalf("b: %+v", got)
	}
	if got := Decide(ceiling, projects, "c"); !got.QuotaAllowed {
		t.Fatalf("c: %+v", got)
	}
}

func typed(limits map[string]string) map[string]resource.Quantity {
	out := map[string]resource.Quantity{}
	for name, value := range limits {
		out[name] = resource.MustParse(value)
	}
	return out
}

func TestQuotaHardLimitsTheClassOfEachVolumeType(t *testing.T) {
	hard := QuotaHard(iamv1.ProjectQuota{StorageByType: typed(map[string]string{"block": "10Gi", "fast": "0", "filesystem": "1Gi"})})
	want := map[corev1.ResourceName]string{
		"block.storageclass.storage.k8s.io/requests.storage":         "10Gi",
		"vt-fast.storageclass.storage.k8s.io/requests.storage":       "0",
		"vt-filesystem.storageclass.storage.k8s.io/requests.storage": "1Gi",
	}
	if len(hard) != len(want) {
		t.Fatalf("hard %v", hard)
	}
	for name, value := range want {
		got := hard[name]
		if _, found := hard[name]; !found || got.Cmp(resource.MustParse(value)) != 0 {
			t.Errorf("%s is %s, want %s", name, got.String(), value)
		}
	}
}

func TestProjectUsageReportsBytesPerVolumeType(t *testing.T) {
	usage := ProjectUsage(corev1.ResourceList{
		"requests.storage": resource.MustParse("30Gi"),
		"block.storageclass.storage.k8s.io/requests.storage":      resource.MustParse("10Gi"),
		"vt-fast.storageclass.storage.k8s.io/requests.storage":    resource.MustParse("20Gi"),
		"filesystem.storageclass.storage.k8s.io/requests.storage": resource.MustParse("1Gi"),
	})
	fast, block := usage.StorageByType["fast"], usage.StorageByType["block"]
	if len(usage.StorageByType) != 2 || fast.Cmp(resource.MustParse("20Gi")) != 0 || block.Cmp(resource.MustParse("10Gi")) != 0 {
		t.Fatalf("storageByType %v", usage.StorageByType)
	}
	if ProjectUsage(corev1.ResourceList{"requests.storage": resource.MustParse("1Gi")}).StorageByType != nil {
		t.Fatal("a project without type limits reports types")
	}
}

func TestTenantUsageSumsVolumeTypes(t *testing.T) {
	projects := []iamv1.Project{
		{Status: iamv1.ProjectStatus{Usage: iamv1.ProjectQuota{StorageByType: typed(map[string]string{"fast": "1Gi"})}}},
		{Status: iamv1.ProjectStatus{Usage: iamv1.ProjectQuota{StorageByType: typed(map[string]string{"fast": "2Gi", "block": "5Gi"})}}},
	}
	usage := TenantUsage(projects, 0)
	fast, block := usage.StorageByType["fast"], usage.StorageByType["block"]
	if len(usage.StorageByType) != 2 || fast.Cmp(resource.MustParse("3Gi")) != 0 || block.Cmp(resource.MustParse("5Gi")) != 0 {
		t.Fatalf("storageByType %v", usage.StorageByType)
	}
	if TenantUsage(projects[:0], 0).StorageByType != nil {
		t.Fatal("a tenant without type usage reports types")
	}
}

func TestDecideTypeCeiling(t *testing.T) {
	ceiling := iamv1.TenantQuota{StorageByType: typed(map[string]string{"fast": "10Gi"})}
	limit := func(value string) iamv1.ProjectQuota {
		return iamv1.ProjectQuota{StorageByType: typed(map[string]string{"fast": value})}
	}
	projects := []iamv1.Project{
		projectAt("first", 0, limit("6Gi"), "acme-first"),
		projectAt("second", time.Second, limit("5Gi"), "acme-second"),
		projectAt("third", 2*time.Second, iamv1.ProjectQuota{}, "acme-third"),
		projectAt("fourth", 3*time.Second, limit("5Gi"), ""),
		projectAt("fifth", 4*time.Second, limit("4Gi"), ""),
	}
	want := map[string]Decision{
		"first":  {Admitted: true, QuotaAllowed: true},
		"second": {Admitted: true, Reason: ReasonTenantQuotaExceeded, Message: "tenant acme has no storage of the volume type fast left to allocate"},
		"third":  {Admitted: true, Reason: ReasonQuotaRequired, Message: "the project must set storageByType.fast because tenant acme limits it"},
		"fourth": {Reason: ReasonTenantQuotaExceeded, Message: "tenant acme has no storage of the volume type fast left to allocate"},
		"fifth":  {Admitted: true, QuotaAllowed: true},
	}
	for name, decision := range want {
		if got := Decide(ceiling, projects, name); got != decision {
			t.Errorf("%s: %+v, want %+v", name, got, decision)
		}
	}
}
