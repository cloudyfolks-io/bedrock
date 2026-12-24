// Package hostruntime keeps the files and rules of the host that the
// runtime of Bedrock needs: kernel modules, sysctls, the containerd
// configuration, the LVM filter and the tenant leg guard.
package hostruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

// ceph-csi opens encrypted volumes with dm_crypt from a container, which
// cannot load it.
var baselineModules = []string{"overlay", "br_netfilter", "kvm", "vhost_net", "dm_crypt"}

var baselineSysctls = map[string]string{
	"net.ipv4.ip_forward":                 "1",
	"net.bridge.bridge-nf-call-iptables":  "1",
	"net.bridge.bridge-nf-call-ip6tables": "1",
	"fs.inotify.max_user_instances":       "8192",
	"fs.inotify.max_user_watches":         "1048576",
	"vm.max_map_count":                    "262144",
}

// Config is what the Cluster asks of every managed host.
type Config struct {
	Modules           []string
	Sysctls           map[string]string
	ContainerdMirrors []host.Mirror
	TenantLegs        []platformv1.TenantLegSpec
}

func Render(cluster platformv1.Cluster) Config {
	config := Config{Modules: slices.Clone(baselineModules), Sysctls: maps.Clone(baselineSysctls)}
	if mirror := cluster.Spec.Registry.Mirror; mirror != "" {
		config.ContainerdMirrors = []host.Mirror{{Registry: "_default", Endpoint: mirror}}
	}
	for _, leg := range cluster.Spec.TenantLegs {
		config.TenantLegs = append(config.TenantLegs, *leg.DeepCopy())
	}
	return config
}

// Hash names the input of an apply: the configuration and the release of
// the agent, which decides what the files hold.
func (c Config) Hash(release string) string {
	// A Config holds only strings, so it always marshals.
	raw, _ := json.Marshal(struct {
		Release string
		Config  Config
	}{release, c})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
