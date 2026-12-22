package preflight

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCPUManagerNeedsCPUsBeyondTheReservation(t *testing.T) {
	root := t.TempDir()
	reserved := []string{"500m", "1"}
	if got := CPUManagerChecks(root, 3, "static", reserved, false); Blocked(got) {
		t.Fatalf("one free CPU: %s", Format(got))
	}
	got := CPUManagerChecks(root, 2, "static", reserved, false)
	if !Blocked(got) || !strings.Contains(Format(got), "the kubelet reserves 2 of 2 CPUs") {
		t.Fatalf("no free CPU: %s", Format(got))
	}
	if got := CPUManagerChecks(root, 2, "", reserved, false); Blocked(got) {
		t.Fatalf("without the policy: %s", Format(got))
	}
}

func TestCPUManagerStateOfAnotherPolicyBlocksTheInstall(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "var", "lib", "kubelet")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		state, policy    string
		running, blocked bool
	}{
		{"none", "static", false, true},
		{"static", "", false, true},
		{"static", "none", false, true},
		{"static", "static", false, false},
		{"none", "", false, false},
		{"none", "static", true, false},
	} {
		if err := os.WriteFile(filepath.Join(dir, "cpu_manager_state"), []byte(`{"policyName":"`+c.state+`","defaultCpuSet":"","checksum":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got := CPUManagerChecks(root, 8, c.policy, []string{"500m", "1"}, c.running)
		if Blocked(got) != c.blocked {
			t.Errorf("state %s, policy %q, running %v: %s", c.state, c.policy, c.running, Format(got))
		}
	}
}
