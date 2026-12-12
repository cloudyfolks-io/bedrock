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
