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

// The pre-lock check lets a host that an admin cordoned reboot itself.
// kured drains it, and its Ceph monitor and OSD pods (Deployments) do not
// start again on the cordoned Node: on the round-5 lab Ceph stayed
// HEALTH_WARN (mon d and osd.1 Pending, 169 PGs undersized) for 32 minutes,
// until e2e-2 was uncordoned. The maintenance guide must say so.
func TestMaintenanceGuideSaysThatACordonedHostKeepsItsCephDaemonsDownAfterItsReboot(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "maintenance.md"))
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(strings.Fields(string(raw)), " ")
	start := strings.Index(text, "Its own cordon does not count")
	if start < 0 {
		t.Fatal("docs/maintenance.md no longer describes the own cordon in the check before the lock")
	}
	end := strings.Index(text[start:], "The command waits up to 45 seconds")
	if end < 0 {
		t.Fatal("docs/maintenance.md changed its structure")
	}
	section := text[start : start+end]
	for _, want := range []string{"do not start again on a cordoned Node", "until you uncordon the host", "min_size"} {
		if !strings.Contains(section, want) {
			t.Errorf("the own-cordon rule does not say %q", want)
		}
	}
}
