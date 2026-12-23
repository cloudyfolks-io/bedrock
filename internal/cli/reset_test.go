package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func resetHost(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for path, content := range map[string]string{
		"proc/self/mountinfo":                      "600 22 252:0 / /var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pvc-1/mount rw - ext4 /dev/rbd0 rw\n",
		"sys/bus/rbd/remove_single_major":          "",
		"etc/systemd/system/bedrock-vip.service":   host.VIPUnit("10.0.10.10", "mgmt0"),
		"etc/systemd/system/k0scontroller.service": "[Service]\nExecStart=/usr/local/bin/k0s controller\n",
		"etc/origin/ovn/ovnnb_db.db":               "old cluster",
		"etc/origin/ovn/ovnnb_db.hdr":              "raft header",
		"etc/origin/openvswitch/conf.db":           "bridges of the old cluster",
		"etc/origin/openvswitch/system-id.conf":    "chassis id",
		"etc/cni/net.d/00-multus.conf":             "old cluster",
		"var/lib/rook/mon-a/data/keyring":          "old cluster",
		"var/lib/bedrock/images/dev/amd64/a.tar":   "old bundle",
		"var/lib/bedrock/backups/etcd-1.tar.age":   "snapshot",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "sys", "bus", "rbd", "devices", "0"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}

func indexOf(calls []string, prefix string) int {
	return slices.IndexFunc(calls, func(call string) bool { return strings.HasPrefix(call, prefix) })
}

func TestResetUnmapsTheGuestDevicesBeforeK0sStopsCeph(t *testing.T) {
	root := resetHost(t)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o := resetOptions{yes: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s", kubeletDir: "/var/lib/kubelet"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	unmount, unmap := indexOf(exec.Calls, "umount -l /var/lib/kubelet/pods/p1"), indexOf(exec.Calls, "sh -c printf '%s force'")
	stop, reset := indexOf(exec.Calls, "/usr/local/bin/k0s stop"), indexOf(exec.Calls, "/usr/local/bin/k0s reset")
	if unmount < 0 || unmap < 0 || stop < 0 || reset < 0 || !(unmount < unmap && unmap < stop && stop < reset) {
		t.Fatalf("order of the calls:\n%s", strings.Join(exec.Calls, "\n"))
	}
	if !slices.Contains(exec.Calls, "systemctl disable --now bedrock-agent.service") {
		t.Fatalf("the agent must stop: %v", exec.Calls)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "systemd", "system", "bedrock-vip.service")); !os.IsNotExist(err) {
		t.Fatalf("bedrock-vip.service must be removed, or the host claims the old API VIP at its next boot: %v", err)
	}
	if !slices.Contains(exec.Calls, "systemctl disable bedrock-vip.service") || !slices.Contains(exec.Calls, "ip addr del 10.0.10.10/32 dev mgmt0") {
		t.Fatalf("the VIP unit must be disabled and its address removed: %v", exec.Calls)
	}
	if !strings.Contains(out.String(), "reboot the host") {
		t.Fatalf("stdout %s", out.String())
	}
	// The kubelet directory of bedrock init and join is /var/lib/kubelet:
	// k0s reset keeps it (and the kubelet serving certificate of the old
	// cluster CA) unless it is named.
	if !slices.Contains(exec.Calls, "/usr/local/bin/k0s reset --data-dir /var/lib/k0s --kubelet-root-dir /var/lib/kubelet") {
		t.Fatalf("k0s reset must clean the kubelet root directory: %v", exec.Calls)
	}
	// A new cluster on the host must not start ovn-central with the raft
	// database of the old one.
	if _, err := os.Stat(filepath.Join(root, "etc", "origin", "ovn", "ovnnb_db.db")); !os.IsNotExist(err) {
		t.Fatalf("the OVN database of the old cluster must be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "origin", "ovn", "ovnnb_db.hdr")); err != nil {
		t.Fatalf("the raft header must stay: %v", err)
	}
	// ovs-ovn loads its database again: a new cluster must not get the
	// provider bridges and ports of the old one.
	if _, err := os.Stat(filepath.Join(root, "etc", "origin", "openvswitch", "conf.db")); !os.IsNotExist(err) {
		t.Fatalf("the Open vSwitch database of the old cluster must be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "origin", "openvswitch", "system-id.conf")); err != nil {
		t.Fatalf("the system id must stay: %v", err)
	}
	// A new cluster installs Fabric before multus: the old multus config
	// would send every pod network to a multus daemon that does not run yet.
	if _, err := os.Stat(filepath.Join(root, "etc", "cni", "net.d", "00-multus.conf")); !os.IsNotExist(err) {
		t.Fatalf("the multus CNI config of the old cluster must be removed: %v", err)
	}
	// Rook names the monitors of a new cluster a, b, c again: mon.a must not
	// start with the store of the old cluster.
	if _, err := os.Stat(filepath.Join(root, "var", "lib", "rook")); !os.IsNotExist(err) {
		t.Fatalf("the Rook state of the old cluster must be removed: %v", err)
	}
	// The archive of the old bundle would keep every tarball of a reinstall
	// of the same release in the k0s images directory. The etcd snapshots stay.
	if _, err := os.Stat(filepath.Join(root, "var", "lib", "bedrock", "images")); !os.IsNotExist(err) {
		t.Fatalf("the image archive of the old cluster must be removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "var", "lib", "bedrock", "backups", "etcd-1.tar.age")); err != nil {
		t.Fatalf("the etcd snapshots must stay: %v", err)
	}
}

func TestResetVolumesOnlyKeepsK0s(t *testing.T) {
	root := resetHost(t)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o := resetOptions{volumesOnly: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d %s", code, errOut.String())
	}
	if indexOf(exec.Calls, "/usr/local/bin/k0s") >= 0 || indexOf(exec.Calls, "systemctl") >= 0 {
		t.Fatalf("calls %v", exec.Calls)
	}
}

func TestResetReportsTheDevicesThatK0sResetWaitedFor(t *testing.T) {
	root := resetHost(t)
	exec := &host.FakeExec{
		ResponsePrefixes: map[string]string{"umount ": "", "systemctl ": "", "/usr/local/bin/k0s stop": ""},
		ErrorPrefixes:    map[string]error{"sh -c ": errors.New("no answer within 1s"), "/usr/local/bin/k0s reset": errors.New("no end within 1s")},
	}
	var out, errOut bytes.Buffer
	o := resetOptions{yes: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s", kubeletDir: "/var/lib/kubelet"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"failed: unmap /dev/rbd0", "RBD devices still mapped: [0]", "reboot the host, then run bedrock reset --yes again"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
	// Round 4: after the reboot, the enabled k0s unit started the controller
	// of the old cluster again. It is disabled before k0s reset, which may
	// not end; the unit of the other role does not exist on this host.
	disable, reset := indexOf(exec.Calls, "systemctl disable k0scontroller.service"), indexOf(exec.Calls, "/usr/local/bin/k0s reset")
	if disable < 0 || disable > reset {
		t.Fatalf("k0scontroller.service must be disabled before k0s reset:\n%s", strings.Join(exec.Calls, "\n"))
	}
	if indexOf(exec.Calls, "systemctl disable k0sworker.service") >= 0 {
		t.Fatalf("only the unit that exists is disabled: %v", exec.Calls)
	}
}

func TestResetNeedsYes(t *testing.T) {
	var errOut bytes.Buffer
	if _, err := parseResetFlags(nil, &errOut); err == nil || !strings.Contains(errOut.String(), "--yes") {
		t.Fatalf("parse = %v, %s", err, errOut.String())
	}
	if o, err := parseResetFlags([]string{"--volumes-only"}, &errOut); err != nil || !o.volumesOnly {
		t.Fatalf("parse = %+v, %v", o, err)
	}
	if o, err := parseResetFlags([]string{"--volumes-only", "--unmount-only"}, &errOut); err != nil || !o.unmountOnly {
		t.Fatalf("parse = %+v, %v", o, err)
	}
	if _, err := parseResetFlags([]string{"--yes", "--unmount-only"}, &errOut); err == nil {
		t.Fatal("--unmount-only without --volumes-only must be refused")
	}
}

// L1 of the A5 rehearsal: a CephFS kernel mount (a Volume hot-plugged into a
// VM) outlived the monitors, k0s reset timed out and the next sync hung in
// the kernel for hours.
func TestResetUnmountsCephFSWhileTheMonitorsRun(t *testing.T) {
	root := resetHost(t)
	mountinfo := "600 22 252:0 / /var/lib/kubelet/pods/p1/volumes/kubernetes.io~csi/pvc-1/mount rw - ext4 /dev/rbd0 rw\n" +
		"610 22 0:60 /volumes/csi/v1 /var/lib/kubelet/pods/p2/volumes/kubernetes.io~csi/pvc-2/mount rw - ceph 10.201.0.10:6789:/volumes/csi/v1 rw,name=csi-cephfs-node\n"
	if err := os.WriteFile(filepath.Join(root, "proc", "self", "mountinfo"), []byte(mountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o := resetOptions{yes: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s", kubeletDir: "/var/lib/kubelet"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	cephfs, agent, stop := indexOf(exec.Calls, "umount -f -l /var/lib/kubelet/pods/p2"), indexOf(exec.Calls, "systemctl disable --now bedrock-agent"), indexOf(exec.Calls, "/usr/local/bin/k0s stop")
	if cephfs < 0 || cephfs > agent || cephfs > stop {
		t.Fatalf("the CephFS mount must be force-unmounted before k0s stops the monitors:\n%s", strings.Join(exec.Calls, "\n"))
	}
}

func TestResetReportsTheCephFSMountsThatK0sResetWaitedFor(t *testing.T) {
	root := resetHost(t)
	mountinfo := "610 22 0:60 /volumes/csi/v1 /mnt/fs rw - ceph 10.201.0.10:6789:/volumes/csi/v1 rw\n"
	if err := os.WriteFile(filepath.Join(root, "proc", "self", "mountinfo"), []byte(mountinfo), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &host.FakeExec{
		ResponsePrefixes: map[string]string{"sh -c ": "", "systemctl ": "", "/usr/local/bin/k0s stop": ""},
		ErrorPrefixes:    map[string]error{"umount ": errors.New("no answer within 1s"), "/usr/local/bin/k0s reset": errors.New("no end within 1s")},
	}
	var out, errOut bytes.Buffer
	o := resetOptions{yes: true, deviceTimeout: time.Second, k0sTimeout: time.Second, k0sBin: "/usr/local/bin/k0s"}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"failed: unmount CephFS /mnt/fs", "CephFS mounts still there: [/mnt/fs]"} {
		if !strings.Contains(errOut.String(), want) {
			t.Fatalf("stderr lacks %q:\n%s", want, errOut.String())
		}
	}
}

// An operator who wiped an old OSD disk with wipefs and sgdisk alone left
// the BlueStore label copies, and the new OSD on it aborted. The reset wipes
// the disks it is given, with the label copies, after k0s reset.
func TestResetWipesTheNamedOSDDisksWithTheBlueStoreLabelCopies(t *testing.T) {
	root := resetHost(t)
	exec := &host.FakeExec{Responses: map[string]string{"blockdev --getsize64 /dev/sdb": "161061273600"}, ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o, err := parseResetFlags([]string{"--yes", "--wipe-disk", "/dev/sdb", "--device-timeout", "1s", "--k0s-timeout", "1s"}, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	reset := indexOf(exec.Calls, o.k0sBin+" reset")
	for _, want := range []string{
		"wipefs -a /dev/sdb",
		"sgdisk --zap-all /dev/sdb",
		"dd if=/dev/zero of=/dev/sdb bs=1M count=1 seek=0 oflag=direct status=none",
		"dd if=/dev/zero of=/dev/sdb bs=1M count=1 seek=1024 oflag=direct status=none",
		"dd if=/dev/zero of=/dev/sdb bs=1M count=1 seek=10240 oflag=direct status=none",
		"dd if=/dev/zero of=/dev/sdb bs=1M count=1 seek=102400 oflag=direct status=none",
	} {
		if i := indexOf(exec.Calls, want); i < 0 || i < reset {
			t.Errorf("%q missing or before k0s reset (%d < %d)", want, i, reset)
		}
	}
	if indexOf(exec.Calls, "dd if=/dev/zero of=/dev/sdb bs=1M count=1 seek=1024000") >= 0 {
		t.Error("zeroed past the end of a 150 GiB disk")
	}
}

func TestResetRefusesToWipeAMountedDisk(t *testing.T) {
	root := resetHost(t)
	exec := &host.FakeExec{Responses: map[string]string{"lsblk -nro MOUNTPOINTS /dev/sda": "/\n/boot\n"}, ResponsePrefixes: map[string]string{"": ""}}
	var out, errOut bytes.Buffer
	o, err := parseResetFlags([]string{"--yes", "--wipe-disk", "/dev/sda"}, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if code := RunReset(context.Background(), o, ResetDeps{Exec: exec, Root: root}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "/dev/sda is mounted at /, /boot") {
		t.Fatalf("exit %d\n%s", code, errOut.String())
	}
	if indexOf(exec.Calls, "wipefs") >= 0 || indexOf(exec.Calls, o.k0sBin+" stop") >= 0 {
		t.Fatalf("wiped a mounted disk or reset the host before refusing it: %v", exec.Calls)
	}
}

// F-shutdown-linger: the ExecStopPost that Bedrock puts on the k0s units must
// parse as the leftover kill, which needs no --yes and takes no other flag.
func TestResetLeftoverProcessesIsTheK0sStopPost(t *testing.T) {
	fields := strings.Fields(host.LeftoverKillCommand)
	if len(fields) < 3 || fields[0] != "/usr/local/bin/bedrock" || fields[1] != "reset" {
		t.Fatalf("command %q", host.LeftoverKillCommand)
	}
	var errOut bytes.Buffer
	o, err := parseResetFlags(fields[2:], &errOut)
	if err != nil || !o.leftovers || o.yes || o.volumesOnly {
		t.Fatalf("parse %v = %+v, %v, %s", fields[2:], o, err, errOut.String())
	}
	for _, args := range [][]string{{"--leftover-processes", "--yes"}, {"--leftover-processes", "--volumes-only"}, {"--leftover-processes", "--wipe-disk", "/dev/sdb"}, {"--leftover-processes", "extra"}} {
		if _, err := parseResetFlags(args, &errOut); err == nil {
			t.Fatalf("%v must be refused", args)
		}
	}
}

func TestRunLeftoverKillReportsASkipAndAKill(t *testing.T) {
	root := t.TempDir()
	self := filepath.Join(root, "self")
	if err := os.WriteFile(self, []byte("0::/system.slice/k0scontroller.service\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	procs := filepath.Join(root, "cg", "kubepods", "pod-a", "c", "cgroup.procs")
	if err := os.MkdirAll(filepath.Dir(procs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(procs, []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var killed []int
	kill := host.LeftoverKill{
		CgroupRoot:     filepath.Join(root, "cg"),
		SelfCgroupFile: self,
		Self:           900,
		Signal: func(pid int, sig syscall.Signal) error {
			killed = append(killed, pid)
			return os.WriteFile(procs, nil, 0o644)
		},
		TermWait: time.Second,
		Wait:     time.Second,
		Poll:     time.Millisecond,
	}
	var out, errOut bytes.Buffer
	kill.Exec = &host.FakeExec{Responses: map[string]string{"systemctl show --property=SystemState --value": "running\n"}}
	if code := RunLeftoverKill(context.Background(), kill, &out, &errOut); code != 0 || len(killed) != 0 || !strings.Contains(out.String(), "systemd is running") {
		t.Fatalf("code %d killed %v out %q", code, killed, out.String())
	}
	out.Reset()
	kill.Exec = &host.FakeExec{Responses: map[string]string{"systemctl show --property=SystemState --value": "stopping\n"}}
	if code := RunLeftoverKill(context.Background(), kill, &out, &errOut); code != 0 || !slices.Equal(killed, []int{4242}) || !strings.Contains(out.String(), "stopped 1 leftover processes of the pods and k0s, 0 of them with SIGKILL") {
		t.Fatalf("code %d killed %v out %q err %q", code, killed, out.String(), errOut.String())
	}
}
