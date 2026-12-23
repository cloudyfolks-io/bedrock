package preflight

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/cephx"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const (
	minFreeBytes      = 20 << 30
	minFreeAdoptBytes = 100 << 30
	rookConfigPath    = hostpaths.RookDataDir + "/rook-ceph/rook-ceph.config"
)

var (
	monitorPorts   = []int{3300, 6789}
	cephSignatures = []string{host.SignatureBlueStore, host.SignatureLVM}
)

type Result struct {
	Name    string
	Fatal   bool
	OK      bool
	Message string
}

func Run(ctx context.Context, e host.Exec, facts host.Facts, devices []host.Device, cfg platformv1.ClusterConfig, supportedOS []string) []Result {
	// The first host has no peer yet: probe the path to the gateway of the
	// management network, the first switch hop.
	iface := cfg.Spec.Network.ManagementInterface
	results := checks(facts, devices, cfg, supportedOS, vipCheck(cfg.Spec.API.VIP, facts.DefaultIP), vipFreeCheck(ctx, e, cfg.Spec.API.VIP), pathMTUCheck(ctx, e, iface, managementGateway(ctx, e, iface)))
	return append(results, nftResults(ctx, e, cfg)...)
}

// RunJoin probes the path MTU to the API VIP, which a controller of the
// cluster holds: the path that etcd, the kubelet and Geneve take.
func RunJoin(ctx context.Context, e host.Exec, facts host.Facts, devices []host.Device, cfg platformv1.ClusterConfig, supportedOS []string) []Result {
	results := checks(facts, devices, cfg, supportedOS, vipCheck(cfg.Spec.API.VIP, facts.DefaultIP), pathMTUCheck(ctx, e, cfg.Spec.Network.ManagementInterface, cfg.Spec.API.VIP))
	return append(results, nftResults(ctx, e, cfg)...)
}

// nftResults refuses a host without nft when the cluster guards tenant legs:
// Bedrock installs no packages, and the guard is nftables rules.
func nftResults(ctx context.Context, e host.Exec, cfg platformv1.ClusterConfig) []Result {
	if len(cfg.Spec.Network.TenantLegs) == 0 {
		return nil
	}
	_, err := e.Run(ctx, "nft", "--version")
	return []Result{check("nftables", true, err == nil, "nft does not run and spec.network.tenantLegs is set: install the package nftables (apt-get install nftables on Ubuntu and Debian, dnf install nftables on Fedora and the RHEL family, zypper install nftables on SLES and openSUSE)")}
}

func checks(facts host.Facts, devices []host.Device, cfg platformv1.ClusterConfig, supportedOS []string, vipResults ...Result) []Result {
	osKey := host.OSKey(facts.OSID, facts.OSVersionID)
	minFree := minFreeFor(cfg)
	results := []Result{
		check("root", true, facts.Root, "run as root"),
		check("systemd", true, facts.Systemd, "systemd is required"),
		check("arch", true, facts.Arch == "amd64" || facts.Arch == "arm64", fmt.Sprintf("unsupported architecture %s", facts.Arch)),
		check("os", true, slices.Contains(supportedOS, osKey), fmt.Sprintf("%s is not in the supported list %v", osKey, supportedOS)),
		check("cgroup-v2", true, facts.CgroupV2, "cgroup v2 is required"),
		check("swap", true, len(facts.Swaps) == 0, swapMessage(facts.Swaps)),
		check("kvm", false, facts.KVM, "/dev/kvm not found, virtual machines will not start on this host"),
		check("ntp", true, facts.NTPSynced, ntpMessage),
		check("disk", false, facts.FreeVarLibBytes >= minFree, fmt.Sprintf("%d GiB free on /var/lib, at least %d GiB recommended", facts.FreeVarLibBytes>>30, minFree>>30)),
		check("management-interface", true, slices.Contains(facts.Interfaces, cfg.Spec.Network.ManagementInterface), fmt.Sprintf("interface %s not found", cfg.Spec.Network.ManagementInterface)),
		managementProviderCheck(facts, cfg),
		hostnameCheck(facts.Hostname),
		clusterNetworksCheck(facts.DefaultIP, config.NetworksOf(cfg)),
		check("management-route", false, managementRoute(facts, cfg), fmt.Sprintf("the default route is on %s, not on the management interface %s; traffic to networks without a route on %s, such as NTP, DNS and the registry, leaves through %s", facts.DefaultInterface, cfg.Spec.Network.ManagementInterface, cfg.Spec.Network.ManagementInterface, facts.DefaultInterface)),
		check("firewall", false, len(facts.Firewalls) == 0, fmt.Sprintf("%s is active; open the ports in docs/install-datacenter.md between the hosts or the joins and Ceph fail", strings.Join(facts.Firewalls, " and "))),
	}
	results = append(results, vipResults...)
	results = append(results, cephxKernelResults(cfg, facts)...)
	results = append(results, check("iommu", false, facts.IOMMUGroups > 0, "no IOMMU groups found, hardware passthrough will not work"))
	for _, device := range devices {
		results = append(results, deviceCheck(device, adoptedFSID(cfg)))
	}
	return results
}

// managementProviderCheck refuses a management interface that Fabric would
// take into the OVS bridge of a provider network, also through the VLAN and
// bond relations of this host that the names do not show.
func managementProviderCheck(facts host.Facts, cfg platformv1.ClusterConfig) Result {
	err := config.ManagementProviderConflict(cfg.Spec.Network.ManagementInterface, cfg.Spec.Network.Fabric.ProviderNetworks, facts.InterfaceLowers)
	if err != nil {
		return Result{Name: "management-provider", Fatal: true, Message: err.Error()}
	}
	return Result{Name: "management-provider", Fatal: true, OK: true}
}

// hostnameCheck refuses a host name that cannot be a Node name. The kubelet
// registers the lowercase host name, and every host needs its own.
func hostnameCheck(hostname string) Result {
	if hostname == "localhost" || strings.HasPrefix(hostname, "localhost.") {
		return Result{Name: "hostname", Fatal: true, Message: fmt.Sprintf("host name %q is not unique, set a unique name with hostnamectl set-hostname", hostname)}
	}
	if errs := validation.IsDNS1123Subdomain(hostname); len(errs) > 0 {
		return Result{Name: "hostname", Fatal: true, Message: fmt.Sprintf("host name %q is not a valid Node name: %s; set one with hostnamectl set-hostname", hostname, strings.Join(errs, "; "))}
	}
	return Result{Name: "hostname", Fatal: true, OK: true}
}

// clusterNetworksCheck refuses a host whose address is inside the pod,
// service or join network of the cluster: pods could not reach it.
func clusterNetworksCheck(address string, networks config.Networks) Result {
	if network, inside := networks.Containing(address); inside {
		return Result{Name: "cluster-networks", Fatal: true, Message: fmt.Sprintf("host address %s is inside the %s network %s of the cluster (%s); give the host an address outside them, or choose other networks in spec.network.fabric before the install", address, network.Name, network.CIDR, networks)}
	}
	return Result{Name: "cluster-networks", Fatal: true, OK: true}
}

// managementRoute is true when the default route uses the management
// interface. k0s picks the API and etcd peer address, and
// the kubelet its node address, from the default route.
func managementRoute(facts host.Facts, cfg platformv1.ClusterConfig) bool {
	iface := cfg.Spec.Network.ManagementInterface
	return iface == "" || facts.DefaultInterface == iface
}

func swapMessage(swaps []string) string {
	var zram, others []string
	for _, device := range swaps {
		if strings.HasPrefix(device, "/dev/zram") {
			zram = append(zram, device)
		} else {
			others = append(others, device)
		}
	}
	var fixes []string
	if len(others) > 0 {
		fixes = append(fixes, fmt.Sprintf("%s: run swapoff and remove its entry from /etc/fstab", strings.Join(others, ", ")))
	}
	if len(zram) > 0 {
		fixes = append(fixes, fmt.Sprintf("%s: run swapoff and disable the zram swap service that creates it, for example the zram generator or zram tools unit", strings.Join(zram, ", ")))
	}
	return "swap is active, " + strings.Join(fixes, "; ")
}

func cephxKernelResults(cfg platformv1.ClusterConfig, facts host.Facts) []Result {
	if cfg.Spec.Storage.CephxCipher != cephx.Aes256k {
		return nil
	}
	problem := cephx.KernelProblem(facts.Hostname, facts.Kernel)
	return []Result{check("cephx-kernel", true, problem == "", problem)}
}

func minFreeFor(cfg platformv1.ClusterConfig) uint64 {
	if cfg.Spec.Storage.Adopt == nil {
		return minFreeBytes
	}
	return minFreeAdoptBytes
}

func adoptedFSID(cfg platformv1.ClusterConfig) string {
	if cfg.Spec.Storage.Adopt == nil {
		return ""
	}
	return cfg.Spec.Storage.Adopt.FSID
}

// ntpMessage says how to fix an unsynchronized clock. The check is fatal:
// Ceph monitors refuse a clock skew (MON_CLOCK_SKEW), and a host that
// boots without a reachable time source keeps it (S1-A H-ntp).
const ntpMessage = "the clock is not synchronized with NTP (timedatectl reports NTPSynchronized=no), and Ceph monitors refuse a clock skew; " +
	"configure chrony or systemd-timesyncd with a time source that the host reaches over the management network or its own route, not through the cluster network, " +
	"wait until 'timedatectl show -p NTPSynchronized --value' prints yes, and run the command again"

func check(name string, fatal, ok bool, message string) Result {
	if ok {
		return Result{Name: name, Fatal: fatal, OK: true}
	}
	return Result{Name: name, Fatal: fatal, Message: message}
}

func vipCheck(vip, nodeIP string) Result {
	addr, err := netip.ParseAddr(vip)
	if err != nil || !addr.Is4() {
		return Result{Name: "vip", Fatal: true, Message: fmt.Sprintf("vip %q is not an IPv4 address", vip)}
	}
	if vip == nodeIP {
		return Result{Name: "vip", Fatal: true, Message: "vip must differ from the node address"}
	}
	return Result{Name: "vip", Fatal: true, OK: true}
}

func vipFreeCheck(ctx context.Context, e host.Exec, vip string) Result {
	assigned, err := host.HasAddress(ctx, e, vip)
	if err != nil {
		return Result{Name: "vip-free", Fatal: true, Message: err.Error()}
	}
	if assigned {
		return Result{Name: "vip-free", Fatal: true, OK: true}
	}
	_, err = e.Run(ctx, "ping", "-c", "1", "-W", "1", vip)
	var exit *host.ExitError
	switch {
	case err == nil:
		return Result{Name: "vip-free", Fatal: true, Message: fmt.Sprintf("vip %s already answers to ping, choose a free address", vip)}
	case errors.As(err, &exit):
		return Result{Name: "vip-free", Fatal: true, OK: true}
	default:
		return Result{Name: "vip-free", Fatal: true, Message: fmt.Sprintf("cannot probe vip %s: %v", vip, err)}
	}
}

func deviceCheck(device host.Device, adoptFSID string) Result {
	name := "device-" + device.Path
	if problem := DeviceProblem(device, adoptFSID); problem != "" {
		return Result{Name: name, Fatal: true, Message: problem}
	}
	return Result{Name: name, Fatal: true, OK: true}
}

// DeviceProblem says why the device cannot become an OSD, or "" when it
// can: a device with a signature or a copy of a BlueStore label is refused,
// unless it holds a Ceph label of storage.adopt.fsid. bedrock init checks
// its devices with it, the operator the devices that the agent probed.
func DeviceProblem(device host.Device, adoptFSID string) string {
	labelled := adoptFSID != "" && slices.Contains(cephSignatures, device.Signature) && device.CephFSID != ""
	switch {
	case !device.Block:
		return "not a block device"
	case labelled && device.CephFSID != adoptFSID:
		return fmt.Sprintf("Ceph label fsid %s does not match storage.adopt.fsid", device.CephFSID)
	case device.Signature != "" && !labelled:
		return fmt.Sprintf("has a %s signature, wipe it first", device.Signature)
	case device.Signature == "" && device.BlueStoreCopyAt != "":
		return fmt.Sprintf("has a copy of a BlueStore label at %s that wipefs and sgdisk do not remove, and Rook would skip the disk as an OSD of another Ceph cluster: zero the first MiB at 0, 1, 10, 100 and 1000 GiB (see docs/install-datacenter.md, step 1)", device.BlueStoreCopyAt)
	}
	return ""
}

// ProbedDevice is the device that the agent reported in a probe.
func ProbedDevice(probe platformv1.DeviceProbe) host.Device {
	return host.Device{Path: probe.Path, Block: probe.Block, Signature: probe.Signature, CephFSID: probe.CephFSID, BlueStoreCopyAt: probe.BlueStoreCopyAt}
}

// CleanProbe tells whether the probe found a device that any cluster may
// take: a block device without a signature or a copy of a BlueStore label.
func CleanProbe(probe platformv1.DeviceProbe) bool {
	return probe.Error == "" && DeviceProblem(ProbedDevice(probe), "") == ""
}

func AdoptChecks(adopt platformv1.AdoptSpec, facts host.Facts, adoptFacts host.AdoptFacts) []Result {
	inList := slices.ContainsFunc(adopt.Hosts, func(h platformv1.AdoptHost) bool { return h.Node == facts.Hostname })
	results := []Result{check("adopt-node", true, inList, fmt.Sprintf("this host is %s, storage.adopt.hosts names no such node", facts.Hostname))}
	if !inList {
		return results
	}
	results = append(results, check("adopt-k0s", true, !adoptFacts.K0sRunning || adoptFacts.BedrockInstalled, "k0s runs but this host is no Bedrock install; stop and reset the old cluster first"))
	for _, monitor := range adopt.Monitors {
		if monitor.Node == facts.Hostname {
			results = append(results, monitorChecks(adopt.FSID, monitor, adoptFacts)...)
		}
	}
	return results
}

func monitorChecks(fsid string, monitor platformv1.AdoptMonitor, adoptFacts host.AdoptFacts) []Result {
	prefix := "adopt-mon-" + monitor.ID + "-"
	results := []Result{
		check(prefix+"store", true, adoptFacts.MonStores[monitor.ID], fmt.Sprintf("%s/mon-%s/data/store.db not found", hostpaths.RookDataDir, monitor.ID)),
		check(prefix+"address", true, adoptFacts.MonAddresses[monitor.ID], fmt.Sprintf("monitor address %s is not an address of this host", monitor.Address)),
		check(prefix+"config", true, adoptFacts.ConfigFSID == fsid, configMessage(fsid, adoptFacts.ConfigFSID)),
	}
	if adoptFacts.K0sRunning && adoptFacts.BedrockInstalled {
		return results
	}
	for _, port := range monitorPorts {
		results = append(results, check(fmt.Sprintf("%sport-%d", prefix, port), true, !slices.Contains(adoptFacts.ListeningPorts, port), fmt.Sprintf("TCP port %d is in use, stop the old monitor first", port)))
	}
	return results
}

func configMessage(want, got string) string {
	if got == "" {
		return rookConfigPath + " has no fsid"
	}
	return fmt.Sprintf("%s has fsid %s, storage.adopt.fsid is %s", rookConfigPath, got, want)
}

func Blocked(results []Result) bool {
	for _, r := range results {
		if r.Fatal && !r.OK {
			return true
		}
	}
	return false
}

func Format(results []Result) string {
	var b strings.Builder
	for _, r := range results {
		switch {
		case r.OK:
			fmt.Fprintf(&b, "[ok] %s\n", r.Name)
		case r.Fatal:
			fmt.Fprintf(&b, "[fail] %s: %s\n", r.Name, r.Message)
		default:
			fmt.Fprintf(&b, "[warn] %s: %s\n", r.Name, r.Message)
		}
	}
	return b.String()
}
