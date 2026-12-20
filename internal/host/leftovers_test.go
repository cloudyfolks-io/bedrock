package host

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCgroups is a cgroup2 tree in a directory: each process is one line in
// the cgroup.procs of its cgroup, and a kill takes it out (unless it is
// immortal, like a process waiting in the kernel).
type fakeCgroups struct {
	t        *testing.T
	root     string
	mu       sync.Mutex
	files    map[int]string
	immortal map[int]bool
	killed   []int
}

func newFakeCgroups(t *testing.T) *fakeCgroups {
	return &fakeCgroups{t: t, root: t.TempDir(), files: map[int]string{}, immortal: map[int]bool{}}
}

func (f *fakeCgroups) add(cgroup string, pids ...int) {
	f.t.Helper()
	dir := filepath.Join(f.root, cgroup)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	file := filepath.Join(dir, "cgroup.procs")
	for _, pid := range pids {
		f.files[pid] = file
	}
	f.write(file)
}

func (f *fakeCgroups) write(file string) {
	f.t.Helper()
	var lines []string
	for pid, owner := range f.files {
		if owner == file {
			lines = append(lines, strconv.Itoa(pid))
		}
	}
	slices.Sort(lines)
	content := ""
	if len(lines) > 0 {
		content = strings.Join(lines, "\n") + "\n"
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeCgroups) kill(pid int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.killed = append(f.killed, pid)
	file, ok := f.files[pid]
	if !ok || f.immortal[pid] {
		return nil
	}
	delete(f.files, pid)
	f.write(file)
	return nil
}

func (f *fakeCgroups) selfCgroup(content string) string {
	f.t.Helper()
	path := filepath.Join(f.t.TempDir(), "cgroup")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
	return path
}

func systemState(state string) *FakeExec {
	return &FakeExec{Responses: map[string]string{"systemctl show --property=SystemState --value": state + "\n"}}
}

// The case of the lab.35 reboots: k0scontroller.service stopped with the
// shims of fabric-frr and of the two Ceph CSI controller plugins, and their
// containers (a shell as PID 1) still ran in kubepods.
func TestLeftoverKillKillsThePodsAndShimsAtAShutdown(t *testing.T) {
	f := newFakeCgroups(t)
	const self = 900
	f.add("kubepods/besteffort/pod-ctrlplugin/log-rotator", 403200)
	f.add("kubepods/burstable/pod-frr/pause", 285900)
	f.add("kubepods.slice/kubepods-pod1.slice/cri-containerd-1.scope", 700)
	f.add("system.slice/k0scontroller.service", 285886, 403095, 403322, self)
	f.add("system.slice/ssh.service", 1413) // not a k0s unit
	kill := LeftoverKill{
		Exec:           systemState("stopping"),
		CgroupRoot:     f.root,
		SelfCgroupFile: f.selfCgroup("0::/system.slice/k0scontroller.service\n"),
		Self:           self,
		Kill:           f.kill,
		Wait:           time.Second,
		Poll:           time.Millisecond,
	}
	report, err := kill.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []int{700, 285886, 285900, 403095, 403200, 403322}
	if !slices.Equal(report.Killed, want) || len(report.Left) != 0 || report.Skipped {
		t.Fatalf("report %+v, want killed %v", report, want)
	}
	if slices.Contains(f.killed, self) || slices.Contains(f.killed, 1413) {
		t.Fatalf("killed itself or a process of another unit: %v", f.killed)
	}
	if len(report.Cgroups) != 3 || !strings.HasSuffix(report.Cgroups[2], "system.slice/k0scontroller.service") {
		t.Fatalf("cgroups %v", report.Cgroups)
	}
}

// A restart or a crash of k0s must keep the pods: KillMode=process is there
// for that. The drop-in runs at every stop of k0s.
func TestLeftoverKillDoesNothingWhileSystemdRuns(t *testing.T) {
	for _, state := range []string{"running", "degraded", "starting", "maintenance"} {
		f := newFakeCgroups(t)
		f.add("kubepods/burstable/pod-a/c", 4242)
		f.add("system.slice/k0sworker.service", 4343, 900)
		report, err := LeftoverKill{
			Exec:           systemState(state),
			CgroupRoot:     f.root,
			SelfCgroupFile: f.selfCgroup("0::/system.slice/k0sworker.service\n"),
			Self:           900,
			Kill:           f.kill,
			Wait:           time.Second,
		}.Run(context.Background())
		if err != nil || !report.Skipped || report.State != state || len(f.killed) != 0 {
			t.Fatalf("state %s: report %+v, err %v, killed %v", state, report, err, f.killed)
		}
	}
}

// Run outside a k0s unit (by hand), it sweeps only the pod cgroups, never
// its own unit or session.
func TestLeftoverKillSweepsItsOwnCgroupOnlyInAK0sUnit(t *testing.T) {
	f := newFakeCgroups(t)
	f.add("kubepods/pod-a/c", 4242)
	f.add("user.slice/user-0.slice/session-3.scope", 5000, 900)
	report, err := LeftoverKill{
		Exec:           systemState("stopping"),
		CgroupRoot:     f.root,
		SelfCgroupFile: f.selfCgroup("0::/user.slice/user-0.slice/session-3.scope\n"),
		Self:           900,
		Kill:           f.kill,
		Wait:           time.Second,
		Poll:           time.Millisecond,
	}.Run(context.Background())
	if err != nil || !slices.Equal(report.Killed, []int{4242}) || slices.Contains(f.killed, 5000) {
		t.Fatalf("report %+v err %v killed %v", report, err, f.killed)
	}
}

// A process in the kernel does not die from SIGKILL: the kill gives up after
// Wait and names it, so the stop of the host goes on.
func TestLeftoverKillGivesUpAfterItsWait(t *testing.T) {
	f := newFakeCgroups(t)
	f.add("kubepods/pod-a/c", 4242, 4243)
	f.immortal[4243] = true
	start := time.Now()
	report, err := LeftoverKill{
		Exec:           systemState("stopping"),
		CgroupRoot:     f.root,
		SelfCgroupFile: f.selfCgroup("0::/system.slice/k0scontroller.service\n"),
		Self:           900,
		Kill:           f.kill,
		Wait:           50 * time.Millisecond,
		Poll:           5 * time.Millisecond,
	}.Run(context.Background())
	if err != nil || !slices.Equal(report.Left, []int{4243}) || !slices.Equal(report.Killed, []int{4242, 4243}) {
		t.Fatalf("report %+v err %v", report, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("took %s", time.Since(start))
	}
}

// Nothing left (the usual reboot): no kill, no wait, no error for the
// missing kubepods.slice of the cgroupfs driver.
func TestLeftoverKillWithNothingLeft(t *testing.T) {
	f := newFakeCgroups(t)
	f.add("kubepods/burstable")
	f.add("system.slice/k0scontroller.service", 900)
	report, err := LeftoverKill{
		Exec:           systemState("stopping"),
		CgroupRoot:     f.root,
		SelfCgroupFile: f.selfCgroup("0::/system.slice/k0scontroller.service\n"),
		Self:           900,
		Kill:           f.kill,
		Wait:           time.Second,
	}.Run(context.Background())
	if err != nil || len(report.Killed) != 0 || len(f.killed) != 0 {
		t.Fatalf("report %+v err %v killed %v", report, err, f.killed)
	}
}
