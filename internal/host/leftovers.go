package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// k0sUnits are the systemd units of k0s. Their drop-in kills what the
// graceful node shutdown leaves behind, see LeftoverKill.
var k0sUnits = hostpaths.K0sUnits()

// podCgroups hold the containers of the pods: kubepods with the cgroupfs
// driver (k0s), kubepods.slice with the systemd driver. systemd does not
// stop the former before systemd-shutdown.
var podCgroups = []string{"kubepods", "kubepods.slice"}

// LeftoverKill kills, at the shutdown of the host, the pod processes and
// containerd shims that are still there when k0s has stopped.
//
// The kubelet's graceful node shutdown gives the critical pods 20 s and then
// releases its logind lock, whether they are gone or not. A container whose
// PID 1 ignores SIGTERM (a shell, such as the log-rotator of the Ceph CSI
// controller plugins or the frr container) uses its whole grace period, and
// containerd's SIGKILL and the kubelet's sandbox stop then race with the end
// of the lock; a pod that the taint eviction deleted with its own grace
// period (30 s) can outlive the lock as well. systemd stops k0s right after
// the lock; with KillMode=process (on purpose: a restart of k0s must keep the
// pods) the shims stay, and systemd-shutdown waits 90 s for them, because a
// container's PID 1 and the shim ignore its SIGTERM.
//
// It acts only while systemd is stopping (a shutdown or reboot), never at a
// restart or a crash of k0s, and only on the pod cgroups and on its own
// cgroup when that is a k0s unit (it runs as the unit's ExecStopPost).
type LeftoverKill struct {
	Exec Exec
	// CgroupRoot is the cgroup2 mount, /sys/fs/cgroup.
	CgroupRoot string
	// SelfCgroupFile is /proc/self/cgroup.
	SelfCgroupFile string
	// Self is the PID of this process; it is not killed.
	Self int
	// Signal sends a signal to a process.
	Signal func(pid int, sig syscall.Signal) error
	// TermWait is the time the leftovers get after SIGTERM before SIGKILL
	// (etcd of a controller can still be writing); Wait bounds the whole
	// kill; Poll is the pause between looks.
	TermWait, Wait, Poll time.Duration
}

// LeftoverReport says what LeftoverKill found and did.
type LeftoverReport struct {
	// State is systemd's SystemState.
	State string
	// Skipped is true when systemd is not stopping.
	Skipped bool
	// Cgroups are the cgroups that were swept.
	Cgroups []string
	// Found are the PIDs found (they got SIGTERM), Killed those that got
	// SIGKILL, Left those still there at the end.
	Found, Killed, Left []int
}

// Run stops the leftovers: SIGTERM, then SIGKILL for those still there after
// TermWait, until they are gone or Wait is over. A container's PID 1 ignores
// the SIGTERM, a shim whose container is gone and etcd do not.
func (l LeftoverKill) Run(ctx context.Context) (LeftoverReport, error) {
	var report LeftoverReport
	out, err := l.Exec.Run(ctx, "systemctl", "show", "--property=SystemState", "--value")
	if err != nil {
		return report, fmt.Errorf("systemd state: %w", err)
	}
	report.State = strings.TrimSpace(out)
	if report.State != "stopping" {
		report.Skipped = true
		return report, nil
	}
	for _, name := range podCgroups {
		report.Cgroups = append(report.Cgroups, filepath.Join(l.CgroupRoot, name))
	}
	if own, err := l.ownK0sCgroup(); err != nil {
		return report, err
	} else if own != "" {
		report.Cgroups = append(report.Cgroups, own)
	}
	poll := l.Poll
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	start := time.Now()
	for {
		pids, err := l.processes(report.Cgroups)
		if err != nil {
			return report, err
		}
		if len(pids) == 0 {
			return report, nil
		}
		elapsed := time.Since(start)
		if elapsed >= l.Wait && len(report.Killed) > 0 {
			report.Left = pids
			return report, nil
		}
		for _, pid := range pids {
			switch {
			case !slices.Contains(report.Found, pid):
				// A process that is gone already is fine.
				report.Found = append(report.Found, pid)
				_ = l.Signal(pid, syscall.SIGTERM)
			case elapsed >= l.TermWait || elapsed >= l.Wait:
				if !slices.Contains(report.Killed, pid) {
					report.Killed = append(report.Killed, pid)
				}
				_ = l.Signal(pid, syscall.SIGKILL)
			}
		}
		select {
		case <-ctx.Done():
			report.Left = pids
			return report, context.Cause(ctx)
		case <-time.After(poll):
		}
	}
}

// ownK0sCgroup is the cgroup of the k0s unit that this process runs in (as
// its ExecStopPost, next to the shims), else "".
func (l LeftoverKill) ownK0sCgroup() (string, error) {
	raw, err := os.ReadFile(l.SelfCgroupFile)
	if err != nil {
		return "", fmt.Errorf("own cgroup: %w", err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		// cgroup2: "0::/system.slice/k0scontroller.service"
		rel, ok := strings.CutPrefix(line, "0::")
		if !ok {
			continue
		}
		// With Delegate=yes (the k0s units) systemd runs ExecStopPost in the
		// subgroup .control of the unit, and k0s may make subgroups of its own:
		// the unit's cgroup is the path up to the k0s unit.
		parts := strings.Split(path.Clean("/"+strings.TrimSpace(rel)), "/")
		for i, part := range parts {
			if slices.Contains(k0sUnits, part) {
				return filepath.Join(l.CgroupRoot, filepath.FromSlash(strings.Join(parts[:i+1], "/"))), nil
			}
		}
	}
	return "", nil
}

// processes lists the PIDs in the cgroups and their children, without Self.
func (l LeftoverKill) processes(cgroups []string) ([]int, error) {
	var pids []int
	for _, cgroup := range cgroups {
		err := filepath.WalkDir(cgroup, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() || d.Name() != "cgroup.procs" {
				return nil
			}
			raw, err := os.ReadFile(p)
			if errors.Is(err, fs.ErrNotExist) {
				// The cgroup went away with its last process.
				return nil
			}
			if err != nil {
				return err
			}
			for _, field := range strings.Fields(string(raw)) {
				pid, err := strconv.Atoi(field)
				if err != nil || pid <= 1 || pid == l.Self || slices.Contains(pids, pid) {
					continue
				}
				pids = append(pids, pid)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", cgroup, err)
		}
	}
	slices.Sort(pids)
	return pids, nil
}
