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
	bytes   map[string]int64
	usedRaw int64
}

func healthyLayout(classes map[string]string, pools map[string]string) *layoutCeph {
	return &layoutCeph{health: "HEALTH_OK", classes: classes, pools: pools, bytes: map[string]int64{"ssd": 1000, "hdd": 1000}, usedRaw: 100}
}

func (f *layoutCeph) run(_ context.Context, command []string) ([]byte, error) {
	if f.broken {
		return nil, errors.New("timed out")
	}
	line := strings.Join(command, " ")
	switch {
	case strings.HasPrefix(line, "ceph status"):
		return []byte(fmt.Sprintf(`{"health":{"status":%q},"osdmap":{"num_up_osds":%d},"pgmap":{"num_pgs":1,"pgs_by_state":[{"state_name":"active+clean","count":1}]}}`, f.health, len(f.classes))), nil
	case strings.HasPrefix(line, "ceph osd tree"):
		var nodes []string
		for i, host := range slices.Sorted(maps.Keys(f.classes)) {
			nodes = append(nodes, fmt.Sprintf(`{"id":%d,"name":%q,"type":"host","children":[%d]}`, -(i+2), host, i),
				fmt.Sprintf(`{"id":%d,"name":"osd.%d","type":"osd","device_class":%q,"status":"up","reweight":1}`, i, i, f.classes[host]))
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
		var classes, pools []string
		for class, total := range f.bytes {
			classes = append(classes, fmt.Sprintf(`%q:{"total_bytes":%d}`, class, total))
		}
		for name := range f.pools {
			pools = append(pools, fmt.Sprintf(`{"name":%q,"stats":{"objects":%d}}`, name, len(f.objects[name])))
		}
		return []byte(fmt.Sprintf(`{"stats":{"total_used_raw_bytes":%d},"stats_by_class":{%s},"pools":[%s]}`, f.usedRaw, strings.Join(classes, ","), strings.Join(pools, ","))), nil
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
		{name: "applied", setting: "ssd", live: map[string]livePool{"block": {Class: "ssd", Size: 3}, "mgr": {Class: "ssd", Size: 3}}, apply: "", reason: "Applied"},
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
		{"no class grows", poolState{Live: map[string]livePool{"block": {Size: 1}}}, 3, ""},
		{"no class follows the Setting down", poolState{Live: map[string]livePool{"block": {Size: 4}}}, 3, ""},
		{"with a class never shrinks", poolState{Live: classed(4)}, 4, "ssd"},
		{"class with hosts grows", poolState{Live: classed(1), Hosts: map[string]int{"ssd": 3}}, 3, "ssd"},
		{"class without hosts keeps", poolState{Live: classed(1), Hosts: map[string]int{"ssd": 2}}, 1, "ssd"},
		{"class unreadable keeps", poolState{Live: classed(1)}, 1, "ssd"},
		{"applying", poolState{Apply: "ssd", Live: map[string]livePool{"block": {Size: 1}}}, 3, "ssd"},
	}
	for _, tc := range cases {
		class, size := tc.state.pool("block", 3)
		if class != tc.class || size != tc.want {
			t.Errorf("%s: class %q size %d, want %q %d", tc.name, class, size, tc.class, tc.want)
		}
	}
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
