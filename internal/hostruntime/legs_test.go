package hostruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

var productionLegs = []platformv1.TenantLegSpec{
	{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}},
	{Interface: "br-public.20"},
}

func TestRenderLegsRulesetGolden(t *testing.T) {
	got, err := RenderLegsRuleset(productionLegs)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "tenant-legs.nft"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("ruleset differs from testdata/tenant-legs.nft:\n%s", got)
	}
}

func TestRenderLegsRulesetIsIndependentOfOrder(t *testing.T) {
	first, _ := RenderLegsRuleset(productionLegs)
	second, _ := RenderLegsRuleset([]platformv1.TenantLegSpec{productionLegs[1], productionLegs[0]})
	if first != second {
		t.Fatal("order of the legs changed the ruleset")
	}
}

func TestRenderLegsRulesetSplitsAddressFamilies(t *testing.T) {
	got, err := RenderLegsRuleset([]platformv1.TenantLegSpec{{Interface: "leg0", AllowSources: []string{"10.1.2.3/24", "fd00::1/64"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{`iifname "leg0" ip saddr { 10.1.2.0/24 } accept`, `iifname "leg0" ip6 saddr { fd00::/64 } accept`} {
		if !strings.Contains(got, line) {
			t.Fatalf("missing %q in\n%s", line, got)
		}
	}
}

func TestRenderLegsRulesetRejectsUnsafeInput(t *testing.T) {
	for name, leg := range map[string]platformv1.TenantLegSpec{
		"quote in interface":  {Interface: `a" accept #`},
		"empty interface":     {},
		"long interface":      {Interface: "abcdefghijklmnop"},
		"any v4 source":       {Interface: "leg0", AllowSources: []string{"0.0.0.0/0"}},
		"any v6 source":       {Interface: "leg0", AllowSources: []string{"::/0"}},
		"source not a prefix": {Interface: "leg0", AllowSources: []string{"1.2.3.4 accept"}},
	} {
		if _, err := RenderLegsRuleset([]platformv1.TenantLegSpec{leg}); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
}

func legsDeps(root string, exec *host.FakeExec) Deps {
	return Deps{Exec: exec, Root: root}
}

const (
	listLegsTable = "nft list table inet bedrock_legs"
	loadedListing = "table inet bedrock_legs {\n\tchain leg_input {\n\t\tcounter packets 0 bytes 0 drop\n\t}\n}\n"
)

func legsExec() *host.FakeExec {
	return &host.FakeExec{
		Responses:        map[string]string{listLegsTable: loadedListing},
		ResponsePrefixes: map[string]string{"systemctl ": "", "nft ": "", "sysctl -p ": ""},
	}
}

func restarts(exec *host.FakeExec) int {
	return strings.Count(strings.Join(exec.Calls, "|"), "systemctl restart bedrock-tenant-legs.service")
}

func TestLegsStepInstallsGuardBeforeNetwork(t *testing.T) {
	root := t.TempDir()
	exec := legsExec()
	message, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs})
	if err != nil {
		t.Fatal(err)
	}
	if message == "" {
		t.Fatal("empty message")
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc", "systemd", "system", "bedrock-tenant-legs.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"DefaultDependencies=no", "StartLimitIntervalSec=0", "After=local-fs.target nftables.service", "Before=network-pre.target", "Wants=network-pre.target", "ExecStart=/usr/sbin/nft -f /etc/bedrock/tenant-legs.nft", "WantedBy=multi-user.target"} {
		if !strings.Contains(string(unit), line) {
			t.Fatalf("unit lacks %q:\n%s", line, unit)
		}
	}
	rules, _ := os.ReadFile(filepath.Join(root, "etc", "bedrock", "tenant-legs.nft"))
	want, _ := RenderLegsRuleset(productionLegs)
	if string(rules) != want {
		t.Fatal("rule file differs from the rendered ruleset")
	}
	if !strings.HasPrefix(strings.Join(exec.Calls, "|"), "nft --version|systemctl daemon-reload|systemctl enable --now bedrock-tenant-legs.service") {
		t.Fatalf("calls %v", exec.Calls)
	}
}

func TestLegsStepIsIdempotent(t *testing.T) {
	root := t.TempDir()
	spec := Config{TenantLegs: productionLegs}
	if _, err := legsStep(context.Background(), legsDeps(root, legsExec()), spec); err != nil {
		t.Fatal(err)
	}
	exec := legsExec()
	if _, err := legsStep(context.Background(), legsDeps(root, exec), spec); err != nil {
		t.Fatal(err)
	}
	if restarts(exec) != 0 {
		t.Fatalf("second run must only confirm the unit, calls %v", exec.Calls)
	}
}

func TestLegsStepReplacesTableInOneTransaction(t *testing.T) {
	root := t.TempDir()
	if _, err := legsStep(context.Background(), legsDeps(root, legsExec()), Config{TenantLegs: productionLegs[:1]}); err != nil {
		t.Fatal(err)
	}
	exec := legsExec()
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	if restarts(exec) != 1 {
		t.Fatalf("calls %v", exec.Calls)
	}
	rules, _ := os.ReadFile(filepath.Join(root, "etc", "bedrock", "tenant-legs.nft"))
	text := string(rules)
	if !strings.HasPrefix(text, "table inet bedrock_legs\ndelete table inet bedrock_legs\n\ntable inet bedrock_legs {") {
		t.Fatalf("the file must create, delete and recreate the table in one transaction:\n%s", text)
	}
}

func TestLegsStepDoesNothingWithoutLegs(t *testing.T) {
	exec := &host.FakeExec{}
	message, err := legsStep(context.Background(), legsDeps(t.TempDir(), exec), Config{})
	if err != nil || message == "" {
		t.Fatalf("message %q err %v", message, err)
	}
	if len(exec.Calls) != 0 {
		t.Fatalf("calls %v", exec.Calls)
	}
}

func TestLegsStepRetiresTheGuardWhenLegsAreRemoved(t *testing.T) {
	root := t.TempDir()
	if _, err := legsStep(context.Background(), legsDeps(root, legsExec()), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	exec := legsExec()
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{}); err != nil {
		t.Fatal(err)
	}
	if strings.Join(exec.Calls, "|") != "systemctl disable --now bedrock-tenant-legs.service|nft delete table inet bedrock_legs|systemctl daemon-reload" {
		t.Fatalf("calls %v", exec.Calls)
	}
	for _, path := range []string{"etc/bedrock/tenant-legs.nft", "etc/bedrock/tenant-legs.applied", "etc/systemd/system/bedrock-tenant-legs.service"} {
		if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatalf("%s must be removed, err %v", path, err)
		}
	}
}

func TestLegsStepFailsOnUnsafeLeg(t *testing.T) {
	exec := &host.FakeExec{}
	_, err := legsStep(context.Background(), legsDeps(t.TempDir(), exec), Config{TenantLegs: []platformv1.TenantLegSpec{{Interface: "a b"}}})
	if err == nil || len(exec.Calls) != 0 {
		t.Fatalf("err %v calls %v", err, exec.Calls)
	}
}

func installedLegs(t *testing.T) (string, *host.FakeExec) {
	t.Helper()
	root := t.TempDir()
	exec := legsExec()
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	return root, exec
}

func TestLegsStepLoadsTheTableOnTheFirstPass(t *testing.T) {
	root, exec := installedLegs(t)
	if restarts(exec) != 1 {
		t.Fatalf("calls %v", exec.Calls)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "bedrock", "tenant-legs.applied")); err != nil {
		t.Fatal(err)
	}
}

type flushedRuleset struct {
	*host.FakeExec
	flushed bool
}

func (f *flushedRuleset) Run(ctx context.Context, name string, args ...string) (string, error) {
	key := strings.TrimSpace(name + " " + strings.Join(args, " "))
	if key == listLegsTable && f.flushed {
		f.Calls = append(f.Calls, key)
		return "", errors.New("No such file or directory")
	}
	if key == "systemctl restart bedrock-tenant-legs.service" {
		f.flushed = false
	}
	return f.FakeExec.Run(ctx, name, args...)
}

func TestLegsStepRepairsAMissingTable(t *testing.T) {
	root, fake := installedLegs(t)
	fake.Calls = nil
	exec := &flushedRuleset{FakeExec: fake, flushed: true}
	deps := Deps{Exec: exec, Root: root}
	if _, err := legsStep(context.Background(), deps, Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	if restarts(fake) != 1 {
		t.Fatalf("a flushed ruleset must be loaded again: %v", fake.Calls)
	}
}

func TestLegsStepRepairsATamperedTable(t *testing.T) {
	root, exec := installedLegs(t)
	exec.Calls = nil
	exec.Responses[listLegsTable] = "table inet bedrock_legs {\n}\n"
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	if restarts(exec) != 1 {
		t.Fatalf("a table with other content must be loaded again: %v", exec.Calls)
	}
}

func TestLegsStepIgnoresCounterChanges(t *testing.T) {
	root, exec := installedLegs(t)
	exec.Calls = nil
	exec.Responses[listLegsTable] = strings.Replace(loadedListing, "packets 0 bytes 0", "packets 912 bytes 70112", 1)
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	if restarts(exec) != 0 {
		t.Fatalf("counters are not content: %v", exec.Calls)
	}
}

func TestLegsStepFailsWhenTheTableIsMissingAfterTheLoad(t *testing.T) {
	exec := legsExec()
	exec.Errors = map[string]error{listLegsTable: errors.New("No such file or directory")}
	delete(exec.Responses, listLegsTable)
	if _, err := legsStep(context.Background(), legsDeps(t.TempDir(), exec), Config{TenantLegs: productionLegs}); err == nil {
		t.Fatal("a guard that did not load must fail the step")
	}
}

func TestLegsStepSaysThatNftIsMissing(t *testing.T) {
	exec := legsExec()
	exec.Errors = map[string]error{"nft --version": errors.New("executable file not found in $PATH")}
	root := t.TempDir()
	steps := Apply(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs})
	got := stateOf(steps, "tenantLegs")
	if got.State != StateFailed || !strings.Contains(got.Message, "install the package nftables") {
		t.Fatalf("tenantLegs %+v", got)
	}
}

func TestGuardLegsSaysThatNftIsMissing(t *testing.T) {
	exec := legsExec()
	exec.Errors = map[string]error{
		"nft --version": errors.New("executable file not found in $PATH"),
		listLegsTable:   errors.New("executable file not found in $PATH"),
	}
	err := GuardLegs(context.Background(), legsDeps(t.TempDir(), exec), Config{TenantLegs: productionLegs})
	if err == nil || !strings.Contains(err.Error(), "install the package nftables") {
		t.Fatalf("error %v", err)
	}
}

// The restart fails once: the retry sees unchanged files and the table of
// the old rules, and must not take that for success.
func TestLegsStepLoadsAgainAfterAFailedReload(t *testing.T) {
	root := t.TempDir()
	exec := legsExec()
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs[:1]}); err != nil {
		t.Fatal(err)
	}
	exec.Errors = map[string]error{"systemctl restart bedrock-tenant-legs.service": errors.New("unit failed")}
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err == nil {
		t.Fatal("expected the failed restart")
	}
	exec.Errors, exec.Calls = nil, nil
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
		t.Fatal(err)
	}
	if restarts(exec) != 1 {
		t.Fatalf("the new rules are not loaded: %v", exec.Calls)
	}
}

func TestGuardLegsRestoresItsFiles(t *testing.T) {
	want, err := RenderLegsRuleset(productionLegs)
	if err != nil {
		t.Fatal(err)
	}
	for name, damage := range map[string]func(root string) error{
		"missing unit":    func(root string) error { return os.Remove(filepath.Join(root, legsUnitPath)) },
		"missing ruleset": func(root string) error { return os.Remove(filepath.Join(root, legsRulesetPath)) },
		"other ruleset": func(root string) error {
			return os.WriteFile(filepath.Join(root, legsRulesetPath), []byte("table inet bedrock_legs\n"), 0o644)
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, exec := installedLegs(t)
			if err := damage(root); err != nil {
				t.Fatal(err)
			}
			exec.Calls = nil
			if err := GuardLegs(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(root, legsUnitPath)); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(root, legsRulesetPath)); err != nil || string(got) != want {
				t.Fatalf("ruleset %q %v", got, err)
			}
			if restarts(exec) != 1 {
				t.Fatalf("calls %v", exec.Calls)
			}
		})
	}
}

// The first repair writes the unit and stops there. The next pass finds the
// files as they must be, and still has to enable the unit for the next boot.
func TestGuardLegsEnablesTheUnitAfterACutOffRepair(t *testing.T) {
	root, exec := installedLegs(t)
	if err := os.Remove(filepath.Join(root, legsUnitPath)); err != nil {
		t.Fatal(err)
	}
	config := Config{TenantLegs: productionLegs}
	exec.Errors = map[string]error{"systemctl daemon-reload": errors.New("connection timed out")}
	if err := GuardLegs(context.Background(), legsDeps(root, exec), config); err == nil {
		t.Fatal("expected the failed daemon-reload")
	}
	exec.Errors, exec.Calls = nil, nil
	if err := GuardLegs(context.Background(), legsDeps(root, exec), config); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(exec.Calls, "|"), "systemctl daemon-reload|systemctl enable --now bedrock-tenant-legs.service") {
		t.Fatalf("the unit is not enabled: %v", exec.Calls)
	}
	exec.Calls = nil
	if err := GuardLegs(context.Background(), legsDeps(root, exec), config); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(exec.Calls, "|"), "systemctl") {
		t.Fatalf("a guard that is whole needs no change: %v", exec.Calls)
	}
}

func TestRetireLegsReportsATableThatStays(t *testing.T) {
	remove := "nft delete table inet bedrock_legs"
	root, exec := installedLegs(t)
	exec.Errors = map[string]error{remove: errors.New("device or resource busy")}
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{}); err == nil {
		t.Fatal("the table still drops traffic")
	}
	if _, err := os.Stat(filepath.Join(root, legsUnitPath)); err != nil {
		t.Fatalf("the next pass needs the unit to try again: %v", err)
	}
	exec.Errors[listLegsTable] = errors.New("No such file or directory")
	if _, err := legsStep(context.Background(), legsDeps(root, exec), Config{}); err != nil {
		t.Fatalf("a table that is already gone is no failure: %v", err)
	}
}

func TestAFailedWriteKeepsTheOldRuleset(t *testing.T) {
	root, exec := installedLegs(t)
	rules := filepath.Join(root, legsRulesetPath)
	before, err := os.ReadFile(rules)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(rules+".part", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := GuardLegs(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs[:1]}); err == nil {
		t.Fatal("expected the failed write")
	}
	if after, err := os.ReadFile(rules); err != nil || string(after) != string(before) {
		t.Fatalf("the next boot loads this ruleset: %q %v", after, err)
	}
}

func TestGuardLegsLoadsAFlushedTableWhenSystemdRefusesTheReload(t *testing.T) {
	root, fake := installedLegs(t)
	fake.Calls = nil
	fake.Errors = map[string]error{"systemctl daemon-reload": errors.New("no space left on /run")}
	exec := &flushedRuleset{FakeExec: fake, flushed: true}
	err := GuardLegs(context.Background(), Deps{Exec: exec, Root: root}, Config{TenantLegs: productionLegs})
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("error %v", err)
	}
	if exec.flushed {
		t.Fatalf("the host stays open: %v", fake.Calls)
	}
}

func TestAFailedWriteKeepsTheOldUnit(t *testing.T) {
	root, exec := installedLegs(t)
	unit := filepath.Join(root, legsUnitPath)
	if err := os.WriteFile(unit, []byte("[Unit]\nDescription=older release\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(unit+".part", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := GuardLegs(context.Background(), legsDeps(root, exec), Config{TenantLegs: productionLegs}); err == nil {
		t.Fatal("expected the failed write")
	}
	if after, err := os.ReadFile(unit); err != nil || !strings.Contains(string(after), "older release") {
		t.Fatalf("the next boot needs a unit: %q %v", after, err)
	}
}
