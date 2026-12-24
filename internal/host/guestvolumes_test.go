package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const guestMountinfo = `22 1 8:1 / / rw,relatime shared:1 - ext4 /dev/sda1 rw
600 22 252:0 / /var/lib/kubelet/plugins/kubernetes.io/csi/rook-ceph.rbd.csi.ceph.com/abc/globalmount rw shared:300 - ext4 /dev/rbd0 rw
601 22 252:0 / /var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pvc-1/mount rw shared:300 - ext4 /dev/rbd0 rw
602 22 0:5 /rbd1 /var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-2/p2 rw shared:2 - devtmpfs udev rw
603 22 43:0 / /mnt/nbd\040disk rw - xfs /dev/nbd0p1 rw
604 22 8:2 / /var/lib/osd rw - xfs /dev/sdb1 rw
605 22 0:60 /volumes/csi/csi-vol-1/x /var/lib/kubelet/plugins/kubernetes.io/csi/rook-ceph.cephfs.csi.ceph.com/def/globalmount rw - ceph 10.201.0.10:6789,10.201.0.11:6789:/volumes/csi/csi-vol-1/x rw,name=csi-cephfs-node
606 22 0:60 /volumes/csi/csi-vol-1/x /var/lib/kubelet/pods/p3/volumes/kubernetes.io~csi/pvc-3/mount rw - ceph 10.201.0.10:6789,10.201.0.11:6789:/volumes/csi/csi-vol-1/x rw,name=csi-cephfs-node
607 22 0:61 / /var/lib/kubelet/pods/p4/volumes/kubernetes.io~csi/pvc-4/mount rw - fuse.ceph-fuse ceph-fuse rw
`

func guestHost(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "proc", "self", "mountinfo"), guestMountinfo)
	writeTestFile(t, filepath.Join(root, "sys", "bus", "rbd", "remove_single_major"), "")
	for _, id := range []string{"0", "1"} {
		if err := os.MkdirAll(filepath.Join(root, "sys", "bus", "rbd", "devices", id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile(t, filepath.Join(root, "sys", "block", "loop3", "loop", "backing_file"), "/dev/rbd1\n")
	writeTestFile(t, filepath.Join(root, "sys", "block", "loop4", "loop", "backing_file"), "/var/lib/image.img\n")
	writeTestFile(t, filepath.Join(root, "sys", "block", "nbd0", "pid"), "4242\n")
	writeTestFile(t, filepath.Join(root, "sys", "block", "nbd1", "pid"), "")
	return root
}

func TestVolumeReleaseUnmapsTheGuestDevicesThroughSysfs(t *testing.T) {
	root := guestHost(t)
	remove := filepath.Join(root, "sys", "bus", "rbd", "remove_single_major")
	exec := &FakeExec{ResponsePrefixes: map[string]string{"umount -f -l ": "", "umount -l ": "", "losetup -d ": "", "sh -c ": "", "kill -TERM ": ""}}
	report, err := VolumeRelease{Root: root, Exec: exec, Timeout: time.Second}.Release(context.Background())
	if err != nil || len(report.Failed) > 0 {
		t.Fatalf("Release = %+v, %v", report, err)
	}
	want := []string{
		"umount -f -l /var/lib/kubelet/pods/p4/volumes/kubernetes.io~csi/pvc-4/mount",
		"umount -f -l /var/lib/kubelet/pods/p3/volumes/kubernetes.io~csi/pvc-3/mount",
		"umount -f -l /var/lib/kubelet/plugins/kubernetes.io/csi/rook-ceph.cephfs.csi.ceph.com/def/globalmount",
		"umount -l /var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pvc-1/mount",
		"umount -l /var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-2/p2",
		"umount -l /var/lib/kubelet/plugins/kubernetes.io/csi/rook-ceph.rbd.csi.ceph.com/abc/globalmount",
		"umount -l /mnt/nbd disk",
		"losetup -d /dev/loop3",
		`sh -c printf '%s force' "$1" > "$2" sh 0 ` + remove,
		`sh -c printf '%s force' "$1" > "$2" sh 1 ` + remove,
		"kill -TERM 4242",
	}
	if !slices.Equal(exec.Calls, want) {
		t.Fatalf("calls\n%s\nwant\n%s", strings.Join(exec.Calls, "\n"), strings.Join(want, "\n"))
	}
	for _, call := range exec.Calls {
		if strings.HasPrefix(call, "rbd ") {
			t.Fatalf("hosts have no rbd CLI: %q", call)
		}
	}
}

func TestVolumeReleaseUsesTheOldRemoveFileWithoutSingleMajor(t *testing.T) {
	root := guestHost(t)
	if err := os.Remove(filepath.Join(root, "sys", "bus", "rbd", "remove_single_major")); err != nil {
		t.Fatal(err)
	}
	exec := &FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	if _, err := (VolumeRelease{Root: root, Exec: exec, Timeout: time.Second}).Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(exec.Calls, `sh -c printf '%s force' "$1" > "$2" sh 0 `+filepath.Join(root, "sys", "bus", "rbd", "remove")) {
		t.Fatalf("calls %v", exec.Calls)
	}
}

// hangingExec blocks like a write to the sysfs file of an RBD device whose
// Ceph cluster is unreachable, until the context of the call ends.
type hangingExec struct{ calls []string }

func (h *hangingExec) Run(ctx context.Context, name string, args ...string) (string, error) {
	h.calls = append(h.calls, name+" "+strings.Join(args, " "))
	if name == "sh" {
		<-ctx.Done()
		return "", context.Cause(ctx)
	}
	return "", nil
}

func TestVolumeReleaseGoesOnWhenAnUnmapHangs(t *testing.T) {
	root := guestHost(t)
	exec := &hangingExec{}
	start := time.Now()
	report, err := VolumeRelease{Root: root, Exec: exec, Timeout: 50 * time.Millisecond}.Release(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("Release took %s", elapsed)
	}
	if len(report.Failed) != 2 || !strings.Contains(report.Failed[0], "unmap /dev/rbd0: no answer within 50ms") {
		t.Fatalf("failed %v", report.Failed)
	}
	if !slices.Contains(exec.calls, "kill -TERM 4242") {
		t.Fatalf("a hanging unmap must not stop the release of the other devices: %v", exec.calls)
	}
}

func TestVolumeReleaseOnAHostWithoutGuestDevices(t *testing.T) {
	exec := &FakeExec{}
	report, err := VolumeRelease{Root: t.TempDir(), Exec: exec, Timeout: time.Second}.Release(context.Background())
	if err != nil || len(report.Released)+len(report.Failed) > 0 || len(exec.Calls) > 0 {
		t.Fatalf("Release = %+v, %v, calls %v", report, err, exec.Calls)
	}
}

func TestDetachedExecDoesNotWaitForAHangingProcess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := DetachedExec{}.Run(ctx, "sleep", "10")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("Run = %v after %s", err, time.Since(start))
	}
	if out, err := (DetachedExec{}).Run(context.Background(), "sh", "-c", "echo ok"); err != nil || out != "ok\n" {
		t.Fatalf("Run = %q, %v", out, err)
	}
}

// S1-C: the shutdown unit runs after the kubelet stopped Open vSwitch and the
// CSI node plugins; a force unmap then waited in the kernel and held the
// reboot for 12 minutes. UnmountOnly only unmounts.
func TestVolumeReleaseUnmountOnlyLeavesTheDevices(t *testing.T) {
	root := guestHost(t)
	exec := &FakeExec{ResponsePrefixes: map[string]string{"umount -f -l ": "", "umount -l ": ""}}
	report, err := VolumeRelease{Root: root, Exec: exec, Timeout: time.Second, UnmountOnly: true}.Release(context.Background())
	if err != nil || len(report.Failed) > 0 {
		t.Fatalf("Release = %+v, %v", report, err)
	}
	for _, call := range exec.Calls {
		if !strings.HasPrefix(call, "umount ") {
			t.Fatalf("UnmountOnly ran %q: %v", call, exec.Calls)
		}
	}
	if len(exec.Calls) != 7 {
		t.Fatalf("calls %v, want the 7 unmounts", exec.Calls)
	}
}

// An encrypted disk is a LUKS mapping on its RBD device. The mounts and loop
// devices are on the mapping, and it holds the device open until it is removed.
func TestVolumeReleaseRemovesTheLUKSMappingsOfEncryptedDisks(t *testing.T) {
	root := guestHost(t)
	writeTestFile(t, filepath.Join(root, "proc", "self", "mountinfo"), guestMountinfo+`608 22 253:3 / /mnt/encrypted rw - ext4 /dev/mapper/luks-rbd-0001-abc rw
609 22 0:5 /dm-3 /var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-5/p5 rw shared:2 - devtmpfs udev rw
610 22 253:0 / /var/log rw - ext4 /dev/mapper/ubuntu--vg-root rw
611 22 0:5 /dm-0 /mnt/own rw - devtmpfs udev rw
`)
	writeTestFile(t, filepath.Join(root, "sys", "block", "dm-0", "dm", "name"), "ubuntu--vg-root\n")
	writeTestFile(t, filepath.Join(root, "sys", "block", "dm-3", "dm", "name"), "luks-rbd-0001-abc\n")
	writeTestFile(t, filepath.Join(root, "sys", "block", "loop5", "loop", "backing_file"), "/dev/dm-3\n")
	exec := &FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	report, err := VolumeRelease{Root: root, Exec: exec, Timeout: time.Second}.Release(context.Background())
	if err != nil || len(report.Failed) > 0 {
		t.Fatalf("Release = %+v, %v", report, err)
	}
	remove := slices.Index(exec.Calls, "dmsetup remove --force luks-rbd-0001-abc")
	for _, before := range []string{
		"umount -l /mnt/encrypted",
		"umount -l /var/lib/kubelet/plugins/kubernetes.io/csi/volumeDevices/publish/pvc-5/p5",
		"losetup -d /dev/loop5",
	} {
		if at := slices.Index(exec.Calls, before); at < 0 || at > remove {
			t.Errorf("%q must come before the removal of the mapping: %v", before, exec.Calls)
		}
	}
	unmap := slices.IndexFunc(exec.Calls, func(call string) bool { return strings.HasPrefix(call, "sh -c ") })
	if remove < 0 || unmap < remove {
		t.Fatalf("the mapping is removed before the unmap: %v", exec.Calls)
	}
	for _, call := range exec.Calls {
		if strings.Contains(call, "ubuntu") || strings.Contains(call, "/var/log") || strings.Contains(call, "/mnt/own") {
			t.Errorf("a device of the host was touched: %q", call)
		}
	}

	exec = &FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	if _, err := (VolumeRelease{Root: root, Exec: exec, Timeout: time.Second, UnmountOnly: true}).Release(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(exec.Calls, func(call string) bool { return strings.HasPrefix(call, "dmsetup ") }) {
		t.Fatalf("a shutdown removes no mapping: %v", exec.Calls)
	}
}
