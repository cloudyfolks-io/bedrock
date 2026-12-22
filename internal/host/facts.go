package host

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type Facts struct {
	Hostname         string
	OSID             string
	OSVersionID      string
	Arch             string
	CPUs             int
	Kernel           string
	Root             bool
	Systemd          bool
	CgroupV2         bool
	KVM              bool
	NTPSynced        bool
	DefaultInterface string
	DefaultIP        string
	Interfaces       []string
	FreeVarLibBytes  uint64
	IOMMUGroups      int
	Swaps            []string
	Firewalls        []string
	// InterfaceLowers maps an interface to the devices under it: the
	// parent of a VLAN interface, the members of a bond
	// (/sys/class/net/<name>/lower_*).
	InterfaceLowers map[string][]string
}

type route struct {
	Dev string `json:"dev"`
}

type link struct {
	Name string `json:"ifname"`
}

type addrInfo struct {
	Family    string `json:"family"`
	Local     string `json:"local"`
	PrefixLen int    `json:"prefixlen"`
}

type addrEntry struct {
	AddrInfo []addrInfo `json:"addr_info"`
}

func Gather(ctx context.Context, e Exec, root string, freeBytes func(string) (uint64, error), uid int) (Facts, error) {
	id, version, err := ReadOSRelease(filepath.Join(root, "etc", "os-release"))
	if err != nil {
		return Facts{}, err
	}
	iface, err := defaultInterface(ctx, e)
	if err != nil {
		return Facts{}, err
	}
	ip, err := primaryAddress(ctx, e, iface)
	if err != nil {
		return Facts{}, err
	}
	links, err := interfaces(ctx, e)
	if err != nil {
		return Facts{}, err
	}
	ntp, err := e.Run(ctx, "timedatectl", "show", "-p", "NTPSynchronized", "--value")
	if err != nil {
		return Facts{}, err
	}
	hostname, err := e.Run(ctx, "hostname")
	if err != nil {
		return Facts{}, err
	}
	free, err := freeBytes(filepath.Join(root, "var", "lib"))
	if err != nil {
		return Facts{}, err
	}
	swaps, err := readSwaps(filepath.Join(root, "proc", "swaps"))
	if err != nil {
		return Facts{}, err
	}
	return Facts{
		Hostname:         strings.ToLower(strings.TrimSpace(hostname)),
		OSID:             id,
		OSVersionID:      version,
		Arch:             runtime.GOARCH,
		CPUs:             runtime.NumCPU(),
		Kernel:           kernelRelease(root),
		Root:             uid == 0,
		Systemd:          exists(filepath.Join(root, "run", "systemd", "system")),
		CgroupV2:         exists(filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers")),
		KVM:              exists(filepath.Join(root, "dev", "kvm")),
		NTPSynced:        strings.TrimSpace(ntp) == "yes",
		DefaultInterface: iface,
		DefaultIP:        ip,
		Interfaces:       links,
		InterfaceLowers:  interfaceLowers(root, links),
		FreeVarLibBytes:  free,
		IOMMUGroups:      countEntries(filepath.Join(root, "sys", "kernel", "iommu_groups")),
		Swaps:            swaps,
		Firewalls:        activeFirewalls(ctx, e, root),
	}, nil
}

// interfaceLowers reads the lower devices of each interface from sysfs.
func interfaceLowers(root string, links []string) map[string][]string {
	lowers := map[string][]string{}
	for _, name := range links {
		entries, err := os.ReadDir(filepath.Join(root, "sys", "class", "net", name))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if lower, ok := strings.CutPrefix(entry.Name(), "lower_"); ok {
				lowers[name] = append(lowers[name], lower)
			}
		}
	}
	return lowers
}

// activeFirewalls names the host firewalls that filter incoming traffic.
// ufw counts when /etc/ufw/ufw.conf enables it; its unit is active on a
// stock Ubuntu host even when ufw is off.
func activeFirewalls(ctx context.Context, e Exec, root string) []string {
	var active []string
	if raw, err := os.ReadFile(filepath.Join(root, "etc", "ufw", "ufw.conf")); err == nil {
		for _, line := range strings.Split(string(raw), "\n") {
			key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
			if ok && key == "ENABLED" && strings.EqualFold(strings.Trim(value, "\"' "), "yes") {
				active = append(active, "ufw")
			}
		}
	}
	if _, err := e.Run(ctx, "firewall-cmd", "--state"); err == nil {
		active = append(active, "firewalld")
	}
	return active
}

func readSwaps(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read swaps: %w", err)
	}
	var devices []string
	for i, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if i > 0 && len(fields) > 0 {
			devices = append(devices, fields[0])
		}
	}
	return devices, nil
}

func kernelRelease(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "proc", "sys", "kernel", "osrelease"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func countEntries(path string) int {
	entries, err := os.ReadDir(path)
	if err != nil {
		return 0
	}
	return len(entries)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func ReadOSRelease(path string) (id, versionID string, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", "", fmt.Errorf("read os-release: %w", err)
	}
	defer file.Close()
	values := map[string]string{}
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, ok := strings.Cut(scanner.Text(), "=")
		if !ok {
			continue
		}
		values[key] = strings.Trim(value, "\"'")
	}
	return values["ID"], values["VERSION_ID"], scanner.Err()
}

func defaultInterface(ctx context.Context, e Exec) (string, error) {
	out, err := e.Run(ctx, "ip", "-json", "route", "show", "default")
	if err != nil {
		return "", err
	}
	var routes []route
	if err := json.Unmarshal([]byte(out), &routes); err != nil {
		return "", fmt.Errorf("parse default route: %w", err)
	}
	if len(routes) == 0 || routes[0].Dev == "" {
		return "", fmt.Errorf("no default route")
	}
	return routes[0].Dev, nil
}

func primaryAddress(ctx context.Context, e Exec, iface string) (string, error) {
	out, err := e.Run(ctx, "ip", "-json", "-4", "addr", "show", "dev", iface)
	if err != nil {
		return "", err
	}
	var entries []addrEntry
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		return "", fmt.Errorf("parse addresses: %w", err)
	}
	for _, entry := range entries {
		for _, info := range entry.AddrInfo {
			if info.Family == "inet" && info.Local != "" {
				return info.Local, nil
			}
		}
	}
	return "", fmt.Errorf("no IPv4 address on %s", iface)
}

const hostPrefixLen = 32

func InterfaceCIDR(ctx context.Context, e Exec, iface string) (string, error) {
	info, err := networkAddress(ctx, e, iface, "")
	if err != nil {
		return "", fmt.Errorf("%w and the management network is ambiguous: set managementCIDR", err)
	}
	return maskedAddress(info, iface)
}

// InterfaceAddress returns the IPv4 address of iface in the network cidr, or
// the address of the one network of iface when cidr is empty. A host address
// (/32), such as the API VIP, does not count.
func InterfaceAddress(ctx context.Context, e Exec, iface, cidr string) (string, error) {
	info, err := networkAddress(ctx, e, iface, cidr)
	if err != nil {
		return "", err
	}
	return info.Local, nil
}

func networkAddress(ctx context.Context, e Exec, iface, cidr string) (addrInfo, error) {
	var network netip.Prefix
	if cidr != "" {
		var err error
		if network, err = netip.ParsePrefix(cidr); err != nil {
			return addrInfo{}, fmt.Errorf("network %q: %w", cidr, err)
		}
	}
	out, err := e.Run(ctx, "ip", "-json", "-4", "addr", "show", "dev", iface)
	if err != nil {
		return addrInfo{}, err
	}
	var entries []addrEntry
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		return addrInfo{}, fmt.Errorf("parse addresses: %w", err)
	}
	var found []addrInfo
	for _, entry := range entries {
		for _, info := range entry.AddrInfo {
			if info.Family != "inet" || info.Local == "" || info.PrefixLen == hostPrefixLen {
				continue
			}
			if addr, err := netip.ParseAddr(info.Local); cidr != "" && (err != nil || !network.Contains(addr)) {
				continue
			}
			found = append(found, info)
		}
	}
	if len(found) != 1 && cidr != "" {
		return addrInfo{}, fmt.Errorf("%s has %d IPv4 addresses in %s", iface, len(found), cidr)
	}
	if len(found) != 1 {
		return addrInfo{}, fmt.Errorf("%s has %d IPv4 networks", iface, len(found))
	}
	return found[0], nil
}

func maskedAddress(info addrInfo, iface string) (string, error) {
	addr, err := netip.ParseAddr(info.Local)
	if err != nil || info.PrefixLen < 1 || info.PrefixLen > 32 {
		return "", fmt.Errorf("address %s/%d on %s is not usable", info.Local, info.PrefixLen, iface)
	}
	return netip.PrefixFrom(addr, info.PrefixLen).Masked().String(), nil
}

func HasAddress(ctx context.Context, e Exec, ip string) (bool, error) {
	out, err := e.Run(ctx, "ip", "-json", "addr")
	if err != nil {
		return false, err
	}
	var entries []addrEntry
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		return false, fmt.Errorf("parse addresses: %w", err)
	}
	for _, entry := range entries {
		for _, info := range entry.AddrInfo {
			if info.Local == ip {
				return true, nil
			}
		}
	}
	return false, nil
}

func interfaces(ctx context.Context, e Exec) ([]string, error) {
	out, err := e.Run(ctx, "ip", "-json", "link", "show")
	if err != nil {
		return nil, err
	}
	var links []link
	if err := json.Unmarshal([]byte(out), &links); err != nil {
		return nil, fmt.Errorf("parse links: %w", err)
	}
	names := make([]string, 0, len(links))
	for _, l := range links {
		names = append(names, l.Name)
	}
	return names, nil
}

func OSKey(id, versionID string) string {
	major, _, _ := strings.Cut(versionID, ".")
	switch id {
	case "rhel", "debian":
		return id + "-" + major
	case "centos":
		return "centos-stream-" + major
	case "sles":
		return "sles-" + major
	}
	return id + "-" + versionID
}
