package operator

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

// labelVolumePool marks the pools that Bedrock made for volume types. Only
// these are ever deleted.
const labelVolumePool = "bedrock.cloudyfolks.io/volume-pool"

type volumePool struct {
	Name string
	// Class is the device class of the type, "" for the default.
	Class string
	// Chunks is nil for a replicated pool.
	Chunks *bedrockstoragev1.ErasureCoding
}

// typePools are the pools of a type besides the block pool: the replicated
// pool of its device class, which holds the image headers, and then the
// erasure coded pool with the data.
func typePools(spec bedrockstoragev1.VolumeTypeSpec) []volumePool {
	var pools []volumePool
	if spec.DeviceClass != "" {
		pools = append(pools, volumePool{Name: "bedrock-class-" + spec.DeviceClass, Class: spec.DeviceClass})
	}
	if chunks := spec.ErasureCoded; chunks != nil {
		name := fmt.Sprintf("bedrock-ec-%d-%d", chunks.DataChunks, chunks.CodingChunks)
		if spec.DeviceClass != "" {
			name += "-" + spec.DeviceClass
		}
		pools = append(pools, volumePool{Name: name, Class: spec.DeviceClass, Chunks: chunks})
	}
	return pools
}

// volumePoolObject is the pool with the device class class and, for a
// replicated pool, size replicas.
func volumePoolObject(pool volumePool, class string, size int) *unstructured.Unstructured {
	spec := map[string]any{"failureDomain": cephFailureDomain}
	if chunks := pool.Chunks; chunks != nil {
		spec["erasureCoded"] = map[string]any{"dataChunks": int64(chunks.DataChunks), "codingChunks": int64(chunks.CodingChunks)}
	} else {
		spec["replicated"] = replicated(size)
		if class != "" {
			spec["enableCrushUpdates"] = true
		}
	}
	if class != "" {
		spec["deviceClass"] = class
	}
	obj := object("ceph.rook.io/v1", "CephBlockPool", storageNamespace, pool.Name, spec)
	obj.SetLabels(map[string]string{labelVolumePool: "true"})
	return obj
}

// The reasons of a VolumeType whose pools cannot be used or deleted yet.
const (
	reasonDefaultDeviceClassRequired = "DefaultDeviceClassRequired"
	reasonDeviceClassNotFound        = "DeviceClassNotFound"
	reasonNotEnoughHosts             = "NotEnoughHosts"
	reasonNotEnoughReplicas          = "NotEnoughReplicas"
	reasonNotEnoughCapacity          = "NotEnoughCapacity"
	reasonPoolNameTaken              = "PoolNameTaken"
	reasonPoolNotReady               = "PoolNotReady"
	reasonPoolNotEmpty               = "PoolNotEmpty"
)

// The headers of erasure coded images are in a replicated pool. Losing them
// loses the images, so it has to survive as many hosts as the smallest layout.
const minHeaderReplicas = 3

// An empty RBD data pool holds only what rbd pool init wrote.
var emptyDataPoolObjects = []string{"rbd_info", "rbd_trash"}

// poolWait is why the pools of a type are not as they should be. The zero
// value says that they are. Every signed-in user reads it.
type poolWait struct{ Reason, Message string }

func poolHeld(reason, format string, args ...any) poolWait {
	return poolWait{reason, fmt.Sprintf(format, args...)}
}

// readLayout reads Ceph and refuses a cluster that must not change.
func (r *VolumeTypeReconciler) readLayout(ctx context.Context) (runFunc, *cephLayout, poolWait) {
	run, err := layoutRunner(ctx, r.Client, r.Exec)
	var layout *cephLayout
	if err == nil {
		layout, err = readCephLayout(ctx, run)
	}
	if err != nil {
		logf.FromContext(ctx).Info("cannot read Ceph", "error", err.Error())
		return nil, nil, poolHeld(reasonPoolNotReady, "cannot read Ceph")
	}
	if layout.Problem != "" {
		return nil, nil, poolHeld(reasonPoolNotReady, "%s", layout.Problem)
	}
	return run, layout, poolWait{}
}

func (r *VolumeTypeReconciler) livePoolObject(ctx context.Context, name string) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(cephBlockPoolGVK)
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	return obj, err
}

// ensurePools makes the pools that the type needs, one after the other.
func (r *VolumeTypeReconciler) ensurePools(ctx context.Context, spec bedrockstoragev1.VolumeTypeSpec) (poolWait, error) {
	pools := typePools(spec)
	if len(pools) == 0 {
		return poolWait{}, nil
	}
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
		return poolWait{}, err
	}
	if cluster.Spec.Storage.Adopt != nil && adoptPhase(cluster) != platformv1.ReasonAdopted {
		return poolHeld(reasonPoolNotReady, "the adoption of the Ceph cluster is not finished"), nil
	}
	values, err := settingValues(ctx, r.Client)
	if err != nil {
		return poolWait{}, err
	}
	replicas, err := replicaCount(values[storageReplicasKey])
	if err != nil {
		return poolWait{}, fmt.Errorf("storage.replicas: %w", err)
	}
	if spec.ErasureCoded != nil && replicas < minHeaderReplicas {
		return poolHeld(reasonNotEnoughReplicas, "an erasure coded type needs %s %d or more: the image headers are in a replicated pool", storageReplicasKey, minHeaderReplicas), nil
	}
	var short poolWait
	for _, pool := range pools {
		live, err := r.livePoolObject(ctx, pool.Name)
		switch {
		case err != nil:
			return poolWait{}, err
		case live == nil:
			return r.createPool(ctx, pool, values[storageDeviceClassKey], replicas)
		case live.GetDeletionTimestamp() != nil:
			return poolHeld(reasonPoolNotReady, "the pool %s is being deleted", pool.Name), nil
		case live.GetLabels()[labelVolumePool] != "true":
			return poolHeld(reasonPoolNameTaken, "a pool %s that Bedrock did not make exists", pool.Name), nil
		}
		if pool.Chunks == nil {
			if short, err = r.growPool(ctx, live, pool, replicas); err != nil {
				return poolWait{}, err
			}
		}
		if phase, _, _ := unstructured.NestedString(live.Object, "status", "phase"); phase != "Ready" {
			return poolHeld(reasonPoolNotReady, "Rook has not made the pool %s ready", pool.Name), nil
		}
	}
	return short, nil
}

func (r *VolumeTypeReconciler) createPool(ctx context.Context, pool volumePool, setting string, replicas int) (poolWait, error) {
	_, layout, wait := r.readLayout(ctx)
	if wait.Reason != "" {
		return wait, nil
	}
	if _, exists := layout.Pools[pool.Name]; exists {
		return poolHeld(reasonPoolNameTaken, "a pool %s that Bedrock did not make exists", pool.Name), nil
	}
	class := cmp.Or(pool.Class, setting)
	if class != "" && layout.Hosts[class] == 0 {
		return poolHeld(reasonDeviceClassNotFound, "no OSD that is up has the device class %s", class), nil
	}
	// A pool on all devices overlaps every device class, and Ceph then stops
	// scaling both.
	for _, name := range slices.Sorted(maps.Keys(layout.Pools)) {
		if (layout.Pools[name].Class == "") != (class == "") {
			return poolHeld(reasonDefaultDeviceClassRequired, "all pools need a device class or none: set storage.device-class and wait until it is applied"), nil
		}
	}
	need := replicas
	if pool.Chunks != nil {
		need = int(pool.Chunks.DataChunks + pool.Chunks.CodingChunks)
	}
	if layout.Hosts[class] < need {
		return poolHeld(reasonNotEnoughHosts, "%d hosts can hold the pool %s, it needs %d", layout.Hosts[class], pool.Name, need), nil
	}
	if pool.Chunks != nil {
		headers := blockPoolName
		if pool.Class != "" {
			headers = typePools(bedrockstoragev1.VolumeTypeSpec{DeviceClass: pool.Class})[0].Name
		}
		if size := layout.Pools[headers].Size; size < minHeaderReplicas {
			return poolHeld(reasonNotEnoughReplicas, "the pool %s with the image headers has %d replicas, it needs %d", headers, size, minHeaderReplicas), nil
		}
	}
	err := r.Client.Create(ctx, volumePoolObject(pool, class, replicas))
	if client.IgnoreAlreadyExists(err) != nil {
		return poolWait{}, err
	}
	return poolHeld(reasonPoolNotReady, "the pool %s is being made", pool.Name), nil
}

// growPool raises the replicas of a pool to those of the Setting when its
// device class has enough hosts and capacity. It never lowers them. Health is
// not asked: a pool with one copy is itself a warning.
func (r *VolumeTypeReconciler) growPool(ctx context.Context, live *unstructured.Unstructured, pool volumePool, replicas int) (poolWait, error) {
	size, _, _ := unstructured.NestedInt64(live.Object, "spec", "replicated", "size")
	if int64(replicas) <= size {
		return poolWait{}, nil
	}
	run, err := layoutRunner(ctx, r.Client, r.Exec)
	var layout *cephLayout
	if err == nil {
		layout, err = readCephLayout(ctx, run)
	}
	if err != nil || !layout.Clean {
		// The pool works as it is.
		return poolWait{}, nil
	}
	if layout.Hosts[pool.Class] < replicas {
		return poolHeld(reasonNotEnoughHosts, "the pool %s keeps %d replicas: %d hosts have the device class %s, %d replicas need %d", pool.Name, size, layout.Hosts[pool.Class], pool.Class, replicas, replicas), nil
	}
	if !layout.canGrow(pool.Class, replicas) {
		return poolHeld(reasonNotEnoughCapacity, "the pool %s keeps %d replicas: the hosts of the device class %s cannot hold %d copies of the data below %d percent", pool.Name, size, pool.Class, replicas, nearFullPercent), nil
	}
	if err := unstructured.SetNestedMap(live.Object, replicated(replicas), "spec", "replicated"); err != nil {
		return poolWait{}, err
	}
	return poolWait{}, r.Client.Update(ctx, live)
}

// releasePools deletes the pools that no other type uses, the data pool
// before the pool with its image headers. It keeps a pool that holds data.
func (r *VolumeTypeReconciler) releasePools(ctx context.Context, volumeType bedrockstoragev1.VolumeType) (poolWait, error) {
	var types bedrockstoragev1.VolumeTypeList
	if err := r.Client.List(ctx, &types); err != nil {
		return poolWait{}, err
	}
	used := map[string]bool{}
	for _, other := range types.Items {
		if other.Name == volumeType.Name {
			continue
		}
		if !other.DeletionTimestamp.IsZero() {
			held, err := r.holdsPools(ctx, other)
			if err != nil {
				return poolWait{}, err
			}
			if !held {
				continue
			}
		}
		for _, pool := range typePools(other.Spec) {
			used[pool.Name] = true
		}
	}
	for _, pool := range slices.Backward(typePools(volumeType.Spec)) {
		if used[pool.Name] {
			continue
		}
		live, err := r.livePoolObject(ctx, pool.Name)
		if err != nil {
			return poolWait{}, err
		}
		if live == nil || live.GetLabels()[labelVolumePool] != "true" {
			continue
		}
		if live.GetDeletionTimestamp() != nil {
			return poolHeld(reasonPoolNotEmpty, "Rook has not deleted the pool %s yet", pool.Name), nil
		}
		run, layout, wait := r.readLayout(ctx)
		if wait.Reason != "" {
			return wait, nil
		}
		if _, exists := layout.Pools[pool.Name]; exists {
			empty, err := poolEmpty(ctx, run, layout, pool)
			if err != nil {
				logf.FromContext(ctx).Info("cannot read the pool", "pool", pool.Name, "error", err.Error())
				return poolHeld(reasonPoolNotReady, "cannot read the pool %s", pool.Name), nil
			}
			if !empty {
				return poolHeld(reasonPoolNotEmpty, "the pool %s holds data", pool.Name), nil
			}
		}
		if err := r.Client.Delete(ctx, live); client.IgnoreNotFound(err) != nil {
			return poolWait{}, err
		}
		return poolHeld(reasonPoolNotEmpty, "Rook has not deleted the pool %s yet", pool.Name), nil
	}
	return poolWait{}, nil
}

// holdsPools says whether a deleted type still needs its pools: an image
// without data, such as a blank disk, does not show in an erasure coded pool.
// A type that has its class still releases the pools itself.
func (r *VolumeTypeReconciler) holdsPools(ctx context.Context, volumeType bedrockstoragev1.VolumeType) (bool, error) {
	if !controllerutil.ContainsFinalizer(&volumeType, finalizerVolumeTypeInUse) {
		return false, nil
	}
	err := r.Client.Get(ctx, client.ObjectKey{Name: bedrockstoragev1.ClassOfType(volumeType.Name)}, &storagev1.StorageClass{})
	if !apierrors.IsNotFound(err) {
		return err == nil, err
	}
	kind, _, err := r.userOf(ctx, volumeType.Name)
	return kind != "", err
}

// poolEmpty decides before Rook does: Rook looks for images in the pool
// itself, so it takes a data pool full of data for an empty one, and it does
// not count the images in the trash.
func poolEmpty(ctx context.Context, run runFunc, layout *cephLayout, pool volumePool) (bool, error) {
	if pool.Chunks == nil {
		var stats struct {
			Images *struct {
				Count int `json:"count"`
				Snaps int `json:"snap_count"`
			} `json:"images"`
			Trash *struct {
				Count int `json:"count"`
				Snaps int `json:"snap_count"`
			} `json:"trash"`
		}
		if err := readJSON(ctx, run, &stats, []string{"rbd", "pool", "stats", pool.Name, "--format", "json", rookConfFlag}); err != nil {
			return false, err
		}
		if stats.Images == nil || stats.Trash == nil {
			return false, fmt.Errorf("rbd pool stats of %s has no counts", pool.Name)
		}
		return stats.Images.Count+stats.Images.Snaps+stats.Trash.Count+stats.Trash.Snaps == 0, nil
	}
	count, known := layout.Objects[pool.Name]
	// Do not list a pool that clearly holds data.
	if !known || count > 8 {
		return false, nil
	}
	var objects []struct {
		Name string `json:"name"`
	}
	if err := readJSON(ctx, run, &objects, []string{"rados", "ls", "-p", pool.Name, "--all", "--format", "json", rookConfFlag}); err != nil {
		return false, err
	}
	for _, object := range objects {
		if !slices.Contains(emptyDataPoolObjects, object.Name) {
			return false, nil
		}
	}
	return int64(len(objects)) >= count, nil
}
