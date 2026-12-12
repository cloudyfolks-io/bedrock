package host

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const stackedSignal = "  signal (send,receive) peer=cri-containerd.apparmor.d//&unconfined,\n"
const stackedPtrace = "  ptrace (trace,tracedby,read,readby) peer=cri-containerd.apparmor.d//&unconfined,\n"

func appArmorHost(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for path, content := range map[string]string{
		"sys/kernel/security/apparmor/profiles":  "",
		"sbin/apparmor_parser":                   "",
		"sys/module/apparmor/parameters/enabled": "Y\n",
		"etc/apparmor.d/abi/3.0":                 "",
		"etc/apparmor.d/tunables/global":         "",
		"etc/apparmor.d/abstractions/base":       "",
	} {
		writeTestFile(t, filepath.Join(root, path), content)
	}
	return root
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestContainerdAppArmorProfileIsUpstreamPlusStackedPeers(t *testing.T) {
	root := appArmorHost(t)
	got, err := ContainerdAppArmorProfile(root)
	if err != nil {
		t.Fatal(err)
	}
	base, err := renderAppArmor(containerdAppArmorTemplate, root)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{stackedSignal, stackedPtrace} {
		if strings.Count(got, want) != 1 {
			t.Fatalf("profile lacks %q:\n%s", want, got)
		}
	}
	added := strings.TrimPrefix(got, strings.TrimSuffix(base, "}\n"))
	if added == got || !strings.HasSuffix(added, stackedSignal+stackedPtrace+"}\n") {
		t.Fatalf("profile is not containerd's template plus the stacked rules:\n%s", got)
	}
	for _, line := range strings.Split(strings.TrimSuffix(added, "}\n"), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") && !strings.Contains(line, "peer=cri-containerd.apparmor.d//&unconfined,") {
			t.Fatalf("unexpected extra rule %q", line)
		}
	}
	for _, want := range []string{
		"abi <abi/3.0>,\n",
		"#include <tunables/global>\n",
		"profile cri-containerd.apparmor.d flags=(attach_disconnected,mediate_deleted) {\n",
		"  #include <abstractions/base>\n",
		"  signal (receive) peer=unconfined,\n  # runc may",
		"  signal (send,receive) peer=cri-containerd.apparmor.d,\n",
		"  ptrace (trace,tracedby,read,readby) peer=cri-containerd.apparmor.d,\n",
		"  deny mount,\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("profile lacks %q:\n%s", want, got)
		}
	}
}

func TestContainerdAppArmorProfileWithoutMacros(t *testing.T) {
	got, err := ContainerdAppArmorProfile(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "abi <") || strings.Contains(got, "#include") || !strings.Contains(got, "@{PROC}=/proc/\n") {
		t.Fatalf("profile without macros:\n%s", got)
	}
}

func TestEnsureContainerdAppArmorWritesAndLoads(t *testing.T) {
	root := appArmorHost(t)
	path := filepath.Join(root, "etc/apparmor.d/bedrock-cri-containerd")
	e := &FakeExec{Responses: map[string]string{"apparmor_parser -r " + path: ""}}
	for range 2 {
		loaded, err := EnsureContainerdAppArmor(context.Background(), e, root)
		if err != nil || !loaded {
			t.Fatalf("loaded %v err %v", loaded, err)
		}
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := ContainerdAppArmorProfile(root)
	if string(got) != want {
		t.Fatalf("profile file %q", got)
	}
	if strings.Join(e.Calls, "\n") != "apparmor_parser -r "+path+"\napparmor_parser -r "+path {
		t.Fatalf("calls %q", e.Calls)
	}
}

func TestEnsureContainerdAppArmorSkipsWithoutAppArmor(t *testing.T) {
	for name, mutate := range map[string]func(root string){
		"no securityfs": func(root string) { os.RemoveAll(filepath.Join(root, "sys/kernel/security/apparmor")) },
		"no parser":     func(root string) { os.Remove(filepath.Join(root, "sbin/apparmor_parser")) },
		"disabled": func(root string) {
			writeTestFile(t, filepath.Join(root, "sys/module/apparmor/parameters/enabled"), "N\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := appArmorHost(t)
			mutate(root)
			e := &FakeExec{}
			loaded, err := EnsureContainerdAppArmor(context.Background(), e, root)
			if err != nil || loaded {
				t.Fatalf("loaded %v err %v", loaded, err)
			}
			if len(e.Calls) != 0 {
				t.Fatalf("calls %q", e.Calls)
			}
			if _, err := os.Stat(filepath.Join(root, "etc/apparmor.d/bedrock-cri-containerd")); !os.IsNotExist(err) {
				t.Fatalf("profile written without AppArmor: %v", err)
			}
		})
	}
}

func TestEnsureContainerdAppArmorReportsParserFailure(t *testing.T) {
	root := appArmorHost(t)
	e := &FakeExec{ErrorPrefixes: map[string]error{"apparmor_parser -r ": &ExitError{Code: 1}}}
	if _, err := EnsureContainerdAppArmor(context.Background(), e, root); err == nil {
		t.Fatal("parser failure was ignored")
	}
}
