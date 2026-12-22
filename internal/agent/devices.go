package agent

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/preflight"
)

// storageStatus probes the devices of spec.storage.devices like bedrock
// init does, so the operator gives Rook only a device without an old
// signature. A clean result is kept and never probed again: Rook writes
// BlueStore on the device once the operator gives it. Another result is
// probed again at each report, so a wiped device is seen. A device that
// left the spec leaves the status.
func storageStatus(ctx context.Context, deps Deps, current platformv1.Host) *platformv1.HostStorageStatus {
	paths := current.Spec.Storage.Devices
	if len(paths) == 0 {
		return nil
	}
	previous := map[string]platformv1.DeviceProbe{}
	if current.Status.Storage != nil {
		for _, probe := range current.Status.Storage.Devices {
			previous[probe.Path] = probe
		}
	}
	status := &platformv1.HostStorageStatus{Devices: make([]platformv1.DeviceProbe, 0, len(paths))}
	for _, path := range paths {
		old, known := previous[path]
		if known && preflight.CleanProbe(old) {
			status.Devices = append(status.Devices, old)
			continue
		}
		probe := bounded(ctx, deps.ProbeTimeout, func(probeCtx context.Context) platformv1.DeviceProbe { return probeDevice(probeCtx, deps, path) })
		if known && sameProbe(old, probe) {
			probe.ProbedAt = old.ProbedAt
		}
		status.Devices = append(status.Devices, probe)
	}
	return status
}

func probeDevice(ctx context.Context, deps Deps, path string) platformv1.DeviceProbe {
	probe := platformv1.DeviceProbe{Path: path, ProbedAt: metav1.NewTime(deps.Now())}
	// Rook takes a bare name such as sdb as /dev/sdb.
	target := path
	if !filepath.IsAbs(target) {
		target = filepath.Join("/dev", target)
	}
	device, err := host.ProbeDevice(ctx, deps.Exec, deps.stat(), target)
	if err != nil {
		probe.Error = err.Error()
		return probe
	}
	probe.Block, probe.Signature, probe.BlueStoreCopyAt = device.Block, device.Signature, device.BlueStoreCopyAt
	labelled, err := host.ProbeCephLabel(ctx, deps.Exec, device)
	if err != nil {
		probe.Error = err.Error()
		return probe
	}
	probe.CephFSID = labelled.CephFSID
	return probe
}

func sameProbe(a, b platformv1.DeviceProbe) bool {
	a.ProbedAt, b.ProbedAt = metav1.Time{}, metav1.Time{}
	return a == b
}

func (d Deps) stat() func(string) (fs.FileInfo, error) {
	if d.Stat != nil {
		return d.Stat
	}
	return os.Stat
}
