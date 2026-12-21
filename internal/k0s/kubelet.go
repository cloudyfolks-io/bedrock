package k0s

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

const (
	nodeStatusUpdateFlag  = "--node-status-update-frequency=4s"
	reservedMemoryDivisor = 8
)

// kubeletConfigDirFlag reads the drop-ins of host.KubeletConfigDir, which
// turn the graceful node shutdown on.
const kubeletConfigDirFlag = "--config-dir=" + host.KubeletConfigDir

type KubeletConfig struct {
	SystemMemory string
	KubeMemory   string
	SystemCPU    string
	KubeCPU      string
	EvictMemory  string
	EvictNodefs  string
	EvictImagefs string
	MaxPods      int64
	ResolverFile string
}

var KubeletSettingKeys = []string{
	settings.KubeletSystemReservedMemory,
	settings.KubeletKubeReservedMemory,
	settings.KubeletSystemReservedCPU,
	settings.KubeletKubeReservedCPU,
	settings.KubeletEvictionMemory,
	settings.KubeletEvictionNodefs,
	settings.KubeletEvictionImagefs,
	settings.KubeletMaxPods,
	settings.KubeletResolverFile,
}

// HostKubeletSettingsFile keeps the kubelet settings that bedrock join was
// given with --kubelet-setting, relative to the root. They belong to this
// host only, so they are not cluster Settings: the agent lays them over the
// Settings of the cluster each time it writes the kubelet flags (K0sUpdate,
// K0sReconfigure), and an upgrade keeps them. bedrock reset removes the file.
const HostKubeletSettingsFile = "etc/bedrock/kubelet-settings.json"

// WriteHostKubeletSettings records the join-time kubelet settings of the host.
func WriteHostKubeletSettings(root string, values map[string]string) error {
	if err := validHostKubeletSettings(values); err != nil {
		return err
	}
	data, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(root, HostKubeletSettingsFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadHostKubeletSettings returns the join-time kubelet settings of the host,
// nil when the host has none. A file that cannot be read or holds an unknown
// key or a bad value is an error: dropping it would silently change the
// reservations of the host.
func ReadHostKubeletSettings(root string) (map[string]string, error) {
	path := filepath.Join(root, HostKubeletSettingsFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var values map[string]string
	if err := json.Unmarshal(data, &values); err != nil {
		return nil, fmt.Errorf("read the host kubelet settings /%s: %w", HostKubeletSettingsFile, err)
	}
	if err := validHostKubeletSettings(values); err != nil {
		return nil, fmt.Errorf("host kubelet settings /%s: %w", HostKubeletSettingsFile, err)
	}
	return values, nil
}

func validHostKubeletSettings(values map[string]string) error {
	for key, value := range values {
		if !slices.Contains(KubeletSettingKeys, key) {
			return fmt.Errorf("unknown kubelet setting %q", key)
		}
		definition, _ := settings.Lookup(key)
		if err := definition.Validate(value); err != nil {
			return fmt.Errorf("kubelet setting %s: %w", key, err)
		}
	}
	return nil
}

// WithHostKubeletSettings lays the non-empty host values over the values of
// the cluster.
func WithHostKubeletSettings(cluster, hostValues map[string]string) map[string]string {
	out := make(map[string]string, len(cluster)+len(hostValues))
	for key, value := range cluster {
		out[key] = value
	}
	for key, value := range hostValues {
		if value != "" {
			out[key] = value
		}
	}
	return out
}

func KubeletConfigFrom(values map[string]string) KubeletConfig {
	get := func(key string) string { return settings.OrDefault(values[key], key) }
	maxPods, err := strconv.ParseInt(get(settings.KubeletMaxPods), 10, 32)
	if err != nil {
		maxPods = 0
	}
	return KubeletConfig{
		SystemMemory: get(settings.KubeletSystemReservedMemory),
		KubeMemory:   get(settings.KubeletKubeReservedMemory),
		SystemCPU:    get(settings.KubeletSystemReservedCPU),
		KubeCPU:      get(settings.KubeletKubeReservedCPU),
		EvictMemory:  get(settings.KubeletEvictionMemory),
		EvictNodefs:  get(settings.KubeletEvictionNodefs),
		EvictImagefs: get(settings.KubeletEvictionImagefs),
		MaxPods:      maxPods,
		ResolverFile: get(settings.KubeletResolverFile),
	}
}

func cappedQuantity(value string, nodeMemory int64) string {
	if nodeMemory <= 0 {
		return value
	}
	quantity, err := resource.ParseQuantity(value)
	if err != nil {
		return value
	}
	limit := nodeMemory / reservedMemoryDivisor
	if quantity.Value() <= limit {
		return value
	}
	return resource.NewQuantity(limit, resource.BinarySI).String()
}

func capEviction(value string, nodeMemory int64) string {
	if strings.HasSuffix(value, "%") {
		return value
	}
	return cappedQuantity(value, nodeMemory)
}

func KubeletArgs(r KubeletConfig, nodeMemory int64) []string {
	eviction := strings.Join([]string{
		"memory.available<" + capEviction(r.EvictMemory, nodeMemory),
		"nodefs.available<" + r.EvictNodefs,
		"nodefs.inodesFree<5%",
		"imagefs.available<" + r.EvictImagefs,
	}, ",")
	args := []string{
		nodeStatusUpdateFlag,
		kubeletConfigDirFlag,
		"--system-reserved=cpu=" + r.SystemCPU + ",memory=" + cappedQuantity(r.SystemMemory, nodeMemory),
		"--kube-reserved=cpu=" + r.KubeCPU + ",memory=" + cappedQuantity(r.KubeMemory, nodeMemory),
		"--eviction-hard=" + eviction,
	}
	if r.MaxPods > 0 {
		args = append(args, "--max-pods="+strconv.FormatInt(r.MaxPods, 10))
	}
	if r.ResolverFile != "" {
		args = append(args, "--resolv-conf="+r.ResolverFile)
	}
	return args
}

func NodeMemory(root string) int64 {
	text, err := os.ReadFile(filepath.Join(root, "proc", "meminfo"))
	if err != nil {
		return 0
	}
	bytes, err := inventory.ParseMeminfo(string(text))
	if err != nil {
		return 0
	}
	return bytes
}

func InstallKubeletArgs(root string, values map[string]string) ([]string, error) {
	config := KubeletConfigFrom(values)
	if config.ResolverFile != "" {
		definition, _ := settings.Lookup(settings.KubeletResolverFile)
		if err := definition.Validate(config.ResolverFile); err != nil {
			return nil, fmt.Errorf("kubelet resolver file: %w", err)
		}
		name := filepath.Join(root, strings.TrimPrefix(config.ResolverFile, "/"))
		info, err := os.Stat(name)
		if err != nil {
			return nil, fmt.Errorf("check the kubelet resolver file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("the kubelet resolver file %s is not a regular file", config.ResolverFile)
		}
	}
	return KubeletArgs(config, NodeMemory(root)), nil
}

func UnitEscape(arg string) string {
	return strings.ReplaceAll(arg, "%", "%%")
}
