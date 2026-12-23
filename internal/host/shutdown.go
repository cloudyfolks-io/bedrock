package host

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// KubeletConfigDir holds the kubelet configuration drop-ins of Bedrock. The
// kubelet reads it with --config-dir, after the configuration that k0s
// writes, which turns the graceful node shutdown off (shutdownGracePeriod 0s).
const KubeletConfigDir = hostpaths.KubeletConfigDir

// VolumesUnitName releases the Ceph volumes of the host when it stops.
const VolumesUnitName = hostpaths.VolumesUnit

// The kubelet stops the pods of the host when it shuts down or reboots: the
// other pods first, then the critical ones (node-critical and
// cluster-critical priority, such as the CSI node plugins and the network)
// for the last 20 s. virt-launcher shuts its guest down within its part.
const kubeletShutdownDropIn = `# Written by Bedrock: graceful node shutdown. A plain reboot or power-off
# stops the pods, so their CephFS mounts and RBD devices go away while the
# network and the Ceph monitors still answer.
apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
shutdownGracePeriod: 60s
shutdownGracePeriodCriticalPods: 20s
`

// The kubelet takes a delay inhibitor lock for its grace period; logind
// limits such a lock to InhibitDelayMaxSec. Ubuntu's
// unattended-upgrades-logind-maxdelay.conf sets 30 s and sorts after the
// 99-kubelet.conf that the kubelet writes, so this file sorts after both.
const logindShutdownDropIn = `# Written by Bedrock: room for the graceful node shutdown of the kubelet (60 s).
[Login]
InhibitDelayMaxSec=90
`

// The last resort: when a stop hangs anyway, a hardware watchdog resets the
// host after 3 minutes instead of the default 10. Without a watchdog device
// the setting does nothing.
const systemShutdownDropIn = `# Written by Bedrock: reset the host through the hardware watchdog when a
# reboot or power-off hangs for 3 minutes.
[Manager]
RebootWatchdogSec=3min
`

// volumesUnit stops before k0s (it is ordered after it) and lazily unmounts
// the CephFS mounts and the mounts of RBD and NBD devices that the kubelet
// could not tear down within its grace period, for example a hot-plugged
// Volume of a VM. The kubelet stops Open vSwitch and the CSI node plugins in
// its last 20 s, so the monitors may be out of reach already: the unit does
// not unmap (a force unmap would wait in the kernel for ever). Without it,
// systemd-shutdown waits for these mounts for many minutes.
const volumesUnit = `[Unit]
Description=Bedrock: release the Ceph volumes of the host before k0s and the network stop
After=network-online.target ` + hostpaths.ControllerUnit + ` ` + hostpaths.WorkerUnit + ` ` + hostpaths.AgentUnit + `
Wants=network-online.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/true
ExecStop=` + hostpaths.BedrockBinary + ` reset --volumes-only --unmount-only --device-timeout 10s
TimeoutStopSec=60
KillMode=process

[Install]
WantedBy=multi-user.target
`

// k0sShutdownDropIn kills, after k0s stopped at a shutdown or reboot, the
// pod processes and shims that outlived the graceful node shutdown (see
// LeftoverKill). systemd-shutdown would otherwise wait 90 s for them before
// it kills them anyway. The network is still up then: bedrock-volumes stopped
// before k0s, and the network stops after it. The leading "-" keeps the stop
// of k0s good when the command fails.
const k0sShutdownDropIn = `# Written by Bedrock: at a shutdown or reboot, kill the pod processes and
# containerd shims that outlived the graceful node shutdown once k0s stopped,
# so that systemd-shutdown does not wait 90 s for them. Does nothing at a
# restart of k0s.
[Service]
ExecStopPost=-` + LeftoverKillCommand + `
`

// LeftoverKillCommand is the ExecStopPost of the k0s units.
const LeftoverKillCommand = hostpaths.BedrockBinary + " reset --leftover-processes"

// k0sShutdownDropInPaths are the drop-ins of both k0s units; a drop-in of a
// unit that the host does not have does nothing.
func k0sShutdownDropInPaths(root string) []string {
	paths := make([]string, 0, len(k0sUnits))
	for _, unit := range k0sUnits {
		paths = append(paths, filepath.Join(root, hostpaths.SystemdUnitDir, unit+".d", "zz-bedrock-shutdown.conf"))
	}
	return paths
}

func kubeletShutdownPath(root string) string {
	return filepath.Join(root, KubeletConfigDir, "50-graceful-shutdown.conf")
}

func logindShutdownPath(root string) string {
	return filepath.Join(root, hostpaths.LogindDropInDir, "zz-bedrock-graceful-shutdown.conf")
}

func systemShutdownPath(root string) string {
	return filepath.Join(root, hostpaths.SystemDropInDir, "bedrock-shutdown-watchdog.conf")
}

func volumesUnitPath(root string) string {
	return filepath.Join(root, hostpaths.SystemdUnitDir, VolumesUnitName)
}

// writeIfChanged writes content to path when it differs and says whether it
// wrote.
func writeIfChanged(path, content string) (bool, error) {
	current, err := os.ReadFile(path)
	if err == nil && bytes.Equal(current, []byte(content)) {
		return false, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(path, []byte(content), 0o644)
}

// EnsureGracefulShutdown sets the host up so that a plain reboot or
// power-off does not hang: the kubelet drop-in for the graceful node
// shutdown (the kubelet needs --config-dir=KubeletConfigDir, see
// k0s.KubeletArgs), the logind delay it needs, the unit that releases the
// Ceph volumes before k0s and the network stop, the k0s drop-in that kills
// what outlived the kubelet's part, and the shutdown watchdog. It restarts
// logind only when its file changed, reloads systemd only when a unit file
// changed, and starts the unit. k0s needs no restart for its drop-in.
func EnsureGracefulShutdown(ctx context.Context, e Exec, root string) error {
	if _, err := writeIfChanged(kubeletShutdownPath(root), kubeletShutdownDropIn); err != nil {
		return err
	}
	if _, err := writeIfChanged(systemShutdownPath(root), systemShutdownDropIn); err != nil {
		return err
	}
	logind, err := writeIfChanged(logindShutdownPath(root), logindShutdownDropIn)
	if err != nil {
		return err
	}
	if logind {
		// logind reads its configuration only when it starts. The sessions
		// stay.
		if _, err := e.Run(ctx, "systemctl", "try-restart", "systemd-logind.service"); err != nil {
			return err
		}
	}
	dropIns, err := writeK0sShutdownDropIns(root)
	if err != nil {
		return err
	}
	unit, err := writeIfChanged(volumesUnitPath(root), volumesUnit)
	if err != nil {
		return err
	}
	if !unit && !dropIns {
		return nil
	}
	if _, err := e.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if !unit {
		return nil
	}
	_, err = e.Run(ctx, "systemctl", "enable", "--now", VolumesUnitName)
	return err
}

func writeK0sShutdownDropIns(root string) (bool, error) {
	written := false
	for _, path := range k0sShutdownDropInPaths(root) {
		changed, err := writeIfChanged(path, k0sShutdownDropIn)
		if err != nil {
			return false, err
		}
		written = written || changed
	}
	return written, nil
}

// EnsureK0sShutdownDropIn writes the k0s drop-in of EnsureGracefulShutdown
// on a host with a k0s unit and reloads systemd when it changed. The agent
// runs it when it starts: the upgrade of a worker updates k0s before the
// agent, so the K0sReconfigure path of the new agent does not run there.
func EnsureK0sShutdownDropIn(ctx context.Context, e Exec, root string) error {
	present := false
	for _, unit := range k0sUnits {
		if _, err := os.Stat(filepath.Join(root, hostpaths.SystemdUnitDir, unit)); err == nil {
			present = true
		}
	}
	if !present {
		return nil
	}
	changed, err := writeK0sShutdownDropIns(root)
	if err != nil || !changed {
		return err
	}
	_, err = e.Run(ctx, "systemctl", "daemon-reload")
	return err
}

// removeGracefulShutdown takes the files of EnsureGracefulShutdown off a host
// that leaves its cluster. The unit is disabled without a stop: reset
// releases the volumes itself.
func removeGracefulShutdown(ctx context.Context, e Exec, root string) error {
	var errs []error
	if _, err := os.Stat(volumesUnitPath(root)); err == nil {
		if _, err := e.Run(ctx, "systemctl", "disable", VolumesUnitName); err != nil {
			errs = append(errs, err)
		}
	}
	paths := append([]string{volumesUnitPath(root), kubeletShutdownPath(root), logindShutdownPath(root), systemShutdownPath(root)}, k0sShutdownDropInPaths(root)...)
	for _, path := range paths {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
