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
	"time"
)

// k0sUnits are the systemd units of k0s. Their drop-in kills what the
// graceful node shutdown leaves behind, see LeftoverKill.
var k0sUnits = []string{"k0scontroller.service", "k0sworker.service"}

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
	// Kill sends SIGKILL to a process.
	Kill func(pid int) error
	// Wait bounds the whole kill; Poll is the pause between rounds.
	Wait, Poll time.Duration
}

// LeftoverReport says what LeftoverKill found and did.
type LeftoverReport struct {
	// State is systemd's SystemState.
	State string
	// Skipped is true when systemd is not stopping.
	Skipped bool
	// Cgroups are the cgroups that were swept.
	Cgroups []string
	// Killed are the PIDs that got SIGKILL, Left those still there at the end.
	Killed, Left []int
}

// Run kills the leftovers and waits until they are gone or Wait is over.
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
	deadline := time.Now().Add(l.Wait)
	for round := 0; ; round++ {
		pids, err := l.processes(report.Cgroups)
		if err != nil {
			return report, err
		}
		if len(pids) == 0 {
			return report, nil
		}
		if round > 0 && !time.Now().Before(deadline) {
			report.Left = pids
			return report, nil
		}
		for _, pid := range pids {
			if !slices.Contains(report.Killed, pid) {
				report.Killed = append(report.Killed, pid)
			}
			// A process that is gone already is fine.
			_ = l.Kill(pid)
		}
		select {
		case <-ctx.Done():
			report.Left = pids
			return report, context.Cause(ctx)
		case <-time.After(poll):
		}
	}
}

// ownK0sCgroup is the cgroup of this process when it is a k0s unit (the
// ExecStopPost of the unit runs there, with the shims), else "".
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
		rel = path.Clean("/" + strings.TrimSpace(rel))
		if slices.Contains(k0sUnits, path.Base(rel)) {
			return filepath.Join(l.CgroupRoot, filepath.FromSlash(rel)), nil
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
