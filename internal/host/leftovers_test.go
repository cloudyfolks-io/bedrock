package host

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fakeCgroups is a cgroup2 tree in a directory: each process is one line in
// the cgroup.procs of its cgroup. SIGTERM takes a process out unless it
// ignores it (a container's PID 1 without a handler), SIGKILL unless it is
// immortal (a process waiting in the kernel).
type fakeCgroups struct {
	t           *testing.T
	root        string
	files       map[int]string
	ignoresTerm map[int]bool
	immortal    map[int]bool
	termed      []int
	killed      []int
}

func newFakeCgroups(t *testing.T) *fakeCgroups {
	return &fakeCgroups{t: t, root: t.TempDir(), files: map[int]string{}, ignoresTerm: map[int]bool{}, immortal: map[int]bool{}}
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

func (f *fakeCgroups) signal(pid int, sig syscall.Signal) error {
	file, ok := f.files[pid]
	switch sig {
	case syscall.SIGTERM:
		f.termed = append(f.termed, pid)
		if !ok || f.ignoresTerm[pid] || f.immortal[pid] {
			return nil
		}
	case syscall.SIGKILL:
		f.killed = append(f.killed, pid)
		if !ok || f.immortal[pid] {
			return nil
		}
	default:
		f.t.Fatalf("signal %v", sig)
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
// containers (a shell as PID 1, it ignores SIGTERM) still ran in kubepods.
// On lab.36 etcd was still there too.
func TestLeftoverKillStopsThePodsAndShimsAtAShutdown(t *testing.T) {
	f := newFakeCgroups(t)
	const self = 900
	f.add("kubepods/besteffort/pod-ctrlplugin/log-rotator", 403200)
	f.add("kubepods/burstable/pod-frr/pause", 285900)
	f.add("kubepods.slice/kubepods-pod1.slice/cri-containerd-1.scope", 700)
	f.add("system.slice/k0scontroller.service", 285886, 403095, 2356916)
	f.add("system.slice/k0scontroller.service/.control", self)
	f.add("system.slice/k0scontroller.service/shims", 403322)
	f.add("system.slice/ssh.service", 1413) // not a k0s unit
	for _, pid := range []int{403200, 700, 285886, 403095, 403322} {
		f.ignoresTerm[pid] = true
	}
	kill := LeftoverKill{
		Exec:       systemState("stopping"),
		CgroupRoot: f.root,
		// systemd runs the ExecStopPost of a unit with Delegate=yes in the
		// subgroup .control: lab.36 missed the shims of the unit so.
		SelfCgroupFile: f.selfCgroup("0::/system.slice/k0scontroller.service/.control\n"),
		Self:           self,
		Signal:         f.signal,
		TermWait:       20 * time.Millisecond,
		Wait:           time.Second,
		Poll:           time.Millisecond,
	}
	report, err := kill.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := []int{700, 285886, 285900, 403095, 403200, 403322, 2356916}
	killed := []int{700, 285886, 403095, 403200, 403322}
	if !slices.Equal(report.Found, found) || !slices.Equal(report.Killed, killed) || len(report.Left) != 0 || report.Skipped {
		t.Fatalf("report %+v, want found %v, killed %v", report, found, killed)
	}
	// etcd and the pause container stop on SIGTERM and get no SIGKILL.
	if slices.Contains(f.killed, 2356916) || slices.Contains(f.killed, 285900) {
		t.Fatalf("SIGKILL for a process that stopped on SIGTERM: %v", f.killed)
	}
	if slices.Contains(f.termed, self) || slices.Contains(f.killed, self) || slices.Contains(f.termed, 1413) {
		t.Fatalf("signalled itself or a process of another unit: term %v kill %v", f.termed, f.killed)
	}
	if len(report.Cgroups) != 3 || report.Cgroups[2] != filepath.Join(f.root, "system.slice", "k0scontroller.service") {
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
			Signal:         f.signal,
			Wait:           time.Second,
		}.Run(context.Background())
		if err != nil || !report.Skipped || report.State != state || len(f.killed) != 0 || len(f.termed) != 0 {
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
		Signal:         f.signal,
		Wait:           time.Second,
		Poll:           time.Millisecond,
	}.Run(context.Background())
	if err != nil || !slices.Equal(report.Found, []int{4242}) || slices.Contains(f.termed, 5000) || slices.Contains(f.killed, 5000) {
		t.Fatalf("report %+v err %v killed %v", report, err, f.killed)
	}
}

// A process in the kernel does not die from SIGKILL: the kill gives up after
// Wait and names it, so the stop of the host goes on.
func TestLeftoverKillGivesUpAfterItsWait(t *testing.T) {
	f := newFakeCgroups(t)
	f.add("kubepods/pod-a/c", 4242, 4243)
	f.ignoresTerm[4242] = true
	f.immortal[4243] = true
	start := time.Now()
	report, err := LeftoverKill{
		Exec:           systemState("stopping"),
		CgroupRoot:     f.root,
		SelfCgroupFile: f.selfCgroup("0::/system.slice/k0scontroller.service\n"),
		Self:           900,
		Signal:         f.signal,
		TermWait:       10 * time.Millisecond,
		Wait:           50 * time.Millisecond,
		Poll:           5 * time.Millisecond,
	}.Run(context.Background())
	if err != nil || !slices.Equal(report.Left, []int{4243}) || !slices.Equal(report.Killed, []int{4242, 4243}) || !slices.Equal(report.Found, []int{4242, 4243}) {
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
		Signal:         f.signal,
		Wait:           time.Second,
	}.Run(context.Background())
	if err != nil || len(report.Found) != 0 || len(f.killed) != 0 || len(f.termed) != 0 {
		t.Fatalf("report %+v err %v killed %v", report, err, f.killed)
	}
}
