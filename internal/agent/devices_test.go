package agent

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

type blockInfo struct{}

func (blockInfo) Name() string       { return "dev" }
func (blockInfo) Size() int64        { return 0 }
func (blockInfo) Mode() fs.FileMode  { return fs.ModeDevice }
func (blockInfo) ModTime() time.Time { return time.Time{} }
func (blockInfo) IsDir() bool        { return false }
func (blockInfo) Sys() any           { return nil }

const diskFSID = "9c1d2f6e-3b4a-4c5d-8e7f-0a1b2c3d4e5f"

// diskExec answers the probe of bedrock init for 150 GiB disks: blkid
// finds the signature of each disk in signatures, the others have none;
// copies holds disks with a copy of a BlueStore label at 1 GiB.
func diskExec(signatures map[string]string, copies ...string) *host.FakeExec {
	e := &host.FakeExec{Responses: map[string]string{}, Errors: map[string]error{}, ResponsePrefixes: map[string]string{}}
	for _, disk := range []string{"sdb", "sdc", "sdd", "sde", "sdf", "sdg"} {
		path := "/dev/" + disk
		blkid := "blkid -p -o value -s TYPE " + path
		if signature, found := signatures[path]; found {
			e.Responses[blkid] = signature + "\n"
		} else {
			e.Errors[blkid] = &host.ExitError{Code: 2}
		}
		e.Responses["blockdev --getsize64 "+path] = "161061273600\n"
		for _, skip := range []string{"262144", "2621440", "26214400"} {
			e.ResponsePrefixes["dd if="+path+" bs=4096 skip="+skip+" "] = ""
		}
		if slices.Contains(copies, path) {
			e.ResponsePrefixes["dd if="+path+" bs=4096 skip=262144 "] = "bluestore block device\n" + diskFSID + "\n"
		}
	}
	e.Responses["pvs --readonly --reportformat json -o vg_name /dev/sdd"] = `{"report":[{"pv":[{"vg_name":"ceph-9c1d"}]}],"log":[]}`
	e.Responses["lvs --readonly --reportformat json -o lv_tags ceph-9c1d"] = `{"report":[{"lv":[{"lv_tags":"ceph.cluster_fsid=` + diskFSID + `,ceph.osd_id=3,ceph.type=block"}]}],"log":[]}`
	e.Responses["head -c 4096 /dev/sdc"] = "\x00\x00\x00\x00"
	return e
}

func createDiskHost(t *testing.T, name string, devices ...string) {
	t.Helper()
	h := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}, Storage: platformv1.HostStorageSpec{Devices: devices}}}
	if err := k8sClient.Create(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), h) })
}

func deviceProbes(t *testing.T, name string) map[string]platformv1.DeviceProbe {
	t.Helper()
	status := getHost(t, name).Status.Storage
	if status == nil {
		t.Fatal("the agent reports no device probe")
	}
	probes := map[string]platformv1.DeviceProbe{}
	for _, probe := range status.Devices {
		probes[probe.Path] = probe
	}
	return probes
}

func probedPaths(calls []string) []string {
	var paths []string
	for _, call := range calls {
		if path, found := strings.CutPrefix(call, "blkid -p -o value -s TYPE "); found {
			paths = append(paths, path)
		}
	}
	return paths
}

// A device added to the Host after the join never went through the
// preflight of bedrock init or join: the agent probes it the same way, so
// the operator can refuse a disk with an old signature (Rook skips such a
// disk without an OSD, or starts a stale OSD of this cluster from it).
func TestTickReportsTheProbeOfEachStorageDevice(t *testing.T) {
	createDiskHost(t, "node-disks", "/dev/sdb", "/dev/sdc", "/dev/sdd", "/dev/sde", "/dev/sdf", "sdg")
	first := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	exec := diskExec(map[string]string{"/dev/sdc": host.SignatureBlueStore, "/dev/sdd": host.SignatureLVM, "/dev/sde": "xfs"}, "/dev/sdf")
	deps := newDeps(exec, first)
	deps.Node = "node-disks"
	deps.Stat = func(string) (fs.FileInfo, error) { return blockInfo{}, nil }
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	probes := deviceProbes(t, "node-disks")
	if len(probes) != 6 {
		t.Fatalf("probes %+v, want one per device", probes)
	}
	clean := platformv1.DeviceProbe{Path: "/dev/sdb", Block: true}
	if got := probes["/dev/sdb"]; got.Signature != "" || got.BlueStoreCopyAt != "" || got.Error != "" || !got.Block || !got.ProbedAt.Time.Equal(first) {
		t.Fatalf("clean disk %+v, want %+v probed at %s", got, clean, first)
	}
	if got := probes["/dev/sdc"]; got.Signature != host.SignatureBlueStore || got.Error == "" {
		t.Fatalf("BlueStore disk %+v: the signature and why its label cannot be read", got)
	}
	if got := probes["/dev/sdd"]; got.Signature != host.SignatureLVM || got.CephFSID != diskFSID || got.Error != "" {
		t.Fatalf("LVM disk %+v: the signature and the fsid of its OSD", got)
	}
	if got := probes["/dev/sde"]; got.Signature != "xfs" {
		t.Fatalf("disk with a file system %+v", got)
	}
	if got := probes["/dev/sdf"]; got.Signature != "" || got.BlueStoreCopyAt != "1 GiB" {
		t.Fatalf("wiped disk with a copy of a BlueStore label %+v", got)
	}
	if got := probes["sdg"]; !got.Block || got.Signature != "" || !slices.Contains(exec.Calls, "blkid -p -o value -s TYPE /dev/sdg") {
		t.Fatalf("a bare name is the device in /dev, as for Rook: %+v", got)
	}

	// Rook wrote BlueStore on the clean disks, and the admin wiped the disk
	// with the file system: the clean results stay as they are, the others
	// are probed again.
	second := first.Add(time.Hour)
	exec = diskExec(map[string]string{"/dev/sdb": host.SignatureBlueStore, "/dev/sdc": host.SignatureBlueStore, "/dev/sdd": host.SignatureLVM, "/dev/sdg": host.SignatureBlueStore}, "/dev/sdf")
	deps.Exec = exec
	deps.Now = func() time.Time { return second }
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	probes = deviceProbes(t, "node-disks")
	if got := probes["/dev/sdb"]; got.Signature != "" || !got.ProbedAt.Time.Equal(first) {
		t.Fatalf("a clean disk is probed once, Rook writes on it afterwards: %+v", got)
	}
	if got := probes["/dev/sde"]; got.Signature != "" || got.Error != "" || !got.ProbedAt.Time.Equal(second) {
		t.Fatalf("the wiped disk %+v is probed again and clean now", got)
	}
	if got := probes["/dev/sdd"]; !got.ProbedAt.Time.Equal(first) {
		t.Fatalf("the same result keeps its probe time: %+v", got)
	}
	probed := probedPaths(exec.Calls)
	slices.Sort(probed)
	if want := []string{"/dev/sdc", "/dev/sdd", "/dev/sde", "/dev/sdf"}; !slices.Equal(probed, want) {
		t.Fatalf("probed %v, want only the disks that were not clean %v", probed, want)
	}

	// A device that left the spec leaves the status.
	current := getHost(t, "node-disks")
	current.Spec.Storage.Devices = []string{"/dev/sdb"}
	if err := k8sClient.Update(context.Background(), &current); err != nil {
		t.Fatal(err)
	}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if probes = deviceProbes(t, "node-disks"); len(probes) != 1 || probes["/dev/sdb"].Path == "" {
		t.Fatalf("probes %+v, want only /dev/sdb", probes)
	}
}

func TestOnlyReportsChangedIgnoresTheDeviceProbes(t *testing.T) {
	previous := &platformv1.Host{}
	next := previous.DeepCopy()
	next.Status.Storage = &platformv1.HostStorageStatus{Devices: []platformv1.DeviceProbe{{Path: "/dev/sdb", Signature: "xfs"}}}
	if !onlyReportsChanged(previous, next) {
		t.Fatal("a new probe result of the agent itself must not wake the agent")
	}
}
