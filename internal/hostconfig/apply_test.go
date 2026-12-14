package hostconfig

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/pkgmgr"
)

func stateOf(steps []v1alpha1.StepResult, name string) v1alpha1.StepResult {
	for _, step := range steps {
		if step.Name == name {
			return step
		}
	}
	return v1alpha1.StepResult{}
}

func TestApplyRunsEveryStep(t *testing.T) {
	root := t.TempDir()
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": ""}, Responses: map[string]string{
		"dnf install -y qemu-kvm":             "",
		"modprobe kvm":                        "",
		"modprobe vhost_net":                  "",
		"systemctl daemon-reload":             "",
		"systemctl enable --now demo.service": "",
	}}
	spec := v1alpha1.HostConfigSpec{
		Packages:          []string{"qemu-kvm"},
		Modules:           []string{"kvm", "vhost_net"},
		Sysctls:           map[string]string{"net.ipv4.ip_forward": "1", "fs.inotify.max_user_watches": "1048576"},
		KernelCmdline:     []string{"intel_iommu=on"},
		Units:             []v1alpha1.UnitSpec{{Name: "demo.service", Content: "[Unit]\nDescription=demo\n", Enabled: true}},
		ContainerdMirrors: []v1alpha1.MirrorSpec{{Registry: "_default", Endpoint: "https://mirror.example"}, {Registry: "quay.io", Endpoint: "https://quay-mirror.example"}},
	}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "dnf", Root: root}}, spec)
	if Failed(steps) {
		t.Fatalf("steps %+v", steps)
	}
	for _, name := range []string{"packages", "modules", "sysctls", "units", "containerdMirrors", "containerdDevices"} {
		if stateOf(steps, name).State != "Applied" {
			t.Fatalf("%s: %+v", name, stateOf(steps, name))
		}
	}
	if stateOf(steps, "kernelCmdline").State != "Skipped" || stateOf(steps, "nmstate").State != "Skipped" || stateOf(steps, "containerdAppArmor").State != "Skipped" {
		t.Fatalf("skipped steps %+v", steps)
	}
	modules, _ := os.ReadFile(filepath.Join(root, "etc", "modules-load.d", "bedrock.conf"))
	if string(modules) != "kvm\nvhost_net\n" {
		t.Fatalf("modules file %q", modules)
	}
	sysctl, _ := os.ReadFile(filepath.Join(root, "etc", "sysctl.d", "90-bedrock.conf"))
	if string(sysctl) != "fs.inotify.max_user_watches = 1048576\nnet.ipv4.ip_forward = 1\n" {
		t.Fatalf("sysctl file %q", sysctl)
	}
	unit, _ := os.ReadFile(filepath.Join(root, "etc", "systemd", "system", "demo.service"))
	if !strings.Contains(string(unit), "Description=demo") {
		t.Fatalf("unit %q", unit)
	}
	hosts, _ := os.ReadFile(filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d", "quay.io", "hosts.toml"))
	if !strings.Contains(string(hosts), `[host."https://quay-mirror.example"]`) {
		t.Fatalf("hosts.toml %q", hosts)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml")); err != nil {
		t.Fatal(err)
	}
}

func TestApplyContinuesAfterFailure(t *testing.T) {
	root := t.TempDir()
	exec := &host.FakeExec{
		Responses:        map[string]string{"modprobe missing": ""},
		ResponsePrefixes: map[string]string{"sysctl -p ": ""},
		Errors:           map[string]error{"modprobe missing": &host.ExitError{Code: 1}},
	}
	spec := v1alpha1.HostConfigSpec{Modules: []string{"missing"}, Sysctls: map[string]string{"a": "1"}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, spec)
	if !Failed(steps) {
		t.Fatal("expected failure")
	}
	if stateOf(steps, "modules").State != "Failed" || stateOf(steps, "modules").Message == "" {
		t.Fatalf("modules %+v", stateOf(steps, "modules"))
	}
	if stateOf(steps, "sysctls").State != "Applied" {
		t.Fatalf("sysctls must still run: %+v", stateOf(steps, "sysctls"))
	}
}

func TestApplyTriesEveryModule(t *testing.T) {
	root := t.TempDir()
	exec := &host.FakeExec{
		Responses:        map[string]string{"modprobe kvm": "", "modprobe vhost_net": ""},
		ResponsePrefixes: map[string]string{"sysctl -p ": ""},
		Errors:           map[string]error{"modprobe kvm": &host.ExitError{Code: 1}, "modprobe vhost_net": &host.ExitError{Code: 1}},
	}
	spec := v1alpha1.HostConfigSpec{Modules: []string{"kvm", "vhost_net"}, Sysctls: map[string]string{"a": "1"}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, spec)
	modules := stateOf(steps, "modules")
	if modules.State != "Failed" {
		t.Fatalf("modules %+v", modules)
	}
	if modules.Message != "kvm: exit status 1; vhost_net: exit status 1" {
		t.Fatalf("message %q", modules.Message)
	}
	if len(exec.Calls) < 2 || exec.Calls[0] != "modprobe kvm" || exec.Calls[1] != "modprobe vhost_net" {
		t.Fatalf("calls %v", exec.Calls)
	}
	if stateOf(steps, "sysctls").State != "Applied" {
		t.Fatalf("sysctls must still run: %+v", stateOf(steps, "sysctls"))
	}
}

func TestApplyDisablesUnits(t *testing.T) {
	root := t.TempDir()
	exec := &host.FakeExec{Responses: map[string]string{"systemctl daemon-reload": "", "systemctl disable --now old.service": ""}, ResponsePrefixes: map[string]string{"sysctl -p ": ""}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, v1alpha1.HostConfigSpec{Units: []v1alpha1.UnitSpec{{Name: "old.service", Content: "[Unit]\n", Enabled: false}}})
	if stateOf(steps, "units").State != "Applied" {
		t.Fatalf("units %+v", stateOf(steps, "units"))
	}
}

func TestApplyRestartsChangedEnabledUnits(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "etc", "systemd", "system")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"app.service": "old", "same.service": "same", "off.service": "old"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"systemctl ": "", "sysctl -p ": ""}}
	units := []v1alpha1.UnitSpec{{Name: "app.service", Content: "new", Enabled: true}, {Name: "same.service", Content: "same", Enabled: true}, {Name: "off.service", Content: "new", Enabled: false}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, v1alpha1.HostConfigSpec{Units: units})
	if stateOf(steps, "units").State != "Applied" {
		t.Fatalf("units %+v", stateOf(steps, "units"))
	}
	restarts := []string{}
	for _, call := range exec.Calls {
		if strings.HasPrefix(call, "systemctl restart ") {
			restarts = append(restarts, call)
		}
	}
	if len(restarts) != 1 || restarts[0] != "systemctl restart app.service" {
		t.Fatalf("only the changed enabled unit may restart, got %v", restarts)
	}
}

func TestApplyRemovesMirrorsNoLongerWanted(t *testing.T) {
	root := t.TempDir()
	certs := filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d")
	stale := filepath.Join(certs, "quay.io", "hosts.toml")
	handWritten := filepath.Join(certs, "_default", "hosts.toml")
	for path, content := range map[string]string{
		stale: "[host.\"https://old.example\"]\n",
		filepath.Join(certs, "quay.io", host.RegistryMarker): "registry = \"quay.io\"\n",
		handWritten: "server = \"https://127.0.0.1:1\"\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": ""}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, v1alpha1.HostConfigSpec{})
	if stateOf(steps, "containerdMirrors").State != "Applied" {
		t.Fatalf("containerdMirrors %+v", stateOf(steps, "containerdMirrors"))
	}
	if _, err := os.Stat(filepath.Dir(stale)); !os.IsNotExist(err) {
		t.Fatalf("a mirror Bedrock wrote and no longer in the HostConfig must be removed, stat error %v", err)
	}
	if got, err := os.ReadFile(handWritten); err != nil || string(got) != "server = \"https://127.0.0.1:1\"\n" {
		t.Fatalf("a hand-written registry dir must stay: %q %v", got, err)
	}
}

func TestApplyReportsAHandWrittenMirrorDir(t *testing.T) {
	root := t.TempDir()
	handWritten := filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml")
	if err := os.MkdirAll(filepath.Dir(handWritten), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(handWritten, []byte("server = \"https://127.0.0.1:1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": ""}}
	spec := v1alpha1.HostConfigSpec{ContainerdMirrors: []v1alpha1.MirrorSpec{{Registry: "_default", Endpoint: "https://mirror.example"}}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, spec)
	got := stateOf(steps, "containerdMirrors")
	if got.State != StateFailed || !strings.Contains(got.Message, filepath.Dir(handWritten)) || !strings.Contains(got.Message, "hand-written") {
		t.Fatalf("containerdMirrors %+v", got)
	}
	if b, _ := os.ReadFile(handWritten); string(b) != "server = \"https://127.0.0.1:1\"\n" {
		t.Fatalf("hand-written hosts.toml changed: %q", b)
	}
}

func TestApplyLoadsTheContainerdAppArmorProfile(t *testing.T) {
	root := t.TempDir()
	for _, path := range []string{"sys/kernel/security/apparmor/profiles", "sbin/apparmor_parser", "sys/module/apparmor/parameters/enabled"} {
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, path), []byte("Y\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	profile := filepath.Join(root, host.ContainerdAppArmorFile)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": ""}, Responses: map[string]string{"apparmor_parser -r " + profile: ""}}
	steps := Apply(context.Background(), Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}, v1alpha1.HostConfigSpec{})
	if stateOf(steps, "containerdAppArmor").State != "Applied" {
		t.Fatalf("containerdAppArmor %+v", stateOf(steps, "containerdAppArmor"))
	}
	if content, err := os.ReadFile(profile); err != nil || !strings.Contains(string(content), "peer=cri-containerd.apparmor.d//&unconfined,") {
		t.Fatalf("profile %q %v", content, err)
	}
}

func TestApplyKeepsLVMOffTheGuestVolumes(t *testing.T) {
	root := t.TempDir()
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": ""}}
	deps := Deps{Exec: exec, Root: root, Packages: pkgmgr.Manager{Exec: exec, Family: "apt", Root: root}}
	if got := stateOf(Apply(context.Background(), deps, v1alpha1.HostConfigSpec{}), "lvmFilter"); got.State != "Skipped" || got.Message != "lvm2 is not installed" {
		t.Fatalf("lvmFilter without lvm2 %+v", got)
	}
	if err := os.MkdirAll(filepath.Join(root, "etc", "lvm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "etc", "lvm", "lvm.conf"), []byte("devices {\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := stateOf(Apply(context.Background(), deps, v1alpha1.HostConfigSpec{}), "lvmFilter"); got.State != "Applied" {
		t.Fatalf("lvmFilter %+v", got)
	}
	local, _ := os.ReadFile(filepath.Join(root, "etc", "lvm", "lvmlocal.conf"))
	if !strings.Contains(string(local), `global_filter = [ "r|^/dev/rbd|", "r|^/dev/nbd|" ]`) {
		t.Fatalf("lvmlocal.conf %q", local)
	}
}
