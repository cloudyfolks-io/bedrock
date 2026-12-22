package operator

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

const staleFSID = "5a6b7c8d-1234-4321-8765-0f1e2d3c4b5a"

// withProbe sets the probe of one device of the host, as its agent reports
// it.
func withProbe(h platformv1.Host, probe platformv1.DeviceProbe) platformv1.Host {
	if h.Status.Storage == nil {
		h.Status.Storage = &platformv1.HostStorageStatus{}
	}
	devices := slices.DeleteFunc(slices.Clone(h.Status.Storage.Devices), func(p platformv1.DeviceProbe) bool { return p.Path == probe.Path })
	h.Status.Storage.Devices = append(devices, probe)
	return h
}

func withoutProbe(h platformv1.Host, path string) platformv1.Host {
	h.Status.Storage.Devices = slices.DeleteFunc(slices.Clone(h.Status.Storage.Devices), func(p platformv1.DeviceProbe) bool { return p.Path == path })
	return h
}

func cephNodes(t *testing.T, out Rendered) map[string][]string {
	t.Helper()
	cluster := findObject(out.Objects, "CephCluster", "rook-ceph")
	if cluster == nil {
		t.Fatalf("no CephCluster in %+v", out)
	}
	return cephDevices(cluster)
}

// A device added to a joined Host never went through the preflight of
// bedrock init. Rook skips a disk with an old signature without an OSD, or
// starts a stale OSD of this cluster from it: the operator leaves such a
// device out and says why, with the words of the preflight.
func TestRenderStorageLeavesOutADeviceWithAnOldSignature(t *testing.T) {
	joined := osdHost("b", "/dev/sdb", "/dev/sdc", "/dev/sdd", "/dev/sde", "/dev/sdf")
	joined = withProbe(joined, platformv1.DeviceProbe{Path: "/dev/sdc", Block: true, Signature: host.SignatureBlueStore, CephFSID: staleFSID})
	joined = withProbe(joined, platformv1.DeviceProbe{Path: "/dev/sdd", Block: true, Signature: host.SignatureLVM})
	joined = withProbe(joined, platformv1.DeviceProbe{Path: "/dev/sde", Block: true, BlueStoreCopyAt: "10 GiB"})
	joined = withoutProbe(joined, "/dev/sdf")
	out, err := RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb"), joined}, "3"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cephNodes(t, out); !slices.Equal(got["a"], []string{"/dev/sdb"}) || !slices.Equal(got["b"], []string{"/dev/sdb"}) {
		t.Fatalf("CephCluster nodes %v, want only the clean devices", got)
	}
	gate := out.Probes[0].Gate
	if got := gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(1)})); got.Ready || got.Reason != "OSDsNotUp" || !strings.Contains(got.Message, "1 of 2 OSDs up") {
		t.Fatalf("the OSDs of the clean devices are not up yet: %+v", got)
	}
	got := gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(2)}))
	for _, want := range []string{
		"b /dev/sdc: has a ceph_bluestore signature, wipe it first",
		"b /dev/sdd: has a LVM2_member signature, wipe it first",
		"b /dev/sde: has a copy of a BlueStore label at 10 GiB",
		"b /dev/sdf: the agent of the host has not probed it yet",
	} {
		if got.Ready || got.Reason != reasonDevicesNotAccepted || !strings.Contains(got.Message, want) {
			t.Fatalf("StorageReady %+v, want %s in the message", got, want)
		}
	}
}

// A fresh bedrock init: the CephCluster does not exist yet, and the agent
// reports the probe of the device of init before Rook ever sees it.
func TestRenderStorageWaitsForTheProbeOfTheAgent(t *testing.T) {
	first := osdHost("a", "/dev/sdb")
	first.Status.Storage = nil
	out, err := RenderStorage(storageInput([]platformv1.Host{first}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	if out.SkipReason != reasonDevicesNotAccepted || len(out.Objects) != 0 || !strings.Contains(out.SkipMessage, "a /dev/sdb: the agent of the host has not probed it yet") {
		t.Fatalf("rendered %+v, want a skip until the agent probed the device", out)
	}
	out, err = RenderStorage(storageInput([]platformv1.Host{osdHost("a", "/dev/sdb")}, "1"))
	if err != nil {
		t.Fatal(err)
	}
	if got := cephNodes(t, out); !slices.Equal(got["a"], []string{"/dev/sdb"}) {
		t.Fatalf("CephCluster nodes %v once the agent found the device clean", got)
	}
	if got := out.Probes[0].Gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(1)})); !got.Ready {
		t.Fatalf("StorageReady %+v", got)
	}
}

// Rook has the devices of the CephCluster already, and writes BlueStore on
// them: such a device stays, whatever the agent finds on it now. This also
// keeps every OSD of a cluster upgraded from a release whose agent does not
// probe the devices.
func TestRenderStorageKeepsTheDevicesOfTheCephCluster(t *testing.T) {
	osd := withProbe(osdHost("a", "/dev/sdb", "/dev/sdc"), platformv1.DeviceProbe{Path: "/dev/sdb", Block: true, Signature: host.SignatureBlueStore, CephFSID: staleFSID})
	osd = withoutProbe(osd, "/dev/sdc")
	upgraded := osdHost("b", "/dev/sdb")
	upgraded.Status.Storage = nil
	in := storageInput([]platformv1.Host{osd, upgraded}, "3")
	in.CephDevices = map[string][]string{"a": {"/dev/sdb", "/dev/sdc"}, "b": {"/dev/sdb"}}
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	if got := cephNodes(t, out); !slices.Equal(got["a"], []string{"/dev/sdb", "/dev/sdc"}) || !slices.Equal(got["b"], []string{"/dev/sdb"}) {
		t.Fatalf("CephCluster nodes %v, want every device that Rook has", got)
	}
	if got := out.Probes[0].Gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(3)})); !got.Ready {
		t.Fatalf("StorageReady %+v", got)
	}
}

// bedrock init takes a device with a Ceph label of storage.adopt.fsid: the
// OSDs of the adopted cluster are on it.
func TestRenderAdoptedTakesTheDevicesOfTheAdoptedCluster(t *testing.T) {
	in := adoptInput(platformv1.ReasonAdopted)
	in.Hosts[0] = withProbe(in.Hosts[0], platformv1.DeviceProbe{Path: "/dev/disk/by-id/wwn-0x4", Block: true, Signature: host.SignatureBlueStore, CephFSID: adoptFSID})
	in.Hosts[1] = withProbe(in.Hosts[1], platformv1.DeviceProbe{Path: "/dev/disk/by-id/wwn-0x1", Block: true, Signature: host.SignatureLVM, CephFSID: adoptFSID})
	in.Hosts[1] = withProbe(in.Hosts[1], platformv1.DeviceProbe{Path: "/dev/disk/by-id/wwn-0x2", Block: true, Signature: host.SignatureBlueStore, CephFSID: otherAdoptFSID})
	out, err := RenderStorage(in)
	if err != nil {
		t.Fatal(err)
	}
	nodes := cephNodes(t, out)
	if !slices.Equal(nodes["node-3"], []string{"/dev/disk/by-id/wwn-0x4"}) || !slices.Equal(nodes["node-1"], []string{"/dev/disk/by-id/wwn-0x1"}) {
		t.Fatalf("CephCluster nodes %v, want the devices of the adopted cluster", nodes)
	}
	got := out.Probes[0].Gate(cephClusterWith("Ready", "HEALTH_OK", map[string]any{"ceph version 20.2.4": int64(3)}))
	if got.Ready || !strings.Contains(got.Message, "node-1 /dev/disk/by-id/wwn-0x2: Ceph label fsid "+otherAdoptFSID+" does not match storage.adopt.fsid") {
		t.Fatalf("StorageReady %+v, want the device of another cluster left out", got)
	}
}

func TestStorageDevicesCondition(t *testing.T) {
	dirty := withProbe(osdHost("a", "/dev/sdb", "/dev/sdc"), platformv1.DeviceProbe{Path: "/dev/sdc", Block: true, Signature: host.SignatureLVM})
	failed := withProbe(osdHost("a", "/dev/sdb"), platformv1.DeviceProbe{Path: "/dev/sdb", Error: "blkid: timed out"})
	waiting := withoutProbe(osdHost("a", "/dev/sdb"), "/dev/sdb")
	worker := osdHost("w", "/dev/sdb")
	worker.Spec.Roles = []string{platformv1.RoleWorkload}
	cases := map[string]struct {
		host    platformv1.Host
		live    []string
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		"clean":        {osdHost("a", "/dev/sdb"), nil, metav1.ConditionTrue, platformv1.ReasonDevicesAccepted, ""},
		"dirty":        {dirty, nil, metav1.ConditionFalse, platformv1.ReasonDeviceNotClean, "left out of the CephCluster: /dev/sdc: has a LVM2_member signature, wipe it first"},
		"in the Ceph":  {dirty, []string{"/dev/sdc"}, metav1.ConditionTrue, platformv1.ReasonDevicesAccepted, ""},
		"probe failed": {failed, nil, metav1.ConditionFalse, platformv1.ReasonDeviceProbeFailed, "/dev/sdb: the agent of the host cannot probe it: blkid: timed out"},
		"not probed":   {waiting, nil, metav1.ConditionFalse, platformv1.ReasonDeviceNotProbed, "/dev/sdb: the agent of the host has not probed it yet"},
	}
	for name, tc := range cases {
		got := storageDevicesCondition(tc.host, tc.live, "")
		if got == nil || got.Type != platformv1.ConditionStorageDevicesAccepted || got.Status != tc.status || got.Reason != tc.reason || !strings.Contains(got.Message, tc.message) {
			t.Fatalf("%s: condition %+v", name, got)
		}
	}
	if got := storageDevicesCondition(worker, nil, ""); got != nil {
		t.Fatalf("a host without the ceph-osd role gives Rook nothing: %+v", got)
	}
}

// The Host of a joined node says which of its devices the operator leaves
// out of the CephCluster, and why.
func TestHostReconcileSaysWhichDevicesAreLeftOut(t *testing.T) {
	c, _ := startTestEnvWithCRDs(t, filepath.Join("testdata", "crds"))
	ctx := context.Background()
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: storageNamespace}}); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	live := object("ceph.rook.io/v1", "CephCluster", storageNamespace, storageNamespace, map[string]any{
		"storage": map[string]any{"nodes": []any{map[string]any{"name": "disk-node", "devices": []any{map[string]any{"name": "/dev/sdb"}}}}},
	})
	if err := c.Create(ctx, live); err != nil {
		t.Fatal(err)
	}
	if err := c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "disk-node", Labels: roles.Labels([]string{platformv1.RoleCephOSD})}}); err != nil {
		t.Fatal(err)
	}
	h := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "disk-node"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}, Storage: platformv1.HostStorageSpec{Devices: []string{"/dev/sdb", "/dev/sdc", "/dev/sdd"}}}}
	if err := c.Create(ctx, h); err != nil {
		t.Fatal(err)
	}
	h.Status.Storage = &platformv1.HostStorageStatus{Devices: []platformv1.DeviceProbe{
		{Path: "/dev/sdb", Block: true, Signature: host.SignatureBlueStore, ProbedAt: metav1.Now()},
		{Path: "/dev/sdc", Block: true, ProbedAt: metav1.Now()},
		{Path: "/dev/sdd", Block: true, Signature: host.SignatureLVM, ProbedAt: metav1.Now()},
	}}
	if err := c.Status().Update(ctx, h); err != nil {
		t.Fatal(err)
	}
	r := &HostReconciler{Client: c, APIReader: c}
	reconcileDisks := func() *metav1.Condition {
		t.Helper()
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "disk-node"}}); err != nil {
			t.Fatal(err)
		}
		var got platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "disk-node"}, &got); err != nil {
			t.Fatal(err)
		}
		return meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionStorageDevicesAccepted)
	}
	got := reconcileDisks()
	if got == nil || got.Status != metav1.ConditionFalse || got.Reason != platformv1.ReasonDeviceNotClean || got.Message != "left out of the CephCluster: /dev/sdd: has a LVM2_member signature, wipe it first" {
		t.Fatalf("condition %+v", got)
	}

	if err := c.Get(ctx, client.ObjectKey{Name: "disk-node"}, h); err != nil {
		t.Fatal(err)
	}
	h.Status.Storage.Devices[2] = platformv1.DeviceProbe{Path: "/dev/sdd", Block: true, ProbedAt: metav1.Now()}
	if err := c.Status().Update(ctx, h); err != nil {
		t.Fatal(err)
	}
	if got := reconcileDisks(); got == nil || got.Status != metav1.ConditionTrue || got.Reason != platformv1.ReasonDevicesAccepted {
		t.Fatalf("condition %+v after the wipe", got)
	}
}

func TestCephDevicesReadsTheNodesOfTheCephCluster(t *testing.T) {
	cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"storage": map[string]any{"nodes": []any{
		map[string]any{"name": "a", "devices": []any{map[string]any{"name": "/dev/sdb"}, map[string]any{"name": "sdc"}}},
		map[string]any{"name": "b"},
	}}}}}
	got := cephDevices(cluster)
	if len(got) != 1 || !slices.Equal(got["a"], []string{"/dev/sdb", "sdc"}) {
		t.Fatalf("devices %v", got)
	}
}
