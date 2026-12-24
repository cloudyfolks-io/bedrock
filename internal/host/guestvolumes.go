package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// DetachedExec runs a command and gives up waiting when the context ends.
// RealExec waits for the killed process, and a process that sits in an
// uninterruptible kernel call (D state, an RBD device whose Ceph cluster is
// gone) never exits. DetachedExec leaves such a process behind, so the caller
// can report it and go on.
type DetachedExec struct{}

func (DetachedExec) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return stdout.String(), fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), runError(ctx, err), strings.TrimSpace(stderr.String()))
		}
		return stdout.String(), nil
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		return "", fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), context.Cause(ctx))
	}
}

var (
	rbdDevice   = regexp.MustCompile(`^/dev/rbd[0-9]+(p[0-9]+)?$`)
	nbdDevice   = regexp.MustCompile(`^/dev/nbd[0-9]+(p[0-9]+)?$`)
	guestDevice = regexp.MustCompile(`^/(rbd|nbd)[0-9]+(p[0-9]+)?$`)
)

// VolumeRelease removes the CephFS mounts and the RBD and NBD devices of
// guest volumes from a host while its network and Ceph still work. Hosts have no rbd CLI, so the
// RBD devices go through /sys/bus/rbd. Every command has a timeout.
type VolumeRelease struct {
	Root    string
	Exec    Exec
	Timeout time.Duration
	// UnmountOnly keeps the RBD devices mapped, their loop devices attached
	// and the NBD servers running:
	// a host that shuts down may have lost its network to the monitors
	// already, and a force unmap then waits in the kernel for ever (D state).
	// The lazy unmounts need no cluster, and they keep systemd-shutdown from
	// waiting for the mounts.
	UnmountOnly bool
}

// VolumeReport lists what Release did and what it could not do.
type VolumeReport struct {
	Released []string
	Failed   []string
}

// Release force-unmounts the CephFS mounts, lazily unmounts the mounts of
// guest devices, detaches the loop devices that kubelet holds on them, removes
// the LUKS mappings of encrypted disks, force-unmaps the RBD devices and stops
// the servers of the NBD devices.
func (v VolumeRelease) Release(ctx context.Context) (VolumeReport, error) {
	var report VolumeReport
	cephfs, err := v.CephFSMounts()
	if err != nil {
		return report, err
	}
	for _, target := range cephfs {
		// -f aborts the requests that wait for the cluster (the kernel
		// calls umount_begin), -l detaches the mount even when a process
		// still has a file open. Without it a CephFS kernel mount outlives
		// the monitors: k0s reset times out and the next sync or umount
		// waits for ever in wait_caps_flush (D state).
		v.run(ctx, &report, "unmount CephFS "+target, "umount", "-f", "-l", target)
	}
	mounts, err := v.guestMounts()
	if err != nil {
		return report, err
	}
	for _, target := range mounts {
		v.run(ctx, &report, "unmount "+target, "umount", "-l", target)
	}
	if v.UnmountOnly {
		return report, nil
	}
	loops, err := v.guestLoops()
	if err != nil {
		return report, err
	}
	for _, loop := range loops {
		v.run(ctx, &report, "detach "+loop, "losetup", "-d", loop)
	}
	mappings, err := v.luksMappings()
	if err != nil {
		return report, err
	}
	for _, name := range slices.Sorted(maps.Values(mappings)) {
		// --force takes the table away from a mapping that is still open, so
		// that the RBD device below it comes free.
		v.run(ctx, &report, "remove the mapping "+name, "dmsetup", "remove", "--force", name)
	}
	rbds, err := v.RBDDevices()
	if err != nil {
		return report, err
	}
	remove := filepath.Join(v.Root, "sys", "bus", "rbd", "remove_single_major")
	if _, err := os.Stat(remove); err != nil {
		remove = filepath.Join(v.Root, "sys", "bus", "rbd", "remove")
	}
	for _, id := range rbds {
		// "force" unmaps a device that is still open, as rbd unmap -o force does.
		v.run(ctx, &report, "unmap /dev/rbd"+id, "sh", "-c", `printf '%s force' "$1" > "$2"`, "sh", id, remove)
	}
	nbds, err := v.nbdServers()
	if err != nil {
		return report, err
	}
	for _, device := range slices.Sorted(maps.Keys(nbds)) {
		v.run(ctx, &report, "stop the server of "+device, "kill", "-TERM", nbds[device])
	}
	return report, nil
}

func (v VolumeRelease) run(ctx context.Context, report *VolumeReport, what, name string, args ...string) {
	callCtx, cancel := context.WithTimeoutCause(ctx, v.Timeout, fmt.Errorf("no answer within %s", v.Timeout))
	defer cancel()
	if _, err := v.Exec.Run(callCtx, name, args...); err != nil {
		report.Failed = append(report.Failed, fmt.Sprintf("%s: %v", what, err))
		return
	}
	report.Released = append(report.Released, what)
}

// RBDDevices lists the ids of the mapped RBD devices.
func (v VolumeRelease) RBDDevices() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(v.Root, "sys", "bus", "rbd", "devices"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.Name())
	}
	slices.Sort(ids)
	return ids, nil
}

// ceph-csi names the LUKS mapping of an encrypted RBD volume after the volume.
const luksMapping = "luks-rbd-"

// luksMappings maps each device-mapper device of an encrypted guest volume,
// as dm-<n>, to its name.
func (v VolumeRelease) luksMappings() (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Join(v.Root, "sys", "block"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mappings := map[string]string{}
	for _, entry := range entries {
		name, err := os.ReadFile(filepath.Join(v.Root, "sys", "block", entry.Name(), "dm", "name"))
		if err != nil {
			continue
		}
		if mapping := strings.TrimSpace(string(name)); strings.HasPrefix(mapping, luksMapping) {
			mappings[entry.Name()] = mapping
		}
	}
	return mappings, nil
}

// guestMounts lists the mount points of RBD and NBD devices and of the LUKS
// mappings on them, also the bind
// mounts of their device files that kubelet makes for block volumes. A mount
// comes before the mounts that it is under.
func (v VolumeRelease) guestMounts() ([]string, error) {
	mappings, err := v.luksMappings()
	if err != nil {
		return nil, err
	}
	file, err := os.Open(filepath.Join(v.Root, "proc", "self", "mountinfo"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var targets []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		separator := slices.Index(fields, "-")
		if separator < 5 || separator+2 >= len(fields) {
			continue
		}
		root, target, fstype, source := fields[3], fields[4], fields[separator+1], fields[separator+2]
		_, mapped := mappings[strings.TrimPrefix(root, "/")]
		if rbdDevice.MatchString(source) || nbdDevice.MatchString(source) || strings.HasPrefix(source, "/dev/mapper/"+luksMapping) ||
			(fstype == "devtmpfs" && (guestDevice.MatchString(root) || mapped)) {
			targets = append(targets, unescapeMount(target))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(targets, func(a, b string) int { return strings.Compare(b, a) })
	return slices.Compact(targets), nil
}

// CephFS kernel and ceph-fuse mounts of the host, the volume mounts of
// pods and the hot-plug staging mounts of VMs alike. A mount comes before
// the mounts that it is under.
func (v VolumeRelease) CephFSMounts() ([]string, error) {
	file, err := os.Open(filepath.Join(v.Root, "proc", "self", "mountinfo"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var targets []string
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		separator := slices.Index(fields, "-")
		if separator < 5 || separator+1 >= len(fields) {
			continue
		}
		if fstype := fields[separator+1]; fstype == "ceph" || fstype == "fuse.ceph-fuse" {
			targets = append(targets, unescapeMount(fields[4]))
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(targets, func(a, b string) int { return strings.Compare(b, a) })
	return slices.Compact(targets), nil
}

func unescapeMount(path string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(path)
}

// guestLoops lists the loop devices whose backing file is an RBD or NBD
// device, or a LUKS mapping.
func (v VolumeRelease) guestLoops() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(v.Root, "sys", "block"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	mappings, err := v.luksMappings()
	if err != nil {
		return nil, err
	}
	var loops []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "loop") {
			continue
		}
		backing, err := os.ReadFile(filepath.Join(v.Root, "sys", "block", entry.Name(), "loop", "backing_file"))
		if err != nil {
			continue
		}
		file := strings.TrimSuffix(strings.TrimSpace(string(backing)), " (deleted)")
		_, mapped := mappings[strings.TrimPrefix(file, "/dev/")]
		if mapped || rbdDevice.MatchString(file) || nbdDevice.MatchString(file) || strings.HasPrefix(file, "/dev/mapper/"+luksMapping) {
			loops = append(loops, "/dev/"+entry.Name())
		}
	}
	return loops, nil
}

// nbdServers maps each connected NBD device to the pid of its server
// (rbd-nbd in the CSI node plugin). Without the server the kernel fails the
// I/O of the device instead of waiting for it.
func (v VolumeRelease) nbdServers() (map[string]string, error) {
	entries, err := os.ReadDir(filepath.Join(v.Root, "sys", "block"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	servers := map[string]string{}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "nbd") {
			continue
		}
		pid, err := os.ReadFile(filepath.Join(v.Root, "sys", "block", entry.Name(), "pid"))
		if err != nil || strings.TrimSpace(string(pid)) == "" {
			continue
		}
		servers["/dev/"+entry.Name()] = strings.TrimSpace(string(pid))
	}
	return servers, nil
}
