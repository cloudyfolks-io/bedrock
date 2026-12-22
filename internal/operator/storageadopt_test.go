package operator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const adoptFSID = "2f3b1c1e-8c5e-4a54-9f41-0c2f6d7a9b10"

var adoptReasons = []string{
	"",
	platformv1.ReasonWaitingForIdentity,
	platformv1.ReasonWaitingForHosts,
	platformv1.ReasonWaitingForQuorum,
	platformv1.ReasonWaitingForOSDs,
	platformv1.ReasonRenaming,
	platformv1.ReasonPoolSizeTooSmall,
	platformv1.ReasonRenameFailed,
}

func adoptSpec() *platformv1.AdoptSpec {
	return &platformv1.AdoptSpec{
		FSID: adoptFSID,
		Monitors: []platformv1.AdoptMonitor{
			{ID: "a", Node: "node-1", Address: "10.0.10.11"},
			{ID: "b", Node: "node-2", Address: "10.0.10.12"},
			{ID: "c", Node: "node-3", Address: "10.0.10.13"},
		},
		Hosts: []platformv1.AdoptHost{
			{Node: "node-1", Devices: []string{"/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"}},
			{Node: "node-2", Devices: []string{"/dev/disk/by-id/wwn-0x3"}},
			{Node: "node-3", Devices: []string{"/dev/disk/by-id/wwn-0x4"}},
		},
		Pools: platformv1.AdoptPools{Block: "storage-block", Filesystem: "filesystem-data", ObjectStore: "objectstore"},
		Cephx: &runtime.RawExtension{Raw: []byte(`{"daemon":{"keyType":"aes256k","keyGeneration":2}}`)},
	}
}

func adoptHosts() []platformv1.Host {
	return []platformv1.Host{
		osdHost("node-3", "/dev/disk/by-id/wwn-0x4"),
		osdHost("node-1", "/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"),
		osdHost("node-2", "/dev/disk/by-id/wwn-0x3"),
	}
}

const otherAdoptFSID = "0b2f7c1d-1111-4222-8333-944455556666"

func adoptInput(phase string) AddonInput {
	in := storageInput(adoptHosts(), "3")
	in.Cluster.Spec.Storage.Adopt = adoptSpec()
	in.CephMonFSID = adoptFSID
	if phase == "" {
		return in
	}
	status := metav1.ConditionFalse
	if phase == platformv1.ReasonAdopted {
		status = metav1.ConditionTrue
	}
	in.Cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionStorageAdopted, Status: status, Reason: phase}}
	return in
}

func renderedKinds(objects []*unstructured.Unstructured) []string {
	kinds := make([]string, 0, len(objects))
	for _, obj := range objects {
		kinds = append(kinds, obj.GetKind())
	}
	return kinds
}

func hasKey(value any, key string) bool {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			if name == key || hasKey(child, key) {
				return true
			}
		}
	case []any:
		for _, child := range typed {
			if hasKey(child, key) {
				return true
			}
		}
	}
	return false
}

func TestAdoptPhase(t *testing.T) {
	withCondition := func(adopt *platformv1.AdoptSpec, reason string) platformv1.Cluster {
		cluster := platformv1.Cluster{}
		cluster.Spec.Storage.Adopt = adopt
		cluster.Status.Conditions = []metav1.Condition{
			{Type: platformv1.ConditionStorageReady, Status: metav1.ConditionFalse, Reason: "Other"},
			{Type: platformv1.ConditionStorageAdopted, Status: metav1.ConditionFalse, Reason: reason},
		}
		return cluster
	}
	noCondition := platformv1.Cluster{}
	noCondition.Spec.Storage.Adopt = adoptSpec()
	cases := []struct {
		name    string
		cluster platformv1.Cluster
		want    string
	}{
		{"no adopt spec", withCondition(nil, platformv1.ReasonRenaming), ""},
		{"no condition", noCondition, ""},
		{"waiting", withCondition(adoptSpec(), platformv1.ReasonWaitingForOSDs), platformv1.ReasonWaitingForOSDs},
		{"adopted", withCondition(adoptSpec(), platformv1.ReasonAdopted), platformv1.ReasonAdopted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := adoptPhase(tc.cluster); got != tc.want {
				t.Fatalf("phase %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRenderStorageAdoptGoldenCephCluster(t *testing.T) {
	out, err := RenderStorage(adoptInput(platformv1.ReasonAdopted))
	if err != nil {
		t.Fatal(err)
	}
	cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
	if cluster == nil || cluster.GetNamespace() != "rook-ceph" || cluster.GetAPIVersion() != "ceph.rook.io/v1" {
		t.Fatalf("objects %+v", out.Objects)
	}
	want := map[string]any{
		"cephVersion":     map[string]any{"image": "quay.io/ceph/ceph:v20.2.4"},
		"dataDirHostPath": "/var/lib/rook",
		"network":         map[string]any{"provider": "host"},
		"mon":             map[string]any{"count": int64(3), "allowMultiplePerNode": false},
		"mgr":             map[string]any{"count": int64(2), "allowMultiplePerNode": false},
		"dashboard":       map[string]any{"enabled": false},
		"monitoring":      map[string]any{"enabled": true},
		"crashCollector":  map[string]any{"disable": true},
		"security":        map[string]any{"cephx": adoptedGoldenCephx()},
		"healthCheck": map[string]any{"muteHealthWarning": map[string]any{
			"AUTH_EMERGENCY_CIPHERS_SET":    map[string]any{"policy": "mute"},
			"AUTH_INSECURE_CLIENT_KEY_TYPE": map[string]any{"policy": "mute"},
			"AUTH_INSECURE_KEYS_ALLOWED":    map[string]any{"policy": "mute"},
			"AUTH_INSECURE_KEYS_CREATABLE":  map[string]any{"policy": "mute"},
			"POOL_NO_REDUNDANCY":            map[string]any{"policy": "unmute"},
			"TOO_FEW_OSDS":                  map[string]any{"policy": "unmute"},
		}},
		"storage": map[string]any{"useAllNodes": false, "useAllDevices": false, "nodes": []any{
			map[string]any{"name": "node-1", "devices": []any{map[string]any{"name": "/dev/disk/by-id/wwn-0x1"}, map[string]any{"name": "/dev/disk/by-id/wwn-0x2"}}},
			map[string]any{"name": "node-2", "devices": []any{map[string]any{"name": "/dev/disk/by-id/wwn-0x3"}}},
			map[string]any{"name": "node-3", "devices": []any{map[string]any{"name": "/dev/disk/by-id/wwn-0x4"}}},
		}},
		"disruptionManagement": map[string]any{"managePodBudgets": true},
		"priorityClassNames":   map[string]any{"mon": "system-node-critical", "osd": "system-node-critical", "mgr": "system-cluster-critical"},
		"resources": map[string]any{
			"osd": map[string]any{"requests": map[string]any{"cpu": "2", "memory": "5Gi"}, "limits": map[string]any{"cpu": "2", "memory": "5Gi"}},
			"mon": map[string]any{"requests": map[string]any{"cpu": "500m", "memory": "2Gi"}, "limits": map[string]any{"memory": "3Gi"}},
			"mgr": map[string]any{"requests": map[string]any{"cpu": "500m", "memory": "1Gi"}, "limits": map[string]any{"memory": "2Gi"}},
		},
		"cephConfig": map[string]any{
			"osd":    map[string]any{"osd_memory_target": "4294967296"},
			"global": map[string]any{"rbd_blocklist_on_break_lock": "false", "rbd_blocklist_expire_seconds": "60"},
			"mon":    map[string]any{"mon_osd_blocklist_default_expire": "60"},
		},
	}
	if !reflect.DeepEqual(cluster.Object["spec"], want) {
		t.Fatalf("spec %+v", cluster.Object["spec"])
	}
}

func TestRenderStorageAdoptMonitorCountFollowsTheMonitors(t *testing.T) {
	in := adoptInput(platformv1.ReasonAdopted)
	in.Cluster.Spec.Storage.Adopt.Monitors = in.Cluster.Spec.Storage.Adopt.Monitors[:1]
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	mon, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "mon")
	if !reflect.DeepEqual(mon, map[string]any{"count": int64(1), "allowMultiplePerNode": false}) {
		t.Fatalf("mon %+v", mon)
	}
}

func TestRenderStorageAdoptWithoutCephxKeepsTheDefaultKeys(t *testing.T) {
	in := adoptInput(platformv1.ReasonAdopted)
	in.Cluster.Spec.Storage.Adopt.Cephx = nil
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	security, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "security")
	if !reflect.DeepEqual(security, map[string]any{"cephx": map[string]any{"csi": map[string]any{"keyType": "aes"}}}) {
		t.Fatalf("security %+v", security)
	}
}

func TestRenderStorageAdoptKeepsTheOldGenerationsOverTheDefaults(t *testing.T) {
	in := withCipher(adoptInput(platformv1.ReasonAdopted), "aes256k")
	in.Cluster.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(`{"csi":{"keyGeneration":7,"keyType":"aes256k"}}`)}
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	cephx, _, _ := unstructured.NestedMap(findObject(out.Objects, "CephCluster", "rook-ceph").Object, "spec", "security", "cephx")
	want := stageACephx()
	want["csi"] = map[string]any{"keyRotationPolicy": "KeyGeneration", "keyGeneration": int64(7), "keepPriorKeyCountMax": int64(1), "keyType": "aes256k"}
	if !reflect.DeepEqual(cephx, want) {
		t.Fatalf("cephx %+v", cephx)
	}
}

func adoptedGoldenCephx() map[string]any {
	return map[string]any{
		"csi":    map[string]any{"keyType": "aes"},
		"daemon": map[string]any{"keyType": "aes256k", "keyGeneration": int64(2)},
	}
}

func TestRenderStorageAdoptRejectsBrokenCephx(t *testing.T) {
	in := adoptInput(platformv1.ReasonAdopted)
	in.Cluster.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(`[1`)}
	if _, err := RenderStorage(in); err == nil {
		t.Fatal("a broken cephx must fail")
	}
}

func TestRenderStorageAdoptRendersOnlyTheCephClusterAndItsConfigBeforeAdopted(t *testing.T) {
	healthy := cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(4)})
	for _, reason := range adoptReasons {
		t.Run("phase "+reason, func(t *testing.T) {
			out, err := RenderStorage(adoptInput(reason))
			if err != nil {
				t.Fatal(err)
			}
			if out.SkipReason != "" || !reflect.DeepEqual(renderedKinds(out.Objects), []string{"ConfigMap", "CephCluster"}) {
				t.Fatalf("rendered %+v", out)
			}
			if len(out.Probes) != 1 || out.Probes[0].Gate(healthy).Ready {
				t.Fatalf("a healthy cluster must not make storage ready before the adoption is done: %+v", out.Probes)
			}
		})
	}
}

func TestRenderStorageAdoptAdvancesToQuorum(t *testing.T) {
	cases := map[string]bool{
		"":                                  true,
		platformv1.ReasonWaitingForIdentity: true,
		platformv1.ReasonWaitingForHosts:    true,
		platformv1.ReasonWaitingForQuorum:   false,
		platformv1.ReasonWaitingForOSDs:     false,
		platformv1.ReasonRenaming:           false,
		platformv1.ReasonPoolSizeTooSmall:   false,
		platformv1.ReasonRenameFailed:       false,
		platformv1.ReasonAdopted:            false,
	}
	for reason, advances := range cases {
		t.Run("phase "+reason, func(t *testing.T) {
			out, err := RenderStorage(adoptInput(reason))
			if err != nil {
				t.Fatal(err)
			}
			if !advances {
				if len(out.Conditions) != 0 {
					t.Fatalf("conditions %+v", out.Conditions)
				}
				return
			}
			want := []metav1.Condition{{
				Type:    platformv1.ConditionStorageAdopted,
				Status:  metav1.ConditionFalse,
				Reason:  platformv1.ReasonWaitingForQuorum,
				Message: "the CephCluster is rendered and waits for every monitor to join the quorum",
			}}
			if !reflect.DeepEqual(out.Conditions, want) {
				t.Fatalf("conditions %+v", out.Conditions)
			}
		})
	}
}

func TestRenderStorageAdoptedRendersTheSameObjectsAsAFreshCluster(t *testing.T) {
	adopted, err := RenderStorage(adoptInput(platformv1.ReasonAdopted))
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := RenderStorage(storageInput(adoptHosts(), "3"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(renderedKinds(adopted.Objects), renderedKinds(fresh.Objects)) {
		t.Fatalf("kinds %v, want %v", renderedKinds(adopted.Objects), renderedKinds(fresh.Objects))
	}
	if !reflect.DeepEqual(withoutCephCluster(adopted.Objects), withoutCephCluster(fresh.Objects)) {
		t.Fatal("pools and classes of an adopted cluster must match a fresh cluster")
	}
	healthy := cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(4)})
	if len(adopted.Probes) != 2 || !adopted.Probes[0].Gate(healthy).Ready {
		t.Fatalf("probes %+v", adopted.Probes)
	}
	if len(adopted.Conditions) != 0 {
		t.Fatalf("conditions %+v", adopted.Conditions)
	}
}

func TestRenderStorageAdoptWaitsForIdentity(t *testing.T) {
	fsids := map[string]string{
		"no fsid":      "",
		"another fsid": otherAdoptFSID,
	}
	for name, fsid := range fsids {
		for _, reason := range adoptReasons {
			t.Run(name+" at phase "+reason, func(t *testing.T) {
				in := adoptInput(reason)
				in.CephMonFSID = fsid
				out, err := RenderStorage(in)
				if err != nil {
					t.Fatal(err)
				}
				if out.SkipReason != platformv1.ReasonWaitingForIdentity || len(out.Objects) != 0 || len(out.Probes) != 0 {
					t.Fatalf("rendered %+v", out)
				}
				if len(out.Conditions) != 1 || out.Conditions[0].Type != platformv1.ConditionStorageAdopted ||
					out.Conditions[0].Status != metav1.ConditionFalse || out.Conditions[0].Reason != platformv1.ReasonWaitingForIdentity {
					t.Fatalf("conditions %+v", out.Conditions)
				}
			})
		}
	}
}

func TestRenderStorageAdoptedIsTerminal(t *testing.T) {
	lostMonitorHost := []platformv1.Host{osdHost("node-1", "/dev/disk/by-id/wwn-0x1"), osdHost("node-2", "/dev/disk/by-id/wwn-0x3")}
	cases := map[string]func(*AddonInput){
		"no fsid":             func(in *AddonInput) { in.CephMonFSID = "" },
		"another fsid":        func(in *AddonInput) { in.CephMonFSID = otherAdoptFSID },
		"a monitor host lost": func(in *AddonInput) { in.Hosts = lostMonitorHost },
		"both":                func(in *AddonInput) { in.CephMonFSID, in.Hosts = "", lostMonitorHost },
	}
	fresh, err := RenderStorage(storageInput(lostMonitorHost, "3"))
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			in := adoptInput(platformv1.ReasonAdopted)
			change(&in)
			out, err := RenderStorage(in)
			if err != nil {
				t.Fatal(err)
			}
			if out.SkipReason != "" || len(out.Conditions) != 0 {
				t.Fatalf("skip %q conditions %+v", out.SkipReason, out.Conditions)
			}
			if !reflect.DeepEqual(renderedKinds(out.Objects), renderedKinds(fresh.Objects)) {
				t.Fatalf("kinds %v", renderedKinds(out.Objects))
			}
		})
	}
}

func TestRenderStorageAdoptedWithoutOSDHostsRendersNothing(t *testing.T) {
	in := adoptInput(platformv1.ReasonAdopted)
	in.Hosts = nil
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipReason != "NoDevices" || len(out.Objects) != 0 || len(out.Conditions) != 0 {
		t.Fatalf("rendered %+v", out)
	}
}

func TestRenderStorageAdoptNamesTheIdentityProblem(t *testing.T) {
	in := adoptInput("")
	in.CephMonFSID = ""
	absent, _ := RenderStorage(in)
	in.CephMonFSID = otherAdoptFSID
	other, _ := RenderStorage(in)
	if absent.SkipMessage != "Secret rook-ceph/rook-ceph-mon does not exist or has no fsid" {
		t.Fatalf("message %q", absent.SkipMessage)
	}
	if other.SkipMessage != "Secret rook-ceph/rook-ceph-mon holds another fsid than storage.adopt.fsid" {
		t.Fatalf("message %q", other.SkipMessage)
	}
	if absent.Conditions[0].Message != absent.SkipMessage || other.Conditions[0].Message != other.SkipMessage {
		t.Fatalf("condition messages %+v %+v", absent.Conditions, other.Conditions)
	}
}

func TestRenderStorageAdoptWaitsForMonitorHosts(t *testing.T) {
	noRole := osdHost("node-3", "/dev/disk/by-id/wwn-0x4")
	noRole.Spec.Roles = []string{platformv1.RoleControlPlane}
	cases := map[string][]platformv1.Host{
		"no host":            nil,
		"a host is missing":  {osdHost("node-1", "/dev/disk/by-id/wwn-0x1"), osdHost("node-2", "/dev/disk/by-id/wwn-0x3")},
		"a host has no role": {osdHost("node-1", "/dev/disk/by-id/wwn-0x1"), osdHost("node-2", "/dev/disk/by-id/wwn-0x3"), noRole},
	}
	for name, hosts := range cases {
		for _, reason := range adoptReasons {
			t.Run(name+" at phase "+reason, func(t *testing.T) {
				in := adoptInput(reason)
				in.Hosts = hosts
				out, err := RenderStorage(in)
				if err != nil {
					t.Fatal(err)
				}
				if out.SkipReason != platformv1.ReasonWaitingForHosts || len(out.Objects) != 0 || len(out.Probes) != 0 {
					t.Fatalf("rendered %+v", out)
				}
				if len(out.Conditions) != 1 || out.Conditions[0].Type != platformv1.ConditionStorageAdopted ||
					out.Conditions[0].Status != metav1.ConditionFalse || out.Conditions[0].Reason != platformv1.ReasonWaitingForHosts {
					t.Fatalf("conditions %+v", out.Conditions)
				}
			})
		}
	}
}

func TestRenderStorageAdoptAcceptsAMonitorHostWithoutDevices(t *testing.T) {
	for _, reason := range adoptReasons {
		t.Run("phase "+reason, func(t *testing.T) {
			in := adoptInput(reason)
			in.Hosts = []platformv1.Host{osdHost("node-1", "/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"), osdHost("node-2", "/dev/disk/by-id/wwn-0x3"), osdHost("node-3")}
			out, err := RenderStorage(in)
			if err != nil {
				t.Fatal(err)
			}
			cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
			if out.SkipReason != "" || cluster == nil {
				t.Fatalf("rendered %+v", out)
			}
			nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
			if len(nodes) != 2 {
				t.Fatalf("storage nodes %v: a host without devices is no storage node", nodes)
			}
		})
	}
}

func TestRenderStorageAdoptNamesTheMonitorHostsThatAreMissing(t *testing.T) {
	in := adoptInput("")
	in.Hosts = []platformv1.Host{osdHost("node-2", "/dev/disk/by-id/wwn-0x3")}
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipMessage != "monitor hosts without the ceph-osd role: node-1, node-3" {
		t.Fatalf("message %q", out.SkipMessage)
	}
}

func TestRenderStorageAdoptChecksTheIdentityBeforeTheHosts(t *testing.T) {
	in := adoptInput("")
	in.CephMonFSID = ""
	in.Hosts = nil
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipReason != platformv1.ReasonWaitingForIdentity {
		t.Fatalf("reason %q", out.SkipReason)
	}
}

func TestRenderStorageAdoptRendersNoPoolBeforeAdopted(t *testing.T) {
	poolKinds := []string{"CephBlockPool", "CephFilesystem", "CephObjectStore", "StorageClass", "VolumeSnapshotClass"}
	fsids := []string{"", adoptFSID}
	hostSets := [][]platformv1.Host{nil, adoptHosts()}
	for _, reason := range adoptReasons {
		for _, fsid := range fsids {
			for _, hosts := range hostSets {
				in := adoptInput(reason)
				in.CephMonFSID = fsid
				in.Hosts = hosts
				out, err := RenderStorage(in)
				if err != nil {
					t.Fatal(err)
				}
				for _, kind := range renderedKinds(out.Objects) {
					for _, pool := range poolKinds {
						if kind == pool {
							t.Fatalf("phase %q rendered %s", reason, kind)
						}
					}
				}
			}
		}
	}
}

func TestRenderStorageNeverRendersCleanupPolicy(t *testing.T) {
	inputs := map[string]AddonInput{
		"fresh":         storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"),
		"fresh three":   storageInput(adoptHosts(), "3"),
		"adopt waiting": adoptInput(platformv1.ReasonWaitingForQuorum),
		"adopt adopted": adoptInput(platformv1.ReasonAdopted),
	}
	for name, in := range inputs {
		t.Run(name, func(t *testing.T) {
			out, err := RenderStorage(in)
			if err != nil {
				t.Fatal(err)
			}
			if len(out.Objects) == 0 {
				t.Fatal("nothing rendered")
			}
			for _, obj := range out.Objects {
				if hasKey(obj.Object, "cleanupPolicy") {
					t.Fatalf("%s %s has a cleanupPolicy", obj.GetKind(), obj.GetName())
				}
			}
		})
	}
}

const (
	keyQuorum     = "ceph quorum_status -f json"
	keyOSDs       = "ceph osd stat -f json"
	keyPools      = "ceph osd pool ls detail -f json"
	keyFS         = "ceph fs ls -f json"
	keyOldFS      = "ceph fs get filesystem-data -f json"
	keyNewFS      = "ceph fs get bedrock-fs -f json"
	keyRealms     = "radosgw-admin realm list"
	keyZoneGroups = "radosgw-admin zonegroup list"
	keyZones      = "radosgw-admin zone list"
	keyOldZone    = "sh -c zone-pools objectstore objectstore"
	keyNewZone    = "sh -c zone-pools objectstore bedrock-rgw"
	keyOldPeriod  = "sh -c period-status objectstore objectstore bedrock-rgw"
	keyNewPeriod  = "sh -c period-status bedrock-rgw objectstore bedrock-rgw"
	keySamePeriod = "sh -c period-status bedrock-rgw bedrock-rgw bedrock-rgw"
	keyCommit     = "sh -c period-commit bedrock-rgw"
)

var (
	blockRename  = []string{"ceph osd pool rename storage-block bedrock-block"}
	cephFSRename = []string{
		"ceph fs fail filesystem-data",
		"ceph fs set filesystem-data refuse_client_session true",
		"ceph fs rename filesystem-data bedrock-fs --yes-i-really-mean-it",
		"ceph osd pool rename filesystem-data-metadata bedrock-fs-metadata",
		"ceph osd pool rename filesystem-data-data0 bedrock-fs-data0",
		"ceph fs set bedrock-fs joinable true",
		"ceph fs set bedrock-fs refuse_client_session false",
	}
	cephFSFlags = []string{
		"ceph fs set bedrock-fs joinable true",
		"ceph fs set bedrock-fs refuse_client_session false",
	}
	rgwIdentityRename = []string{
		"radosgw-admin realm rename --rgw-realm=objectstore --realm-new-name=bedrock-rgw",
		"radosgw-admin zonegroup rename --rgw-zonegroup=objectstore --zonegroup-new-name=bedrock-rgw",
		"radosgw-admin zone rename --rgw-zone=objectstore --zone-new-name=bedrock-rgw --rgw-zonegroup=bedrock-rgw",
	}
	rgwZoneSet      = []string{"radosgw-admin zone set --rgw-zone=bedrock-rgw"}
	rgwPeriodCommit = []string{"radosgw-admin period update --commit --rgw-realm=bedrock-rgw"}
	rgwPoolRenames  = []string{
		"ceph osd pool rename objectstore.rgw.buckets.data bedrock-rgw.rgw.buckets.data",
		"ceph osd pool rename objectstore.rgw.buckets.index bedrock-rgw.rgw.buckets.index",
		"ceph osd pool rename objectstore.rgw.buckets.non-ec bedrock-rgw.rgw.buckets.non-ec",
		"ceph osd pool rename objectstore.rgw.control bedrock-rgw.rgw.control",
		"ceph osd pool rename objectstore.rgw.log bedrock-rgw.rgw.log",
		"ceph osd pool rename objectstore.rgw.meta bedrock-rgw.rgw.meta",
		"ceph osd pool rename objectstore.rgw.otp bedrock-rgw.rgw.otp",
	}
)

type fakeCeph struct {
	outputs   map[string]json.RawMessage
	failures  map[string]error
	reads     []string
	mutations []string
}

func commandKey(command []string) string {
	kept := make([]string, 0, len(command))
	for _, arg := range command {
		if !strings.HasPrefix(arg, "--conf=") && !strings.HasPrefix(arg, "--connect-timeout=") {
			kept = append(kept, arg)
		}
	}
	if kept[0] == "sh" && len(kept) > 3 {
		kept = slices.Delete(kept, 2, 3)
	}
	return strings.Join(kept, " ")
}

func zonePoolLines(output []byte) []byte {
	var names []string
	if err := json.Unmarshal(output, &names); err != nil {
		panic(err)
	}
	var lines []byte
	for _, name := range names {
		lines = append(lines, []byte(`"`+name+`"`+"\n")...)
	}
	return lines
}

func (f *fakeCeph) run(_ context.Context, command []string) ([]byte, error) {
	key := commandKey(command)
	if err := f.failures[key]; err != nil {
		f.mutations = append(f.mutations, key)
		return nil, err
	}
	if output, found := f.outputs[key]; found {
		f.reads = append(f.reads, key)
		if strings.HasPrefix(key, "sh -c zone-pools ") {
			return zonePoolLines(output), nil
		}
		if strings.HasPrefix(key, "sh -c period-status ") {
			var status string
			if err := json.Unmarshal(output, &status); err != nil {
				return nil, err
			}
			return []byte(status), nil
		}
		return output, nil
	}
	f.mutations = append(f.mutations, key)
	return nil, nil
}

func cephFixture(t *testing.T, overrides ...map[string]any) *fakeCeph {
	t.Helper()
	return fixtureFrom(t, "fresh.json", overrides...)
}

func fixtureFrom(t *testing.T, file string, overrides ...map[string]any) *fakeCeph {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "ceph", file))
	if err != nil {
		t.Fatal(err)
	}
	outputs := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &outputs); err != nil {
		t.Fatal(err)
	}
	outputs[keyOldPeriod] = json.RawMessage(`"stale"`)
	outputs[keyNewPeriod] = json.RawMessage(`"current"`)
	outputs[keySamePeriod] = json.RawMessage(`"current"`)
	for _, group := range overrides {
		for key, value := range group {
			if value == nil {
				delete(outputs, key)
				continue
			}
			raw, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			outputs[key] = raw
		}
	}
	return &fakeCeph{outputs: outputs, failures: map[string]error{}}
}

func poolEntries(size int, names ...string) []map[string]any {
	pools := make([]map[string]any, 0, len(names))
	for i, name := range names {
		pools = append(pools, map[string]any{"pool_id": i + 1, "pool_name": name, "size": size})
	}
	return pools
}

func rgwPoolNames(prefix string) []string {
	var names []string
	for _, suffix := range []string{"control", "meta", "log", "buckets.index", "buckets.non-ec", "otp", "buckets.data"} {
		names = append(names, prefix+".rgw."+suffix)
	}
	return names
}

func clusterPools(block, metadata, data, rgwPrefix string) []map[string]any {
	names := slices.Concat([]string{".mgr", block, metadata, data, ".rgw.root"}, rgwPoolNames(rgwPrefix))
	return poolEntries(3, names...)
}

func filesystemEntry(name, metadata, data string) []map[string]any {
	return []map[string]any{{"name": name, "metadata_pool": metadata, "data_pools": []string{data}}}
}

func filesystemFlags(joinable, refuse bool) map[string]any {
	return map[string]any{"mdsmap": map[string]any{"flags_state": map[string]any{"joinable": joinable, "refuse_client_session": refuse}}}
}

func nameList(field string, names ...string) map[string]any {
	return map[string]any{"default_info": "id", field: names}
}

func zoneDocument(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "ceph", "zone.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func zonePoolRefs(t *testing.T, prefix string) []string {
	t.Helper()
	if prefix != "objectstore" {
		return []string{}
	}
	var names []string
	if err := json.Unmarshal(cephFixture(t).outputs[keyOldZone], &names); err != nil {
		t.Fatal(err)
	}
	return names
}

func blockDone() map[string]any {
	return map[string]any{keyPools: clusterPools("bedrock-block", "filesystem-data-metadata", "filesystem-data-data0", "objectstore")}
}

func filesystemDone() map[string]any {
	return map[string]any{
		keyPools: clusterPools("bedrock-block", "bedrock-fs-metadata", "bedrock-fs-data0", "objectstore"),
		keyFS:    filesystemEntry("bedrock-fs", "bedrock-fs-metadata", "bedrock-fs-data0"),
		keyOldFS: nil,
		keyNewFS: filesystemFlags(true, false),
	}
}

func identityRenamed(t *testing.T, zonePrefix string) map[string]any {
	return map[string]any{
		keyRealms:     nameList("realms", "bedrock-rgw"),
		keyZoneGroups: nameList("zonegroups", "bedrock-rgw"),
		keyZones:      nameList("zones", "bedrock-rgw"),
		keyOldZone:    nil,
		keyNewZone:    zonePoolRefs(t, zonePrefix),
	}
}

func allDone(t *testing.T) []map[string]any {
	done := filesystemDone()
	done[keyPools] = clusterPools("bedrock-block", "bedrock-fs-metadata", "bedrock-fs-data0", "bedrock-rgw")
	return []map[string]any{done, identityRenamed(t, "bedrock-rgw")}
}

func planNames(plan []renameCommand) []string {
	names := make([]string, 0, len(plan))
	for _, command := range plan {
		names = append(names, command.Name)
	}
	return names
}

func TestRenamePlan(t *testing.T) {
	cases := []struct {
		name      string
		overrides []map[string]any
		want      []string
	}{
		{"fresh", nil, slices.Concat(blockRename, cephFSRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit)},
		{"block done", []map[string]any{blockDone()}, slices.Concat(cephFSRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit)},
		{
			"CephFS half done",
			[]map[string]any{{
				keyPools: clusterPools("bedrock-block", "bedrock-fs-metadata", "filesystem-data-data0", "objectstore"),
				keyFS:    filesystemEntry("bedrock-fs", "bedrock-fs-metadata", "filesystem-data-data0"),
				keyOldFS: nil,
				keyNewFS: filesystemFlags(false, true),
			}},
			slices.Concat([]string{"ceph osd pool rename filesystem-data-data0 bedrock-fs-data0"}, cephFSFlags, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit),
		},
		{
			"CephFS renamed and pools renamed but flags pending",
			[]map[string]any{filesystemDone(), {keyNewFS: filesystemFlags(false, true)}, identityRenamed(t, "bedrock-rgw"), {keyPools: clusterPools("bedrock-block", "bedrock-fs-metadata", "bedrock-fs-data0", "bedrock-rgw")}},
			cephFSFlags,
		},
		{
			"RGW zone renamed but pools not",
			[]map[string]any{filesystemDone(), identityRenamed(t, "objectstore")},
			slices.Concat(rgwZoneSet, rgwPoolRenames, rgwPeriodCommit),
		},
		{
			"RGW zone rewritten and some pools renamed",
			[]map[string]any{filesystemDone(), identityRenamed(t, "bedrock-rgw"), {keyPools: poolEntries(3,
				".mgr", "bedrock-block", "bedrock-fs-metadata", "bedrock-fs-data0", ".rgw.root",
				"bedrock-rgw.rgw.buckets.data", "bedrock-rgw.rgw.buckets.index",
				"objectstore.rgw.buckets.non-ec", "objectstore.rgw.control", "objectstore.rgw.log", "objectstore.rgw.meta", "objectstore.rgw.otp")}},
			slices.Concat(rgwPoolRenames[2:], rgwPeriodCommit),
		},
		{
			"CephFS failed but not renamed",
			[]map[string]any{blockDone(), {keyOldFS: filesystemFlags(false, true)}},
			slices.Concat(cephFSRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit),
		},
		{
			"RGW realm renamed but zonegroup not",
			[]map[string]any{filesystemDone(), {keyRealms: nameList("realms", "bedrock-rgw")}},
			slices.Concat(rgwIdentityRename[1:], rgwZoneSet, rgwPoolRenames, rgwPeriodCommit),
		},
		{"RGW pools renamed and zone rewritten with a stale period", append(allDone(t), map[string]any{keyNewPeriod: "stale"}), rgwPeriodCommit},
		{"all done", allDone(t), nil},
		{
			"no CephFS and no object store",
			[]map[string]any{{
				keyPools:      poolEntries(3, ".mgr", "storage-block"),
				keyFS:         []map[string]any{},
				keyOldFS:      nil,
				keyRealms:     nameList("realms"),
				keyZoneGroups: nameList("zonegroups"),
				keyZones:      nameList("zones"),
				keyOldZone:    nil,
			}},
			blockRename,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := cephFixture(t, tc.overrides...)
			state, err := readCephState(context.Background(), fake.run, *adoptSpec())
			if err != nil {
				t.Fatal(err)
			}
			got := planNames(renamePlan(state, *adoptSpec()))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("plan\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			if len(fake.mutations) != 0 {
				t.Fatalf("reading the state ran %v", fake.mutations)
			}
		})
	}
}

func TestRenamePlanLeavesAnExistingBedrockFilesystemAloneForAnEmptyName(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools.Filesystem = ""
	pending := map[string]any{
		keyFS:    filesystemEntry("bedrock-fs", "filesystem-data-metadata", "filesystem-data-data0"),
		keyOldFS: nil,
		keyNewFS: filesystemFlags(false, true),
	}
	state, err := readCephState(context.Background(), cephFixture(t, pending).run, *adopt)
	if err != nil {
		t.Fatal(err)
	}
	got := planNames(renamePlan(state, *adopt))
	want := slices.Concat(blockRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit)
	if !slices.Equal(got, want) {
		t.Fatalf("plan\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if conflict := renameConflict(state, *adopt); conflict != "" {
		t.Fatalf("conflict %q", conflict)
	}
}

func TestRenamePlanCommitsThePeriodAfterEveryRGWPoolRename(t *testing.T) {
	state, err := readCephState(context.Background(), cephFixture(t).run, *adoptSpec())
	if err != nil {
		t.Fatal(err)
	}
	names := planNames(renamePlan(state, *adoptSpec()))
	commit := slices.Index(names, rgwPeriodCommit[0])
	zoneSet := slices.Index(names, rgwZoneSet[0])
	if commit != len(names)-1 {
		t.Fatalf("the period commit must be the last command, plan\n%s", strings.Join(names, "\n"))
	}
	for _, rename := range rgwPoolRenames {
		position := slices.Index(names, rename)
		if position < 0 || position > commit || position < zoneSet {
			t.Fatalf("%q at %d, zone set at %d, period commit at %d", rename, position, zoneSet, commit)
		}
	}
}

type rgwSimulator struct {
	pools           []string
	realm           string
	zoneGroup       string
	zone            string
	rewritten       bool
	periodCommitted bool
	ran             []string
}

func newRGWSimulator() *rgwSimulator {
	return &rgwSimulator{
		pools: slices.Concat([]string{".mgr", ".rgw.root"}, rgwPoolNames("objectstore")),
		realm: "objectstore", zoneGroup: "objectstore", zone: "objectstore",
	}
}

func (s *rgwSimulator) has(pool string) bool {
	return slices.Contains(s.pools, pool)
}

func (s *rgwSimulator) json(value any) ([]byte, error) {
	return json.Marshal(value)
}

func (s *rgwSimulator) run(_ context.Context, command []string) ([]byte, error) {
	key := commandKey(command)
	switch {
	case key == keyQuorum:
		return s.json(map[string]any{"quorum_names": []string{"a", "b", "c"}})
	case key == keyOSDs:
		return s.json(map[string]any{"num_up_osds": 4})
	case key == keyPools:
		var entries []map[string]any
		for i, pool := range s.pools {
			entries = append(entries, map[string]any{"pool_id": i + 1, "pool_name": pool, "size": 3})
		}
		return s.json(entries)
	case key == keyFS:
		return []byte("[]"), nil
	case key == keyRealms:
		return s.json(nameList("realms", s.realm))
	case key == keyZoneGroups:
		return s.json(nameList("zonegroups", s.zoneGroup))
	case key == keyZones:
		return s.json(nameList("zones", s.zone))
	case key == keyOldPeriod && s.realm == "objectstore", key == keyNewPeriod && s.realm == "bedrock-rgw":
		if s.periodCommitted {
			return []byte("current\n"), nil
		}
		return []byte("stale\n"), nil
	case strings.HasPrefix(key, "sh -c zone-pools "):
		if s.rewritten {
			return nil, nil
		}
		var lines []byte
		for _, pool := range rgwPoolNames("objectstore") {
			lines = append(lines, []byte(`"`+pool+`"`+"\n")...)
		}
		return lines, nil
	}
	s.ran = append(s.ran, key)
	switch {
	case strings.HasPrefix(key, "ceph osd pool rename "):
		fields := strings.Fields(key)
		from, to := fields[4], fields[5]
		if !s.has(from) || s.has(to) {
			return nil, fmt.Errorf("Error EEXIST: pool %q already exists or %q is missing", to, from)
		}
		s.pools[slices.Index(s.pools, from)] = to
	case strings.HasPrefix(key, "radosgw-admin realm rename "):
		s.realm = "bedrock-rgw"
	case strings.HasPrefix(key, "radosgw-admin zonegroup rename "):
		s.zoneGroup = "bedrock-rgw"
	case strings.HasPrefix(key, "radosgw-admin zone rename "):
		s.zone = "bedrock-rgw"
	case strings.HasPrefix(key, "sh -c zone-rewrite "):
		s.rewritten = true
	case key == keyCommit:
		if s.rewritten {
			for _, pool := range rgwPoolNames("bedrock-rgw") {
				if !s.has(pool) {
					s.pools = append(s.pools, pool)
				}
			}
		}
		s.periodCommitted = true
	default:
		return nil, fmt.Errorf("unexpected command %q", key)
	}
	return nil, nil
}

func TestRGWRenameEndsAdoptedWithoutTheCommitCreatingTargetPools(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools.Block = ""
	adopt.Pools.Filesystem = ""
	sim := newRGWSimulator()
	var got metav1.Condition
	for attempt := 0; attempt < 3 && got.Reason != platformv1.ReasonAdopted; attempt++ {
		got = adoptStep(context.Background(), sim.run, *adopt, 3)
		if got.Reason == platformv1.ReasonRenameFailed {
			t.Fatalf("condition %+v after %v", got, sim.ran)
		}
	}
	if got.Reason != platformv1.ReasonAdopted {
		t.Fatalf("condition %+v", got)
	}
	want := slices.Concat([]string{".mgr", ".rgw.root"}, rgwPoolNames("bedrock-rgw"))
	slices.Sort(want)
	pools := slices.Clone(sim.pools)
	slices.Sort(pools)
	if !slices.Equal(pools, want) {
		t.Fatalf("pools %v, want %v", pools, want)
	}
}

func TestAdoptStepResumesAfterTheLastRGWPoolRename(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools.Block = ""
	adopt.Pools.Filesystem = ""
	sim := newRGWSimulator()
	ctx := context.Background()
	interrupt := func(ctx context.Context, command []string) ([]byte, error) {
		if commandKey(command) == keyCommit {
			return nil, errors.New("connection lost before commit")
		}
		return sim.run(ctx, command)
	}
	if got := adoptStep(ctx, interrupt, *adopt, 3); got.Reason != platformv1.ReasonRenameFailed {
		t.Fatalf("first condition %+v", got)
	}
	if !sim.has("bedrock-rgw.rgw.otp") || sim.has("objectstore.rgw.otp") || sim.periodCommitted {
		t.Fatalf("pool and period state after interruption: %+v", sim)
	}
	mutations := len(sim.ran)
	if got := adoptStep(ctx, sim.run, *adopt, 3); got.Reason != platformv1.ReasonRenaming {
		t.Fatalf("resume condition %+v", got)
	}
	if !slices.Equal(sim.ran[mutations:], []string{keyCommit}) {
		t.Fatalf("resume ran %v", sim.ran[mutations:])
	}
	for range 2 {
		if got := adoptStep(ctx, sim.run, *adopt, 3); got.Reason != platformv1.ReasonAdopted || got.Status != metav1.ConditionTrue {
			t.Fatalf("committed condition %+v", got)
		}
	}
	if len(sim.ran) != mutations+1 {
		t.Fatalf("commands after commit %v", sim.ran[mutations+1:])
	}
}

func TestAdoptStepRejectsAnAmbiguousRGWTopologyBeforeMutations(t *testing.T) {
	for name, override := range map[string]map[string]any{
		"unexpected period map":  {keyOldPeriod: "invalid"},
		"conflicting realm":      {keyRealms: nameList("realms", "objectstore", "bedrock-rgw")},
		"conflicting zone group": {keyZoneGroups: nameList("zonegroups", "objectstore", "bedrock-rgw")},
		"conflicting zone":       {keyZones: nameList("zones", "objectstore", "bedrock-rgw")},
	} {
		t.Run(name, func(t *testing.T) {
			fake := cephFixture(t, override)
			got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
			if got.Reason != platformv1.ReasonRenameFailed || !strings.Contains(got.Message, "RGW topology is ambiguous") || len(fake.mutations) != 0 {
				t.Fatalf("condition %+v, mutations %v", got, fake.mutations)
			}
		})
	}
}

func TestRenamePlanKeepsTheNamesThatAreAlreadyBedrockNames(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools = platformv1.AdoptPools{Block: "bedrock-block", Filesystem: "bedrock-fs", ObjectStore: "bedrock-rgw"}
	fake := cephFixture(t, allDone(t)...)
	state, err := readCephState(context.Background(), fake.run, *adopt)
	if err != nil {
		t.Fatal(err)
	}
	if plan := renamePlan(state, *adopt); len(plan) != 0 {
		t.Fatalf("plan %v", planNames(plan))
	}
}

func TestRenamePlanSkipsTheNamesThatAreEmpty(t *testing.T) {
	cases := []struct {
		name  string
		empty func(*platformv1.AdoptPools)
		want  []string
	}{
		{"block", func(pools *platformv1.AdoptPools) { pools.Block = "" }, slices.Concat(cephFSRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit)},
		{"filesystem", func(pools *platformv1.AdoptPools) { pools.Filesystem = "" }, slices.Concat(blockRename, rgwIdentityRename, rgwZoneSet, rgwPoolRenames, rgwPeriodCommit)},
		{"object store", func(pools *platformv1.AdoptPools) { pools.ObjectStore = "" }, slices.Concat(blockRename, cephFSRename)},
		{"all", func(pools *platformv1.AdoptPools) { *pools = platformv1.AdoptPools{} }, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adopt := adoptSpec()
			tc.empty(&adopt.Pools)
			state, err := readCephState(context.Background(), cephFixture(t).run, *adopt)
			if err != nil {
				t.Fatal(err)
			}
			got := planNames(renamePlan(state, *adopt))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("plan\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestReadCephStateReadsTheInventoryOnlyAfterTheMonitorsAndOSDsAnswer(t *testing.T) {
	cases := map[string]map[string]any{
		"a monitor is out of quorum": {keyQuorum: map[string]any{"quorum_names": []string{"a", "b"}}},
		"an OSD is down":             {keyOSDs: map[string]any{"num_up_osds": 3}},
	}
	for name, override := range cases {
		t.Run(name, func(t *testing.T) {
			fake := cephFixture(t, override)
			state, err := readCephState(context.Background(), fake.run, *adoptSpec())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(fake.reads, []string{keyQuorum, keyOSDs}) || len(state.Pools) != 0 {
				t.Fatalf("reads %v, pools %v", fake.reads, state.Pools)
			}
		})
	}
}

func TestReadCephStateSkipsTheObjectStoreForAnEmptyName(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools.ObjectStore = ""
	fake := cephFixture(t)
	state, err := readCephState(context.Background(), fake.run, *adopt)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range slices.Concat(fake.reads, fake.mutations) {
		if strings.HasPrefix(key, "radosgw-admin") || strings.HasPrefix(key, "sh ") {
			t.Fatalf("an empty object store name must not run %q", key)
		}
	}
	if len(state.Realms)+len(state.ZoneGroups)+len(state.Zones)+len(state.ZoneStalePools) != 0 || len(state.Pools) == 0 {
		t.Fatalf("state %+v", state)
	}
}

func TestReadCephStateFailsLoudWithoutTheFlagsOfTheFilesystem(t *testing.T) {
	fake := cephFixture(t, map[string]any{keyOldFS: map[string]any{"mdsmap": map[string]any{"flags_state": map[string]any{"allow_snaps": true}}}})
	if _, err := readCephState(context.Background(), fake.run, *adoptSpec()); err == nil {
		t.Fatal("a filesystem without the joinable flag must fail the read")
	}
}

func executedPlan(plan []renameCommand) []string {
	keys := make([]string, 0, len(plan))
	for _, command := range plan {
		keys = append(keys, commandKey(command.Args))
	}
	return keys
}

func TestAdoptStepGates(t *testing.T) {
	cases := []struct {
		name      string
		overrides []map[string]any
		replicas  int
		reason    string
		message   string
		reads     int
	}{
		{"monitor out of quorum", []map[string]any{{keyQuorum: map[string]any{"quorum_names": []string{"a", "c"}}}}, 3, platformv1.ReasonWaitingForQuorum, "monitors not in quorum: b", 2},
		{"OSD down", []map[string]any{{keyOSDs: map[string]any{"num_up_osds": 3}}}, 3, platformv1.ReasonWaitingForOSDs, "3 of 4 OSDs are up", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := cephFixture(t, tc.overrides...)
			got := adoptStep(context.Background(), fake.run, *adoptSpec(), tc.replicas)
			if got.Type != platformv1.ConditionStorageAdopted || got.Status != metav1.ConditionFalse || got.Reason != tc.reason || got.Message != tc.message {
				t.Fatalf("condition %+v", got)
			}
			if len(fake.reads) != tc.reads || len(fake.mutations) != 0 {
				t.Fatalf("reads %v, mutations %v", fake.reads, fake.mutations)
			}
		})
	}
}

func TestAdoptStepRefusesPoolsLargerThanTheReplicas(t *testing.T) {
	states := map[string][]map[string]any{"fresh": nil, "renamed": allDone(t)}
	for name, overrides := range states {
		t.Run(name, func(t *testing.T) {
			fake := cephFixture(t, overrides...)
			got := adoptStep(context.Background(), fake.run, *adoptSpec(), 1)
			if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonPoolSizeTooSmall {
				t.Fatalf("condition %+v", got)
			}
			if len(fake.mutations) != 0 {
				t.Fatalf("a failed size gate ran %v", fake.mutations)
			}
			if strings.Contains(got.Message, ".mgr") || !strings.Contains(got.Message, "storage.replicas is 1") {
				t.Fatalf("message %q", got.Message)
			}
		})
	}
}

func TestAdoptStepNamesEveryAdoptedPoolThatIsTooLarge(t *testing.T) {
	fake := cephFixture(t)
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 2)
	for _, pool := range []string{"storage-block (3)", "filesystem-data-metadata (3)", "filesystem-data-data0 (3)", ".rgw.root (3)", "objectstore.rgw.buckets.data (3)"} {
		if !strings.Contains(got.Message, pool) {
			t.Fatalf("message %q lacks %s", got.Message, pool)
		}
	}
}

func TestAdoptStepAcceptsPoolsThatFitTheReplicas(t *testing.T) {
	fake := cephFixture(t, map[string]any{keyPools: poolEntries(1, ".mgr", "storage-block", "filesystem-data-metadata", "filesystem-data-data0", ".rgw.root")})
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 1)
	if got.Reason == platformv1.ReasonPoolSizeTooSmall {
		t.Fatalf("condition %+v", got)
	}
}

func TestAdoptStepRunsThePlanInOrder(t *testing.T) {
	fake := cephFixture(t)
	state, err := readCephState(context.Background(), cephFixture(t).run, *adoptSpec())
	if err != nil {
		t.Fatal(err)
	}
	plan := renamePlan(state, *adoptSpec())
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
	if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonRenaming {
		t.Fatalf("condition %+v", got)
	}
	if !slices.Equal(fake.mutations, executedPlan(plan)) || len(plan) != 20 {
		t.Fatalf("ran %d commands:\n%s", len(fake.mutations), strings.Join(fake.mutations, "\n"))
	}
}

func TestAdoptStepStopsAtTheFirstFailureWithoutKeyLines(t *testing.T) {
	fake := cephFixture(t)
	failing := "ceph fs rename filesystem-data bedrock-fs --yes-i-really-mean-it"
	fake.failures[failing] = errors.New("command terminated with exit code 1: Error EPERM: CephFS is not offline\nauthenticated with key AQBfake==\nMON KEYRING line")
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
	if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonRenameFailed {
		t.Fatalf("condition %+v", got)
	}
	want := failing + ": command terminated with exit code 1: Error EPERM: CephFS is not offline"
	if got.Message != want {
		t.Fatalf("message %q, want %q", got.Message, want)
	}
	wantRan := []string{
		"ceph osd pool rename storage-block bedrock-block",
		"ceph fs fail filesystem-data",
		"ceph fs set filesystem-data refuse_client_session true",
		failing,
	}
	if !slices.Equal(fake.mutations, wantRan) {
		t.Fatalf("ran %v", fake.mutations)
	}
}

func TestAdoptStepRunsTheSameCommandsAgainAfterAFailure(t *testing.T) {
	failing := "ceph fs rename filesystem-data bedrock-fs --yes-i-really-mean-it"
	attempt := func() []string {
		fake := cephFixture(t)
		fake.failures[failing] = errors.New("busy")
		got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
		if got.Reason != platformv1.ReasonRenameFailed {
			t.Fatalf("condition %+v", got)
		}
		return fake.mutations
	}
	first, second := attempt(), attempt()
	if len(first) == 0 || !slices.Equal(first, second) {
		t.Fatalf("first attempt %v, second attempt %v", first, second)
	}
}

func TestAdoptStepReportsAnUnreadableState(t *testing.T) {
	fake := cephFixture(t)
	fake.failures[keyPools] = errors.New("RADOS timed out")
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
	if got.Reason != platformv1.ReasonWaitingForQuorum || got.Message != "cannot read the Ceph state: RADOS timed out" {
		t.Fatalf("condition %+v", got)
	}
}

func TestAdoptStepSetsAdoptedWhenNothingIsLeftToRename(t *testing.T) {
	fake := cephFixture(t, allDone(t)...)
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
	if got.Status != metav1.ConditionTrue || got.Reason != platformv1.ReasonAdopted {
		t.Fatalf("condition %+v", got)
	}
	if len(fake.mutations) != 0 {
		t.Fatalf("ran %v", fake.mutations)
	}
}

func TestAdoptStepRefusesNamesThatAreNotCephNames(t *testing.T) {
	for _, bad := range []string{"has space", "semi;colon", "$(id)", "slash/name", "-leading"} {
		t.Run(bad, func(t *testing.T) {
			adopt := adoptSpec()
			adopt.Pools.ObjectStore = bad
			fake := cephFixture(t)
			got := adoptStep(context.Background(), fake.run, *adopt, 3)
			if got.Reason != platformv1.ReasonRenameFailed || got.Message != "storage.adopt.pools.objectStore is not a valid Ceph name" {
				t.Fatalf("condition %+v", got)
			}
			if len(fake.reads) != 0 || len(fake.mutations) != 0 {
				t.Fatalf("reads %v, mutations %v", fake.reads, fake.mutations)
			}
		})
	}
}

func TestAdoptStepStopsOnAnAdoptedNameThatDoesNotExist(t *testing.T) {
	noObjectStorePools := poolEntries(3, ".mgr", "storage-block", "filesystem-data-metadata", "filesystem-data-data0", ".rgw.root")
	cases := []struct {
		name      string
		mutate    func(*platformv1.AdoptSpec)
		overrides []map[string]any
		want      string
	}{
		{"block pool typo", func(a *platformv1.AdoptSpec) { a.Pools.Block = "storage-bloc" }, nil, "adopted block pool storage-bloc not found"},
		{"filesystem typo", func(a *platformv1.AdoptSpec) { a.Pools.Filesystem = "filesystem-dat" }, nil, "adopted filesystem filesystem-dat not found"},
		{"object store typo", func(a *platformv1.AdoptSpec) { a.Pools.ObjectStore = "objectstor" }, nil, "adopted realm objectstor not found"},
		{"realm", nil, []map[string]any{{keyRealms: nameList("realms")}}, "adopted realm objectstore not found"},
		{"zonegroup", nil, []map[string]any{{keyZoneGroups: nameList("zonegroups")}}, "adopted zonegroup objectstore not found"},
		{"zone", nil, []map[string]any{{keyZones: nameList("zones")}}, "adopted zone objectstore not found"},
		{"object store pools", nil, []map[string]any{{keyPools: noObjectStorePools}}, "adopted object store pools objectstore.rgw.* not found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adopt := adoptSpec()
			if tc.mutate != nil {
				tc.mutate(adopt)
			}
			fake := cephFixture(t, tc.overrides...)
			got := adoptStep(context.Background(), fake.run, *adopt, 3)
			if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonRenameFailed || got.Message != tc.want {
				t.Fatalf("condition %+v, want message %q", got, tc.want)
			}
			if len(fake.mutations) != 0 {
				t.Fatalf("ran %v", fake.mutations)
			}
		})
	}
}

func withPools(base []map[string]any, extra ...string) []map[string]any {
	pools := slices.Clone(base)
	for i, name := range extra {
		pools = append(pools, map[string]any{"pool_id": 100 + i, "pool_name": name, "size": 3})
	}
	return pools
}

func TestAdoptStepRefusesARenameTargetThatExists(t *testing.T) {
	fresh := clusterPools("storage-block", "filesystem-data-metadata", "filesystem-data-data0", "objectstore")
	cases := []struct {
		name      string
		overrides []map[string]any
		want      string
	}{
		{"CephFS metadata pool", []map[string]any{{keyPools: withPools(fresh, "bedrock-fs-metadata")}}, "adopted pool bedrock-fs-metadata target exists"},
		{"CephFS data pool", []map[string]any{{keyPools: withPools(fresh, "bedrock-fs-data0")}}, "adopted pool bedrock-fs-data0 target exists"},
		{"block pool", []map[string]any{{keyPools: withPools(fresh, "bedrock-block")}}, "adopted pool bedrock-block target exists"},
		{"object store pool", []map[string]any{{keyPools: withPools(fresh, "bedrock-rgw.rgw.meta")}}, "adopted pool bedrock-rgw.rgw.meta target exists"},
		{
			"filesystem",
			[]map[string]any{{
				keyFS: []map[string]any{
					{"name": "filesystem-data", "metadata_pool": "filesystem-data-metadata", "data_pools": []string{"filesystem-data-data0"}},
					{"name": "bedrock-fs", "metadata_pool": "other-metadata", "data_pools": []string{"other-data"}},
				},
				keyNewFS: filesystemFlags(true, false),
			}},
			"adopted filesystem bedrock-fs target exists",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := cephFixture(t, tc.overrides...)
			got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
			if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonRenameFailed || got.Message != tc.want {
				t.Fatalf("condition %+v, want message %q", got, tc.want)
			}
			if len(fake.mutations) != 0 {
				t.Fatalf("a target that exists must stop the step before any command, ran %v", fake.mutations)
			}
		})
	}
}

func TestAdoptStepAcceptsATargetThatIsTheObjectAlreadyRenamed(t *testing.T) {
	halfDone := map[string]any{
		keyPools: clusterPools("bedrock-block", "bedrock-fs-metadata", "filesystem-data-data0", "objectstore"),
		keyFS:    filesystemEntry("bedrock-fs", "bedrock-fs-metadata", "filesystem-data-data0"),
		keyOldFS: nil,
		keyNewFS: filesystemFlags(false, true),
	}
	fake := cephFixture(t, halfDone)
	got := adoptStep(context.Background(), fake.run, *adoptSpec(), 3)
	if got.Reason != platformv1.ReasonRenaming || !slices.Contains(fake.mutations, "ceph osd pool rename filesystem-data-data0 bedrock-fs-data0") {
		t.Fatalf("condition %+v, ran %v", got, fake.mutations)
	}
}

func TestAdoptStepSkipsTheNamesThatAreEmpty(t *testing.T) {
	adopt := adoptSpec()
	adopt.Pools = platformv1.AdoptPools{}
	fake := cephFixture(t)
	got := adoptStep(context.Background(), fake.run, *adopt, 3)
	if got.Status != metav1.ConditionTrue || got.Reason != platformv1.ReasonAdopted || len(fake.mutations) != 0 {
		t.Fatalf("condition %+v, ran %v", got, fake.mutations)
	}
	adopt = adoptSpec()
	adopt.Pools.Block = ""
	fake = cephFixture(t)
	got = adoptStep(context.Background(), fake.run, *adopt, 3)
	if got.Reason != platformv1.ReasonRenaming || slices.Contains(fake.mutations, "ceph osd pool rename storage-block bedrock-block") {
		t.Fatalf("condition %+v, ran %v", got, fake.mutations)
	}
}

func TestSafeMessage(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"plain", "pool does not exist", "pool does not exist"},
		{"drops key lines of any case", "first\nkeyring: AQB\nSecond KEY here\nthird", "first; third"},
		{"keeps the last lines", "one\ntwo\nthree\nfour\nfive", "three; four; five"},
		{"drops blank lines", "one\n\n  \ntwo\n", "one; two"},
		{"only key lines", "key\nsecret_key: x", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := safeMessage(tc.in); got != tc.want {
				t.Fatalf("%q, want %q", got, tc.want)
			}
		})
	}
}

func writeZoneStub(t *testing.T, getScript string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	zoneGet := filepath.Join(dir, "zone-get.json")
	zoneSet := filepath.Join(dir, "zone-set.json")
	stub := `#!/bin/sh
case "$1 $2" in
"zone get") ` + getScript + ` ;;
"zone set") tee "$ZONE_SET" ;;
"period get")
  test "$#" -eq 4 && test "$3" = "--rgw-realm=${PERIOD_REALM:-objectstore}" || exit 9
  if [ "${PERIOD_GET_EXIT:-0}" != 0 ]; then
    echo PERIODPRIVATEERROR >&2
    exit "$PERIOD_GET_EXIT"
  fi
  if [ -n "$PERIOD_GET" ]; then
    cat "$PERIOD_GET"
  else
    printf '%s\n' '{"period_map":{"zonegroups":[{"name":"objectstore","zones":[{"name":"objectstore"}],"secret":"PERIODSECRET"}]}}'
  fi
  ;;
"period update") echo PERIODSTDOUT; echo PERIODSTDERR >&2; exit "${PERIOD_EXIT:-0}" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "radosgw-admin"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, zoneGet, zoneSet
}

func shellCommand(command renameCommand, dir, zoneGet, zoneSet string) *exec.Cmd {
	return shellArgs(command.Args, dir, zoneGet, zoneSet)
}

func shellArgs(args []string, dir, zoneGet, zoneSet string) *exec.Cmd {
	run := exec.Command(args[0], args[1:]...)
	run.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "ZONE_GET="+zoneGet, "ZONE_SET="+zoneSet)
	return run
}

func zoneWithLookalikes(t *testing.T, old string) (string, []string) {
	t.Helper()
	zone := strings.ReplaceAll(zoneDocument(t), "objectstore.rgw.", old+".rgw.")
	lookalikes := []string{"x" + old + ".rgw.meta", old + "2.rgw.meta"}
	if strings.Contains(old, ".") {
		lookalikes = append(lookalikes, strings.ReplaceAll(old, ".", "X")+".rgw.meta")
	}
	extra, err := json.Marshal(lookalikes)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(zone, `"name": "objectstore"`, `"name": "objectstore", "other_pools": `+string(extra), 1), lookalikes
}

func TestSafeMessageHasAtMost512Characters(t *testing.T) {
	cases := map[string]string{
		"one long line":    strings.Repeat("a", 100000),
		"three long lines": strings.Repeat("b", 400) + "\n" + strings.Repeat("c", 400) + "\n" + strings.Repeat("d", 400),
		"wide characters":  strings.Repeat("\u00e9", 600),
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			got := safeMessage(in)
			if count := utf8.RuneCountInString(got); count != 512 || !utf8.ValidString(got) {
				t.Fatalf("%d characters, valid %v", count, utf8.ValidString(got))
			}
		})
	}
	short := strings.Repeat("e", 512)
	if got := safeMessage(short); got != short {
		t.Fatalf("a message of 512 characters must stay whole, got %d", len(got))
	}
}

func TestZonePoolRewriteRewritesOnlyThePoolNames(t *testing.T) {
	cases := map[string]string{"objectstore": "objectstore", "dotted store": "my.store"}
	for name, old := range cases {
		t.Run(name, func(t *testing.T) {
			input, lookalikes := zoneWithLookalikes(t, old)
			dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
			if err := os.WriteFile(zoneGet, []byte(input), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			run := shellCommand(zonePoolRewrite(old), dir, zoneGet, zoneSet)
			run.Stdout, run.Stderr = &stdout, &stderr
			if err := run.Run(); err != nil {
				t.Fatalf("%v: %s", err, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Fatalf("the rewrite printed %q, the operator must receive nothing", stdout.String())
			}
			data, err := os.ReadFile(zoneSet)
			if err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(input, `"`+old+".rgw.", `"bedrock-rgw.rgw.`)
			if strings.TrimSpace(string(data)) != strings.TrimSpace(want) {
				t.Fatalf("zone\n%s\nwant\n%s", data, want)
			}
			if !strings.Contains(string(data), "ZONESECRET") || strings.Contains(string(data), `"`+old+".rgw.") {
				t.Fatalf("zone %s", data)
			}
			for _, lookalike := range lookalikes {
				if !strings.Contains(string(data), `"`+lookalike+`"`) {
					t.Fatalf("lookalike %s changed in %s", lookalike, data)
				}
			}
		})
	}
}

func TestZonePoolRewriteStopsWhenTheZoneCannotBeRead(t *testing.T) {
	dir, zoneGet, zoneSet := writeZoneStub(t, "exit 2")
	run := shellCommand(zonePoolRewrite("objectstore"), dir, zoneGet, zoneSet)
	if err := run.Run(); err == nil {
		t.Fatal("an unreadable zone must fail the command")
	}
	if _, err := os.Stat(zoneSet); err == nil {
		t.Fatal("zone set must not run after a failed zone get")
	}
}

func TestZoneStalePoolsCommandPrintsOnlyThePoolNames(t *testing.T) {
	cases := map[string]string{"objectstore": "objectstore", "dotted store": "my.store"}
	for name, old := range cases {
		t.Run(name, func(t *testing.T) {
			input, _ := zoneWithLookalikes(t, old)
			dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
			if err := os.WriteFile(zoneGet, []byte(input), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			run := shellArgs(zoneStalePoolsCommand(old, "bedrock-rgw"), dir, zoneGet, zoneSet)
			run.Stdout = &stdout
			if err := run.Run(); err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, ref := range regexp.MustCompile(`"`+regexp.QuoteMeta(old)+`\.rgw\.[^"]*"`).FindAllString(input, -1) {
				want = append(want, strings.Trim(ref, `"`))
			}
			got := quotedNames(stdout.Bytes())
			if len(want) == 0 || !slices.Equal(got, want) {
				t.Fatalf("names %v, want %v", got, want)
			}
			for _, secret := range []string{"ZONESECRET", "ZONEACCESS", "system_key", "secret_key"} {
				if strings.Contains(stdout.String(), secret) {
					t.Fatalf("the output holds %s: %s", secret, stdout.String())
				}
			}
		})
	}
}

func TestZoneStalePoolsCommandPrintsNothingWhenNoPoolIsStale(t *testing.T) {
	dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
	renamed := strings.ReplaceAll(zoneDocument(t), "objectstore.rgw.", "bedrock-rgw.rgw.")
	if err := os.WriteFile(zoneGet, []byte(renamed), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	run := shellArgs(zoneStalePoolsCommand("objectstore", "bedrock-rgw"), dir, zoneGet, zoneSet)
	run.Stdout = &stdout
	if err := run.Run(); err != nil || stdout.Len() != 0 {
		t.Fatalf("error %v, output %q", err, stdout.String())
	}
}

func TestZoneStalePoolsCommandFailsWhenTheZoneCannotBeRead(t *testing.T) {
	dir, zoneGet, zoneSet := writeZoneStub(t, "exit 2")
	run := shellArgs(zoneStalePoolsCommand("objectstore", "bedrock-rgw"), dir, zoneGet, zoneSet)
	if err := run.Run(); err == nil {
		t.Fatal("an unreadable zone must fail the command")
	}
}

func withRealShell(t *testing.T, fake *fakeCeph) (runFunc, *[][]byte, string, string) {
	t.Helper()
	dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
	if err := os.WriteFile(zoneGet, []byte(zoneDocument(t)), 0o600); err != nil {
		t.Fatal(err)
	}
	received := &[][]byte{}
	run := func(ctx context.Context, command []string) ([]byte, error) {
		var out []byte
		var err error
		if command[0] == "sh" {
			out, err = shellArgs(command, dir, zoneGet, zoneSet).Output()
			if command[3] == "zone-pools" || command[3] == "period-status" {
				fake.reads = append(fake.reads, commandKey(command))
			} else {
				fake.mutations = append(fake.mutations, commandKey(command))
			}
		} else {
			out, err = fake.run(ctx, command)
		}
		*received = append(*received, out)
		return out, err
	}
	return run, received, zoneSet, dir
}

func TestAdoptStepFailsWhenThePoolsOfTheZoneCannotBeRead(t *testing.T) {
	cases := []struct{ name, tool, script string }{
		{"grep fails", "grep", "#!/bin/sh\nexit 2\n"},
		{"grep is missing", "grep", "#!/bin/sh\nexit 127\n"},
		{"zone get fails", "radosgw-admin", "#!/bin/sh\nexit 2\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := cephFixture(t)
			run, _, _, dir := withRealShell(t, fake)
			if err := os.WriteFile(filepath.Join(dir, tc.tool), []byte(tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			got := adoptStep(context.Background(), run, *adoptSpec(), 3)
			if got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonRenameFailed || !strings.HasPrefix(got.Message, "cannot read the pools of the zone: ") {
				t.Fatalf("condition %+v", got)
			}
			if len(fake.mutations) != 0 {
				t.Fatalf("ran %v", fake.mutations)
			}
		})
	}
}

func TestPeriodCommitPrintsNothingAndKeepsTheError(t *testing.T) {
	adopt := adoptSpec()
	state, err := readCephState(context.Background(), cephFixture(t).run, *adopt)
	if err != nil {
		t.Fatal(err)
	}
	var commit renameCommand
	for _, command := range renamePlan(state, *adopt) {
		if command.Name == "radosgw-admin period update --commit --rgw-realm=bedrock-rgw" {
			commit = command
		}
	}
	if commit.Name == "" {
		t.Fatal("the plan has no period commit")
	}
	for _, exit := range []string{"0", "3"} {
		t.Run("exit "+exit, func(t *testing.T) {
			dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
			t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
			run := shellArgs(commit.Args, dir, zoneGet, zoneSet)
			run.Env = append(run.Env, "PERIOD_EXIT="+exit)
			var stdout, stderr bytes.Buffer
			run.Stdout, run.Stderr = &stdout, &stderr
			err := run.Run()
			if stdout.Len() != 0 {
				t.Fatalf("the period commit printed %q, the operator must receive nothing", stdout.String())
			}
			if (exit == "0") != (err == nil) || !strings.Contains(stderr.String(), "PERIODSTDERR") {
				t.Fatalf("exit %s: error %v, stderr %q", exit, err, stderr.String())
			}
		})
	}
}

func TestPeriodReadProjectsTheCommittedTopologyWithoutCredentials(t *testing.T) {
	period := func(groups string) string {
		return `{"period_map":{"zonegroups":[` + groups + `]},"secret":"PERIODSECRET"}`
	}
	const ready = `{"name":"bedrock-rgw","zones":[{"name":"bedrock-rgw"}]}`
	const legacy = `{"name":"objectstore","zones":[{"name":"objectstore"}]}`
	cases := []struct {
		name, realm, manifest string
		status                string
	}{
		{"fresh legacy", "objectstore", period(legacy), "stale"},
		{"renamed before commit", "bedrock-rgw", period(legacy), "stale"},
		{"renamed after commit", "bedrock-rgw", period(ready), "current"},
		{"mixed period", "bedrock-rgw", period(`{"name":"bedrock-rgw","zones":[{"name":"objectstore"}]}`), "stale"},
		{"two zone groups", "bedrock-rgw", period(ready + "," + legacy), "invalid"},
		{"two zones", "bedrock-rgw", period(`{"name":"bedrock-rgw","zones":[{"name":"bedrock-rgw"},{"name":"objectstore"}]}`), "invalid"},
		{"unrelated name", "bedrock-rgw", period(`{"name":"bedrock-rgw","zones":[{"name":"PERIODSECRET"}]}`), "invalid"},
		{"empty period", "bedrock-rgw", period(""), "invalid"},
		{"invalid JSON", "bedrock-rgw", "PERIODSECRET", "invalid"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
			fixture := filepath.Join(dir, "period-get.json")
			if err := os.WriteFile(fixture, []byte(tc.manifest), 0o600); err != nil {
				t.Fatal(err)
			}
			run := func(_ context.Context, args []string) ([]byte, error) {
				cmd := shellArgs(args, dir, zoneGet, zoneSet)
				cmd.Env = append(cmd.Env, "PERIOD_GET="+fixture, "PERIOD_REALM="+tc.realm)
				out, err := cmd.CombinedOutput()
				if string(out) != tc.status+"\n" {
					t.Fatalf("the command must project only %q, got %q", tc.status, out)
				}
				return out, err
			}
			stale, err := periodStale(context.Background(), run, tc.realm, "objectstore")
			if stale != (tc.status == "stale") || errors.Is(err, errObjectStoreNames) != (tc.status == "invalid") {
				t.Fatalf("stale %t, error %v", stale, err)
			}
		})
	}
}

func TestPeriodReadFailureDoesNotPrintTheAdminError(t *testing.T) {
	dir, zoneGet, zoneSet := writeZoneStub(t, `cat "$ZONE_GET"`)
	run := func(_ context.Context, args []string) ([]byte, error) {
		cmd := shellArgs(args, dir, zoneGet, zoneSet)
		cmd.Env = append(cmd.Env, "PERIOD_GET_EXIT=5")
		out, err := cmd.CombinedOutput()
		if len(out) != 0 || err == nil {
			t.Fatalf("the admin read must fail silently, got %q and %v", out, err)
		}
		return out, err
	}
	stale, err := periodStale(context.Background(), run, "objectstore", "objectstore")
	if stale || err == nil || err.Error() != "cannot read the committed RGW period for realm objectstore" {
		t.Fatalf("stale %t, error %v", stale, err)
	}
}

func TestTheZoneSystemKeyNeverReachesTheOperator(t *testing.T) {
	fake := cephFixture(t)
	run, received, zoneSet, _ := withRealShell(t, fake)
	state, err := readCephState(context.Background(), run, *adoptSpec())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(state.ZoneStalePools, zonePoolRefs(t, "objectstore")) {
		t.Fatalf("stale pools %v", state.ZoneStalePools)
	}
	got := adoptStep(context.Background(), run, *adoptSpec(), 3)
	if got.Reason != platformv1.ReasonRenaming {
		t.Fatalf("condition %+v", got)
	}
	for _, out := range *received {
		for _, secret := range []string{"ZONESECRET", "ZONEACCESS", "system_key", "secret_key", "PERIODSTDOUT", "PERIODSECRET"} {
			if bytes.Contains(out, []byte(secret)) {
				t.Fatalf("the operator received %s in %q", secret, out)
			}
		}
	}
	written, err := os.ReadFile(zoneSet)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(written), `"bedrock-rgw.rgw.meta:root"`) || !strings.Contains(string(written), "ZONESECRET") {
		t.Fatalf("the rewrite did not run in the shell: %s", written)
	}
}

func operatorPod(phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "rook-ceph-operator-0", Namespace: storageNamespace, Labels: map[string]string{"app": "rook-ceph-operator"}},
		Status:     corev1.PodStatus{Phase: phase},
	}
}

func TestOperatorRunReportsTheExitMessageWithoutTheCommandLine(t *testing.T) {
	podError := fmt.Errorf("exec ceph fs rename a b in rook-ceph/pod: %w", fmt.Errorf("%w: %s", errors.New("command terminated with exit code 1"), "Error EPERM"))
	var calls []recordedExec
	_, err := operatorRun(fakeExec("", podError, &calls), "rook-ceph-operator-0")(context.Background(), []string{"ceph", "fs"})
	if err == nil || err.Error() != "command terminated with exit code 1: Error EPERM" {
		t.Fatalf("error %v", err)
	}
	if len(calls) != 1 || calls[0].namespace != "rook-ceph" || calls[0].pod != "rook-ceph-operator-0" || calls[0].container != "rook-ceph-operator" || !slices.Equal(calls[0].command, []string{"ceph", "fs"}) {
		t.Fatalf("calls %+v", calls)
	}
	out, err := operatorRun(fakeExec("answer", nil, &calls), "pod")(context.Background(), []string{"ceph"})
	if err != nil || string(out) != "answer" {
		t.Fatalf("out %q, error %v", out, err)
	}
}

func TestAdvanceAdoptionRunsOnlyInTheStepPhases(t *testing.T) {
	phases := map[string]bool{
		"":                                  false,
		platformv1.ReasonWaitingForIdentity: false,
		platformv1.ReasonWaitingForHosts:    false,
		platformv1.ReasonWaitingForQuorum:   true,
		platformv1.ReasonWaitingForOSDs:     true,
		platformv1.ReasonRenaming:           true,
		platformv1.ReasonPoolSizeTooSmall:   true,
		platformv1.ReasonRenameFailed:       true,
		platformv1.ReasonAdopted:            false,
	}
	for phase, runs := range phases {
		t.Run("phase "+phase, func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(operatorPod(corev1.PodRunning)).Build()
			var calls []recordedExec
			got := advanceAdoption(context.Background(), c, fakeExec("", errors.New("no answer"), &calls), adoptInput(phase))
			if runs != (len(calls) > 0) || runs != (len(got) == 1) {
				t.Fatalf("calls %d, conditions %+v", len(calls), got)
			}
		})
	}
}

func TestAdvanceAdoptionRunsInTheRookOperatorPod(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(operatorPod(corev1.PodRunning)).Build()
	var calls []recordedExec
	got := advanceAdoption(context.Background(), c, fakeExec("", errors.New("no answer"), &calls), adoptInput(platformv1.ReasonWaitingForQuorum))
	if len(calls) == 0 || calls[0].namespace != "rook-ceph" || calls[0].pod != "rook-ceph-operator-0" || calls[0].container != "rook-ceph-operator" || calls[0].command[0] != "ceph" {
		t.Fatalf("calls %+v", calls)
	}
	if len(got) != 1 || got[0].Type != platformv1.ConditionStorageAdopted || got[0].Reason != platformv1.ReasonWaitingForQuorum {
		t.Fatalf("conditions %+v", got)
	}
}

func TestAdvanceAdoptionWaitsForTheRookOperatorPod(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(operatorPod(corev1.PodPending)).Build()
	var calls []recordedExec
	got := advanceAdoption(context.Background(), c, fakeExec("", nil, &calls), adoptInput(platformv1.ReasonRenaming))
	if len(calls) != 0 || len(got) != 1 || got[0].Reason != platformv1.ReasonWaitingForQuorum || got[0].Message != "no running rook-ceph-operator pod in rook-ceph" {
		t.Fatalf("calls %d, conditions %+v", len(calls), got)
	}
}

func TestAdvanceAdoptionDoesNothingWithoutAnAdoptSpec(t *testing.T) {
	in := adoptInput(platformv1.ReasonWaitingForQuorum)
	in.Cluster.Spec.Storage.Adopt = nil
	var calls []recordedExec
	if got := advanceAdoption(context.Background(), fake.NewClientBuilder().Build(), fakeExec("", nil, &calls), in); got != nil || len(calls) != 0 {
		t.Fatalf("calls %d, conditions %+v", len(calls), got)
	}
}

func TestAddonReconcilerAdvancesOnlyAfterAnApply(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}}); err != nil {
		t.Fatal(err)
	}
	var advanced int
	step := metav1.Condition{Type: "Step", Status: metav1.ConditionFalse, Reason: "Stepped"}
	advance := func(context.Context, client.Client, execFunc, AddonInput) []metav1.Condition {
		advanced++
		return []metav1.Condition{step}
	}
	var calls []recordedExec
	cases := []struct {
		name   string
		render func(AddonInput) (Rendered, error)
		exec   execFunc
		want   int
	}{
		{"applied", probeConfigMap, fakeExec("", nil, &calls), 1},
		{"skipped", skipAlways, fakeExec("", nil, &calls), 0},
		{"missing CRD", renderUnknownKind, fakeExec("", nil, &calls), 0},
		{"no exec", probeConfigMap, nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			advanced = 0
			r := &AddonReconciler{Client: c, Exec: tc.exec}
			addon := Addon{Name: "step", Condition: "StepReady", Render: tc.render, Advance: advance}
			_, extra := r.reconcileAddon(ctx, addon, AddonInput{})
			if advanced != tc.want || (tc.want == 1) != slices.ContainsFunc(extra, func(c metav1.Condition) bool { return c.Type == "Step" }) {
				t.Fatalf("advanced %d times, extra %+v", advanced, extra)
			}
		})
	}
}

func withoutCephCluster(objects []*unstructured.Unstructured) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, obj := range objects {
		if obj.GetKind() != "CephCluster" {
			out = append(out, obj)
		}
	}
	return out
}
