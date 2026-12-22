package hostruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

type Deps struct {
	Exec host.Exec
	Root string
}

type step struct {
	name string
	run  func(ctx context.Context, deps Deps, config Config) (string, error)
}

const (
	StateApplied = "Applied"
	StateFailed  = "Failed"
	StateSkipped = "Skipped"
)

func modulesStep(ctx context.Context, deps Deps, config Config) (string, error) {
	content := strings.Join(config.Modules, "\n")
	if content != "" {
		content += "\n"
	}
	if err := writeFile(filepath.Join(deps.Root, hostpaths.ModulesLoadDir, "bedrock.conf"), content); err != nil {
		return "", err
	}
	var failures []string
	for _, module := range config.Modules {
		if _, err := deps.Exec.Run(ctx, "modprobe", module); err != nil {
			failures = append(failures, module+": "+err.Error())
		}
	}
	if len(failures) > 0 {
		return "", errors.New(strings.Join(failures, "; "))
	}
	return "", nil
}

func sysctlsStep(ctx context.Context, deps Deps, config Config) (string, error) {
	keys := make([]string, 0, len(config.Sysctls))
	for key := range config.Sysctls {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, key := range keys {
		b.WriteString(key + " = " + config.Sysctls[key] + "\n")
	}
	path := filepath.Join(deps.Root, hostpaths.SysctlDir, "90-bedrock.conf")
	if err := writeFile(path, b.String()); err != nil {
		return "", err
	}
	_, err := deps.Exec.Run(ctx, "sysctl", "-p", path)
	return "", err
}

func mirrorsStep(_ context.Context, deps Deps, config Config) (string, error) {
	return "", host.EnsureMirrors(deps.Root, config.ContainerdMirrors)
}

func devicesStep(_ context.Context, deps Deps, _ Config) (string, error) {
	return "", host.EnsureDeviceOwnership(deps.Root)
}

func lvmFilterStep(_ context.Context, deps Deps, _ Config) (string, error) {
	skipped, err := host.EnsureLVMFilter(deps.Root)
	if err == nil && skipped != "" {
		return skipped, errSkipped
	}
	return "", err
}

func appArmorStep(ctx context.Context, deps Deps, _ Config) (string, error) {
	loaded, err := host.EnsureContainerdAppArmor(ctx, deps.Exec, deps.Root)
	if err == nil && !loaded {
		return "apparmor not enabled", errSkipped
	}
	return "", err
}

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}
