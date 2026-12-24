package operator

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func storageInput(hosts []platformv1.Host, replicas string) AddonInput {
	bundle := release.Bundle{}
	bundle.Spec.Version = "v0.1.0-test"
	bundle.Spec.Addons = []platformv1.ReleaseAddon{{Name: "rook-ceph", Versions: []platformv1.ReleaseAddonVersion{{Version: "1.21", Parts: []platformv1.ReleaseComponent{{Name: "rook", Version: "1.21.0", Image: "quay.io/ceph/ceph:v20.2.4"}}}}}}
	return AddonInput{Hosts: hosts, Settings: map[string]string{"storage.replicas": replicas}, Bundle: bundle, CephImage: "quay.io/ceph/ceph:v20.2.4"}
}

// osdHost is a host whose agent found every device clean.
func osdHost(name string, devices ...string) platformv1.Host {
	host := platformv1.Host{}
	host.Name = name
	host.Spec.Roles = []string{platformv1.RoleControlPlane, platformv1.RoleCephOSD}
	host.Spec.Storage.Devices = devices
	if len(devices) > 0 {
		host.Status.Storage = &platformv1.HostStorageStatus{}
		for _, device := range devices {
			host.Status.Storage.Devices = append(host.Status.Storage.Devices, platformv1.DeviceProbe{Path: device, Block: true, ProbedAt: metav1.NewTime(time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC))})
		}
	}
	return host
}

func findObject(objects []*unstructured.Unstructured, kind, name string) *unstructured.Unstructured {
	for _, obj := range objects {
		if obj.GetKind() == kind && obj.GetName() == name {
			return obj
		}
	}
	return nil
}

func TestRenderStorageSkipsWithoutDevices(t *testing.T) {
	plain := osdHost("a")
	worker := osdHost("b", "/dev/sdb")
	worker.Spec.Roles = []string{platformv1.RoleWorkload}
	out, err := RenderStorage(storageInput([]platformv1.Host{plain, worker}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipReason != "NoDevices" || len(out.Objects) != 0 {
		t.Fatalf("rendered %+v", out)
	}
}

func TestRenderStorageSingleNode(t *testing.T) {
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb", "/dev/sdc")}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
	if cluster == nil || cluster.GetNamespace() != "rook-ceph" {
		t.Fatalf("objects %+v", out.Objects)
	}
	image, _, _ := unstructured.NestedString(cluster.Object, "spec", "cephVersion", "image")
	mons, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "mon", "count")
	multi, _, _ := unstructured.NestedBool(cluster.Object, "spec", "mon", "allowMultiplePerNode")
	mgrs, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "mgr", "count")
	useAll, _, _ := unstructured.NestedBool(cluster.Object, "spec", "storage", "useAllDevices")
	nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
	if image != "quay.io/ceph/ceph:v20.2.4" || mons != 1 || !multi || mgrs != 1 || useAll || len(nodes) != 1 {
		t.Fatalf("cluster spec %+v", cluster.Object["spec"])
	}
	node := nodes[0].(map[string]any)
	devices := node["devices"].([]any)
	if node["name"] != "a" || len(devices) != 2 || devices[1].(map[string]any)["name"] != "/dev/sdc" {
		t.Fatalf("node %+v", node)
	}
	pool := findObject(out.Objects, "CephBlockPool", "bedrock-block")
	size, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicated", "size")
	safe, _, _ := unstructured.NestedBool(pool.Object, "spec", "replicated", "requireSafeReplicaSize")
	domain, _, _ := unstructured.NestedString(pool.Object, "spec", "failureDomain")
	if size != 1 || safe || domain != "host" {
		t.Fatalf("pool spec %+v", pool.Object["spec"])
	}
	fs := findObject(out.Objects, "CephFilesystem", "bedrock-fs")
	standby, _, _ := unstructured.NestedBool(fs.Object, "spec", "metadataServer", "activeStandby")
	if fs == nil || standby {
		t.Fatalf("filesystem %+v", fs)
	}
	block := findObject(out.Objects, "StorageClass", "block")
	if block.GetAnnotations()["storageclass.kubernetes.io/is-default-class"] != "true" {
		t.Fatalf("block annotations %+v", block.GetAnnotations())
	}
	provisioner, _, _ := unstructured.NestedString(block.Object, "provisioner")
	pool2, _, _ := unstructured.NestedString(block.Object, "parameters", "pool")
	reclaim, _, _ := unstructured.NestedString(block.Object, "reclaimPolicy")
	if provisioner != "rook-ceph.rbd.csi.ceph.com" || pool2 != "bedrock-block" || reclaim != "Delete" {
		t.Fatalf("block %+v", block.Object)
	}
	retain := findObject(out.Objects, "StorageClass", "block-retain")
	reclaimRetain, _, _ := unstructured.NestedString(retain.Object, "reclaimPolicy")
	if reclaimRetain != "Retain" || retain.GetAnnotations()["storageclass.kubernetes.io/is-default-class"] != "" {
		t.Fatalf("block-retain %+v", retain.Object)
	}
	filesystem := findObject(out.Objects, "StorageClass", "filesystem")
	fsName, _, _ := unstructured.NestedString(filesystem.Object, "parameters", "fsName")
	fsPool, _, _ := unstructured.NestedString(filesystem.Object, "parameters", "pool")
	if fsName != "bedrock-fs" || fsPool != "bedrock-fs-data0" {
		t.Fatalf("filesystem class %+v", filesystem.Object)
	}
	// The state of a VM is a claim of its own class, so a file share quota of 0 does not refuse it.
	state := findObject(out.Objects, "StorageClass", "vm-state")
	if state == nil || !reflect.DeepEqual(state.Object["parameters"], filesystem.Object["parameters"]) || state.Object["provisioner"] != filesystem.Object["provisioner"] || state.GetLabels()["storage.bedrock.cloudyfolks.io/open-to-tenants"] != "false" {
		t.Fatalf("vm state class %+v", state)
	}
	snap := findObject(out.Objects, "VolumeSnapshotClass", "block")
	driver, _, _ := unstructured.NestedString(snap.Object, "driver")
	if driver != "rook-ceph.rbd.csi.ceph.com" || snap.GetAPIVersion() != "snapshot.storage.k8s.io/v1" {
		t.Fatalf("snapshot class %+v", snap.Object)
	}
	if len(out.Probes) != 2 || out.Probes[0].Key.Name != "rook-ceph" || out.Probes[0].GVK.Kind != "CephCluster" {
		t.Fatalf("probes %+v", out.Probes)
	}
}

func TestRenderStorageThreeNodes(t *testing.T) {
	hosts := []platformv1.Host{osdHost("c", "/dev/sdb"), osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb")}
	out, err := RenderStorage(storageInput(hosts, "3"))
	if err != nil {
		t.Fatal(err)
	}
	cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
	mons, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "mon", "count")
	multi, _, _ := unstructured.NestedBool(cluster.Object, "spec", "mon", "allowMultiplePerNode")
	mgrs, _, _ := unstructured.NestedInt64(cluster.Object, "spec", "mgr", "count")
	nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
	if mons != 3 || multi || mgrs != 2 || nodes[0].(map[string]any)["name"] != "a" || nodes[2].(map[string]any)["name"] != "c" {
		t.Fatalf("cluster spec %+v", cluster.Object["spec"])
	}
	pool := findObject(out.Objects, "CephBlockPool", "bedrock-block")
	size, _, _ := unstructured.NestedInt64(pool.Object, "spec", "replicated", "size")
	safe, _, _ := unstructured.NestedBool(pool.Object, "spec", "replicated", "requireSafeReplicaSize")
	domain, _, _ := unstructured.NestedString(pool.Object, "spec", "failureDomain")
	if size != 3 || !safe || domain != "host" {
		t.Fatalf("pool spec %+v", pool.Object["spec"])
	}
	if budgets, _, _ := unstructured.NestedBool(cluster.Object, "spec", "disruptionManagement", "managePodBudgets"); !budgets {
		t.Fatalf("three hosts need the Rook PodDisruptionBudgets: %+v", cluster.Object["spec"])
	}
}

func TestRenderStorageSingleNodeManagesNoPodBudgets(t *testing.T) {
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
	budgets, found, _ := unstructured.NestedBool(cluster.Object, "spec", "disruptionManagement", "managePodBudgets")
	if !found || budgets {
		t.Fatalf("one host keeps managePodBudgets false: %+v", cluster.Object["spec"])
	}
}

func TestStorageWaitsForObjectGatewayReplicas(t *testing.T) {
	fresh := storageInput(adoptHosts(), "3")
	adopted := adoptInput(platformv1.ReasonAdopted)
	for _, input := range []AddonInput{fresh, adopted} {
		out, err := RenderStorage(input)
		if err != nil {
			t.Fatal(err)
		}
		probe := out.Probes[1]
		if probe.GVK.Kind != "Deployment" || probe.Key.Namespace != "rook-ceph" || probe.Key.Name != "rook-ceph-rgw-bedrock-rgw-a" {
			t.Fatalf("object gateway probe %+v", probe.Key)
		}
		for _, tc := range []struct {
			name     string
			spec     int64
			ready    int64
			observed int64
			want     bool
		}{
			{name: "scaled down", spec: 1, ready: 1, observed: 2},
			{name: "one gateway ready", spec: 2, ready: 1, observed: 2},
			{name: "stale status", spec: 2, ready: 2, observed: 1},
			{name: "both gateways ready", spec: 2, ready: 2, observed: 2, want: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				deployment := object("apps/v1", "Deployment", probe.Key.Namespace, probe.Key.Name, map[string]any{"replicas": tc.spec})
				deployment.SetGeneration(2)
				deployment.Object["status"] = map[string]any{
					"observedGeneration": tc.observed,
					"replicas":           tc.spec,
					"updatedReplicas":    tc.spec,
					"availableReplicas":  tc.ready,
				}
				result := probe.Gate(deployment)
				if result.Ready != tc.want || !tc.want && (result.Reason != "WaitingForObjectGateway" || result.Message == "") {
					t.Fatalf("gate %+v, want ready %t", result, tc.want)
				}
			})
		}
	}
}

func TestRenderStorageKeepsHostFailureDomain(t *testing.T) {
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb")}, "3"))
	if err != nil {
		t.Fatal(err)
	}
	pool := findObject(out.Objects, "CephBlockPool", "bedrock-block")
	domain, _, _ := unstructured.NestedString(pool.Object, "spec", "failureDomain")
	fs := findObject(out.Objects, "CephFilesystem", "bedrock-fs")
	dataPools, _, _ := unstructured.NestedSlice(fs.Object, "spec", "dataPools")
	if domain != "host" || dataPools[0].(map[string]any)["failureDomain"] != "host" {
		t.Fatalf("domain %s data pools %+v", domain, dataPools)
	}
}

func TestRenderStorageTopologyDoesNotShrink(t *testing.T) {
	hosts := []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb"), osdHost("c", "/dev/sdb")}
	grown, err := RenderStorage(storageInput(hosts, "3"))
	if err != nil {
		t.Fatal(err)
	}
	shrunk, err := RenderStorage(storageInput(hosts[:1], "3"))
	if err != nil {
		t.Fatal(err)
	}
	monsBefore, _, _ := unstructured.NestedInt64(findObject(grown.Objects, "CephCluster", storageNamespace).Object, "spec", "mon", "count")
	monsAfter, _, _ := unstructured.NestedInt64(findObject(shrunk.Objects, "CephCluster", storageNamespace).Object, "spec", "mon", "count")
	if monsBefore != 3 || monsAfter != monsBefore {
		t.Fatalf("mon count went from %d to %d", monsBefore, monsAfter)
	}
	multi, _, _ := unstructured.NestedBool(findObject(shrunk.Objects, "CephCluster", storageNamespace).Object, "spec", "mon", "allowMultiplePerNode")
	if !multi {
		t.Fatal("a shrunk cluster must allow multiple mons per node")
	}
	before, _, _ := unstructured.NestedString(findObject(grown.Objects, "CephBlockPool", blockPoolName).Object, "spec", "failureDomain")
	after, _, _ := unstructured.NestedString(findObject(shrunk.Objects, "CephBlockPool", blockPoolName).Object, "spec", "failureDomain")
	if after != before {
		t.Fatalf("failure domain changed from %s to %s", before, after)
	}
	size, _, _ := unstructured.NestedInt64(findObject(shrunk.Objects, "CephBlockPool", blockPoolName).Object, "spec", "replicated", "size")
	if size != 3 {
		t.Fatalf("replica size shrank to %d", size)
	}
}

func TestRenderStorageRejectsInvalidReplicas(t *testing.T) {
	in := storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "not-a-number")
	if _, err := RenderStorage(in); err == nil {
		t.Fatal("invalid storage.replicas must fail")
	}
}

func TestRenderStorageIsPure(t *testing.T) {
	in := storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1")
	first, _ := RenderStorage(in)
	findObject(first.Objects, "CephCluster", "rook-ceph").Object["spec"] = "changed"
	second, _ := RenderStorage(in)
	if findObject(second.Objects, "CephCluster", "rook-ceph").Object["spec"] == "changed" || in.Hosts[0].Spec.Storage.Devices[0] != "/dev/sdb" {
		t.Fatal("render must not share state between calls")
	}
}

func cephClusterWith(phase, health string, upOSDs map[string]any) *unstructured.Unstructured {
	versions := map[string]any{"mon": map[string]any{"ceph version 20.2.4": int64(1)}}
	if upOSDs != nil {
		versions["osd"] = upOSDs
	}
	ceph := map[string]any{"versions": versions}
	if health != "" {
		ceph["health"] = health
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": "rook-ceph"},
		"status":   map[string]any{"phase": phase, "ceph": ceph},
	}}
}

func TestCephGate(t *testing.T) {
	oneOSD := map[string]any{"ceph version 20.2.4": int64(1)}
	cases := []struct {
		name    string
		obj     *unstructured.Unstructured
		ready   bool
		message string
	}{
		{"progressing", cephClusterWith("Progressing", "", oneOSD), false, "rook-ceph phase Progressing, health unknown"},
		{"warning", cephClusterWith("Ready", "HEALTH_WARN", oneOSD), false, "rook-ceph phase Ready, health HEALTH_WARN"},
		{"healthy", cephClusterWith("Ready", "HEALTH_OK", oneOSD), true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if r := cephGate(1)(tc.obj); r.Ready != tc.ready || r.Message != tc.message || r.Reason != "" {
				t.Fatalf("readiness %+v", r)
			}
		})
	}
}

func TestCephGateWaitsForOSDsWhileMutesKeepHealthOK(t *testing.T) {
	got := cephGate(1)(cephClusterWith("Ready", "HEALTH_OK", nil))
	want := release.Readiness{Reason: "OSDsNotUp", Message: "rook-ceph has 0 of 1 OSDs up"}
	if got != want {
		t.Fatalf("readiness %+v", got)
	}
}

func TestCephGateCountsOSDsOfEveryVersion(t *testing.T) {
	upgrading := map[string]any{"ceph version 20.2.3": int64(1), "ceph version 20.2.4": int64(1)}
	cases := []struct {
		want    int
		ready   bool
		message string
	}{
		{1, true, ""},
		{2, true, ""},
		{3, false, "rook-ceph has 2 of 3 OSDs up"},
	}
	for _, tc := range cases {
		got := cephGate(tc.want)(cephClusterWith("Ready", "HEALTH_OK", upgrading))
		if got.Ready != tc.ready || got.Message != tc.message {
			t.Fatalf("want %d OSDs: readiness %+v", tc.want, got)
		}
	}
}

func TestRenderStorageGateWantsAnOSDPerDevice(t *testing.T) {
	storageOnly := osdHost("c", "/dev/sdb")
	storageOnly.Spec.Roles = []string{platformv1.RoleWorkload}
	hosts := []platformv1.Host{osdHost("a", "/dev/sdb", "/dev/sdc"), osdHost("b", "/dev/sdb"), storageOnly, osdHost("d")}
	out, err := RenderStorage(storageInput(hosts, "3"))
	if err != nil {
		t.Fatal(err)
	}
	gate := out.Probes[0].Gate
	if got := gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(2)})); got.Ready || got.Reason != "OSDsNotUp" {
		t.Fatalf("two OSDs for three devices: %+v", got)
	}
	if got := gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(3)})); !got.Ready {
		t.Fatalf("three OSDs for three devices: %+v", got)
	}
}

func TestRenderStorageIncludesTheObjectStore(t *testing.T) {
	cases := []struct {
		name      string
		hosts     []platformv1.Host
		replicas  string
		size      int64
		safe      bool
		instances int64
	}{
		{"single", []platformv1.Host{osdHost("a", "/dev/sdb")}, "1", 1, false, 1},
		{"pair", []platformv1.Host{osdHost("a", "/dev/sdb"), osdHost("b", "/dev/sdb")}, "3", 3, true, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := RenderStorage(storageInput(tc.hosts, tc.replicas))
			if err != nil {
				t.Fatal(err)
			}
			store := findObject(out.Objects, "CephObjectStore", "bedrock-rgw")
			if store == nil || store.GetNamespace() != "rook-ceph" || store.GetAPIVersion() != "ceph.rook.io/v1" {
				t.Fatalf("store %+v", store)
			}
			pool := map[string]any{"failureDomain": "host", "replicated": map[string]any{"size": tc.size, "requireSafeReplicaSize": tc.safe}}
			want := map[string]any{
				"metadataPool":           pool,
				"dataPool":               pool,
				"preservePoolsOnDelete":  true,
				"allowUsersInNamespaces": []any{"*"},
				"gateway": map[string]any{
					"port": int64(80), "instances": tc.instances,
					"resources": map[string]any{"requests": map[string]any{"cpu": "1", "memory": "2Gi"}, "limits": map[string]any{"cpu": "2", "memory": "4Gi"}},
					"rgwConfig": map[string]any{
						"rgw_gc_max_concurrent_io": "20", "rgw_override_bucket_index_max_shards": "101", "rgw_bucket_quota_ttl": "60",
						"rgw_user_quota_bucket_sync_interval": "60", "rgw_user_quota_sync_interval": "60",
					},
				},
				"protocols": map[string]any{"enableAPIs": []any{"s3", "admin", "iam"}},
			}
			if tc.instances > 1 {
				want["gateway"].(map[string]any)["placement"] = spreadPlacement(len(tc.hosts), map[string]any{"app": "rook-ceph-rgw", "rook_object_store": "bedrock-rgw"})
			}
			if !reflect.DeepEqual(store.Object["spec"], want) {
				t.Fatalf("spec %+v", store.Object["spec"])
			}
		})
	}
}

// Rook creates the second metadata server and the second gateway when the
// second OSD host registers, while that host still imports its bundle
// images: both landed on the first host (round 4), so its failure took the
// file system and the object store down. From three hosts the two must be
// on different hosts; with two it is a preference, so a drain of one host
// does not leave one Pending.
func TestRenderStorageSpreadsTheMetadataServersAndTheGateways(t *testing.T) {
	hostList := func(n int) []platformv1.Host {
		var hosts []platformv1.Host
		for i := range n {
			hosts = append(hosts, osdHost(string(rune('a'+i)), "/dev/sdb"))
		}
		return hosts
	}
	for _, tc := range []struct {
		hosts int
		rule  string
	}{
		{1, ""},
		{2, "preferredDuringSchedulingIgnoredDuringExecution"},
		{3, "requiredDuringSchedulingIgnoredDuringExecution"},
		{5, "requiredDuringSchedulingIgnoredDuringExecution"},
	} {
		objects := renderedStorage(t, storageInput(hostList(tc.hosts), "1"))
		for _, daemon := range []struct {
			kind, name string
			path       []string
			labels     map[string]any
		}{
			{"CephFilesystem", "bedrock-fs", []string{"spec", "metadataServer", "placement"}, map[string]any{"app": "rook-ceph-mds", "rook_file_system": "bedrock-fs"}},
			{"CephObjectStore", "bedrock-rgw", []string{"spec", "gateway", "placement"}, map[string]any{"app": "rook-ceph-rgw", "rook_object_store": "bedrock-rgw"}},
		} {
			placement, found, err := unstructured.NestedMap(findObject(objects, daemon.kind, daemon.name).Object, daemon.path...)
			if err != nil {
				t.Fatal(err)
			}
			if tc.rule == "" {
				if found {
					t.Fatalf("%d host: %s has a placement %v", tc.hosts, daemon.kind, placement)
				}
				continue
			}
			rules, _, _ := unstructured.NestedSlice(placement, "podAntiAffinity", tc.rule)
			if len(rules) != 1 {
				t.Fatalf("%d hosts: %s wants one %s rule: %v", tc.hosts, daemon.kind, tc.rule, placement)
			}
			term := rules[0].(map[string]any)
			if tc.rule == "preferredDuringSchedulingIgnoredDuringExecution" {
				term = term["podAffinityTerm"].(map[string]any)
			}
			want := map[string]any{"labelSelector": map[string]any{"matchLabels": daemon.labels}, "topologyKey": "kubernetes.io/hostname"}
			if !reflect.DeepEqual(term, want) {
				t.Fatalf("%d hosts: %s term %v", tc.hosts, daemon.kind, term)
			}
		}
	}
}

func TestRenderStorageIncludesTheBucketClass(t *testing.T) {
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	class := findObject(out.Objects, "StorageClass", "bucket")
	if class == nil {
		t.Fatal("no bucket class")
	}
	want := map[string]any{
		"apiVersion":        "storage.k8s.io/v1",
		"kind":              "StorageClass",
		"metadata":          map[string]any{"name": "bucket", "labels": map[string]any{"aws-s3/object": ""}},
		"provisioner":       "rook-ceph.ceph.rook.io/bucket",
		"parameters":        map[string]any{"objectStoreName": "bedrock-rgw", "objectStoreNamespace": "rook-ceph"},
		"reclaimPolicy":     "Delete",
		"volumeBindingMode": "Immediate",
	}
	if !reflect.DeepEqual(class.Object, want) {
		t.Fatalf("class %+v", class.Object)
	}
}

func TestRenderStorageKeepsTheOtherObjects(t *testing.T) {
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range [][2]string{
		{"CephCluster", "rook-ceph"}, {"CephBlockPool", "bedrock-block"}, {"CephFilesystem", "bedrock-fs"},
		{"StorageClass", "block"}, {"StorageClass", "block-retain"}, {"StorageClass", "filesystem"}, {"StorageClass", "vm-state"}, {"VolumeSnapshotClass", "block"},
	} {
		if findObject(out.Objects, key[0], key[1]) == nil {
			t.Fatalf("missing %v", key)
		}
	}
	if len(out.Probes) != 2 || out.Probes[0].GVK.Kind != "CephCluster" {
		t.Fatalf("probes %+v", out.Probes)
	}
}

func TestOperatorRoleCoversTheObjectStore(t *testing.T) {
	role, err := OperatorRole(rbacBundle(t))
	if err != nil {
		t.Fatal(err)
	}
	if !allows(role, "ceph.rook.io", "cephobjectstores", "patch") || !allows(role, "storage.k8s.io", "storageclasses", "patch") {
		t.Fatalf("rules %+v", role.Rules)
	}
}

func TestRookValues(t *testing.T) {
	raw, err := os.ReadFile("../../release/values/rook.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]any
	if err := sigyaml.Unmarshal(raw, &values); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"allowLoopDevices": true,
		"ceph-csi-operator": map[string]any{"controllerManager": map[string]any{"manager": map[string]any{
			"image": map[string]any{"tag": "v1.1.1"},
		}}},
		"crds": map[string]any{"enabled": true},
		"csi": map[string]any{
			"installCsiOperator": true,
			// ceph-csi v3.18.1 fails a second DeleteVolume (plan issue 18)
			"cephcsi": map[string]any{"repository": "quay.io/cephcsi/cephcsi", "tag": "v3.18.2"},
		},
		"enableDiscoveryDaemon":          false,
		"monitoring":                     map[string]any{"enabled": true},
		"obcAllowAdditionalConfigFields": "maxObjects,maxSize,bucketMaxObjects,bucketMaxSize,bucketOwner",
	}
	if !reflect.DeepEqual(values, want) {
		t.Fatalf("values %+v", values)
	}
}

func authPolicies(t *testing.T, in AddonInput) map[string]string {
	t.Helper()
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	muted, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "healthCheck", "muteHealthWarning")
	got := map[string]string{}
	for check, spec := range muted {
		got[check], _, _ = unstructured.NestedString(spec.(map[string]any), "policy")
	}
	return got
}

func withCipher(in AddonInput, cipher string) AddonInput {
	in.Settings["storage.cephx-cipher"] = cipher
	return in
}

func TestRenderStorageMutesOnlyWarningsThatReplicasExplain(t *testing.T) {
	policies := func(replicas string) map[string]string {
		return authPolicies(t, withCipher(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, replicas), "aes256k"))
	}
	want := map[string]string{
		"AUTH_EMERGENCY_CIPHERS_SET":    "unmute",
		"AUTH_INSECURE_CLIENT_KEY_TYPE": "unmute",
		"AUTH_INSECURE_KEYS_ALLOWED":    "unmute",
		"AUTH_INSECURE_KEYS_CREATABLE":  "unmute",
		"POOL_NO_REDUNDANCY":            "mute",
		"TOO_FEW_OSDS":                  "mute",
	}
	if got := policies("1"); !reflect.DeepEqual(got, want) {
		t.Fatalf("one replica: %v", got)
	}
	want["POOL_NO_REDUNDANCY"], want["TOO_FEW_OSDS"] = "unmute", "unmute"
	if got := policies("3"); !reflect.DeepEqual(got, want) {
		t.Fatalf("three replicas: %v", got)
	}
}

func TestRenderStorageAesModeKeepsTheKeysOfRook120(t *testing.T) {
	in := storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "3")
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	cephx, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "security", "cephx")
	if !reflect.DeepEqual(cephx, map[string]any{"csi": map[string]any{"keyType": "aes"}}) {
		t.Fatalf("cephx %+v", cephx)
	}
	for check, policy := range authPolicies(t, in) {
		if strings.HasPrefix(check, "AUTH_") && policy != "mute" {
			t.Errorf("%s is %s", check, policy)
		}
	}
}

func TestRenderStorageGivesTheAes256kCephxBlockToANewCluster(t *testing.T) {
	out, err := RenderStorage(withCipher(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"), "aes256k"))
	if err != nil {
		t.Fatal(err)
	}
	cephx, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "security", "cephx")
	want := map[string]any{
		"allowedCiphers": []any{"aes256k"},
		"daemon":         map[string]any{"keyRotationPolicy": "KeyGeneration", "keyGeneration": int64(2)},
		"csi":            map[string]any{"keyRotationPolicy": "KeyGeneration", "keyGeneration": int64(3), "keepPriorKeyCountMax": int64(1), "keyType": "aes256k"},
		"rbdMirrorPeer":  map[string]any{"keyRotationPolicy": "KeyGeneration", "keyGeneration": int64(2), "keyType": "aes256k"},
	}
	if !reflect.DeepEqual(cephx, want) {
		t.Fatalf("cephx %+v", cephx)
	}
}
