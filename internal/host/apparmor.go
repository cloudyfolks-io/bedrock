package host

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

// containerdAppArmorProfile is the name containerd gives the runtime-default
// profile (internal/cri/sputil/securityprofile_linux.go). containerd only
// generates and loads it when no profile of that name is loaded yet
// (contrib/apparmor LoadDefaultProfile -> isLoaded), so loading ours first
// makes containerd use it.
const containerdAppArmorProfile = "cri-containerd.apparmor.d"

// ContainerdAppArmorFile is loaded by apparmor.service at boot, which is
// ordered Before=sysinit.target and so before the k0s units.
var ContainerdAppArmorFile = hostpaths.Rel(hostpaths.AppArmorDir + "/bedrock-cri-containerd")

// containerdAppArmorTemplate is defaultTemplate from containerd v2.3.3 (the
// containerd shipped by k0s v1.36.3+k0s.1), copied verbatim from
// https://github.com/containerd/containerd/blob/v2.3.3/contrib/apparmor/template.go
// Update it together with the k0s pin.
const containerdAppArmorTemplate = `
{{if .Abi}}abi <{{.Abi}}>,
{{end}}
{{range $value := .Imports}}
{{$value}}
{{end}}

profile {{.Name}} flags=(attach_disconnected,mediate_deleted) {
{{range $value := .InnerImports}}
  {{$value}}
{{end}}

  network,
  capability,
  file,
  umount,
  # Host (privileged) processes may send signals to container processes.
  signal (receive) peer=unconfined,
  # runc may send signals to container processes.
  signal (receive) peer=runc,
  # crun may send signals to container processes.
  signal (receive) peer=crun,
  # Manager may send signals to container processes.
  signal (receive) peer={{.DaemonProfile}},
  # Container processes may send signals amongst themselves.
  signal (send,receive) peer={{.Name}},
{{if .RootlessKit}}
  # https://github.com/containerd/nerdctl/issues/2730
  signal (receive) peer={{.RootlessKit}},
{{end}}

  deny @{PROC}/* w,   # deny write for all files directly in /proc (not in a subdir)
  # deny write to files not in /proc/<number>/** or /proc/sys/**
  deny @{PROC}/{[^1-9/],[^1-9/][^0-9/],[^1-9s/][^0-9y/][^0-9s/],[^1-9/][^0-9/][^0-9/][^0-9/]*}/** w,
  deny @{PROC}/sys/[^k]** w,  # deny /proc/sys except /proc/sys/k* (effectively /proc/sys/kernel)
  deny @{PROC}/sys/kernel/{?,??,[^s][^h][^m]**} w,  # deny everything except shm* in /proc/sys/kernel/
  deny @{PROC}/sysrq-trigger rwklx,
  deny @{PROC}/kcore rwklx,

  deny mount,

  deny /sys/[^f]*/** wklx,
  deny /sys/f[^s]*/** wklx,
  deny /sys/fs/[^c]*/** wklx,
  deny /sys/fs/c[^g]*/** wklx,
  deny /sys/fs/cg[^r]*/** wklx,
  deny /sys/firmware/** rwklx,
  deny /sys/devices/virtual/powercap/** rwklx,
  deny /sys/kernel/security/** rwklx,

  # allow processes within the container to trace each other,
  # provided all other LSM and yama setting allow it.
  ptrace (trace,tracedby,read,readby) peer={{.Name}},
}
`

// stackedPeerRules repeat the template's two container-to-container rules for
// the stacked label. With kernel.apparmor_restrict_unprivileged_unconfined=1
// (Ubuntu 26.04 default) runc's exec transition is stacked with unconfined, so
// container processes run as {{.Name}}//&unconfined and the plain peer rules
// no longer match: QEMU cannot kick its own vCPU threads (SIGUSR1) and Go
// preemption (SIGURG) is denied. With the sysctl at 0 they never match.
const stackedPeerRules = `  # Bedrock: the same peers when the runtime's exec transition is stacked
  # (kernel.apparmor_restrict_unprivileged_unconfined=1).
  signal (send,receive) peer={{.Name}}//&unconfined,
  ptrace (trace,tracedby,read,readby) peer={{.Name}}//&unconfined,
}
`

type appArmorData struct {
	Abi           string
	Name          string
	Imports       []string
	InnerImports  []string
	DaemonProfile string
	RootlessKit   string
}

// AppArmorEnabled mirrors containerd's HostSupports (pkg/apparmor): only
// then does containerd apply cri-containerd.apparmor.d to containers.
func AppArmorEnabled(root string) bool {
	if !exists(filepath.Join(root, "sys", "kernel", "security", "apparmor")) || !exists(filepath.Join(root, "sbin", "apparmor_parser")) {
		return false
	}
	enabled, err := os.ReadFile(filepath.Join(root, "sys", "module", "apparmor", "parameters", "enabled"))
	return err == nil && len(enabled) > 1 && enabled[0] == 'Y'
}

// EnsureContainerdAppArmor installs and loads containerd's runtime-default
// profile with the stacked-peer rules. It reports false and does nothing when
// AppArmor is not enabled, as containerd then applies no profile.
func EnsureContainerdAppArmor(ctx context.Context, e Exec, root string) (bool, error) {
	if !AppArmorEnabled(root) {
		return false, nil
	}
	profile, err := ContainerdAppArmorProfile(root)
	if err != nil {
		return false, err
	}
	path := filepath.Join(root, ContainerdAppArmorFile)
	if _, err := ReplaceFile(path, profile, 0o644); err != nil {
		return false, err
	}
	if _, err := e.Run(ctx, "apparmor_parser", "-r", path); err != nil {
		return false, err
	}
	return true, nil
}

// ContainerdAppArmorProfile renders the profile the way containerd's loadData
// does, with the daemon profile fixed to unconfined (k0s runs containerd
// unconfined) and no RootlessKit rule (k0s containerd is not rootless).
func ContainerdAppArmorProfile(root string) (string, error) {
	return renderAppArmor(withStackedPeers(containerdAppArmorTemplate), root)
}

func withStackedPeers(base string) string {
	body, ok := strings.CutSuffix(base, "}\n")
	if !ok {
		panic("containerd AppArmor template does not end with the profile's closing brace")
	}
	return body + stackedPeerRules
}

func renderAppArmor(text, root string) (string, error) {
	tmpl, err := template.New("apparmor_profile").Parse(text)
	if err != nil {
		return "", err
	}
	macros := filepath.Join(root, hostpaths.AppArmorDir)
	data := appArmorData{Name: containerdAppArmorProfile, DaemonProfile: "unconfined"}
	if exists(filepath.Join(macros, "abi", "3.0")) {
		data.Abi = "abi/3.0"
	}
	if exists(filepath.Join(macros, "tunables", "global")) {
		data.Imports = append(data.Imports, "#include <tunables/global>")
	} else {
		data.Imports = append(data.Imports, "@{PROC}=/proc/")
	}
	if exists(filepath.Join(macros, "abstractions", "base")) {
		data.InnerImports = append(data.InnerImports, "#include <abstractions/base>")
	}
	var b bytes.Buffer
	if err := tmpl.Execute(&b, data); err != nil {
		return "", err
	}
	return b.String(), nil
}
