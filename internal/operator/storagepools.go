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
	// The data that moves to a device class, or gets more copies, must stay
	// below the nearfull ratio of Ceph.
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
	// Stored is one copy of the data. Used is what an erasure coded pool
	// takes on the devices.
	Stored int64
	Used   int64
}

// cephLayout is what Ceph says about its pools, its devices and its health.
type cephLayout struct {
	// Problem is why the cluster must not change, "" when it is healthy.
	Problem string
	// Clean says whether every placement group is active+clean.
	Clean bool
	Pools map[string]layoutPool
	// Hosts counts the hosts with a working OSD of a device class, and under
	// "" the hosts with any working OSD.
	Hosts map[string]int
	// HostBytes is the capacity of each of these hosts.
	HostBytes map[string][]int64
	UsedRaw   int64
	// Stored is the data in all pools, one copy of it.
	Stored  int64
	Objects map[string]int64
}

// dataFor is the data to hold in size copies. The used raw bytes count the
// overhead, and Stored counts a pool that is about to get more copies.
func (l *cephLayout) dataFor(size int) int64 {
	return max(l.Stored, l.UsedRaw/int64(max(size, 1)))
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
	facts := &cephLayout{Problem: cephStableProblem(report), Clean: report.CleanPGs == report.PGs, Pools: map[string]layoutPool{}, Hosts: map[string]int{}, HostBytes: map[string][]int64{}, Objects: map[string]int64{}}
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
	var devices struct {
		Nodes []struct {
			ID       int     `json:"id"`
			KB       int64   `json:"kb"`
			Reweight float64 `json:"reweight"`
		} `json:"nodes"`
	}
	if err := readJSON(ctx, run, &devices, cephArgs("osd", "df", "-f", "json")); err != nil {
		return nil, unreadable("ceph osd df", err)
	}
	capacity := map[int]int64{}
	for _, osd := range devices.Nodes {
		capacity[osd.ID] = int64(float64(osd.KB) * 1024 * osd.Reweight)
	}
	for _, node := range tree.Nodes {
		if node.Type != "host" {
			continue
		}
		classes := map[string]int64{}
		for _, id := range node.Children {
			class, ok := working[id]
			if !ok {
				continue
			}
			if capacity[id] <= 0 {
				return nil, unreadable("ceph osd df", fmt.Errorf("no size of osd.%d", id))
			}
			classes[""] += capacity[id]
			if class != "" {
				classes[class] += capacity[id]
			}
		}
		for class, bytes := range classes {
			facts.Hosts[class]++
			facts.HostBytes[class] = append(facts.HostBytes[class], bytes)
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
		Pools []struct {
			Name  string `json:"name"`
			Stats struct {
				Objects *int64 `json:"objects"`
				Stored  *int64 `json:"stored"`
				Used    *int64 `json:"bytes_used"`
			} `json:"stats"`
		} `json:"pools"`
	}
	if err := readJSON(ctx, run, &usage, cephArgs("df", "-f", "json")); err != nil {
		return nil, unreadable("ceph df", err)
	}
	facts.UsedRaw = usage.Stats.UsedRaw
	for _, pool := range usage.Pools {
		if pool.Stats.Stored == nil {
			return nil, unreadable("ceph df", fmt.Errorf("no stored bytes of pool %s", pool.Name))
		}
		facts.Stored += *pool.Stats.Stored
		if listed, ok := facts.Pools[pool.Name]; ok {
			listed.Stored = *pool.Stats.Stored
			if listed.Erasure {
				if pool.Stats.Used == nil {
					return nil, unreadable("ceph df", fmt.Errorf("no used bytes of pool %s", pool.Name))
				}
				listed.Used = *pool.Stats.Used
			}
			facts.Pools[pool.Name] = listed
		}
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
	Apply string
	Live  map[string]livePool
	// Grow has the device classes whose pools may gain replicas, "" for the
	// pools without one.
	Grow      map[string]bool
	Condition *metav1.Condition
	// Replicas says whether a pool has another number of replicas than the
	// Setting asks.
	Replicas *metav1.Condition
}

// pool is the device class and the size of a built-in pool. A pool never loses
// replicas, and one that exists gains them only when its hosts can hold them.
func (s poolState) pool(key string, replicas int) (string, int) {
	live := s.Live[key]
	class := cmp.Or(s.Apply, live.Class)
	size := max(replicas, live.Size)
	if s.Apply == "" && live.Size > 0 && size > live.Size && !s.Grow[class] {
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

// growth says for each device class whether its pools may get the replicas of
// the Setting now, and why the first one may not. facts is nil when Ceph could
// not be read. Health is not asked: a pool with one copy is itself a warning.
func growth(replicas int, live map[string]livePool, facts *cephLayout) (map[string]bool, *metav1.Condition) {
	grow := map[string]bool{}
	var held *metav1.Condition
	for _, key := range slices.Sorted(maps.Keys(live)) {
		pool := live[key]
		if pool.Size == 0 || pool.Size >= replicas {
			continue
		}
		class, of := pool.Class, ""
		if class != "" {
			of = " of the device class " + class
		}
		refuse := func(reason, format string, args ...any) {
			if held == nil {
				message := fmt.Sprintf("%s is %d, but pools keep fewer replicas: ", storageReplicasKey, replicas) + fmt.Sprintf(format, args...)
				held = &metav1.Condition{Type: platformv1.ConditionStorageReplicas, Status: metav1.ConditionFalse, Reason: reason, Message: message}
			}
		}
		switch {
		case facts == nil:
			refuse("CephUnreadable", "cannot read Ceph")
		case !facts.Clean:
			refuse("CephNotReady", "PGs are not %s", cephActiveClean)
		case facts.Hosts[class] < replicas:
			refuse("NotEnoughHosts", "%d hosts%s can hold them, %d are needed", facts.Hosts[class], of, replicas)
		case !facts.canGrow(class, replicas):
			refuse("NotEnoughCapacity", "the hosts%s cannot hold the copies below %d percent", of, nearFullPercent)
		default:
			grow[class] = true
		}
	}
	return grow, held
}

// replicasCondition reports the pools that keep more replicas than the
// Setting. It stays nil on a cluster whose pools never differed from it.
func replicasCondition(replicas int, live map[string]livePool, reported bool) *metav1.Condition {
	kept := 0
	for _, pool := range live {
		kept = max(kept, pool.Size)
	}
	condition := metav1.Condition{Type: platformv1.ConditionStorageReplicas, Status: metav1.ConditionFalse, Reason: "SettingLower"}
	switch {
	case kept > replicas:
		condition.Message = fmt.Sprintf("%s is %d, but the pools keep up to %d replicas: Bedrock never lowers the replicas of a pool", storageReplicasKey, replicas, kept)
	case reported:
		condition.Status, condition.Reason = metav1.ConditionTrue, "NotLower"
		condition.Message = "no pool has more replicas than " + storageReplicasKey
	default:
		return nil
	}
	return &condition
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

// canHold says whether copies bytes of data bytes, each copy on another host,
// stay below the nearfull ratio on these hosts.
func canHold(hosts []int64, data, copies int64) bool {
	var fill int64
	for _, bytes := range hosts {
		fill += min(bytes/100*nearFullPercent, data)
	}
	return fill >= copies
}

// canGrow says whether the hosts of a device class can hold its pools once the
// replicated ones have replicas copies. With no class it counts every pool.
func (l *cephLayout) canGrow(class string, replicas int) bool {
	var data, copies int64
	for _, pool := range l.Pools {
		if class != "" && pool.Class != class {
			continue
		}
		data += pool.Stored
		if pool.Erasure {
			copies += pool.Used
		} else {
			copies += pool.Stored * int64(max(pool.Size, replicas))
		}
	}
	return canHold(l.HostBytes[class], data, copies)
}

// unmovedPool is the first built-in pool that Ceph does not yet place on the
// device class, "" when there is none. Rook names the pools.
func unmovedPool(class string, live map[string]livePool, pools map[string]layoutPool) string {
	names := map[string]string{
		poolBlock:       blockPoolName,
		poolMgr:         cephMgrPool,
		poolFSMetadata:  filesystemName + "-metadata",
		poolFSData:      filesystemName + "-data0",
		poolRGWMetadata: ".rgw.root",
		poolRGWData:     objectStoreName + ".rgw.buckets.data",
	}
	var builtIn []string
	for key := range live {
		builtIn = append(builtIn, names[key])
	}
	for name := range pools {
		if strings.HasPrefix(name, objectStoreName+".rgw.") {
			builtIn = append(builtIn, name)
		}
	}
	slices.Sort(builtIn)
	for _, name := range builtIn {
		if pool, ok := pools[name]; !ok || pool.Class != class {
			return name
		}
	}
	return ""
}

// appliedCondition reports what Ceph did with pools that ask for the class.
func appliedCondition(class string, live map[string]livePool, facts *cephLayout) *metav1.Condition {
	if facts == nil {
		return deviceClassCondition(metav1.ConditionFalse, "CephUnreadable", "cannot read Ceph, so it is not known where the pools are")
	}
	moving := "the pools move to the device class " + class
	if name := unmovedPool(class, live, facts.Pools); name != "" {
		return deviceClassCondition(metav1.ConditionFalse, "Applying", moving+": the pool "+name+" does not use it yet")
	}
	if !facts.Clean {
		return deviceClassCondition(metav1.ConditionFalse, "Applying", moving+": PGs are not "+cephActiveClean)
	}
	return deviceClassCondition(metav1.ConditionTrue, "Applied", "the pools use the device class "+class)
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
		return "", appliedCondition(setting, live, facts)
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
	data := facts.dataFor(need)
	if !canHold(facts.HostBytes[setting], data, data*int64(need)) {
		return refuse("NotEnoughCapacity", "the hosts of the device class %s cannot hold %d copies of %d bytes below %d percent", setting, need, data, nearFullPercent)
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

// readPoolState reads Ceph only when a device class is wanted or a pool is to
// gain replicas.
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
		grows = grows || (pool.Size > 0 && pool.Size < replicas)
	}
	var facts *cephLayout
	if grows || (setting != "" && !adopted) {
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
	var held *metav1.Condition
	if state.Apply == "" {
		state.Grow, held = growth(replicas, live, facts)
	}
	state.Replicas = cmp.Or(held, replicasCondition(replicas, live, meta.FindStatusCondition(in.Cluster.Status.Conditions, platformv1.ConditionStorageReplicas) != nil))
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
