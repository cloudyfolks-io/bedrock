package host

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func fakeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMappedRBDImagesNamesTheDeviceThatTakesTheIO(t *testing.T) {
	root := t.TempDir()
	fakeTree(t, root, map[string]string{
		"sys/bus/rbd/devices/0/pool":    "bedrock-block\n",
		"sys/bus/rbd/devices/0/name":    "csi-vol-plain\n",
		"sys/block/rbd0/dev":            "252:0\n",
		"sys/bus/rbd/devices/1/pool":    "bedrock-block\n",
		"sys/bus/rbd/devices/1/name":    "csi-vol-secret\n",
		"sys/block/rbd1/dev":            "252:16\n",
		"sys/block/rbd1/holders/dm-3/x": "",
		"sys/block/dm-3/dev":            "253:3\n",
		"sys/block/dm-3/dm/name":        "luks-rbd-csi-vol-secret\n",
		"sys/bus/rbd/devices/2/pool":    "bedrock-block\n",
		"sys/bus/rbd/devices/2/name":    "csi-vol-half-gone\n",
		"sys/bus/rbd/devices/3/pool":    "bedrock-block\n",
		"sys/bus/rbd/devices/3/name":    "csi-vol-with-volume-group\n",
		"sys/block/rbd3/dev":            "252:48\n",
		"sys/block/rbd3/holders/dm-4/x": "",
		"sys/block/dm-4/dev":            "253:4\n",
		"sys/block/dm-4/dm/name":        "guest-root\n",
	})
	got, err := MappedRBDImages(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []RBDImage{
		{Pool: "bedrock-block", Image: "csi-vol-plain", Device: "252:0"},
		{Pool: "bedrock-block", Image: "csi-vol-secret", Device: "253:3", Encrypted: true},
		{Pool: "bedrock-block", Image: "csi-vol-with-volume-group", Device: "252:48"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	if none, err := MappedRBDImages(t.TempDir()); err != nil || len(none) != 0 {
		t.Fatalf("a host without rbd: %v %v", none, err)
	}
}

func TestFindPodCgroupWithBothDrivers(t *testing.T) {
	const uid = "0b0c0d0e-1111-4222-8333-444455556666"
	const unit = "0b0c0d0e_1111_4222_8333_444455556666"
	for dir, wantUnit := range map[string]string{
		"kubepods.slice/kubepods-pod" + unit + ".slice":                                      "kubepods-pod" + unit + ".slice",
		"kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod" + unit + ".slice":   "kubepods-burstable-pod" + unit + ".slice",
		"kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod" + unit + ".slice": "kubepods-besteffort-pod" + unit + ".slice",
		"kubepods/pod" + uid:            "",
		"kubepods/burstable/pod" + uid:  "",
		"kubepods/besteffort/pod" + uid: "",
	} {
		root := t.TempDir()
		fakeTree(t, root, map[string]string{"sys/fs/cgroup/" + dir + "/cgroup.procs": ""})
		got, found := FindPodCgroup(root, uid)
		if !found || got.Dir != dir || got.Unit != wantUnit {
			t.Errorf("%s: %+v %v", dir, got, found)
		}
	}
	if _, found := FindPodCgroup(t.TempDir(), uid); found {
		t.Error("a pod without a cgroup was found")
	}
}

func TestIOMaxReadsAndWritesKernelLines(t *testing.T) {
	got := ParseIOMax("252:0 rbps=2097152 wbps=max riops=max wiops=120\n253:3 rbps=max wbps=max riops=500 wiops=max\n\n")
	want := map[string]IOMax{"252:0": {ReadBPS: 2097152, WriteIOPS: 120}, "253:3": {ReadIOPS: 500}}
	if !maps.Equal(got, want) {
		t.Fatalf("got %+v", got)
	}
	if line := want["252:0"].Line("252:0"); line != "252:0 rbps=2097152 wbps=max riops=max wiops=120" {
		t.Fatal(line)
	}
}

func TestEnableIOOfASystemdPodAsksSystemd(t *testing.T) {
	e := &FakeExec{Responses: map[string]string{"systemctl set-property --runtime kubepods-podx.slice IOAccounting=yes": ""}}
	if err := EnableIO(context.Background(), e, t.TempDir(), PodCgroup{Dir: "kubepods.slice/kubepods-podx.slice", Unit: "kubepods-podx.slice"}); err != nil {
		t.Fatal(err)
	}
	if len(e.Calls) != 1 {
		t.Fatalf("calls %v", e.Calls)
	}
}

func TestEnableIOOfACgroupfsPodTurnsTheControllerOnAboveIt(t *testing.T) {
	root := t.TempDir()
	fakeTree(t, root, map[string]string{
		"sys/fs/cgroup/cgroup.subtree_control":                    "cpu io memory\n",
		"sys/fs/cgroup/kubepods/cgroup.subtree_control":           "cpu memory\n",
		"sys/fs/cgroup/kubepods/burstable/cgroup.subtree_control": "",
		"sys/fs/cgroup/kubepods/burstable/podx/cgroup.procs":      "",
	})
	if err := EnableIO(context.Background(), &FakeExec{}, root, PodCgroup{Dir: "kubepods/burstable/podx"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"": "cpu io memory\n", "kubepods": "+io", "kubepods/burstable": "+io"} {
		got, err := os.ReadFile(filepath.Join(root, "sys/fs/cgroup", name, "cgroup.subtree_control"))
		if err != nil || string(got) != want {
			t.Errorf("%q: %q %v", name, got, err)
		}
	}
}
