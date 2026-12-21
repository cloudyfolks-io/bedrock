package pkgmgr

import (
	"context"
	"fmt"
	"strings"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

var families = map[string]string{
	"ubuntu": "apt", "debian": "apt",
	"fedora": "dnf", "rhel": "dnf", "centos": "dnf", "rocky": "dnf", "almalinux": "dnf",
	"sles": "zypper", "opensuse-leap": "zypper", "opensuse-tumbleweed": "zypper",
}

type Manager struct {
	Exec   host.Exec
	Family string
}

func Detect(osID string) (string, error) {
	family, ok := families[osID]
	if !ok {
		return "", fmt.Errorf("no package manager known for os %q", osID)
	}
	return family, nil
}

// Install installs the packages that are not installed yet. A host that
// has them all runs no package manager: apt-get refuses any install while
// dpkg has an interrupted run to finish, even of installed packages.
func (m Manager) Install(ctx context.Context, packages []string) error {
	packages = m.missing(ctx, packages)
	if len(packages) == 0 {
		return nil
	}
	var args []string
	switch m.Family {
	case "apt":
		args = append([]string{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "--no-install-recommends"}, packages...)
	case "dnf":
		args = append([]string{"dnf", "install", "-y"}, packages...)
	case "zypper":
		args = append([]string{"zypper", "--non-interactive", "install"}, packages...)
	default:
		return fmt.Errorf("unknown package family %q", m.Family)
	}
	_, err := m.Exec.Run(ctx, args[0], args[1:]...)
	return err
}

// missing keeps the packages that the package database does not list as
// installed; a failed query counts as missing.
func (m Manager) missing(ctx context.Context, packages []string) []string {
	var missing []string
	for _, name := range packages {
		var installed bool
		switch m.Family {
		case "apt":
			out, err := m.Exec.Run(ctx, "dpkg-query", "-W", "-f=${Status}", name)
			installed = err == nil && strings.TrimSpace(out) == "install ok installed"
		case "dnf", "zypper":
			_, err := m.Exec.Run(ctx, "rpm", "-q", name)
			installed = err == nil
		}
		if !installed {
			missing = append(missing, name)
		}
	}
	return missing
}
