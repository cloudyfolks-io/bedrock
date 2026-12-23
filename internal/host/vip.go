package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const vipUnitTemplate = `[Unit]
Description=Bedrock API VIP
Before=` + hostpaths.ControllerUnit + `
After=network-online.target
Wants=network-online.target

[Service]
Type=oneshot
ExecStart=/bin/sh -c 'ping -c 1 -W 1 %s >/dev/null 2>&1 || ip addr replace %s/32 dev %s'
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
`

func VIPUnit(vip, iface string) string {
	return fmt.Sprintf(vipUnitTemplate, vip, vip, iface)
}

const vipUnitName = hostpaths.VIPUnit

var vipUnitAddress = regexp.MustCompile(`ip addr replace (\S+/32) dev (\S+)'`)

func vipUnitPath(root string) string {
	return filepath.Join(root, hostpaths.SystemdUnitDir, vipUnitName)
}

func EnsureVIPUnit(ctx context.Context, e Exec, root, vip, iface string) error {
	path := vipUnitPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(VIPUnit(vip, iface)), 0o644); err != nil {
		return err
	}
	if _, err := e.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	_, err := e.Run(ctx, "systemctl", "enable", vipUnitName)
	return err
}

// RemoveHostUnits takes the boot units of init and join off a host that
// leaves its cluster: bedrock-vip.service would otherwise put the old API VIP
// on the interface at every boot whenever the VIP does not answer a ping, and
// the host would answer ARP for an address of another cluster. The address
// that the unit added is removed too.
func RemoveHostUnits(ctx context.Context, e Exec, root string) error {
	var errs []error
	raw, err := os.ReadFile(vipUnitPath(root))
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		errs = append(errs, err)
	default:
		if _, err := e.Run(ctx, "systemctl", "disable", vipUnitName); err != nil {
			errs = append(errs, err)
		}
		if m := vipUnitAddress.FindStringSubmatch(string(raw)); m != nil {
			// Absent when kube-vip already dropped it: the error does not matter.
			_, _ = e.Run(ctx, "ip", "addr", "del", m[1], "dev", m[2])
		}
	}
	if err := removeGracefulShutdown(ctx, e, root); err != nil {
		errs = append(errs, err)
	}
	for _, path := range []string{vipUnitPath(root), agentUnitPath(root)} {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	if _, err := e.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
