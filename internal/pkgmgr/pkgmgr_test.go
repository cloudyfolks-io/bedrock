package pkgmgr

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func TestDetect(t *testing.T) {
	cases := map[string]string{"ubuntu": "apt", "debian": "apt", "fedora": "dnf", "rhel": "dnf", "centos": "dnf", "sles": "zypper", "opensuse-leap": "zypper"}
	for id, want := range cases {
		got, err := Detect(id)
		if err != nil || got != want {
			t.Fatalf("%s: got %s err %v", id, got, err)
		}
	}
	if _, err := Detect("alpine"); err == nil {
		t.Fatal("expected error for unknown family")
	}
}

func TestInstallSkipsEmptyList(t *testing.T) {
	exec := &host.FakeExec{}
	if err := (Manager{Exec: exec, Family: "apt"}).Install(context.Background(), nil); err != nil || len(exec.Calls) != 0 {
		t.Fatalf("err %v calls %v", err, exec.Calls)
	}
}

func TestInstallPerFamily(t *testing.T) {
	cases := map[string]string{
		"apt":    "env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends a b",
		"dnf":    "dnf install -y a b",
		"zypper": "zypper --non-interactive install a b",
	}
	for family, want := range cases {
		exec := &host.FakeExec{Responses: map[string]string{want: ""}}
		if err := (Manager{Exec: exec, Family: family}).Install(context.Background(), []string{"a", "b"}); err != nil {
			t.Fatalf("%s: %v", family, err)
		}
	}
}

// On e2e-0 of the 3-node lab dpkg kept a run interrupted by a reset, and
// apt-get install of the already installed nftables failed on every
// apply: ManagementApplied stayed False and the host guard was reported
// as not applied although its nft table was in place.
func TestInstallRunsNoPackageManagerForInstalledPackages(t *testing.T) {
	exec := &host.FakeExec{
		Responses: map[string]string{
			"dpkg-query -W -f=${Status} nftables":                                                  "install ok installed",
			"dpkg-query -W -f=${Status} chrony":                                                    "deinstall ok config-files",
			"env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends chrony": "",
		},
	}
	m := Manager{Exec: exec, Family: "apt"}
	if err := m.Install(context.Background(), []string{"nftables"}); err != nil {
		t.Fatal(err)
	}
	for _, call := range exec.Calls {
		if strings.Contains(call, "apt-get") {
			t.Fatalf("installed package: calls %v", exec.Calls)
		}
	}
	if err := m.Install(context.Background(), []string{"nftables", "chrony"}); err != nil {
		t.Fatalf("calls %v: %v", exec.Calls, err)
	}
	rpm := &host.FakeExec{Responses: map[string]string{"rpm -q nftables": "nftables-1.0.9-3.el9.x86_64"}}
	if err := (Manager{Exec: rpm, Family: "dnf"}).Install(context.Background(), []string{"nftables"}); err != nil || len(rpm.Calls) != 1 {
		t.Fatalf("dnf: calls %v err %v", rpm.Calls, err)
	}
}
