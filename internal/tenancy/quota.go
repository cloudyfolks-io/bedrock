package tenancy

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/storagequota"
)

const (
	resourceRequestsCPU     corev1.ResourceName = "requests.cpu"
	resourceRequestsMemory  corev1.ResourceName = "requests.memory"
	resourceRequestsStorage corev1.ResourceName = "requests.storage"
	resourceFileStorage     corev1.ResourceName = "filesystem.storageclass.storage.k8s.io/requests.storage"
	resourceCountVMs        corev1.ResourceName = "count/virtualmachines.compute.cloudyfolks.io"
	resourceCountContainers corev1.ResourceName = "count/containers.compute.cloudyfolks.io"
	resourceCountClusters   corev1.ResourceName = "count/kubernetesclusters.compute.cloudyfolks.io"
	resourceCountDatabases  corev1.ResourceName = "count/databases.database.cloudyfolks.io"
	resourceCountRegistries corev1.ResourceName = "count/registries.registry.cloudyfolks.io"
)

type Decision struct {
	Admitted     bool
	QuotaAllowed bool
	Reason       string
	Message      string
}

// dimension is one quantity that a project quota allocates and that a tenant
// may cap.
type dimension struct {
	name    string
	key     corev1.ResourceName
	project func(*iamv1.ProjectQuota) **resource.Quantity
	tenant  func(*iamv1.TenantQuota) **resource.Quantity
}

var dimensions = []dimension{
	{
		"cpu", resourceRequestsCPU,
		func(q *iamv1.ProjectQuota) **resource.Quantity { return &q.CPU },
		func(q *iamv1.TenantQuota) **resource.Quantity { return &q.CPU },
	},
	{
		"memory", resourceRequestsMemory,
		func(q *iamv1.ProjectQuota) **resource.Quantity { return &q.Memory },
		func(q *iamv1.TenantQuota) **resource.Quantity { return &q.Memory },
	},
	{
		"storage", resourceRequestsStorage,
		func(q *iamv1.ProjectQuota) **resource.Quantity { return &q.Storage },
		func(q *iamv1.TenantQuota) **resource.Quantity { return &q.Storage },
	},
	{
		"fileStorage", resourceFileStorage,
		func(q *iamv1.ProjectQuota) **resource.Quantity { return &q.FileStorage },
		func(q *iamv1.TenantQuota) **resource.Quantity { return &q.FileStorage },
	},
	{
		// The images of a registry are no objects of the cluster, so no
		// ResourceQuota counts them: the gate of the registry enforces it.
		"registryStorage", "",
		func(q *iamv1.ProjectQuota) **resource.Quantity { return &q.RegistryStorage },
		func(q *iamv1.TenantQuota) **resource.Quantity { return &q.RegistryStorage },
	},
}

// dimensionsFor adds to the fixed dimensions one for each volume type that
// limits name. Its accessors read a copy: usage writes the map itself.
func dimensionsFor(limits map[string]resource.Quantity) []dimension {
	all := slices.Clone(dimensions)
	for _, volumeType := range slices.Sorted(maps.Keys(limits)) {
		all = append(all, dimension{
			typeDimension(volumeType), storagequota.Key(volumeType),
			func(q *iamv1.ProjectQuota) **resource.Quantity { return entry(q.StorageByType, volumeType) },
			func(q *iamv1.TenantQuota) **resource.Quantity { return entry(q.StorageByType, volumeType) },
		})
	}
	return all
}

func typeDimension(volumeType string) string {
	return "storage of the volume type " + volumeType
}

func entry(limits map[string]resource.Quantity, name string) **resource.Quantity {
	var value *resource.Quantity
	if found, ok := limits[name]; ok {
		value = ptr.To(found.DeepCopy())
	}
	return &value
}

type allocation struct {
	count int32
	total map[string]resource.Quantity
}

func Decide(ceiling iamv1.TenantQuota, projects []iamv1.Project, name string) Decision {
	running := allocation{}
	for _, project := range inDecisionOrder(projects) {
		next := running.with(project.Spec.Quota)
		decision := judge(ceiling, next, project)
		if project.Name == name {
			return decision
		}
		running = advance(running, next, project, decision)
	}
	return Decision{}
}

func advance(running, next allocation, project iamv1.Project, decision Decision) allocation {
	switch {
	case holdsNoSlot(project):
		return running
	case decision.Admitted && decision.QuotaAllowed:
		return next
	case decision.Admitted:
		return allocation{count: running.count + 1, total: running.total}
	}
	return running
}

func holdsNoSlot(project iamv1.Project) bool {
	if provisioned(project) {
		return false
	}
	condition := meta.FindStatusCondition(project.Status.Conditions, ConditionNamespaceReady)
	return condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == ReasonNamespaceConflict
}

// RegistryLimit is what the registries of a project may store: its own limit,
// nil when it has none, or why the ceiling of its tenant allows it no push.
// The other dimensions do not count here.
func RegistryLimit(ceiling iamv1.TenantQuota, projects []iamv1.Project, name string) (*resource.Quantity, string) {
	index := slices.IndexFunc(projects, func(project iamv1.Project) bool { return project.Name == name })
	if index < 0 {
		return nil, ""
	}
	project := projects[index]
	if ceiling.RegistryStorage != nil {
		only := iamv1.TenantQuota{RegistryStorage: ceiling.RegistryStorage}
		if decision := Decide(only, projectsOfTenant(project.Spec.TenantRef, projects), name); !decision.QuotaAllowed {
			return nil, decision.Message
		}
	}
	return project.Spec.Quota.RegistryStorage, ""
}

// RegistryBytes is what the registries of a project store. A blob that two of
// them hold counts in both.
func RegistryBytes(registries []registryv1.Registry) resource.Quantity {
	var total int64
	for _, registry := range registries {
		if used := registry.Status.UsedBytes; used != nil {
			total += *used
		}
	}
	return *resource.NewQuantity(total, resource.BinarySI)
}

func QuotaHard(quota iamv1.ProjectQuota) corev1.ResourceList {
	hard := corev1.ResourceList{}
	for _, d := range dimensionsFor(quota.StorageByType) {
		if value := *d.project(&quota); value != nil && d.key != "" {
			hard[d.key] = value.DeepCopy()
		}
	}
	if quota.VMs != nil {
		hard[resourceCountVMs] = *resource.NewQuantity(int64(*quota.VMs), resource.DecimalSI)
	}
	if quota.Containers != nil {
		hard[resourceCountContainers] = *resource.NewQuantity(int64(*quota.Containers), resource.DecimalSI)
	}
	if quota.KubernetesClusters != nil {
		hard[resourceCountClusters] = *resource.NewQuantity(int64(*quota.KubernetesClusters), resource.DecimalSI)
	}
	if quota.Databases != nil {
		hard[resourceCountDatabases] = *resource.NewQuantity(int64(*quota.Databases), resource.DecimalSI)
	}
	if quota.Registries != nil {
		hard[resourceCountRegistries] = *resource.NewQuantity(int64(*quota.Registries), resource.DecimalSI)
	}
	return hard
}

func ProjectUsage(used corev1.ResourceList) iamv1.ProjectQuota {
	usage := iamv1.ProjectQuota{}
	for _, d := range dimensions {
		if value, found := used[d.key]; found && d.key != "" {
			*d.project(&usage) = ptr.To(value.DeepCopy())
		}
	}
	for name, value := range used {
		if volumeType := storagequota.TypeOfKey(name); volumeType != "" {
			usage.StorageByType = set(usage.StorageByType, volumeType, value)
		}
	}
	if value, found := used[resourceCountVMs]; found {
		usage.VMs = ptr.To(int32(value.Value()))
	}
	if value, found := used[resourceCountContainers]; found {
		usage.Containers = ptr.To(int32(value.Value()))
	}
	if value, found := used[resourceCountClusters]; found {
		usage.KubernetesClusters = ptr.To(int32(value.Value()))
	}
	if value, found := used[resourceCountDatabases]; found {
		usage.Databases = ptr.To(int32(value.Value()))
	}
	if value, found := used[resourceCountRegistries]; found {
		usage.Registries = ptr.To(int32(value.Value()))
	}
	return usage
}

func TenantUsage(projects []iamv1.Project, elasticIPs int) iamv1.TenantQuota {
	total := allocation{}
	types := map[string]resource.Quantity{}
	for _, project := range projects {
		total = total.with(project.Status.Usage)
		maps.Copy(types, project.Status.Usage.StorageByType)
	}
	usage := iamv1.TenantQuota{Projects: ptr.To(total.count), ElasticIPs: ptr.To(int32(elasticIPs))}
	for _, d := range dimensions {
		*d.tenant(&usage) = ptr.To(total.total[d.name])
	}
	for volumeType := range types {
		usage.StorageByType = set(usage.StorageByType, volumeType, total.total[typeDimension(volumeType)])
	}
	return usage
}

func (a allocation) with(quota iamv1.ProjectQuota) allocation {
	next := allocation{count: a.count + 1, total: maps.Clone(a.total)}
	if next.total == nil {
		next.total = map[string]resource.Quantity{}
	}
	for _, d := range dimensionsFor(quota.StorageByType) {
		next.total[d.name] = sum(a.total[d.name], *d.project(&quota))
	}
	return next
}

func set(limits map[string]resource.Quantity, name string, value resource.Quantity) map[string]resource.Quantity {
	if limits == nil {
		limits = map[string]resource.Quantity{}
	}
	limits[name] = value.DeepCopy()
	return limits
}

func sum(base resource.Quantity, extra *resource.Quantity) resource.Quantity {
	total := base.DeepCopy()
	if extra != nil {
		total.Add(*extra)
	}
	return total
}

func provisioned(project iamv1.Project) bool {
	return project.Status.Namespace != ""
}

func inDecisionOrder(projects []iamv1.Project) []iamv1.Project {
	ordered := slices.Clone(projects)
	slices.SortStableFunc(ordered, func(a, b iamv1.Project) int {
		if byState := cmp.Compare(boolRank(provisioned(b)), boolRank(provisioned(a))); byState != 0 {
			return byState
		}
		if byTime := a.CreationTimestamp.Time.Compare(b.CreationTimestamp.Time); byTime != 0 {
			return byTime
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return ordered
}

func boolRank(value bool) int {
	if value {
		return 1
	}
	return 0
}

func judge(ceiling iamv1.TenantQuota, next allocation, project iamv1.Project) Decision {
	tenant := project.Spec.TenantRef
	over := overAllocated(ceiling, next)
	missing := missingRequired(ceiling, project.Spec.Quota)
	overAllocation := Decision{Reason: ReasonTenantQuotaExceeded, Message: fmt.Sprintf("tenant %s has no %s left to allocate", tenant, over)}
	required := Decision{Reason: ReasonQuotaRequired, Message: fmt.Sprintf("the project must set %s because tenant %s limits it", fieldOf(missing), tenant)}
	if provisioned(project) {
		switch {
		case missing != "":
			required.Admitted = true
			return required
		case over != "":
			overAllocation.Admitted = true
			return overAllocation
		}
		return Decision{Admitted: true, QuotaAllowed: true}
	}
	switch {
	case ceiling.Projects != nil && next.count > *ceiling.Projects:
		return Decision{Reason: ReasonProjectQuotaExceeded, Message: fmt.Sprintf("tenant %s allows %d projects", tenant, *ceiling.Projects)}
	case missing != "":
		return required
	case over != "":
		return overAllocation
	}
	return Decision{Admitted: true, QuotaAllowed: true}
}

func missingRequired(ceiling iamv1.TenantQuota, quota iamv1.ProjectQuota) string {
	for _, d := range dimensionsFor(ceiling.StorageByType) {
		if *d.tenant(&ceiling) != nil && *d.project(&quota) == nil {
			return d.name
		}
	}
	return ""
}

func fieldOf(dimensionName string) string {
	if volumeType, found := strings.CutPrefix(dimensionName, typeDimension("")); found {
		return "storageByType." + volumeType
	}
	return dimensionName
}

func overAllocated(ceiling iamv1.TenantQuota, next allocation) string {
	for _, d := range dimensionsFor(ceiling.StorageByType) {
		if exceeds(*d.tenant(&ceiling), next.total[d.name]) {
			return d.name
		}
	}
	return ""
}

func exceeds(ceiling *resource.Quantity, total resource.Quantity) bool {
	return ceiling != nil && total.Cmp(*ceiling) > 0
}
