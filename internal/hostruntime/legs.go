package hostruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const (
	legsUnitName = hostpaths.TenantLegsUnit
	legsTable    = "bedrock_legs"
)

var counterValues = regexp.MustCompile(`packets \d+ bytes \d+`)

var (
	legsRulesetPath = hostpaths.Rel(hostpaths.TenantLegsRuleset)
	legsAppliedPath = hostpaths.Rel(hostpaths.TenantLegsApplied)
	legsUnitPath    = filepath.Join(hostpaths.Rel(hostpaths.SystemdUnitDir), legsUnitName)
	legNamePattern  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
)

// systemd refuses the sixth start in 10 seconds by default. A refused repair
// leaves the legs open, so the unit has no limit.
const legsUnit = `[Unit]
Description=drop host-bound traffic from the tenant-facing legs
DefaultDependencies=no
StartLimitIntervalSec=0
After=local-fs.target nftables.service
Before=network-pre.target
Wants=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f ` + hostpaths.TenantLegsRuleset + `

[Install]
WantedBy=multi-user.target
`

const legsRulesetTemplate = `table inet bedrock_legs
delete table inet bedrock_legs

table inet bedrock_legs {
  chain prerouting {
    type filter hook prerouting priority dstnat - 10; policy accept;
    iifname %[1]s ct state new fib daddr type local meta l4proto { tcp, udp } th dport 30000-32767 counter drop
  }

  chain input {
    type filter hook input priority filter - 10; policy accept;
    iifname %[1]s jump leg_input
  }

  chain forward {
    type filter hook forward priority filter - 10; policy accept;
    iifname %[1]s jump leg_forward
  }

  chain leg_forward {
    ct state established,related accept
    ct status dnat accept
    counter drop
  }

  chain leg_input {
    ct state established,related accept
%[2]s    icmp type { echo-request, destination-unreachable, time-exceeded } accept
    icmpv6 type { nd-neighbor-solicit, nd-neighbor-advert, packet-too-big, destination-unreachable, time-exceeded } accept
    counter drop
  }
}
`

func RenderLegsRuleset(legs []platformv1.TenantLegSpec) (string, error) {
	sorted := slices.SortedFunc(slices.Values(legs), func(a, b platformv1.TenantLegSpec) int {
		return strings.Compare(a.Interface, b.Interface)
	})
	names := make([]string, len(sorted))
	var sources strings.Builder
	for i, leg := range sorted {
		if !legNamePattern.MatchString(leg.Interface) {
			return "", fmt.Errorf("tenant leg interface %q is not a valid interface name", leg.Interface)
		}
		names[i] = strconv.Quote(leg.Interface)
		rules, err := sourceRules(leg)
		if err != nil {
			return "", err
		}
		sources.WriteString(rules)
	}
	return fmt.Sprintf(legsRulesetTemplate, "{ "+strings.Join(names, ", ")+" }", sources.String()), nil
}

func sourceRules(leg platformv1.TenantLegSpec) (string, error) {
	var v4, v6 []string
	for _, source := range slices.Sorted(slices.Values(leg.AllowSources)) {
		prefix, err := netip.ParsePrefix(source)
		if err != nil {
			return "", fmt.Errorf("tenant leg %s: allow source %q is not a CIDR", leg.Interface, source)
		}
		if prefix.Bits() == 0 {
			return "", fmt.Errorf("tenant leg %s: allow source %q matches every address", leg.Interface, source)
		}
		masked := prefix.Masked().String()
		if prefix.Addr().Is4() {
			v4 = append(v4, masked)
		} else {
			v6 = append(v6, masked)
		}
	}
	var b strings.Builder
	if len(v4) > 0 {
		fmt.Fprintf(&b, "    iifname %s ip saddr { %s } accept\n", strconv.Quote(leg.Interface), strings.Join(v4, ", "))
	}
	if len(v6) > 0 {
		fmt.Fprintf(&b, "    iifname %s ip6 saddr { %s } accept\n", strconv.Quote(leg.Interface), strings.Join(v6, ", "))
	}
	return b.String(), nil
}

func legsStep(ctx context.Context, deps Deps, config Config) (string, error) {
	if len(config.TenantLegs) == 0 {
		return retireLegs(ctx, deps)
	}
	ruleset, err := RenderLegsRuleset(config.TenantLegs)
	if err != nil {
		return "", err
	}
	if err := requireNft(ctx, deps); err != nil {
		return "", err
	}
	if err := replaceLegsFiles(deps, ruleset); err != nil {
		return "", err
	}
	if _, err := deps.Exec.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return "", err
	}
	if err := enableLegsUnit(ctx, deps); err != nil {
		return "", err
	}
	return fmt.Sprintf("guarding %d tenant legs", len(config.TenantLegs)), nil
}

// replaceLegsFiles writes the ruleset and the unit. The record of the loaded
// table goes first: only a reload that succeeds makes the table intact again,
// also when this one fails and a later pass finds the files unchanged.
func replaceLegsFiles(deps Deps, ruleset string) error {
	current, err := legsFilesCurrent(deps, ruleset)
	if err != nil || current {
		return err
	}
	if err := os.Remove(filepath.Join(deps.Root, legsAppliedPath)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := writeWhole(filepath.Join(deps.Root, legsRulesetPath), ruleset); err != nil {
		return err
	}
	return writeWhole(filepath.Join(deps.Root, legsUnitPath), legsUnit)
}

// writeWhole never leaves half a file, on a full disk for example: the next
// boot would load no rules, and the host would be open.
func writeWhole(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	part, err := os.OpenFile(path+".part", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = part.WriteString(content)
	if err := errors.Join(err, part.Sync(), part.Close()); err != nil {
		return errors.Join(err, os.Remove(part.Name()))
	}
	return os.Rename(part.Name(), path)
}

func legsFilesCurrent(deps Deps, ruleset string) (bool, error) {
	for path, want := range map[string]string{legsRulesetPath: ruleset, legsUnitPath: legsUnit} {
		got, err := os.ReadFile(filepath.Join(deps.Root, path))
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if string(got) != want {
			return false, nil
		}
	}
	return true, nil
}

func enableLegsUnit(ctx context.Context, deps Deps) error {
	if _, err := deps.Exec.Run(ctx, "systemctl", "enable", "--now", legsUnitName); err != nil {
		return err
	}
	if tableIntact(ctx, deps) {
		return nil
	}
	return reloadTable(ctx, deps)
}

// GuardLegs keeps the guard that config asks for: it runs the whole step when
// a file of the guard or the loaded table differs. A table alone is not enough:
// a repair that was cut off may have left the unit disabled.
func GuardLegs(ctx context.Context, deps Deps, config Config) error {
	if len(config.TenantLegs) == 0 {
		return nil
	}
	ruleset, err := RenderLegsRuleset(config.TenantLegs)
	if err != nil {
		return err
	}
	current, err := legsFilesCurrent(deps, ruleset)
	if err != nil {
		return err
	}
	if current && tableIntact(ctx, deps) {
		return nil
	}
	if _, err := legsStep(ctx, deps, config); err != nil {
		// Load the rules all the same. The table is not recorded, so the next
		// pass runs the whole step again.
		_, restartErr := deps.Exec.Run(ctx, "systemctl", "restart", legsUnitName)
		return errors.Join(err, restartErr)
	}
	return nil
}

// KeepGuard keeps the guard of the ruleset that the host holds, for an agent
// that does not know what the Cluster asks. It loads that ruleset again when
// the table differs, and writes and removes no rules.
func KeepGuard(ctx context.Context, deps Deps) error {
	_, err := os.Stat(filepath.Join(deps.Root, legsRulesetPath))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if tableIntact(ctx, deps) {
		return nil
	}
	if err := requireNft(ctx, deps); err != nil {
		return err
	}
	return reloadTable(ctx, deps)
}

// requireNft names the package when the guard cannot work without it:
// Bedrock installs no packages.
func requireNft(ctx context.Context, deps Deps) error {
	if _, err := deps.Exec.Run(ctx, "nft", "--version"); err != nil {
		return fmt.Errorf("nft does not run (%w), so the tenant leg guard cannot work: install the package nftables", err)
	}
	return nil
}

func reloadTable(ctx context.Context, deps Deps) error {
	if _, err := deps.Exec.Run(ctx, "systemctl", "restart", legsUnitName); err != nil {
		return err
	}
	return recordLoadedTable(ctx, deps)
}

func loadedTable(ctx context.Context, deps Deps) (string, error) {
	listing, err := deps.Exec.Run(ctx, "nft", "list", "table", "inet", legsTable)
	if err != nil {
		return "", err
	}
	return counterValues.ReplaceAllString(listing, "packets 0 bytes 0"), nil
}

func tableIntact(ctx context.Context, deps Deps) bool {
	listing, err := loadedTable(ctx, deps)
	if err != nil {
		return false
	}
	recorded, err := os.ReadFile(filepath.Join(deps.Root, legsAppliedPath))
	return err == nil && string(recorded) == listing
}

func recordLoadedTable(ctx context.Context, deps Deps) error {
	listing, err := loadedTable(ctx, deps)
	if err != nil {
		return fmt.Errorf("table inet %s is not loaded after the start: %w", legsTable, err)
	}
	_, err = host.ReplaceFile(filepath.Join(deps.Root, legsAppliedPath), listing, 0o644)
	return err
}

func retireLegs(ctx context.Context, deps Deps) (string, error) {
	unit := filepath.Join(deps.Root, legsUnitPath)
	if _, err := os.Stat(unit); errors.Is(err, fs.ErrNotExist) {
		return "no tenant legs", nil
	}
	if _, err := deps.Exec.Run(ctx, "systemctl", "disable", "--now", legsUnitName); err != nil {
		return "", err
	}
	if _, err := deps.Exec.Run(ctx, "nft", "delete", "table", "inet", legsTable); err != nil {
		// The delete also fails when the table is already gone.
		if _, listErr := loadedTable(ctx, deps); listErr == nil {
			return "", err
		}
	}
	for _, path := range []string{unit, filepath.Join(deps.Root, legsRulesetPath), filepath.Join(deps.Root, legsAppliedPath)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	_, err := deps.Exec.Run(ctx, "systemctl", "daemon-reload")
	return "tenant leg guard removed", err
}
