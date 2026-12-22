package preflight

import (
	"context"
	"errors"
	"strings"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func goodFacts() host.Facts {
	return host.Facts{Hostname: "node-1", OSID: "ubuntu", OSVersionID: "24.04", Arch: "amd64", Root: true, Systemd: true, CgroupV2: true, KVM: true, NTPSynced: true, DefaultInterface: "bond0", DefaultIP: "10.0.10.11", Interfaces: []string{"lo", "bond0"}, FreeVarLibBytes: 100 << 30, IOMMUGroups: 1}
}

func goodConfig() platformv1.ClusterConfig {
	var cfg platformv1.ClusterConfig
	cfg.Spec.API = platformv1.APISpec{VIP: "10.0.10.10", VIPMode: "arp"}
	cfg.Spec.Network.ManagementInterface = "bond0"
	cfg.Spec.Storage.Devices = []string{"/dev/sdb"}
	return cfg
}

func goodExec() *host.FakeExec {
	e := &host.FakeExec{
		Responses: map[string]string{"ip -json addr": `[{"addr_info":[{"family":"inet","local":"10.0.10.11"}]}]`},
		Errors:    map[string]error{"ping -c 1 -W 1 10.0.10.10": &host.ExitError{Code: 1}},
	}
	goodPath(e, "10.0.10.1")
	return e
}

// goodPath answers the path MTU probes from bond0 (MTU 9000) to target.
func goodPath(e *host.FakeExec, target string) {
	e.Responses["ip -json link show dev bond0"] = `[{"ifname":"bond0","mtu":9000}]`
	e.Responses["ip -json route show default dev bond0"] = `[{"dst":"default","gateway":"10.0.10.1","dev":"bond0"}]`
	e.Responses["ping -c 1 -W 1 -I bond0 "+target] = ""
	e.Responses["ping -M do -s 8972 -c 3 -W 1 -I bond0 "+target] = ""
}

func TestRunAllGood(t *testing.T) {
	results := Run(context.Background(), goodExec(), goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	if Blocked(results) {
		t.Fatalf("unexpected block: %s", Format(results))
	}
	for _, r := range results {
		if !r.OK {
			t.Fatalf("result not ok: %+v", r)
		}
	}
}

func TestRunFatalFailures(t *testing.T) {
	facts := goodFacts()
	facts.Root = false
	facts.OSID = "gentoo"
	facts.Interfaces = []string{"lo"}
	cfg := goodConfig()
	cfg.Spec.API.VIP = "10.0.10.11"
	e := &host.FakeExec{Responses: map[string]string{"ip -json addr": `[{"addr_info":[{"family":"inet","local":"10.0.10.11"}]}]`}}
	results := Run(context.Background(), e, facts, []host.Device{{Path: "/dev/sdb", Block: true, Signature: "ext4"}}, cfg, []string{"ubuntu-24.04"})
	if !Blocked(results) {
		t.Fatal("expected block")
	}
	failed := map[string]bool{}
	for _, r := range results {
		if !r.OK && r.Fatal {
			failed[r.Name] = true
		}
	}
	for _, name := range []string{"root", "os", "management-interface", "vip", "device-/dev/sdb"} {
		if !failed[name] {
			t.Fatalf("expected %s to fail: %s", name, Format(results))
		}
	}
}

func TestRunSwapBlocksAndNamesTheDevice(t *testing.T) {
	facts := goodFacts()
	facts.Swaps = []string{"/swap.img"}
	results := Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	if !Blocked(results) {
		t.Fatal("swap must block")
	}
	out := Format(results)
	for _, want := range []string{"[fail] swap:", "/swap.img", "swapoff", "/etc/fstab"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in %s", want, out)
		}
	}
}

func TestRunSwapMessageFitsTheDeviceKind(t *testing.T) {
	zram := swapMessage([]string{"/dev/zram0"})
	if !strings.Contains(zram, "zram") || strings.Contains(zram, "/etc/fstab") {
		t.Fatalf("zram message %q", zram)
	}
	file := swapMessage([]string{"/swap.img"})
	if !strings.Contains(file, "/etc/fstab") || strings.Contains(file, "zram") {
		t.Fatalf("file message %q", file)
	}
	both := swapMessage([]string{"/dev/zram0", "/swap.img"})
	if !strings.Contains(both, "zram") || !strings.Contains(both, "/etc/fstab") {
		t.Fatalf("mixed message %q", both)
	}
}

func TestRunUbuntu2604IsSupported(t *testing.T) {
	facts := goodFacts()
	facts.OSVersionID = "26.04"
	results := Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-26.04"})
	if Blocked(results) {
		t.Fatalf("unexpected block: %s", Format(results))
	}
}

func TestRunWarningsDoNotBlock(t *testing.T) {
	facts := goodFacts()
	facts.KVM = false
	facts.FreeVarLibBytes = 1 << 30
	facts.IOMMUGroups = 0
	results := Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	if Blocked(results) {
		t.Fatalf("warnings must not block: %s", Format(results))
	}
	out := Format(results)
	if !strings.Contains(out, "[warn] kvm") || !strings.Contains(out, "[warn] disk") || !strings.Contains(out, "[warn] iommu") {
		t.Fatalf("format %s", out)
	}
}

// S1-A H-ntp: a host without a time source gave MON_CLOCK_SKEW after a
// reboot. init and join refuse an unsynchronized clock and say how to fix it.
func TestRunAndRunJoinRefuseAnUnsynchronizedClock(t *testing.T) {
	facts := goodFacts()
	facts.NTPSynced = false
	for name, run := range map[string]func(context.Context, host.Exec, host.Facts, []host.Device, platformv1.ClusterConfig, []string) []Result{"init": Run, "join": RunJoin} {
		results := run(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"})
		if !Blocked(results) {
			t.Fatalf("%s: an unsynchronized clock must block: %s", name, Format(results))
		}
		out := Format(results)
		if !strings.Contains(out, "[fail] ntp: the clock is not synchronized with NTP") || !strings.Contains(out, "timedatectl show -p NTPSynchronized --value") {
			t.Fatalf("%s: format %s", name, out)
		}
	}
}

func TestRunNonBlockDevice(t *testing.T) {
	results := Run(context.Background(), goodExec(), goodFacts(), []host.Device{{Path: "/dev/sdb", Block: false}}, goodConfig(), []string{"ubuntu-24.04"})
	if !Blocked(results) {
		t.Fatal("non-block device must block")
	}
}

func TestRunVIPFreeFailsWhenVIPAnswersPing(t *testing.T) {
	e := &host.FakeExec{
		Responses: map[string]string{
			"ip -json addr":             "[]",
			"ping -c 1 -W 1 10.0.10.10": "",
		},
	}
	results := Run(context.Background(), e, goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	if !Blocked(results) {
		t.Fatal("expected block when the vip already answers to ping")
	}
	for _, r := range results {
		if r.Name == "vip-free" && !r.OK {
			return
		}
	}
	t.Fatalf("expected vip-free to fail: %s", Format(results))
}

func TestRunVIPFreeSkippedWhenAlreadyAssignedToThisHost(t *testing.T) {
	e := &host.FakeExec{
		Responses: map[string]string{"ip -json addr": `[{"addr_info":[{"family":"inet","local":"10.0.10.10"}]}]`},
	}
	results := Run(context.Background(), e, goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	if Blocked(results) {
		t.Fatalf("must not block when the vip is already on this host: %s", Format(results))
	}
}

func TestRunVIPFreeFailsWhenPingCannotRun(t *testing.T) {
	e := &host.FakeExec{
		Responses: map[string]string{"ip -json addr": "[]"},
		Errors:    map[string]error{"ping -c 1 -W 1 10.0.10.10": errors.New("exec: ping: not found")},
	}
	results := Run(context.Background(), e, goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
	for _, r := range results {
		if r.Name == "vip-free" && !r.OK && strings.Contains(r.Message, "cannot probe") {
			return
		}
	}
	t.Fatalf("expected vip-free to fail when ping cannot run: %s", Format(results))
}

func TestRunJoinAcceptsAVIPThatAnswersPing(t *testing.T) {
	e := &host.FakeExec{
		Responses: map[string]string{
			"ip -json addr":             "[]",
			"ping -c 1 -W 1 10.0.10.10": "",
		},
	}
	results := RunJoin(context.Background(), e, goodFacts(), nil, goodConfig(), []string{"ubuntu-24.04"})
	if Blocked(results) {
		t.Fatalf("a joining host must not block on the vip of the cluster: %s", Format(results))
	}
	for _, r := range results {
		if r.Name == "vip-free" {
			t.Fatalf("a joining host must not probe the vip: %s", Format(results))
		}
	}
	for _, call := range e.Calls {
		if call == "ping -c 1 -W 1 10.0.10.10" {
			t.Fatalf("a joining host must not probe that the vip is free, ran %q", call)
		}
	}
}

func TestRunJoinKeepsTheOtherChecks(t *testing.T) {
	facts := goodFacts()
	facts.Root = false
	cfg := goodConfig()
	cfg.Spec.API.VIP = "10.0.10.11"
	results := RunJoin(context.Background(), &host.FakeExec{}, facts, nil, cfg, []string{"ubuntu-24.04"})
	failed := map[string]bool{}
	for _, r := range results {
		if !r.OK {
			failed[r.Name] = true
		}
	}
	if !failed["root"] || !failed["vip"] {
		t.Fatalf("want root and vip to fail: %s", Format(results))
	}
}

func TestRunRefusesAKernelThatCannotMountAes256kKeys(t *testing.T) {
	facts := goodFacts()
	facts.Kernel = "6.8.0-45-generic"
	cfg := goodConfig()
	cfg.Spec.Storage.CephxCipher = "aes256k"
	results := Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, cfg, []string{"ubuntu-24.04"})
	if !Blocked(results) || !strings.Contains(Format(results), "kernel 7.0") {
		t.Fatalf("expected a block that names the rule: %s", Format(results))
	}
	if blocked := Blocked(RunJoin(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, cfg, []string{"ubuntu-24.04"})); !blocked {
		t.Fatal("a join must block too")
	}
}

func TestRunAcceptsTheKernelForAes256kAndAnyKernelForAes(t *testing.T) {
	facts := goodFacts()
	facts.Kernel = "7.0.2"
	cfg := goodConfig()
	cfg.Spec.Storage.CephxCipher = "aes256k"
	if Blocked(Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, cfg, []string{"ubuntu-24.04"})) {
		t.Fatal("kernel 7.0 must pass")
	}
	facts.Kernel = "5.14.0"
	cfg.Spec.Storage.CephxCipher = "aes"
	if Blocked(Run(context.Background(), goodExec(), facts, []host.Device{{Path: "/dev/sdb", Block: true}}, cfg, []string{"ubuntu-24.04"})) {
		t.Fatal("aes must pass on an old kernel")
	}
}

func TestHostnameMustBeAValidUniqueNodeName(t *testing.T) {
	for _, name := range []string{"localhost", "localhost.localdomain", "node_1", "", "-node"} {
		facts := goodFacts()
		facts.Hostname = name
		results := RunJoin(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"})
		if got := resultNamed(t, results, "hostname"); got.OK || !got.Fatal || !strings.Contains(got.Message, "hostnamectl set-hostname") {
			t.Errorf("%q: %+v", name, got)
		}
	}
	for _, name := range []string{"node-1", "node-1.dc1.example.com"} {
		facts := goodFacts()
		facts.Hostname = name
		if got := resultNamed(t, RunJoin(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"}), "hostname"); !got.OK {
			t.Errorf("%q: %+v", name, got)
		}
	}
}

func TestManagementInterfaceOffTheDefaultRouteWarns(t *testing.T) {
	facts := goodFacts()
	facts.DefaultInterface = "eno1"
	facts.Interfaces = append(facts.Interfaces, "eno1")
	results := Run(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"})
	got := resultNamed(t, results, "management-route")
	if got.OK || got.Fatal || !strings.Contains(got.Message, "default route is on eno1, not on the management interface bond0") {
		t.Fatalf("%+v", got)
	}
	if Blocked(results) {
		t.Fatalf("a warning must not block: %s", Format(results))
	}
}

func TestActiveFirewallWarns(t *testing.T) {
	facts := goodFacts()
	facts.Firewalls = []string{"firewalld"}
	results := Run(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"})
	got := resultNamed(t, results, "firewall")
	if got.OK || got.Fatal || !strings.Contains(got.Message, "firewalld is active") {
		t.Fatalf("%+v", got)
	}
}

func TestHostInsideAFixedClusterNetworkIsRefused(t *testing.T) {
	for _, address := range []string{"10.16.3.4", "10.100.0.5", "100.64.0.9"} {
		facts := goodFacts()
		facts.DefaultIP = address
		got := resultNamed(t, RunJoin(context.Background(), goodExec(), facts, nil, goodConfig(), []string{"ubuntu-24.04"}), "cluster-networks")
		if got.OK || !got.Fatal || !strings.Contains(got.Message, "spec.network.fabric") {
			t.Errorf("%s: %+v", address, got)
		}
	}
	if got := resultNamed(t, RunJoin(context.Background(), goodExec(), goodFacts(), nil, goodConfig(), []string{"ubuntu-24.04"}), "cluster-networks"); !got.OK {
		t.Fatalf("10.0.10.11 is outside the cluster networks: %+v", got)
	}
}

func TestHostInsideAConfiguredClusterNetworkIsRefused(t *testing.T) {
	cfg := goodConfig()
	cfg.Spec.Network.Fabric.PodCIDR = "10.0.0.0/16"
	cfg.Spec.Network.Fabric.ServiceCIDR = "172.21.0.0/16"
	cfg.Spec.Network.Fabric.JoinCIDR = "172.22.0.0/16"
	got := resultNamed(t, Run(context.Background(), goodExec(), goodFacts(), nil, cfg, []string{"ubuntu-24.04"}), "cluster-networks")
	if got.OK || !got.Fatal || !strings.Contains(got.Message, "pod network 10.0.0.0/16") {
		t.Fatalf("10.0.10.11 is inside the configured pod network: %+v", got)
	}
	cfg.Spec.Network.Fabric.PodCIDR = "172.20.0.0/16"
	facts := goodFacts()
	facts.DefaultIP = "10.16.3.4"
	if got := resultNamed(t, RunJoin(context.Background(), goodExec(), facts, nil, cfg, []string{"ubuntu-24.04"}), "cluster-networks"); !got.OK {
		t.Fatalf("10.16.3.4 is outside the configured networks: %+v", got)
	}
}

// wipefs -a leaves the copies of the BlueStore label of an old OSD, and
// Rook skips such a disk: refuse it before the install.
func TestRunRefusesADeviceWithACopyOfABlueStoreLabel(t *testing.T) {
	results := Run(context.Background(), goodExec(), goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true, BlueStoreCopyAt: "1 GiB"}}, goodConfig(), []string{"ubuntu-24.04"})
	if !Blocked(results) {
		t.Fatalf("a label copy must block: %s", Format(results))
	}
	for _, r := range results {
		if r.Name == "device-/dev/sdb" && (r.OK || !strings.Contains(r.Message, "BlueStore label at 1 GiB") || !strings.Contains(r.Message, "docs/install-datacenter.md")) {
			t.Fatalf("result %+v", r)
		}
	}
}

func TestManagementInterfaceInAProviderBondIsRefused(t *testing.T) {
	facts := goodFacts()
	facts.Interfaces = append(facts.Interfaces, "bond1", "eno1")
	facts.InterfaceLowers = map[string][]string{"bond1": {"eno1"}}
	cfg := goodConfig()
	cfg.Spec.Network.ManagementInterface = "eno1"
	cfg.Spec.Network.Fabric.ProviderNetworks = []platformv1.ProviderNetworkSpec{{Name: "public", Interface: "bond1", Vlan: 100}}
	results := Run(context.Background(), goodExec(), facts, nil, cfg, []string{"ubuntu-24.04"})
	got := resultNamed(t, results, "management-provider")
	if got.OK || !got.Fatal || !strings.Contains(got.Message, "eno1 is under bond1") {
		t.Fatalf("%+v", got)
	}
	cfg.Spec.Network.ManagementInterface = "bond0"
	if got := resultNamed(t, Run(context.Background(), goodExec(), facts, nil, cfg, []string{"ubuntu-24.04"}), "management-provider"); !got.OK {
		t.Fatalf("two bonds must pass: %+v", got)
	}
}

func pathMTUResult(t *testing.T, results []Result) Result {
	t.Helper()
	for _, r := range results {
		if r.Name == "path-mtu" {
			return r
		}
	}
	t.Fatalf("no path-mtu check: %s", Format(results))
	return Result{}
}

// P9: a switch port with a smaller MTU drops large frames without an error;
// init and join must refuse a path that does not carry the MTU.
func TestPathMTUMismatchBlocksInitAndJoin(t *testing.T) {
	devices := []host.Device{{Path: "/dev/sdb", Block: true}}
	e := goodExec()
	e.Errors["ping -M do -s 8972 -c 3 -W 1 -I bond0 10.0.10.1"] = &host.ExitError{Code: 1}
	results := Run(context.Background(), e, goodFacts(), devices, goodConfig(), []string{"ubuntu-24.04"})
	if r := pathMTUResult(t, results); r.OK || !r.Fatal || !strings.Contains(r.Message, "MTU 9000") || !Blocked(results) {
		t.Fatalf("init: %+v", r)
	}

	join := &host.FakeExec{Responses: map[string]string{}, Errors: map[string]error{}}
	goodPath(join, "10.0.10.10")
	join.Errors["ping -M do -s 8972 -c 3 -W 1 -I bond0 10.0.10.10"] = &host.ExitError{Code: 1}
	results = RunJoin(context.Background(), join, goodFacts(), nil, goodConfig(), []string{"ubuntu-24.04"})
	if r := pathMTUResult(t, results); r.OK || !r.Fatal || !strings.Contains(r.Message, "10.0.10.10") {
		t.Fatalf("join: %+v", r)
	}
}

func TestPathMTUPassesOnAPathThatCarriesTheMTU(t *testing.T) {
	join := &host.FakeExec{Responses: map[string]string{}, Errors: map[string]error{}}
	goodPath(join, "10.0.10.10")
	results := RunJoin(context.Background(), join, goodFacts(), nil, goodConfig(), []string{"ubuntu-24.04"})
	if r := pathMTUResult(t, results); !r.OK {
		t.Fatalf("join: %+v", r)
	}
}

// A target that does not answer ping (a gateway that filters ICMP) only
// warns: the path cannot be probed, which is no proof of a mismatch.
func TestPathMTUWarnsWhenTheTargetDoesNotAnswer(t *testing.T) {
	for name, mutate := range map[string]func(*host.FakeExec){
		"no answer":  func(e *host.FakeExec) { e.Errors["ping -c 1 -W 1 -I bond0 10.0.10.1"] = &host.ExitError{Code: 1} },
		"no gateway": func(e *host.FakeExec) { e.Responses["ip -json route show default dev bond0"] = "[]" },
		"no MTU":     func(e *host.FakeExec) { e.Errors["ip -json link show dev bond0"] = errors.New("no device") },
	} {
		e := goodExec()
		mutate(e)
		results := Run(context.Background(), e, goodFacts(), []host.Device{{Path: "/dev/sdb", Block: true}}, goodConfig(), []string{"ubuntu-24.04"})
		if r := pathMTUResult(t, results); r.OK || r.Fatal || Blocked(results) {
			t.Fatalf("%s: %+v", name, r)
		}
	}
}
