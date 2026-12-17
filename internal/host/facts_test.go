package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const osRelease = "NAME=\"Ubuntu\"\nID=ubuntu\nVERSION_ID=\"24.04\"\nPRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\n"

func fakeRoot(t *testing.T, kvm bool) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"etc", "sys/fs/cgroup", "dev", "run/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "etc", "os-release"), []byte(osRelease), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sys", "fs", "cgroup", "cgroup.controllers"), []byte("cpu memory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if kvm {
		if err := os.WriteFile(filepath.Join(root, "dev", "kvm"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func fakeIP() *FakeExec {
	return &FakeExec{Responses: map[string]string{
		"ip -json route show default":                 `[{"dst":"default","gateway":"10.0.10.1","dev":"bond0.10","protocol":"static"}]`,
		"ip -json -4 addr show dev bond0.10":          `[{"ifname":"bond0.10","addr_info":[{"family":"inet","local":"10.0.10.11","prefixlen":24}]}]`,
		"ip -json link show":                          `[{"ifname":"lo"},{"ifname":"bond0"},{"ifname":"bond0.10"}]`,
		"timedatectl show -p NTPSynchronized --value": "yes\n",
		"hostname": "host-01\n",
	}}
}

func TestGather(t *testing.T) {
	root := fakeRoot(t, true)
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if facts.OSID != "ubuntu" || facts.OSVersionID != "24.04" || !facts.Root || !facts.Systemd || !facts.CgroupV2 || !facts.KVM || !facts.NTPSynced {
		t.Fatalf("facts %+v", facts)
	}
	if facts.DefaultInterface != "bond0.10" || facts.DefaultIP != "10.0.10.11" || len(facts.Interfaces) != 3 || facts.FreeVarLibBytes != 50<<30 || facts.Hostname != "host-01" {
		t.Fatalf("facts %+v", facts)
	}
}

func TestGatherLowersTheHostname(t *testing.T) {
	root := fakeRoot(t, true)
	e := fakeIP()
	e.Responses["hostname"] = "Host-01.Example\n"
	facts, err := Gather(context.Background(), e, root, func(string) (uint64, error) { return 1, nil }, 0)
	if err != nil || facts.Hostname != "host-01.example" {
		t.Fatalf("hostname %q err %v", facts.Hostname, err)
	}
}

func TestGatherWithoutKVMAndNotRoot(t *testing.T) {
	root := fakeRoot(t, false)
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 1, nil }, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if facts.KVM || facts.Root {
		t.Fatalf("facts %+v", facts)
	}
}

func TestGatherCountsIOMMUGroups(t *testing.T) {
	root := fakeRoot(t, true)
	for _, group := range []string{"0", "1"} {
		if err := os.MkdirAll(filepath.Join(root, "sys", "kernel", "iommu_groups", group), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if facts.IOMMUGroups != 2 {
		t.Fatalf("iommu groups %d", facts.IOMMUGroups)
	}
}

func TestGatherWithoutIOMMU(t *testing.T) {
	root := fakeRoot(t, true)
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if facts.IOMMUGroups != 0 {
		t.Fatalf("iommu groups %d", facts.IOMMUGroups)
	}
}

func TestGatherListsSwapDevices(t *testing.T) {
	root := fakeRoot(t, true)
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	swaps := "Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n/swap.img                               file\t\t8388604\t\t0\t\t-2\n/dev/zram0                              partition\t4194300\t\t0\t\t100\n"
	if err := os.WriteFile(filepath.Join(root, "proc", "swaps"), []byte(swaps), 0o644); err != nil {
		t.Fatal(err)
	}
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.Swaps) != 2 || facts.Swaps[0] != "/swap.img" || facts.Swaps[1] != "/dev/zram0" {
		t.Fatalf("swaps %v", facts.Swaps)
	}
}

func TestGatherWithoutSwap(t *testing.T) {
	root := fakeRoot(t, true)
	if err := os.MkdirAll(filepath.Join(root, "proc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "swaps"), []byte("Filename\t\t\t\tType\t\tSize\t\tUsed\t\tPriority\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.Swaps) != 0 {
		t.Fatalf("swaps %v", facts.Swaps)
	}
}

func TestGatherWithoutProcSwapsMeansNoSwap(t *testing.T) {
	root := fakeRoot(t, true)
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts.Swaps) != 0 {
		t.Fatalf("swaps %v", facts.Swaps)
	}
}

func TestGatherFailsWhenProcSwapsCannotBeRead(t *testing.T) {
	root := fakeRoot(t, true)
	if err := os.MkdirAll(filepath.Join(root, "proc", "swaps"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err == nil || !strings.Contains(err.Error(), "swaps") {
		t.Fatalf("err %v", err)
	}
}

func TestOSKey(t *testing.T) {
	cases := map[[2]string]string{
		{"ubuntu", "24.04"}: "ubuntu-24.04",
		{"ubuntu", "26.04"}: "ubuntu-26.04",
		{"debian", "13"}:    "debian-13",
		{"fedora", "43"}:    "fedora-43",
		{"rhel", "9.4"}:     "rhel-9",
		{"centos", "10"}:    "centos-stream-10",
		{"sles", "16.0"}:    "sles-16",
		{"arch", ""}:        "arch-",
	}
	for in, want := range cases {
		if got := OSKey(in[0], in[1]); got != want {
			t.Fatalf("OSKey(%q,%q)=%q want %q", in[0], in[1], got, want)
		}
	}
}

func TestGatherReadsTheKernelRelease(t *testing.T) {
	root := fakeRoot(t, true)
	if err := os.MkdirAll(filepath.Join(root, "proc", "sys", "kernel"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "sys", "kernel", "osrelease"), []byte("6.8.0-45-generic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	facts, err := Gather(context.Background(), fakeIP(), root, func(string) (uint64, error) { return 50 << 30, nil }, 0)
	if err != nil {
		t.Fatal(err)
	}
	if facts.Kernel != "6.8.0-45-generic" {
		t.Fatalf("kernel %q", facts.Kernel)
	}
}

func TestInterfaceCIDRMasksTheAddress(t *testing.T) {
	got, err := InterfaceCIDR(context.Background(), fakeIP(), "bond0.10")
	if err != nil || got != "10.0.10.0/24" {
		t.Fatalf("cidr %q err %v", got, err)
	}
}

func TestInterfaceCIDRNeedsAPrefixLength(t *testing.T) {
	exec := &FakeExec{Responses: map[string]string{"ip -json -4 addr show dev eth0": `[{"addr_info":[{"family":"inet","local":"10.0.10.11"}]}]`}}
	if got, err := InterfaceCIDR(context.Background(), exec, "eth0"); err == nil {
		t.Fatalf("cidr %q without a prefix length", got)
	}
}

func addrExec(addrs string) *FakeExec {
	return &FakeExec{Responses: map[string]string{"ip -json -4 addr show dev eth0": `[{"addr_info":[` + addrs + `]}]`}}
}

func TestInterfaceCIDRIgnoresHostAddresses(t *testing.T) {
	exec := addrExec(`{"family":"inet","local":"192.168.5.15","prefixlen":24},{"family":"inet","local":"192.168.5.250","prefixlen":32}`)
	got, err := InterfaceCIDR(context.Background(), exec, "eth0")
	if err != nil || got != "192.168.5.0/24" {
		t.Fatalf("cidr %q err %v", got, err)
	}
}

func TestInterfaceCIDRRefusesSeveralNetworks(t *testing.T) {
	exec := addrExec(`{"family":"inet","local":"10.0.10.11","prefixlen":24},{"family":"inet","local":"10.0.20.11","prefixlen":24}`)
	_, err := InterfaceCIDR(context.Background(), exec, "eth0")
	if err == nil || !strings.Contains(err.Error(), "managementCIDR") {
		t.Fatalf("err %v", err)
	}
}

func TestInterfaceCIDRRefusesOnlyHostAddresses(t *testing.T) {
	exec := addrExec(`{"family":"inet","local":"10.0.10.10","prefixlen":32}`)
	_, err := InterfaceCIDR(context.Background(), exec, "eth0")
	if err == nil || !strings.Contains(err.Error(), "managementCIDR") {
		t.Fatalf("err %v", err)
	}
}

func TestGatherFindsActiveFirewalls(t *testing.T) {
	root := fakeRoot(t, true)
	e := fakeIP()
	facts, err := Gather(context.Background(), e, root, func(string) (uint64, error) { return 1, nil }, 0)
	if err != nil || len(facts.Firewalls) != 0 {
		t.Fatalf("no firewall: %v %v", facts.Firewalls, err)
	}
	if err := os.MkdirAll(filepath.Join(root, "etc", "ufw"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc", "ufw", "ufw.conf"), []byte("# comment\nENABLED=no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if facts, _ := Gather(context.Background(), e, root, func(string) (uint64, error) { return 1, nil }, 0); len(facts.Firewalls) != 0 {
		t.Fatalf("a disabled ufw is no firewall: %v", facts.Firewalls)
	}
	if err := os.WriteFile(filepath.Join(root, "etc", "ufw", "ufw.conf"), []byte("ENABLED=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.Responses["firewall-cmd --state"] = "running\n"
	facts, err = Gather(context.Background(), e, root, func(string) (uint64, error) { return 1, nil }, 0)
	if err != nil || strings.Join(facts.Firewalls, ",") != "ufw,firewalld" {
		t.Fatalf("firewalls %v %v", facts.Firewalls, err)
	}
}

func TestInterfaceAddressIgnoresTheVIP(t *testing.T) {
	exec := addrExec(`{"family":"inet","local":"192.168.5.250","prefixlen":32},{"family":"inet","local":"192.168.5.15","prefixlen":24}`)
	if got, err := InterfaceAddress(context.Background(), exec, "eth0", ""); err != nil || got != "192.168.5.15" {
		t.Fatalf("address %q err %v", got, err)
	}
}

func TestInterfaceAddressPicksTheManagementNetwork(t *testing.T) {
	exec := addrExec(`{"family":"inet","local":"10.0.20.11","prefixlen":24},{"family":"inet","local":"10.0.10.11","prefixlen":24}`)
	if got, err := InterfaceAddress(context.Background(), exec, "eth0", "10.0.10.0/24"); err != nil || got != "10.0.10.11" {
		t.Fatalf("address %q err %v", got, err)
	}
	if got, err := InterfaceAddress(context.Background(), exec, "eth0", ""); err == nil {
		t.Fatalf("two networks without managementCIDR: %q", got)
	}
	if got, err := InterfaceAddress(context.Background(), exec, "eth0", "10.0.30.0/24"); err == nil {
		t.Fatalf("no address in the management network: %q", got)
	}
}
