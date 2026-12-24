package registry

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/tenancy"
)

// What a Registry may store has two limits: its own quotaGB, and the
// registryStorage of its project, which all registries of the project share.
// Both count the real size of each blob, once in each Registry: one that a
// manifest of the Registry names, tagged or not, and one that was uploaded
// after the last garbage collection and has no manifest. An upload that still
// runs does not count in the status; the gate counts it when it ends. The gate,
// the condition of a Registry and the usage of its project follow this one rule.

const (
	ConditionQuotaExceeded = "QuotaExceeded"

	reasonRegistryLimit = "RegistryLimit"
	reasonProjectLimit  = "ProjectLimit"
	reasonWithinQuota   = "WithinQuota"

	gib = int64(1) << 30

	quotaRemedy = "; delete images and let the garbage collection run, or raise the limit"
)

// bound is one limit on what a Registry may store.
type bound struct {
	reason, name string
	bytes        int64
	// others is what counts against the limit outside this Registry.
	others int64
}

// allowance is what a Registry may still store.
type allowance struct {
	// used is what the status of the Registry says that it stores.
	used   int64
	bounds []bound
	// refusal says why the tenant allows the project no push.
	refusal string
}

func ownLimit(registry *registryv1.Registry) (int64, bool) {
	if registry.Spec.QuotaGB == nil {
		return 0, false
	}
	return *registry.Spec.QuotaGB * gib, true
}

func storedBy(registry *registryv1.Registry) int64 {
	if registry.Status.UsedBytes == nil {
		return 0
	}
	return *registry.Status.UsedBytes
}

func allowanceOf(ctx context.Context, c client.Reader, registry *registryv1.Registry) (allowance, error) {
	held := allowance{used: storedBy(registry)}
	if limit, ok := ownLimit(registry); ok {
		held.bounds = append(held.bounds, bound{reason: reasonRegistryLimit, name: "the Registry (quotaGB)", bytes: limit})
	}
	var projects iamv1.ProjectList
	if err := c.List(ctx, &projects); err != nil {
		return allowance{}, err
	}
	index := slices.IndexFunc(projects.Items, func(project iamv1.Project) bool {
		return iamv1.ProjectNamespace(project.Spec.TenantRef, project.Name) == registry.Namespace
	})
	if index < 0 {
		return held, nil
	}
	project := projects.Items[index]
	var tenant iamv1.Tenant
	if err := c.Get(ctx, client.ObjectKey{Name: project.Spec.TenantRef}, &tenant); client.IgnoreNotFound(err) != nil {
		return allowance{}, err
	}
	limit, refusal := tenancy.RegistryLimit(tenant.Spec.Quota, projects.Items, project.Name)
	held.refusal = refusal
	if limit == nil {
		return held, nil
	}
	var registries registryv1.RegistryList
	if err := c.List(ctx, &registries, client.InNamespace(registry.Namespace)); err != nil {
		return allowance{}, err
	}
	others := slices.DeleteFunc(registries.Items, func(other registryv1.Registry) bool { return other.Name == registry.Name })
	total := tenancy.RegistryBytes(others)
	held.bounds = append(held.bounds, bound{reason: reasonProjectLimit, name: "the project (registryStorage)", bytes: limit.Value(), others: total.Value()})
	return held, nil
}

func (a allowance) limited() bool { return a.refusal != "" || len(a.bounds) > 0 }

// reached is the first limit that leaves no room when the Registry stores used.
func (a allowance) reached(used int64) (bound, bool) {
	return a.first(func(b bound) bool { return b.others+used >= b.bytes })
}

// exceeded is the first limit that the Registry goes over when it stores used.
func (a allowance) exceeded(used int64) (bound, bool) {
	return a.first(func(b bound) bool { return b.others+used > b.bytes })
}

func (a allowance) first(match func(bound) bool) (bound, bool) {
	index := slices.IndexFunc(a.bounds, match)
	if index < 0 {
		return bound{}, false
	}
	return a.bounds[index], true
}

// tightest is the limit with the least room, and the room.
func (a allowance) tightest() (bound, int64) {
	least, room := bound{}, int64(math.MaxInt64)
	for _, b := range a.bounds {
		if left := b.bytes - b.others - a.used; left < room {
			least, room = b, left
		}
	}
	return least, room
}

// docker and crane show these to the person who pushes.
func noPush(refusal string) string { return "the project takes no push: " + refusal }

func (b bound) full(used int64) string {
	return fmt.Sprintf("the storage limit of %s is reached: %s of %s are used%s", b.name, sizeOf(b.others+used), sizeOf(b.bytes), quotaRemedy)
}

func (b bound) tooLarge(used int64) string {
	return fmt.Sprintf("the upload does not fit the storage limit of %s: %s of %s are used%s", b.name, sizeOf(b.others+used), sizeOf(b.bytes), quotaRemedy)
}

func (b bound) overWith(used int64) string {
	return fmt.Sprintf("the image does not fit the storage limit of %s: %s of %s would be used%s", b.name, sizeOf(b.others+used), sizeOf(b.bytes), quotaRemedy)
}

func sizeOf(bytes int64) string {
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	value, unit := float64(bytes)/1024, 0
	for value >= 1024 && unit < len(units)-1 {
		value, unit = value/1024, unit+1
	}
	return fmt.Sprintf("%.1f %s", value, units[unit])
}

// condition says whether a push to the Registry can start.
func (a allowance) condition(generation int64) metav1.Condition {
	condition := metav1.Condition{Type: ConditionQuotaExceeded, Status: metav1.ConditionTrue, Reason: reasonProjectLimit, ObservedGeneration: generation}
	if a.refusal != "" {
		condition.Message = noPush(a.refusal)
		return condition
	}
	if b, ok := a.reached(a.used); ok {
		condition.Reason, condition.Message = b.reason, b.full(a.used)
		return condition
	}
	condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reasonWithinQuota, "no storage limit is reached"
	return condition
}

// uploadOffset is how much an upload session holds, as the state in its URL
// says. The registry signs the state and refuses any other, so here it is
// only what a client says: it never makes room.
func uploadOffset(state string) int64 {
	const signature = 32
	raw, err := base64.URLEncoding.DecodeString(state)
	if err != nil || len(raw) < signature {
		return 0
	}
	var upload struct{ Offset int64 }
	if err := json.Unmarshal(raw[signature:], &upload); err != nil {
		return 0
	}
	return max(upload.Offset, 0)
}

// CountIn counts in the bucket of the registry what the repositories of a
// Registry store, and keeps there what running writes add to it.
func CountIn(config GateConfig, c client.Reader, objects *s3.Client, endpoint, bucket string) GateConfig {
	scanner := &inventory.Scanner{}
	hosted := func(ctx context.Context) (inventory.Bucket, error) {
		var identity corev1.Secret
		if err := c.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: StoreIdentity}, &identity); err != nil {
			return inventory.Bucket{}, err
		}
		return bucketWith(identity, objects, endpoint, bucket), nil
	}
	config.Cluster = c
	config.Stored = func(ctx context.Context, namespace string, also ...string) (map[string]int64, error) {
		held, err := hosted(ctx)
		if err != nil {
			return nil, err
		}
		state, err := readCollection(ctx, c)
		if err != nil {
			return nil, err
		}
		return scanner.Stored(ctx, held, repositoriesPrefix+namespace+"/", state.Collected, also...)
	}
	config.Uploads = func(ctx context.Context, namespace string) (int, error) {
		held, err := hosted(ctx)
		if err != nil {
			return 0, err
		}
		return held.Uploads(ctx, repositoriesPrefix+namespace+"/")
	}
	config.Reserve = func(ctx context.Context, scope string, adds map[string]int64) ([]map[string]int64, func(), error) {
		held, err := hosted(ctx)
		if err != nil {
			return nil, nil, err
		}
		return held.Reserve(ctx, scope, adds)
	}
	config.Guard = func(ctx context.Context, scope, against string) (bool, func(), error) {
		held, err := hosted(ctx)
		if err != nil {
			return false, nil, err
		}
		return held.Guard(ctx, scope, against)
	}
	return config
}

func bucketWith(identity corev1.Secret, objects *s3.Client, endpoint, name string) inventory.Bucket {
	keys := s3.Credentials{AccessKey: string(identity.Data[StoreAccessKey]), SecretKey: string(identity.Data[StoreSecretKey])}
	return inventory.Bucket{S3: objects, Endpoint: endpoint, Region: objectstorage.Region, Name: name, Credentials: keys}
}
