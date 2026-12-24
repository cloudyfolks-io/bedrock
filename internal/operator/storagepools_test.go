package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// layoutCeph answers the read commands of a Ceph cluster from its fields.
type layoutCeph struct {
	health  string
	broken  bool
	classes map[string]string // host -> device class of its one OSD
	// pools is name -> device class of its rule, "" for none.
	pools   map[string]string
	sizes   map[string]int
	erasure map[string]bool
	objects map[string][]string
	images  map[string]int
	trash   map[string]int
	// Sizes are in KiB. bytes is the size of a class, which its hosts share
	// evenly unless hostBytes names them.
	bytes     map[string]int64
	hostBytes map[string]int64
	usedRaw   int64
	stored    int64
	unclean   bool
	// poolStored is KiB of one pool; stored is that of the first one.
	poolStored map[string]int64
}

func (f *layoutCeph) sizeOfHost(host string) int64 {
	if size, ok := f.hostBytes[host]; ok {
		return size
	}
	var hosts int64
	for _, class := range f.classes {
		if class == f.classes[host] {
			hosts++
		}
	}
	return f.bytes[f.classes[host]] / hosts
}

func healthyLayout(classes map[string]string, pools map[string]string) *layoutCeph {
	return &layoutCeph{health: "HEALTH_OK", classes: classes, pools: pools, bytes: map[string]int64{"ssd": 1000, "hdd": 1000, "nvme": 1000}, usedRaw: 100}
}

func (f *layoutCeph) run(_ context.Context, command []string) ([]byte, error) {
	if f.broken {
		return nil, errors.New("timed out")
	}
	line := strings.Join(command, " ")
	switch {
	case strings.HasPrefix(line, "ceph status"):
		state := "active+clean"
		if f.unclean {
			state = "active+remapped"
		}
		return []byte(fmt.Sprintf(`{"health":{"status":%q},"osdmap":{"num_up_osds":%d},"pgmap":{"num_pgs":1,"pgs_by_state":[{"state_name":%q,"count":1}]}}`, f.health, len(f.classes), state)), nil
	case strings.HasPrefix(line, "ceph osd tree"):
		var nodes []string
		for i, host := range slices.Sorted(maps.Keys(f.classes)) {
			nodes = append(nodes, fmt.Sprintf(`{"id":%d,"name":%q,"type":"host","children":[%d]}`, -(i+2), host, i),
				fmt.Sprintf(`{"id":%d,"name":"osd.%d","type":"osd","device_class":%q,"status":"up","reweight":1}`, i, i, f.classes[host]))
		}
		return []byte(`{"nodes":[` + strings.Join(nodes, ",") + `]}`), nil
	case strings.HasPrefix(line, "ceph osd df"):
		var nodes []string
		for i, host := range slices.Sorted(maps.Keys(f.classes)) {
			nodes = append(nodes, fmt.Sprintf(`{"id":%d,"kb":%d,"reweight":1}`, i, f.sizeOfHost(host)))
		}
		return []byte(`{"nodes":[` + strings.Join(nodes, ",") + `]}`), nil
	case strings.HasPrefix(line, "ceph osd pool ls detail"):
		var pools []string
		for i, name := range slices.Sorted(maps.Keys(f.pools)) {
			kind := 1
			if f.erasure[name] {
				kind = 3
			}
			pools = append(pools, fmt.Sprintf(`{"pool_name":%q,"size":%d,"type":%d,"crush_rule":%d}`, name, max(f.sizes[name], 1), kind, i))
		}
		return []byte("[" + strings.Join(pools, ",") + "]"), nil
	case strings.HasPrefix(line, "ceph osd crush rule dump"):
		var rules []string
		for i, name := range slices.Sorted(maps.Keys(f.pools)) {
			item := "default"
			if class := f.pools[name]; class != "" {
				item += "~" + class
			}
			rules = append(rules, fmt.Sprintf(`{"rule_id":%d,"steps":[{"op":"take","item_name":%q},{"op":"emit"}]}`, i, item))
		}
		return []byte("[" + strings.Join(rules, ",") + "]"), nil
	case strings.HasPrefix(line, "ceph df"):
		var pools []string
		for i, name := range slices.Sorted(maps.Keys(f.pools)) {
			var stored int64
			if i == 0 {
				stored = f.stored * 1024
			}
			if kib, ok := f.poolStored[name]; ok {
				stored = kib * 1024
			}
			pools = append(pools, fmt.Sprintf(`{"name":%q,"stats":{"objects":%d,"stored":%d,"bytes_used":%d}}`, name, len(f.objects[name]), stored, stored*int64(max(f.sizes[name], 1))))
		}
		return []byte(fmt.Sprintf(`{"stats":{"total_used_raw_bytes":%d},"pools":[%s]}`, f.usedRaw*1024, strings.Join(pools, ","))), nil
	case strings.HasPrefix(line, "rados ls"):
		var objects []string
		for _, name := range f.objects[command[3]] {
			objects = append(objects, fmt.Sprintf(`{"namespace":"","name":%q}`, name))
		}
		return []byte("[" + strings.Join(objects, ",") + "]"), nil
	case strings.HasPrefix(line, "rbd pool stats"):
		return []byte(fmt.Sprintf(`{"images":{"count":%d,"snap_count":0},"trash":{"count":%d,"snap_count":0}}`, f.images[command[3]], f.trash[command[3]])), nil
	}
	return nil, fmt.Errorf("unexpected command %q", line)
}

func readLayout(t *testing.T, f *layoutCeph) *cephLayout {
	t.Helper()
	facts, err := readCephLayout(context.Background(), f.run)
	if err != nil {
		t.Fatal(err)
	}
	return facts
}

func TestCephPoolsCountHostsOfAClass(t *testing.T) {
	f := healthyLayout(map[string]string{"a": "ssd", "b": "ssd", "c": "hdd"}, map[string]string{"bedrock-block": "", "x": "ssd"})
	facts := readLayout(t, f)
	if facts.Problem != "" || facts.Hosts["ssd"] != 2 || facts.Hosts["hdd"] != 1 || facts.Hosts[""] != 3 {
		t.Fatalf("facts %+v", facts)
	}
	if facts.Pools["bedrock-block"].Class != "" || facts.Pools["x"].Class != "ssd" {
		t.Fatalf("pools %+v", facts.Pools)
	}
	f.health = "HEALTH_WARN"
	if facts := readLayout(t, f); facts.Problem == "" {
		t.Fatal("a warning is a problem")
	}
	f.broken = true
	if _, err := readCephLayout(context.Background(), f.run); err == nil {
		t.Fatal("an unreadable cluster must be an error")
	}
}

func TestDeviceClassIsAppliedOnlyWhenItsClassCanHoldTheData(t *testing.T) {
	ssd := map[string]string{"a": "ssd", "b": "ssd", "c": "ssd"}
	blockOnly := map[string]string{"bedrock-block": ""}
	live := map[string]livePool{"block": {Size: 3}}
	cases := []struct {
		name    string
		setting string
		adopted bool
		live    map[string]livePool
		ceph    func() *layoutCeph
		apply   string
		reason  string
	}{
		{name: "no setting", ceph: func() *layoutCeph { return healthyLayout(ssd, blockOnly) }, live: live},
		{name: "enough", setting: "ssd", ceph: func() *layoutCeph { return healthyLayout(ssd, blockOnly) }, live: live, apply: "ssd", reason: "Applying"},
		{name: "applied", setting: "ssd", live: classedLive(), ceph: func() *layoutCeph {
			return healthyLayout(ssd, map[string]string{"bedrock-block": "ssd", ".mgr": "ssd"})
		}, reason: "Applied"},
		{name: "asked for but not moved", setting: "ssd", live: classedLive(), ceph: func() *layoutCeph { return healthyLayout(ssd, map[string]string{"bedrock-block": "", ".mgr": "ssd"}) }, reason: "Applying"},
		{name: "asked for but a pool is missing", setting: "ssd", live: classedLive(), ceph: func() *layoutCeph { return healthyLayout(ssd, map[string]string{"bedrock-block": "ssd"}) }, reason: "Applying"},
		{name: "asked for and data still moves", setting: "ssd", live: classedLive(), ceph: func() *layoutCeph {
			f := healthyLayout(ssd, map[string]string{"bedrock-block": "ssd", ".mgr": "ssd"})
			f.unclean = true
			return f
		}, reason: "Applying"},
		{name: "asked for with a gateway pool left behind", setting: "ssd", live: classedLive(), ceph: func() *layoutCeph {
			return healthyLayout(ssd, map[string]string{"bedrock-block": "ssd", ".mgr": "ssd", "bedrock-rgw.rgw.log": ""})
		}, reason: "Applying"},
		{name: "asked for and unreadable", setting: "ssd", live: classedLive(), reason: "CephUnreadable"},
		{name: "cleared", live: map[string]livePool{"block": {Class: "ssd", Size: 3}}, reason: "Kept"},
		{name: "adopted", setting: "ssd", adopted: true, live: live, ceph: func() *layoutCeph { return healthyLayout(ssd, blockOnly) }, reason: "AdoptedCluster"},
		{name: "unreadable", setting: "ssd", live: live, reason: "CephUnreadable"},
		{name: "unhealthy", setting: "ssd", live: live, ceph: func() *layoutCeph { f := healthyLayout(ssd, blockOnly); f.health = "HEALTH_WARN"; return f }, reason: "CephNotHealthy"},
		{name: "no such class", setting: "nvme", live: live, ceph: func() *layoutCeph { return healthyLayout(ssd, blockOnly) }, reason: "DeviceClassNotFound"},
		{name: "two hosts", setting: "ssd", live: live, ceph: func() *layoutCeph {
			return healthyLayout(map[string]string{"a": "ssd", "b": "ssd", "c": "hdd"}, blockOnly)
		}, reason: "NotEnoughHosts"},
		{name: "manager pool larger than the class", setting: "ssd", live: map[string]livePool{"block": {Size: 1}}, ceph: func() *layoutCeph {
			f := healthyLayout(map[string]string{"a": "ssd"}, map[string]string{"bedrock-block": "", ".mgr": ""})
			f.sizes = map[string]int{".mgr": 3}
			return f
		}, reason: "NotEnoughHosts"},
		{name: "erasure pool without class", setting: "ssd", live: live, ceph: func() *layoutCeph {
			f := healthyLayout(ssd, map[string]string{"bedrock-block": "", "bedrock-ec-2-2": ""})
			f.erasure = map[string]bool{"bedrock-ec-2-2": true}
			return f
		}, reason: "ErasureCodedPoolWithoutClass"},
		{name: "too small", setting: "ssd", live: live, ceph: func() *layoutCeph {
			f := healthyLayout(ssd, blockOnly)
			f.usedRaw = 900
			return f
		}, reason: "NotEnoughCapacity"},
		{name: "one small host", setting: "ssd", live: live, ceph: func() *layoutCeph {
			f := healthyLayout(ssd, blockOnly)
			f.hostBytes = map[string]int64{"a": 10000, "b": 10000, "c": 100}
			f.usedRaw = 3000
			return f
		}, reason: "NotEnoughCapacity"},
		{name: "one small host among enough others", setting: "ssd", live: live, ceph: func() *layoutCeph {
			f := healthyLayout(map[string]string{"a": "ssd", "b": "ssd", "c": "ssd", "d": "ssd"}, blockOnly)
			f.hostBytes = map[string]int64{"a": 10000, "b": 10000, "c": 10000, "d": 100}
			f.usedRaw = 3000
			return f
		}, apply: "ssd", reason: "Applying"},
		{name: "more replicas in the same step", setting: "ssd", live: map[string]livePool{"block": {Size: 1}}, ceph: func() *layoutCeph {
			f := healthyLayout(ssd, blockOnly)
			f.usedRaw, f.stored = 400, 400
			return f
		}, reason: "NotEnoughCapacity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var facts *cephLayout
			if tc.ceph != nil {
				facts = readLayout(t, tc.ceph())
			}
			replicas := 3
			if tc.name == "manager pool larger than the class" {
				replicas = 1
			}
			apply, condition := planDeviceClass(tc.setting, tc.adopted, replicas, tc.live, facts)
			reason := ""
			if condition != nil {
				reason = condition.Reason
			}
			if apply != tc.apply || reason != tc.reason {
				t.Fatalf("apply %q reason %q, want %q %q", apply, reason, tc.apply, tc.reason)
			}
		})
	}
}

func TestPoolSizeNeverShrinksAndGrowsOnlyWithHosts(t *testing.T) {
	classed := func(size int) map[string]livePool { return map[string]livePool{"block": {Class: "ssd", Size: size}} }
	cases := []struct {
		name  string
		state poolState
		want  int
		class string
	}{
		{"new pool", poolState{}, 3, ""},
		{"no class grows", poolState{Live: map[string]livePool{"block": {Size: 1}}, Grow: map[string]bool{"": true}}, 3, ""},
		{"no class keeps", poolState{Live: map[string]livePool{"block": {Size: 1}}}, 1, ""},
		{"no class never shrinks", poolState{Live: map[string]livePool{"block": {Size: 4}}}, 4, ""},
		{"with a class never shrinks", poolState{Live: classed(4)}, 4, "ssd"},
		{"class grows", poolState{Live: classed(1), Grow: map[string]bool{"ssd": true}}, 3, "ssd"},
		{"class keeps", poolState{Live: classed(1), Grow: map[string]bool{"hdd": true}}, 1, "ssd"},
		{"applying", poolState{Apply: "ssd", Live: map[string]livePool{"block": {Size: 1}}}, 3, "ssd"},
	}
	for _, tc := range cases {
		class, size := tc.state.pool("block", 3)
		if class != tc.class || size != tc.want {
			t.Errorf("%s: class %q size %d, want %q %d", tc.name, class, size, tc.class, tc.want)
		}
	}
}

func classedLive() map[string]livePool {
	return map[string]livePool{"block": {Class: "ssd", Size: 3}, "mgr": {Class: "ssd", Size: 3}}
}

func golden(t *testing.T, file string, objects []*unstructured.Unstructured) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "ceph", file))
	if err != nil {
		t.Fatal(err)
	}
	var want []map[string]any
	if err := sigyaml.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	got := make([]map[string]any, 0, len(objects))
	for _, obj := range objects {
		got = append(got, obj.Object)
	}
	gotYAML, err := sigyaml.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantYAML, err := sigyaml.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotYAML, wantYAML) {
		t.Fatalf("%s differs, rendered:\n%s", file, gotYAML)
	}
}

func poolObjects(objects []*unstructured.Unstructured) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, obj := range objects {
		switch obj.GetKind() {
		case "CephBlockPool", "CephFilesystem", "CephObjectStore":
			out = append(out, obj)
		}
	}
	return out
}

func TestRenderStorageWithDeviceClass(t *testing.T) {
	hosts := []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb"), osdHost("c", "/dev/sdb")}
	in := storageInput(hosts, "3")
	in.Pools = poolState{Apply: "ssd"}
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "pools-ssd.yaml", poolObjects(out.Objects))

	in.Pools = poolState{}
	out, err = RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, obj := range poolObjects(out.Objects) {
		if strings.Contains(fmt.Sprint(obj.Object), "deviceClass") || obj.GetName() == mgrPoolName {
			t.Fatalf("without the setting %s has %v", obj.GetName(), obj.Object["spec"])
		}
	}
}

func TestPoolGrowthCountsTheRawBytesOfErasureCodedPools(t *testing.T) {
	f := healthyLayout(map[string]string{"a": "ssd", "b": "ssd", "c": "ssd"}, map[string]string{"bedrock-class-ssd": "ssd", "bedrock-ec-2-2-ssd": "ssd"})
	f.erasure = map[string]bool{"bedrock-ec-2-2-ssd": true}
	// The fake uses stored times size bytes: 2 is what 2+2 takes.
	f.sizes = map[string]int{"bedrock-ec-2-2-ssd": 2}
	f.bytes["ssd"] = 3000
	f.stored = 100
	for stored, want := range map[int64]bool{1000: true, 1200: false} {
		f.poolStored = map[string]int64{"bedrock-ec-2-2-ssd": stored}
		if got := readLayout(t, f).canGrow("ssd", 3); got != want {
			t.Errorf("%d KiB of erasure coded data: %v, want %v", stored, got, want)
		}
	}
}
