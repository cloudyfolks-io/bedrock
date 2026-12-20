package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

const resetUsage = "usage: bedrock reset --yes [--wipe-disk DEVICE]... [--volumes-only] [--device-timeout 30s] [--k0s-timeout 10m] [--k0s-bin FILE] [--kubelet-root-dir DIR] | bedrock reset --leftover-processes"

type resetOptions struct {
	yes           bool
	volumesOnly   bool
	unmountOnly   bool
	leftovers     bool
	deviceTimeout time.Duration
	k0sTimeout    time.Duration
	k0sBin        string
	kubeletDir    string
	wipeDisks     stringList
}

type stringList []string

func (l *stringList) String() string     { return strings.Join(*l, ",") }
func (l *stringList) Set(v string) error { *l = append(*l, v); return nil }

// ResetDeps are the host access of bedrock reset. Exec must not wait for a
// process that hangs in the kernel, see host.DetachedExec.
type ResetDeps struct {
	Exec host.Exec
	Root string
}

func resetCommand(args []string, stdout, stderr io.Writer) int {
	o, err := parseResetFlags(args, stderr)
	if err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if o.leftovers {
		kill := host.LeftoverKill{
			Exec:           host.RealExec{},
			CgroupRoot:     "/sys/fs/cgroup",
			SelfCgroupFile: "/proc/self/cgroup",
			Self:           os.Getpid(),
			Signal:         syscall.Kill,
			TermWait:       leftoverTermWait,
			Wait:           leftoverWait,
		}
		return RunLeftoverKill(ctx, kill, stdout, stderr)
	}
	return RunReset(ctx, o, ResetDeps{Exec: host.DetachedExec{}, Root: "/"}, stdout, stderr)
}

func parseResetFlags(args []string, stderr io.Writer) (resetOptions, error) {
	flags := flag.NewFlagSet("reset", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o resetOptions
	flags.BoolVar(&o.yes, "yes", false, "remove k0s and the cluster state from this host")
	flags.BoolVar(&o.volumesOnly, "volumes-only", false, "only release the CephFS mounts and the RBD and NBD devices of guest volumes, keep k0s")
	flags.BoolVar(&o.unmountOnly, "unmount-only", false, "with --volumes-only: only unmount, keep the RBD and NBD devices (the shutdown of the host, when the monitors may be gone)")
	flags.BoolVar(&o.leftovers, "leftover-processes", false, "only at a shutdown or reboot, after k0s stopped (ExecStopPost of the k0s unit): kill the pod processes and containerd shims that outlived the graceful node shutdown; does nothing while systemd is not stopping")
	flags.DurationVar(&o.deviceTimeout, "device-timeout", 30*time.Second, "timeout of each unmount and unmap")
	flags.DurationVar(&o.k0sTimeout, "k0s-timeout", 10*time.Minute, "timeout of k0s stop and of k0s reset")
	flags.StringVar(&o.k0sBin, "k0s-bin", k0s.DefaultBinary, "k0s binary path")
	flags.Var(&o.wipeDisks, "wipe-disk", "after the reset, wipe this OSD disk for a new cluster (signatures, partition table and the BlueStore label copies at 0, 1, 10, 100 and 1000 GiB); repeat for each disk")
	flags.StringVar(&o.kubeletDir, "kubelet-root-dir", k0s.DefaultKubeletRootDir, "kubelet root directory that bedrock init and join gave k0s")
	if err := flags.Parse(args); err != nil {
		return o, err
	}
	if o.leftovers {
		if o.yes || o.volumesOnly || o.unmountOnly || len(o.wipeDisks) > 0 || flags.NArg() > 0 {
			fmt.Fprintln(stderr, "--leftover-processes takes no other flag")
			return o, fmt.Errorf("--leftover-processes with other flags")
		}
		return o, nil
	}
	if len(o.wipeDisks) > 0 && o.volumesOnly {
		fmt.Fprintln(stderr, "--wipe-disk needs a full reset, not --volumes-only")
		return o, fmt.Errorf("--wipe-disk with --volumes-only")
	}
	if o.unmountOnly && !o.volumesOnly {
		fmt.Fprintln(stderr, "--unmount-only needs --volumes-only")
		return o, fmt.Errorf("--unmount-only without --volumes-only")
	}
	if flags.NArg() > 0 || (!o.yes && !o.volumesOnly) {
		fmt.Fprintln(stderr, resetUsage)
		fmt.Fprintln(stderr, "bedrock reset removes k0s and the cluster state from this host: pass --yes")
		return o, fmt.Errorf("--yes is required")
	}
	return o, nil
}

// The leftovers of a shutdown get SIGTERM, and SIGKILL after
// leftoverTermWait. leftoverWait bounds it all: a process in the kernel (D
// state) does not die from SIGKILL, and the stop of the host must go on.
const (
	leftoverTermWait = 3 * time.Second
	leftoverWait     = 10 * time.Second
)

// RunLeftoverKill runs the leftover kill of a shutdown and reports it in the
// journal of the k0s unit.
func RunLeftoverKill(ctx context.Context, kill host.LeftoverKill, stdout, stderr io.Writer) int {
	report, err := kill.Run(ctx)
	if report.Skipped {
		fmt.Fprintf(stdout, "systemd is %s, not stopping: no leftover processes are killed\n", report.State)
		return 0
	}
	fmt.Fprintf(stdout, "shutdown: stopped %d leftover processes of the pods and k0s, %d of them with SIGKILL (%s)\n", len(report.Found), len(report.Killed), strings.Join(report.Cgroups, " "))
	if len(report.Left) > 0 {
		fmt.Fprintf(stderr, "still there after %s: %v\n", kill.Wait, report.Left)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// RunReset removes a host from its cluster without hanging on guest volumes.
// It releases the CephFS mounts and the RBD and NBD devices while k0s and the
// Ceph monitors still run, because k0s reset stops the network and Ceph
// first: a device that is still mapped or a CephFS mount that is still there
// then waits for ever, and k0s reset, a later sync and the shutdown hang.
func RunReset(ctx context.Context, o resetOptions, deps ResetDeps, stdout, stderr io.Writer) int {
	// Refuse a wrong disk before the reset changes anything.
	for _, disk := range o.wipeDisks {
		if err := host.CheckWipeable(ctx, deps.Exec, disk); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	volumes := host.VolumeRelease{Root: deps.Root, Exec: deps.Exec, Timeout: o.deviceTimeout, UnmountOnly: o.unmountOnly}
	release := func() bool {
		step(stdout, "releasing the CephFS mounts and the RBD and NBD devices of guest volumes")
		report, err := volumes.Release(ctx)
		for _, line := range report.Released {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		for _, line := range report.Failed {
			fmt.Fprintf(stderr, "    failed: %s\n", line)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return false
		}
		return len(report.Failed) == 0
	}
	released := release()
	if o.volumesOnly {
		if !released {
			return 1
		}
		return 0
	}
	k0sCall := func(args ...string) error {
		callCtx, cancel := context.WithTimeoutCause(ctx, o.k0sTimeout, fmt.Errorf("no end within %s", o.k0sTimeout))
		defer cancel()
		_, err := deps.Exec.Run(callCtx, o.k0sBin, args...)
		return err
	}
	step(stdout, "stopping the bedrock agent")
	agentCtx, cancel := context.WithTimeout(ctx, o.deviceTimeout)
	if _, err := deps.Exec.Run(agentCtx, "systemctl", "disable", "--now", "bedrock-agent.service"); err != nil {
		fmt.Fprintf(stderr, "    %v\n", err)
	}
	cancel()
	step(stdout, "removing bedrock-vip.service and bedrock-agent.service")
	unitsCtx, cancel := context.WithTimeout(ctx, o.deviceTimeout)
	if err := host.RemoveHostUnits(unitsCtx, deps.Exec, deps.Root); err != nil {
		fmt.Fprintf(stderr, "    %v\n", err)
	}
	cancel()
	step(stdout, "k0s stop")
	if err := k0sCall("stop"); err != nil {
		fmt.Fprintf(stderr, "    %v\n", err)
	}
	// k0s reset removes the k0s unit only when it ends. When it waits for a
	// device until its timeout, the host is rebooted, and an enabled unit
	// would start the controller of the old cluster again, with its etcd
	// data and without the Bedrock PKI that this command already removed.
	step(stdout, "disabling the k0s service")
	disableK0sUnits(ctx, deps, o.deviceTimeout, stderr)
	// kubelet can map a device again until k0s stops.
	if !release() {
		fmt.Fprintln(stderr, "some devices are still mapped: k0s reset can wait for them until its timeout")
	}
	step(stdout, "backing up and removing the Bedrock PKI and configuration")
	if err := resetBedrockState(deps.Root, time.Now(), stdout); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	step(stdout, "k0s reset")
	// Without --kubelet-root-dir, k0s reset cleans only the kubelet directory
	// under its data directory and keeps /var/lib/kubelet, with the kubelet
	// serving certificate of the old cluster CA: on a new cluster the API
	// server then refuses that kubelet for logs, exec and metrics.
	resetArgs := []string{"reset"}
	if o.kubeletDir != "" {
		resetArgs = append(resetArgs, "--kubelet-root-dir", o.kubeletDir)
	}
	if err := k0sCall(resetArgs...); err != nil {
		fmt.Fprintln(stderr, err)
		if ids, _ := volumes.RBDDevices(); len(ids) > 0 {
			fmt.Fprintf(stderr, "RBD devices still mapped: %v. The LVM filter of /etc/lvm/lvmlocal.conf keeps the shutdown from waiting for them\n", ids)
		}
		if mounts, _ := volumes.CephFSMounts(); len(mounts) > 0 {
			fmt.Fprintf(stderr, "CephFS mounts still there: %v. Do not run sync, umount or a disk wipe before the reboot: they wait for the gone Ceph cluster\n", mounts)
		}
		fmt.Fprintln(stderr, "the reset did not finish: reboot the host, then run bedrock reset --yes again. k0s is disabled and does not start at boot")
		return 1
	}
	step(stdout, "removing the OVN databases")
	removed, err := host.RemoveOVNDatabases(deps.Root)
	for _, path := range removed {
		fmt.Fprintf(stdout, "    %s\n", path)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	step(stdout, "removing the Open vSwitch database")
	removed, err = host.RemoveOVSDatabase(deps.Root)
	for _, path := range removed {
		fmt.Fprintf(stdout, "    %s\n", path)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	step(stdout, "removing the CNI configuration of multus and Fabric")
	removed, err = host.RemoveCNIConfig(deps.Root)
	for _, path := range removed {
		fmt.Fprintf(stdout, "    %s\n", path)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	step(stdout, "removing the Ceph monitor stores and Rook files in /var/lib/rook")
	if _, err := host.RemoveRookState(deps.Root); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	step(stdout, "removing the image archive in /var/lib/bedrock/images")
	if _, err := host.RemoveImageArchive(deps.Root); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	for _, disk := range o.wipeDisks {
		step(stdout, "wiping "+disk)
		done, err := host.WipeDisk(ctx, deps.Exec, disk)
		for _, line := range done {
			fmt.Fprintf(stdout, "    %s\n", line)
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	}
	fmt.Fprintln(stdout, "reset done: reboot the host before it joins a cluster again")
	return 0
}

// k0sUnits are the systemd units of k0s install controller and worker.
var k0sUnits = []string{"k0scontroller.service", "k0sworker.service"}

// disableK0sUnits disables the k0s units that exist, so a reboot before k0s
// reset ends does not start the old cluster.
func disableK0sUnits(ctx context.Context, deps ResetDeps, timeout time.Duration, stderr io.Writer) {
	for _, unit := range k0sUnits {
		if _, err := os.Stat(filepath.Join(deps.Root, "etc", "systemd", "system", unit)); err != nil {
			continue
		}
		unitCtx, cancel := context.WithTimeout(ctx, timeout)
		if _, err := deps.Exec.Run(unitCtx, "systemctl", "disable", unit); err != nil {
			fmt.Fprintf(stderr, "    %v\n", err)
		}
		cancel()
	}
}
