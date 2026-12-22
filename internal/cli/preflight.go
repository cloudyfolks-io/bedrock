package cli

import (
	"context"
	"fmt"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/preflight"
)

type preflightRun func(context.Context, host.Exec, host.Facts, []host.Device, platformv1.ClusterConfig, []string) []preflight.Result

func preflightResults(ctx context.Context, deps InitDeps, k0sClient k0s.Client, run preflightRun, facts host.Facts, cfg platformv1.ClusterConfig, supportedOS []string) ([]preflight.Result, error) {
	adopt := cfg.Spec.Storage.Adopt
	if adopt == nil {
		// A k0s that runs is kept, so its disks can already be OSDs of this
		// cluster. The operator checks the devices of every Host itself.
		var devices []host.Device
		if !k0sClient.Running(ctx) {
			var err error
			if devices, err = probeDevices(ctx, deps, cfg.Spec.Storage.Devices); err != nil {
				return nil, err
			}
		}
		return run(ctx, deps.Exec, facts, devices, cfg, supportedOS), nil
	}
	devices, err := probeAdoptDevices(ctx, deps, platformv1.AdoptHostDevices(adopt, facts.Hostname))
	if err != nil {
		return nil, err
	}
	adoptFacts, err := host.GatherAdopt(ctx, deps.Exec, deps.Root, adoptMonitors(*adopt, facts.Hostname))
	if err != nil {
		return nil, err
	}
	adoptFacts.K0sRunning = k0sClient.Running(ctx)
	results := run(ctx, deps.Exec, facts, devices, cfg, supportedOS)
	return append(results, preflight.AdoptChecks(*adopt, facts, adoptFacts)...), nil
}

func cpuManagerResults(ctx context.Context, deps InitDeps, k0sClient k0s.Client, facts host.Facts, kubelet kubeletValues) []preflight.Result {
	config := k0s.KubeletConfigFrom(kubelet)
	return preflight.CPUManagerChecks(deps.Root, facts.CPUs, config.CPUManager, []string{config.SystemCPU, config.KubeCPU}, k0sClient.Running(ctx))
}

func probeAdoptDevices(ctx context.Context, deps InitDeps, paths []string) ([]host.Device, error) {
	probed, err := probeDevices(ctx, deps, paths)
	if err != nil {
		return nil, err
	}
	devices := make([]host.Device, 0, len(probed))
	for _, device := range probed {
		labelled, err := host.ProbeCephLabel(ctx, deps.Exec, device)
		if err != nil {
			return nil, fmt.Errorf("probe %s: %w", device.Path, err)
		}
		devices = append(devices, labelled)
	}
	return devices, nil
}

func adoptMonitors(adopt platformv1.AdoptSpec, hostname string) []host.AdoptMonitor {
	var monitors []host.AdoptMonitor
	for _, monitor := range adopt.Monitors {
		if monitor.Node == hostname {
			monitors = append(monitors, host.AdoptMonitor{ID: monitor.ID, Address: monitor.Address})
		}
	}
	return monitors
}

func loadAdoptSpec(path string) (*platformv1.AdoptSpec, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	if cfg.Spec.Storage.Adopt == nil {
		return nil, fmt.Errorf("%s has no spec.storage.adopt", path)
	}
	return cfg.Spec.Storage.Adopt, nil
}
