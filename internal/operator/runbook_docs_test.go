package operator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The member of a broken controller is offline: k0s is stopped there (step 1),
// and the k0s of a member carries out the leave request of its own EtcdMember
// object. On the lab (round 4) the patch only reported "Member is offline;
// waiting for it to leave" and the member stayed in the list.
func TestReplaceEtcdMemberRunbookRemovesTheOfflineMemberByPeerAddress(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "runbooks", "replace-etcd-member.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	start := strings.Index(text, "## 1. Stop k0s on the broken host")
	step2 := strings.Index(text, "## 2. Remove the member from the etcd cluster")
	step3 := strings.Index(text, "## 3. Wipe the etcd data")
	if start < 0 || step2 < start || step3 < step2 {
		t.Fatal("the runbook no longer has steps 1, 2 and 3 in this order")
	}
	remove := text[step2:step3]
	if !strings.Contains(remove, "k0s etcd leave --peer-address") {
		t.Error("step 2 does not remove the member with k0s etcd leave --peer-address")
	}
	if strings.Contains(remove, `{"spec":{"leave":true}}`) {
		t.Error("step 2 asks the stopped member to leave through its EtcdMember object")
	}
}

// The pre-lock check holds the own reboot of a host that an admin cordoned
// and that runs a Ceph monitor or OSD, unless the Host is in maintenance:
// on the round-5 lab such a host rebooted itself and Ceph stayed HEALTH_WARN
// (mon d and osd.1 Pending, 169 PGs undersized) for 32 minutes, until e2e-2
// was uncordoned. The maintenance guide and the runbook of
// BedrockHostRebootHeld must say what holds the reboot and what to do.
func TestMaintenanceGuideSaysThatACordonedCephHostRebootsOnlyInMaintenance(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", "docs", name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(raw)), " ")
	}
	text := read("maintenance.md")
	start := strings.Index(text, "**its own cordon.**")
	if start < 0 {
		t.Fatal("docs/maintenance.md no longer describes the own cordon in the check before the lock")
	}
	end := strings.Index(text[start:], "The command waits up to 45 seconds")
	if end < 0 {
		t.Fatal("docs/maintenance.md changed its structure")
	}
	section := text[start : start+end]
	if strings.Contains(section, "does not count") {
		t.Error("the own-cordon rule still says that the own cordon does not count")
	}
	for _, want := range []string{"runs a Ceph monitor or OSD does not reboot itself", "spec.maintenance", "kubectl uncordon <host>", "min_size", "without a Ceph monitor or OSD reboots itself"} {
		if !strings.Contains(section, want) {
			t.Errorf("the own-cordon rule does not say %q", want)
		}
	}
	alerts := read("alerts.md")
	start = strings.Index(alerts, "### BedrockHostRebootHeld")
	if start < 0 {
		t.Fatal("docs/alerts.md has no runbook for BedrockHostRebootHeld")
	}
	runbook := alerts[start:]
	runbook = runbook[:strings.Index(runbook, "## Fencing")]
	for _, want := range []string{"the host itself is cordoned and runs Ceph", "kubectl uncordon <host>", `{"spec":{"maintenance":true}}`} {
		if !strings.Contains(runbook, want) {
			t.Errorf("the runbook of BedrockHostRebootHeld does not say %q", want)
		}
	}
	if strings.Contains(runbook, "a host that you cordoned yourself still reboots by itself") {
		t.Error("the runbook of BedrockHostRebootHeld still says that a cordoned host reboots by itself")
	}
}
