package operator

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	storageDeviceClassKey = "storage.device-class"
	mgrPoolName           = "builtin-mgr"
	cephMgrPool           = ".mgr"
	// cephErasurePool is the type of an erasure coded pool in the OSD map.
	cephErasurePool = 3
	// The data that moves to a device class must stay below the nearfull
	// ratio of Ceph on it.
	nearFullPercent = 85
)

// The built-in pools of the storage add-on.
const (
	poolBlock       = "block"
	poolMgr         = "mgr"
	poolFSMetadata  = "fsMetadata"
	poolFSData      = "fsData"
	poolRGWMetadata = "rgwMetadata"
	poolRGWData     = "rgwData"
)

var (
	cephBlockPoolGVK   = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephBlockPool"}
	cephFilesystemGVK  = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephFilesystem"}
	cephObjectStoreGVK = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephObjectStore"}
)

type layoutPool struct {
	Size    int
	Erasure bool
	// Class is the device class of the CRUSH rule, "" for all devices.
	Class string
}

// cephLayout is what Ceph says about its pools, its devices and its health.
type cephLayout struct {
	// Problem is why the cluster must not change, "" when it is healthy.
	Problem string
	Pools   map[string]layoutPool
	// Hosts counts the hosts with a working OSD of a device class, and under
	// "" the hosts with any working OSD.
	Hosts      map[string]int
	ClassBytes map[string]int64
	UsedRaw    int64
	Objects    map[string]int64
}

// ruleClasses is the device class of each CRUSH rule that takes one.
func ruleClasses(data []byte) (map[int]string, error) {
	var rules []struct {
		ID    int `json:"rule_id"`
		Steps []struct {
			Op   string `json:"op"`
			Item string `json:"item_name"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(data, &rules); err != nil {
		return nil, fmt.Errorf("parse ceph osd crush rule dump: %w", err)
	}
	classes := map[int]string{}
	for _, rule := range rules {
		for _, step := range rule.Steps {
			if _, class, found := strings.Cut(step.Item, "~"); found && step.Op == "take" {
				classes[rule.ID] = class
			}
		}
	}
	return classes, nil
}

func readCephLayout(ctx context.Context, run runFunc) (*cephLayout, error) {
	out, err := run(ctx, cephArgs("status", "-f", "json"))
	if err != nil {
		return nil, unreadable("ceph status", err)
	}
	report, err := parseCephStatus(out)
	if err != nil {
		return nil, unreadable("ceph status", err)
	}
	facts := &cephLayout{Problem: cephStableProblem(report), Pools: map[string]layoutPool{}, Hosts: map[string]int{}, ClassBytes: map[string]int64{}, Objects: map[string]int64{}}
	var tree struct {
		Nodes []struct {
			ID       int     `json:"id"`
			Type     string  `json:"type"`
			Class    string  `json:"device_class"`
			Status   string  `json:"status"`
			Reweight float64 `json:"reweight"`
			Children []int   `json:"children"`
		} `json:"nodes"`
	}
	if err := readJSON(ctx, run, &tree, cephArgs("osd", "tree", "-f", "json")); err != nil {
		return nil, unreadable("ceph osd tree", err)
	}
	working := map[int]string{}
	for _, node := range tree.Nodes {
		if node.Type == "osd" && node.Status == "up" && node.Reweight > 0 {
			working[node.ID] = node.Class
		}
	}
	for _, node := range tree.Nodes {
		if node.Type != "host" {
			continue
		}
		classes := map[string]bool{}
		for _, id := range node.Children {
			if class, ok := working[id]; ok {
				classes[""], classes[class] = true, true
			}
		}
		for class := range classes {
			facts.Hosts[class]++
		}
	}
	out, err = run(ctx, cephArgs("osd", "crush", "rule", "dump", "-f", "json"))
	if err != nil {
		return nil, unreadable("ceph osd crush rule dump", err)
	}
	classes, err := ruleClasses(out)
	if err != nil {
		return nil, unreadable("ceph osd crush rule dump", err)
	}
	var pools []struct {
		Name string `json:"pool_name"`
		Size int    `json:"size"`
		Type int    `json:"type"`
		Rule int    `json:"crush_rule"`
	}
	if err := readJSON(ctx, run, &pools, cephArgs("osd", "pool", "ls", "detail", "-f", "json")); err != nil {
		return nil, unreadable("ceph osd pool ls detail", err)
	}
	for _, pool := range pools {
		facts.Pools[pool.Name] = layoutPool{Size: pool.Size, Erasure: pool.Type == cephErasurePool, Class: classes[pool.Rule]}
	}
	var usage struct {
		Stats struct {
			UsedRaw int64 `json:"total_used_raw_bytes"`
		} `json:"stats"`
		ByClass map[string]struct {
			Total int64 `json:"total_bytes"`
		} `json:"stats_by_class"`
		Pools []struct {
			Name  string `json:"name"`
			Stats struct {
				Objects *int64 `json:"objects"`
			} `json:"stats"`
		} `json:"pools"`
	}
	if err := readJSON(ctx, run, &usage, cephArgs("df", "-f", "json")); err != nil {
		return nil, unreadable("ceph df", err)
	}
	facts.UsedRaw = usage.Stats.UsedRaw
	for class, stats := range usage.ByClass {
		facts.ClassBytes[class] = stats.Total
	}
	for _, pool := range usage.Pools {
		if pool.Stats.Objects != nil {
			facts.Objects[pool.Name] = *pool.Stats.Objects
		}
	}
	return facts, nil
}

// layoutRunner runs commands in the Rook operator pod.
func layoutRunner(ctx context.Context, c client.Client, exec execFunc) (runFunc, error) {
	if exec == nil {
		return nil, errors.New("no way to run Ceph commands")
	}
	pod, err := rookOperatorPod(ctx, c)
	if err != nil {
		return nil, err
	}
	return operatorRun(exec, pod), nil
}

// livePool is what the object of a built-in pool asks Rook for.
type livePool struct {
	Class string
	Size  int
}

// poolState is how the built-in pools are placed. The zero value places them
// on all devices with the replicas of the Setting.
type poolState struct {
	// Apply is the device class to give every built-in pool now, "" to keep
	// the class that each one has.
	Apply     string
	Live      map[string]livePool
	Hosts     map[string]int
	Condition *metav1.Condition
}

// pool is the device class and the size of a built-in pool. A pool without a
// device class follows the replicas of the Setting. One with a class never
// loses replicas, and gains them only when the class has enough hosts.
func (s poolState) pool(key string, replicas int) (string, int) {
	live := s.Live[key]
	class := cmp.Or(s.Apply, live.Class)
	if class == "" {
		return "", replicas
	}
	size := max(replicas, live.Size)
	if s.Apply == "" && live.Size > 0 && size > live.Size && s.Hosts[class] < size {
		size = live.Size
	}
	return class, size
}

func (s poolState) classed() bool {
	for _, pool := range s.Live {
		if pool.Class != "" {
			return true
		}
	}
	return false
}

func (s poolState) rendersMgr() bool {
	_, live := s.Live[poolMgr]
	return live || s.Apply != ""
}

func deviceClassCondition(status metav1.ConditionStatus, reason, message string) *metav1.Condition {
	return &metav1.Condition{Type: platformv1.ConditionStorageDeviceClass, Status: status, Reason: reason, Message: message}
}

// appliedClass says whether every built-in pool asks for the class already.
func appliedClass(class string, live map[string]livePool) bool {
	if _, mgr := live[poolMgr]; !mgr {
		return false
	}
	for _, pool := range live {
		if pool.Class != class {
			return false
		}
	}
	return true
}

// planDeviceClass decides whether the built-in pools get the device class of
// the Setting now. facts is nil when Ceph could not be read.
func planDeviceClass(setting string, adopted bool, replicas int, live map[string]livePool, facts *cephLayout) (string, *metav1.Condition) {
	refuse := func(reason, format string, args ...any) (string, *metav1.Condition) {
		return "", deviceClassCondition(metav1.ConditionFalse, reason, fmt.Sprintf(format, args...))
	}
	switch {
	case setting == "" && !(poolState{Live: live}).classed():
		return "", nil
	case setting == "":
		return "", deviceClassCondition(metav1.ConditionTrue, "Kept", "the pools keep their device class while storage.device-class is empty")
	case adopted:
		return refuse("AdoptedCluster", "Bedrock does not move the pools of an adopted cluster")
	case appliedClass(setting, live):
		return "", deviceClassCondition(metav1.ConditionTrue, "Applied", "the pools use the device class "+setting)
	case facts == nil:
		return refuse("CephUnreadable", "cannot read Ceph, the pools stay where they are")
	case facts.Problem != "":
		return refuse("CephNotHealthy", "%s, the pools stay where they are", facts.Problem)
	case facts.Hosts[setting] == 0:
		return refuse("DeviceClassNotFound", "no OSD that is up has the device class %s", setting)
	}
	need := max(replicas, facts.Pools[cephMgrPool].Size)
	for _, pool := range live {
		need = max(need, pool.Size)
	}
	if facts.Hosts[setting] < need {
		return refuse("NotEnoughHosts", "%d hosts have the device class %s, the pools need %d", facts.Hosts[setting], setting, need)
	}
	for _, name := range slices.Sorted(maps.Keys(facts.Pools)) {
		if pool := facts.Pools[name]; pool.Erasure && pool.Class == "" {
			return refuse("ErasureCodedPoolWithoutClass", "Ceph cannot move the erasure coded pool %s to a device class; delete its volume types first", name)
		}
	}
	if facts.ClassBytes[setting]/100*nearFullPercent < facts.UsedRaw {
		return refuse("NotEnoughCapacity", "the OSDs of the class %s cannot hold the %d bytes that are in use", setting, facts.UsedRaw)
	}
	return setting, deviceClassCondition(metav1.ConditionFalse, "Applying", "the pools move to the device class "+setting)
}

func livePoolOf(spec map[string]any, path ...string) livePool {
	pool := spec
	if len(path) > 0 {
		pool, _, _ = unstructured.NestedMap(spec, path...)
	}
	class, _, _ := unstructured.NestedString(pool, "deviceClass")
	size, _, _ := unstructured.NestedInt64(pool, "replicated", "size")
	return livePool{Class: class, Size: int(size)}
}

// liveSpec is the spec of a Rook object, or nil when it does not exist.
func liveSpec(ctx context.Context, c client.Reader, gvk schema.GroupVersionKind, name string) (map[string]any, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk)
	err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: name}, obj)
	if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	spec, _, _ := unstructured.NestedMap(obj.Object, "spec")
	return spec, nil
}

func readLivePools(ctx context.Context, c client.Reader) (map[string]livePool, error) {
	live := map[string]livePool{}
	for key, name := range map[string]string{poolBlock: blockPoolName, poolMgr: mgrPoolName} {
		spec, err := liveSpec(ctx, c, cephBlockPoolGVK, name)
		if err != nil {
			return nil, err
		}
		if spec != nil {
			live[key] = livePoolOf(spec)
		}
	}
	filesystem, err := liveSpec(ctx, c, cephFilesystemGVK, filesystemName)
	if err != nil {
		return nil, err
	}
	if filesystem != nil {
		live[poolFSMetadata] = livePoolOf(filesystem, "metadataPool")
		if data, _, _ := unstructured.NestedSlice(filesystem, "dataPools"); len(data) > 0 {
			if first, ok := data[0].(map[string]any); ok {
				live[poolFSData] = livePoolOf(first)
			}
		}
	}
	store, err := liveSpec(ctx, c, cephObjectStoreGVK, objectStoreName)
	if err != nil {
		return nil, err
	}
	if store != nil {
		live[poolRGWMetadata] = livePoolOf(store, "metadataPool")
		live[poolRGWData] = livePoolOf(store, "dataPool")
	}
	return live, nil
}

// readPoolState reads Ceph only when a device class is wanted or a pool with
// a class is to gain replicas.
func readPoolState(ctx context.Context, c client.Client, exec execFunc, in AddonInput) (poolState, error) {
	live, err := readLivePools(ctx, c)
	if err != nil {
		return poolState{}, err
	}
	state := poolState{Live: live}
	replicas, err := storageReplicas(in)
	if err != nil {
		// The render reports the bad Setting.
		return state, nil
	}
	setting := in.Settings[storageDeviceClassKey]
	adopted := in.Cluster.Spec.Storage.Adopt != nil
	grows := false
	for _, pool := range live {
		grows = grows || (pool.Class != "" && pool.Size < replicas)
	}
	var facts *cephLayout
	if grows || (setting != "" && !adopted && !appliedClass(setting, live)) {
		run, err := layoutRunner(ctx, c, exec)
		if err == nil {
			facts, err = readCephLayout(ctx, run)
		}
		if err != nil {
			facts = nil
		}
	}
	state.Apply, state.Condition = planDeviceClass(setting, adopted, replicas, live, facts)
	// A condition that was reported stays on the Cluster until it is replaced.
	if state.Condition == nil && meta.FindStatusCondition(in.Cluster.Status.Conditions, platformv1.ConditionStorageDeviceClass) != nil {
		state.Condition = deviceClassCondition(metav1.ConditionTrue, "NotSet", "storage.device-class is empty, the pools use all devices")
	}
	if facts != nil && facts.Problem == "" {
		state.Hosts = facts.Hosts
	}
	if _, mgr := live[poolMgr]; !mgr && state.Apply != "" {
		live[poolMgr] = livePool{Size: facts.Pools[cephMgrPool].Size}
	}
	return state, nil
}

// placed sets the size and the device class of a built-in pool.
func (s poolState) placed(key string, replicas int, pool map[string]any) map[string]any {
	class, size := s.pool(key, replicas)
	pool["replicated"] = replicated(size)
	if class != "" {
		pool["failureDomain"] = cephFailureDomain
		pool["deviceClass"] = class
		pool["enableCrushUpdates"] = true
	}
	return pool
}

// cephMgrBlockPool is the pool of the Ceph managers. Ceph makes it on all
// devices, and one pool there overlaps every device class.
func cephMgrBlockPool(replicas int, pools poolState) *unstructured.Unstructured {
	return object("ceph.rook.io/v1", "CephBlockPool", storageNamespace, mgrPoolName,
		pools.placed(poolMgr, replicas, map[string]any{"name": cephMgrPool, "failureDomain": cephFailureDomain}))
}
