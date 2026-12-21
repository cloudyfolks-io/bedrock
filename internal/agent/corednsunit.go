package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

const (
	k0sControllerUnitFile = "etc/systemd/system/k0scontroller.service"
	k0sCoreDNSComponent   = "coredns"
	// k0sEndpointReconcilerComponent writes the API VIP into the kubernetes
	// Service. Without it each kube-apiserver writes its own address.
	k0sEndpointReconcilerComponent = "endpoint-reconciler"
)

var disabledComponentsFlag = regexp.MustCompile(`(--disable-components[= ])([A-Za-z0-9,-]+)`)

func withCoreDNSDisabled(unit string) (string, bool) {
	return withComponentDisabled(unit, k0sCoreDNSComponent)
}

func withComponentDisabled(unit, component string) (string, bool) {
	match := disabledComponentsFlag.FindStringSubmatchIndex(unit)
	if match == nil {
		return unit, false
	}
	components := unit[match[4]:match[5]]
	if slices.Contains(strings.Split(components, ","), component) {
		return unit, false
	}
	return unit[:match[5]] + "," + component + unit[match[5]:], true
}

// withDisabledComponents adds coredns and endpoint-reconciler to the
// --disable-components flag of the k0s controller unit.
func withDisabledComponents(unit string) (string, bool) {
	next, dns := withComponentDisabled(unit, k0sCoreDNSComponent)
	next, endpoints := withComponentDisabled(next, k0sEndpointReconcilerComponent)
	return next, dns || endpoints
}

func ensureCoreDNSDisabled(ctx context.Context, env StepEnv, service k0sService) (bool, error) {
	if service.Unit != k0sControllerUnit {
		return false, nil
	}
	path := filepath.Join(env.Deps.Root, k0sControllerUnitFile)
	current, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	next, changed := withDisabledComponents(string(current))
	if !changed {
		return false, nil
	}
	if _, err := host.ReplaceFile(path, next, 0o644); err != nil {
		return false, err
	}
	_, err = env.Deps.Exec.Run(ctx, "systemctl", "daemon-reload")
	return err == nil, err
}
