package cli

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/encryption"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func TestJoinRequiresToken(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"join"}, &out, &errOut); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !bytes.Contains(errOut.Bytes(), []byte("--token")) {
		t.Fatalf("stderr %q", errOut.String())
	}
}

func TestJoinRejectsGarbageToken(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"join", "--token", "###"}, &out, &errOut); code != 1 {
		t.Fatalf("exit %d", code)
	}
}

func joinToken(t *testing.T) string {
	t.Helper()
	return joinTokenWithRoles(t, "workload")
}

func joinTokenWithRoles(t *testing.T, roles ...string) string {
	t.Helper()
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: roles, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestRunJoinInstallsWhenNotRunning(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	executable := fakeExecutable(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: executable}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("joined as workload")) {
		t.Fatalf("stdout %s", out.String())
	}
	installed := false
	for _, call := range e.Calls {
		if call == "/usr/local/bin/k0s "+strings.Join(installArgs, " ") {
			installed = true
		}
	}
	if !installed {
		t.Fatal("expected k0s install to run when not already running")
	}
	assertAgentInstalled(t, root, dataDir, executable)
	assertDeviceOwnership(t, root)
	assertContainerdAppArmorBeforeK0s(t, root, e)
}

func TestRunJoinAcceptsAVIPThatAnswersPing(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	delete(e.Errors, "ping -c 1 -W 1 10.0.10.10")
	e.Responses["ping -c 1 -W 1 10.0.10.10"] = ""
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if bytes.Contains(out.Bytes(), []byte("vip-free")) {
		t.Fatalf("join must not check that the vip is free: %s", out.String())
	}
}

func controlPlaneJoinToken(t *testing.T) string {
	t.Helper()
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"control-plane"}, K0sToken: "tok",
		K0sConfig:  []byte("apiVersion: k0s.k0sproject.io/v1beta1\nkind: ClusterConfig\n"),
		AuthnFiles: map[string][]byte{"authentication.yaml": []byte("authn-config"), "webhook.kubeconfig": []byte("webhook-config"), "webhook-token": []byte("webhook-bearer")},
		VIP:        "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestRunJoinRejectsControlPlaneWithoutConfig(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"control-plane"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	executable := fakeExecutable(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: executable}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 1 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "k0s.yaml")); !os.IsNotExist(err) {
		t.Fatal("k0s.yaml must not be written without a k0s config")
	}
	for _, call := range e.Calls {
		if strings.Contains(call, "k0s install") {
			t.Fatal("k0s must not be installed without a k0s config")
		}
	}
}

func TestRunJoinControlPlaneEnablesWorkerWithoutWorkloadRole(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	configPath := filepath.Join(root, "etc", "k0s", "k0s.yaml")
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{
		Role: "controller", Force: true, ConfigPath: configPath, TokenFile: tokenPath,
		EnableWorker: true, NoTaints: true, DynamicConfig: true, Labels: roles.Labels([]string{"control-plane"}),
		KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents,
	})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	executable := fakeExecutable(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: executable, NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	installed := false
	for _, call := range e.Calls {
		if call == "/usr/local/bin/k0s "+strings.Join(installArgs, " ") {
			installed = true
		}
	}
	if !installed {
		t.Fatal("expected controller install to enable the kubelet")
	}
	vipUnit, err := os.ReadFile(filepath.Join(root, "etc", "systemd", "system", "bedrock-vip.service"))
	if err != nil || string(vipUnit) != host.VIPUnit("10.0.10.10", "bond0.10") {
		t.Fatalf("vip unit %q %v", vipUnit, err)
	}
	vipEnabled := false
	for _, call := range e.Calls {
		if call == "systemctl enable bedrock-vip.service" {
			vipEnabled = true
		}
	}
	if !vipEnabled {
		t.Fatal("expected the vip unit to be enabled")
	}
}

func TestRunJoinFromBundle(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	workDir := filepath.Join(root, "var", "lib", "bedrock")
	k0sBin := filepath.Join(root, "usr", "local", "bin", "k0s")
	bundlePath, sum := buildFixtureBundle(t, "v0.1.0-test", "v1.99.0+k0s.0")
	e.Errors[k0sBin+" status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), Taints: []string{"bedrock.cloudyfolks.io/images-importing=true:NoSchedule"}, KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses[k0sBin+" "+strings.Join(installArgs, " ")] = ""
	e.Responses[k0sBin+" start"] = ""
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "v1.99.0+k0s.0", K0sChecksums: map[string]string{fixtureArch: sum},
		SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	executable := fakeExecutable(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: executable}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", k0sBin, "--bundle", bundlePath, "--work-dir", workDir}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	got, err := os.ReadFile(k0sBin)
	if err != nil {
		t.Fatalf("k0s binary not installed from bundle: %v", err)
	}
	if string(got) != fakeK0sContent {
		t.Fatalf("k0s binary content %q, want %q", got, fakeK0sContent)
	}
	entries, err := os.ReadDir(filepath.Join(dataDir, "images"))
	if err != nil {
		t.Fatal(err)
	}
	tars, airgap := 0, false
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tar") {
			tars++
		}
		if entry.Name() == "k0s-airgap.tar" {
			airgap = true
		}
	}
	if tars != 3 || !airgap {
		t.Fatalf("images dir entries %v", entries)
	}
	if _, err := os.Stat(filepath.Join(workDir, "bundle")); !os.IsNotExist(err) {
		t.Fatal("extracted bundle dir must be removed after a successful join")
	}
	for _, name := range []string{release.BundleFileName, "k0s-airgap.tar"} {
		if _, err := os.Stat(filepath.Join(root, "var/lib/bedrock/images/v0.1.0-test", fixtureArch, name)); err != nil {
			t.Fatalf("a joined host must archive what names its images, or they are never removed: %v", err)
		}
	}
	pending, found, err := host.ReadJoinImages(root)
	if err != nil || !found || len(pending.Images) != tars-1 || pending.Missing != len(pending.Images) {
		t.Fatalf("the agent needs the images of the bundle to lift the taint: %+v %v %v", pending, found, err)
	}
}

func TestRunJoinSkipsInstallWhenAlreadyRunning(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	scriptRunning(t, e, root, dataDir, k0sWorker)
	executable := fakeExecutable(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: executable}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	for _, call := range e.Calls {
		if strings.Contains(call, "k0s install") || call == "/usr/local/bin/k0s start" {
			t.Fatalf("k0s must not be reinstalled or restarted when already running, got %q", call)
		}
	}
}

func TestRunJoinWritesMirror(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
		Mirror: "https://m.example",
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	got, err := os.ReadFile(filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "https://m.example") {
		t.Fatalf("hosts.toml %q", got)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "containerd.d", "certs.d", "_default", host.RegistryMarker)); err != nil {
		t.Fatalf("the mirror dir must carry the Bedrock marker so host management owns it: %v", err)
	}
}

type filesAtStart struct {
	*host.FakeExec
	paths   []string
	present *bool
}

func (f filesAtStart) Run(ctx context.Context, name string, args ...string) (string, error) {
	if strings.HasSuffix(strings.TrimSpace(name+" "+strings.Join(args, " ")), "k0s start") {
		*f.present = allExist(f.paths)
	}
	return f.FakeExec.Run(ctx, name, args...)
}

func allExist(paths []string) bool {
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return true
}

func authnPaths(root string) []string {
	return []string{filepath.Join(root, "etc", "bedrock", "authn", "authentication.yaml"), filepath.Join(root, "etc", "bedrock", "authn", "webhook.kubeconfig"), filepath.Join(root, "etc", "bedrock", "authn", "webhook-token")}
}

func TestJoinWritesAuthnFiles(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	installArgs := k0s.InstallArgs(k0s.InstallOptions{
		Role: "controller", Force: true, ConfigPath: filepath.Join(root, "etc", "k0s", "k0s.yaml"), TokenFile: filepath.Join(root, "etc", "k0s", "join-token"),
		EnableWorker: true, NoTaints: true, DynamicConfig: true, Labels: roles.Labels([]string{"control-plane"}),
		KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents,
	})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	present := false
	exec := filesAtStart{FakeExec: e, paths: authnPaths(root), present: &present}
	deps := InitDeps{Exec: exec, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if !present {
		t.Fatal("the authn files must exist before k0s starts")
	}
	for path, want := range map[string]string{authnPaths(root)[0]: "authn-config", authnPaths(root)[1]: "webhook-config"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q %v", path, got, err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v %v", path, info, err)
		}
	}
}

func auditPolicyPaths(root string) []string {
	return []string{filepath.Join(root, "etc", "bedrock", "audit", "policy.yaml")}
}

func joinAuditPolicyPresentAtStart(t *testing.T, token string, controlPlane bool) (bool, int) {
	t.Helper()
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	if !controlPlane {
		installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
		e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	}
	if controlPlane {
		installArgs := k0s.InstallArgs(k0s.InstallOptions{
			Role: "controller", Force: true, ConfigPath: filepath.Join(root, "etc", "k0s", "k0s.yaml"), TokenFile: filepath.Join(root, "etc", "k0s", "join-token"),
			EnableWorker: true, NoTaints: true, DynamicConfig: true, Labels: roles.Labels([]string{"control-plane"}),
			KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents,
		})
		e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	}
	present := false
	exec := filesAtStart{FakeExec: e, paths: auditPolicyPaths(root), present: &present}
	deps := InitDeps{Exec: exec, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	_, statErr := os.Stat(auditPolicyPaths(root)[0])
	return present, map[bool]int{true: 1, false: 0}[statErr == nil]
}

func TestJoinWritesAuditPolicyBeforeStart(t *testing.T) {
	present, _ := joinAuditPolicyPresentAtStart(t, controlPlaneJoinToken(t), true)
	if !present {
		t.Fatal("the audit policy must exist before k0s starts on a control-plane join")
	}
}

func TestJoinWorkerWritesNoAuditPolicy(t *testing.T) {
	_, written := joinAuditPolicyPresentAtStart(t, joinToken(t), false)
	if written != 0 {
		t.Fatal("a worker join must not write the audit policy")
	}
}

func TestJoinRefusesControllerTokenWithoutAuthnFiles(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"control-plane"}, K0sToken: "tok",
		K0sConfig: []byte("apiVersion: k0s.k0sproject.io/v1beta1\nkind: ClusterConfig\n"),
		VIP:       "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 1 || !strings.Contains(errOut.String(), "authentication.yaml") {
		t.Fatalf("exit %d stderr %s", code, errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "k0s.yaml")); !os.IsNotExist(err) {
		t.Fatal("k0s.yaml must not be written without the authn files")
	}
	for _, call := range e.Calls {
		if strings.Contains(call, "k0s install") {
			t.Fatal("k0s must not be installed without the authn files")
		}
	}
}

func TestCheckAuthnFilesRefusesOtherNames(t *testing.T) {
	complete := map[string][]byte{"authentication.yaml": []byte("a"), "webhook.kubeconfig": []byte("w"), "webhook-token": []byte("t")}
	if err := checkAuthnFiles(complete); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../../usr/local/bin/k0s", "ca.key"} {
		files := map[string][]byte{"authentication.yaml": []byte("a"), "webhook.kubeconfig": []byte("w"), "webhook-token": []byte("t"), name: []byte("x")}
		if err := checkAuthnFiles(files); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("a token file named %q must be refused: %v", name, err)
		}
	}
	if err := checkAuthnFiles(map[string][]byte{"authentication.yaml": []byte("a"), "webhook-token": []byte("t"), "webhook.kubeconfig": nil}); err == nil || !strings.Contains(err.Error(), "webhook.kubeconfig") {
		t.Fatalf("an empty webhook file must be refused: %v", err)
	}
}

func fakeCluster(t *testing.T, objects ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func clusterWith(t *testing.T, objects ...client.Object) func(string) (client.Client, error) {
	t.Helper()
	c := fakeCluster(t, objects...)
	return func(string) (client.Client, error) { return c, nil }
}

func controllerJoinHost(t *testing.T) (string, string, *host.FakeExec) {
	t.Helper()
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	installArgs := k0s.InstallArgs(k0s.InstallOptions{
		Role: "controller", Force: true, ConfigPath: filepath.Join(root, "etc", "k0s", "k0s.yaml"), TokenFile: filepath.Join(root, "etc", "k0s", "join-token"),
		EnableWorker: true, NoTaints: true, DynamicConfig: true, Labels: roles.Labels([]string{"control-plane"}),
		KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir, DisableComponents: k0s.DefaultDisabledComponents,
	})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	return root, dataDir, e
}

func clusterAuthnSecretsFor(t *testing.T, bearer string) ([]byte, []byte, []client.Object) {
	t.Helper()
	certPEM, keyPEM, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, keyPEM, []client.Object{apiserver.CASecret(certPEM, keyPEM), operator.WebhookTokenSecret(bearer)}
}

func TestJoinRestoresAuthnBootstrapFromTheCluster(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	certPEM, keyPEM, secrets := clusterAuthnSecretsFor(t, "cluster-bearer")
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t, secrets...)}
	var out, errOut bytes.Buffer
	if code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	dir := filepath.Join(root, "var", "lib", "bedrock", "authn")
	for name, want := range map[string]string{"ca.crt": string(certPEM), "ca.key": string(keyPEM), "webhook-token": "cluster-bearer"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q %v", name, got, err)
		}
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v %v", name, info, err)
		}
	}
}

func TestJoinWithoutClusterMaterialLeavesNoBootstrap(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	if code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "var", "lib", "bedrock", "authn")); !os.IsNotExist(err) {
		t.Fatalf("a join must not make authn material: %v", err)
	}
}

func TestJoinRefusesOtherAuthnBootstrap(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	_, _, secrets := clusterAuthnSecretsFor(t, "cluster-bearer")
	dir := filepath.Join(root, "var", "lib", "bedrock", "authn")
	if _, _, err := loadOrBootstrapAuthn(dir, rand.Reader, time.Now(), "lab.example"); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, "ca.key"))
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t, secrets...)}
	var out, errOut bytes.Buffer
	// No record names the cluster of the material, so the join stops before
	// it installs k0s, not after the new member has joined etcd.
	if code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "Bedrock PKI of another cluster: /var/lib/bedrock/authn") {
		t.Fatalf("exit %d stderr %s", code, errOut.String())
	}
	if slices.ContainsFunc(e.Calls, func(call string) bool { return strings.Contains(call, "install controller") }) {
		t.Fatalf("k0s must not be installed: %v", e.Calls)
	}
	if after, err := os.ReadFile(filepath.Join(dir, "ca.key")); err != nil || string(after) != string(before) {
		t.Fatal("the host material must stay")
	}
}

func startJoinAPI(t *testing.T, status int, ca k0s.CA) (string, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if status != http.StatusOK {
			http.Error(w, "invalid token", status)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string][]byte{"cert": ca.Cert, "key": ca.Key})
	}))
	t.Cleanup(srv.Close)
	kubeconfig := fmt.Sprintf("apiVersion: v1\nkind: Config\nclusters:\n- name: k0s\n  cluster:\n    server: %s\n    certificate-authority-data: %s\ncontexts:\n- name: k0s\n  context:\n    cluster: k0s\n    user: controller-join\ncurrent-context: k0s\nusers:\n- name: controller-join\n  user:\n    token: abcdef.0123456789abcdef\n",
		srv.URL, base64.StdEncoding.EncodeToString(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))
	var zipped bytes.Buffer
	writer := gzip.NewWriter(&zipped)
	if _, err := writer.Write([]byte(kubeconfig)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(zipped.Bytes()), requests
}

func newJoinCA(t *testing.T) k0s.CA {
	t.Helper()
	certPEM, keyPEM, err := apiserver.NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return k0s.CA{Cert: certPEM, Key: keyPEM}
}

var testEncryptionKey = bytes.Repeat([]byte{7}, 32)

func testEncryptionContent(t *testing.T) []byte {
	t.Helper()
	content, err := encryption.NewConfig(bytes.NewReader(testEncryptionKey), nil)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func encryptionJoinToken(t *testing.T, nodeRoles []string, k0sToken string, apiArgs map[string]string) string {
	t.Helper()
	config, err := k0s.RenderConfig(k0s.Config{VIP: "10.0.10.10", SANs: []string{"10.0.10.10"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12", APIExtraArgs: apiArgs})
	if err != nil {
		t.Fatal(err)
	}
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: nodeRoles, K0sToken: k0sToken, K0sConfig: config,
		AuthnFiles: map[string][]byte{"authentication.yaml": []byte("authn-config"), "webhook.kubeconfig": []byte("webhook-config"), "webhook-token": []byte("webhook-bearer")},
		VIP:        "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func configClient(t *testing.T, seen *[]*rest.Config, objects ...client.Object) func(*rest.Config) (client.Client, error) {
	t.Helper()
	c := fakeCluster(t, objects...)
	return func(config *rest.Config) (client.Client, error) {
		*seen = append(*seen, config)
		return c, nil
	}
}

func runJoinWithToken(t *testing.T, root, dataDir string, exec host.Exec, token string, newConfigClient func(*rest.Config) (client.Client, error)) (int, string, string) {
	t.Helper()
	deps := InitDeps{Exec: exec, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t), NewConfigClient: newConfigClient}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	return code, out.String(), errOut.String()
}

func k0sInstallCalled(e *host.FakeExec) bool {
	for _, call := range e.Calls {
		if strings.Contains(call, "k0s install") {
			return true
		}
	}
	return false
}

func TestRunJoinFetchesEncryptionFile(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	content := testEncryptionContent(t)
	k0sToken, requests := startJoinAPI(t, http.StatusOK, newJoinCA(t))
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, encryption.Args())
	path := filepath.Join(root, encryption.File)
	present := false
	var seen []*rest.Config
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, filesAtStart{FakeExec: e, paths: []string{path}, present: &present}, token, configClient(t, &seen, encryption.Secret(content)))
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if !present {
		t.Fatal("the encryption file must exist before k0s starts")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("encryption file %q %v, want %q", got, err, content)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("encryption file %v %v", info, err)
	}
	if info, err := os.Stat(filepath.Dir(path)); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("encryption dir %v %v", info, err)
	}
	if !strings.Contains(stdout, "==> secrets encryption\n") {
		t.Fatalf("stdout lacks the encryption step: %s", stdout)
	}
	if requests.Load() != 1 || len(seen) != 1 {
		t.Fatalf("join api requests %d, secret clients %d", requests.Load(), len(seen))
	}
	if seen[0].Host != "https://10.0.10.10:6443" {
		t.Fatalf("secret read host %q", seen[0].Host)
	}
	block, _ := pem.Decode(seen[0].CertData)
	if block == nil {
		t.Fatalf("join client certificate is not PEM: %q", seen[0].CertData)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil || cert.Subject.CommonName != encryption.JoinUser {
		t.Fatalf("join certificate %v %v", cert, err)
	}
}

func TestRunJoinRefusesAnotherEncryptionPath(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	k0sToken, requests := startJoinAPI(t, http.StatusOK, newJoinCA(t))
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, map[string]string{encryption.ArgName: "/var/lib/k0s/pki/encryption.yaml"})
	var seen []*rest.Config
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, configClient(t, &seen))
	want := "the cluster keeps its encryption config at /var/lib/k0s/pki/encryption.yaml, this bedrock version expects /etc/bedrock/encryption/encryption.yaml"
	if code != 1 || !strings.Contains(stderr, want) {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if requests.Load() != 0 || len(seen) != 0 || len(e.Calls) != 0 {
		t.Fatalf("join api requests %d, secret clients %d, calls %v", requests.Load(), len(seen), e.Calls)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "k0s.yaml")); !os.IsNotExist(err) {
		t.Fatal("k0s.yaml must not be written")
	}
}

func TestRunJoinRefusedByJoinAPI(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	k0sToken, _ := startJoinAPI(t, http.StatusUnauthorized, k0s.CA{})
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, encryption.Args())
	var seen []*rest.Config
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, configClient(t, &seen))
	if code != 1 || !strings.Contains(stderr, "fetch the cluster CA") || !strings.Contains(stderr, "401") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if k0sInstallCalled(e) || len(seen) != 0 {
		t.Fatalf("k0s must not be installed after a refused join: calls %v", e.Calls)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "k0s.yaml")); !os.IsNotExist(err) {
		t.Fatal("k0s.yaml must not be written after a refused join")
	}
}

func TestRunJoinMissingEncryptionSecret(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	k0sToken, _ := startJoinAPI(t, http.StatusOK, newJoinCA(t))
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, encryption.Args())
	var seen []*rest.Config
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, configClient(t, &seen))
	if code != 1 || !strings.Contains(stderr, "kube-system/bedrock-secrets-encryption") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if k0sInstallCalled(e) {
		t.Fatalf("k0s must not be installed without the encryption secret: calls %v", e.Calls)
	}
	if _, err := os.Stat(filepath.Join(root, encryption.File)); !os.IsNotExist(err) {
		t.Fatalf("no encryption file may exist: %v", err)
	}
}

func TestRunJoinWithoutEncryption(t *testing.T) {
	root, dataDir, e := controllerJoinHost(t)
	k0sToken, requests := startJoinAPI(t, http.StatusOK, newJoinCA(t))
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, nil)
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, nil)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if requests.Load() != 0 {
		t.Fatalf("join api requests %d, want none", requests.Load())
	}
	if _, err := os.Stat(filepath.Join(root, encryption.File)); !os.IsNotExist(err) {
		t.Fatalf("no encryption file may exist: %v", err)
	}
}

func TestRunJoinWorkerSkipsEncryption(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: filepath.Join(root, "etc", "k0s", "join-token"), Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	k0sToken, requests := startJoinAPI(t, http.StatusOK, newJoinCA(t))
	token := encryptionJoinToken(t, []string{"workload"}, k0sToken, encryption.Args())
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, nil)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if requests.Load() != 0 {
		t.Fatalf("join api requests %d, want none", requests.Load())
	}
	if _, err := os.Stat(filepath.Join(root, encryption.File)); !os.IsNotExist(err) {
		t.Fatalf("no encryption file may exist: %v", err)
	}
}

func TestRunJoinRunningNodeSkipsEncryptionFetch(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	k0sToken, requests := startJoinAPI(t, http.StatusUnauthorized, k0s.CA{})
	identity, err := tokenIdentity(k0sToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeClusterIdentity(root, clusterIdentity{K0sCA: identity}); err != nil {
		t.Fatal(err)
	}
	scriptRunning(t, e, root, dataDir, k0sController)
	token := encryptionJoinToken(t, []string{"control-plane"}, k0sToken, encryption.Args())
	code, stdout, stderr := runJoinWithToken(t, root, dataDir, e, token, nil)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if requests.Load() != 0 {
		t.Fatalf("join api requests %d, want none", requests.Load())
	}
}

func TestRunJoinRefusesAKernelThatCannotMountAes256kKeys(t *testing.T) {
	root, e := fakeHost(t)
	if err := os.MkdirAll(filepath.Join(root, "proc", "sys", "kernel"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proc", "sys", "kernel", "osrelease"), []byte("6.8.0-45-generic\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := k0s.EncodeToken(k0s.Token{Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok", VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"}, CephxCipher: "aes256k"})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", raw, "--data-dir", filepath.Join(root, "var", "lib", "k0s"), "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code == 0 || !strings.Contains(out.String(), "kernel 7.0") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
}

var defaultKubeletArgs = k0s.KubeletArgs(k0s.KubeletConfigFrom(nil), 0)

// initKubeletArgs are the kubelet flags of bedrock init on fakeHost: the node
// address is the address of the management interface bond0.10.
var initKubeletArgs = slices.Concat(defaultKubeletArgs, []string{"--node-ip=10.0.10.11"})

func controlPlaneJoinTokenOn(t *testing.T, iface string) string {
	t.Helper()
	token, err := k0s.DecodeToken(controlPlaneJoinToken(t))
	if err != nil {
		t.Fatal(err)
	}
	token.ManagementInterface = iface
	encoded, err := k0s.EncodeToken(token)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestRunJoinControlPlanePutsTheVIPOnTheClusterInterface(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	e.Responses["ip -json link show"] = `[{"ifname":"lo"},{"ifname":"bond0.10"},{"ifname":"eno2"}]`
	e.Responses["ip -json -4 addr show dev eno2"] = `[{"addr_info":[{"family":"inet","local":"10.0.20.12","prefixlen":24}]}]`
	e.ResponsePrefixes = map[string]string{"/usr/local/bin/k0s install controller": ""}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinTokenOn(t, "eno2"), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	vipUnit, err := os.ReadFile(filepath.Join(root, "etc", "systemd", "system", "bedrock-vip.service"))
	if err != nil || string(vipUnit) != host.VIPUnit("10.0.10.10", "eno2") {
		t.Fatalf("the vip unit must use the kube-vip interface eno2, not the default route bond0.10: %q %v", vipUnit, err)
	}
}

func TestRunJoinControlPlaneAdvertisesItsManagementAddress(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	e.Responses["ip -json link show"] = `[{"ifname":"lo"},{"ifname":"bond0.10"},{"ifname":"eno2"}]`
	e.Responses["ip -json -4 addr show dev eno2"] = `[{"addr_info":[{"family":"inet","local":"10.0.20.12","prefixlen":24}]}]`
	e.ResponsePrefixes = map[string]string{"/usr/local/bin/k0s install controller": ""}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinTokenOn(t, "eno2"), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	config, err := os.ReadFile(filepath.Join(root, "etc", "k0s", "k0s.yaml"))
	if err != nil || !strings.Contains(string(config), "address: 10.0.20.12") || !strings.Contains(string(config), "peerAddress: 10.0.20.12") {
		t.Fatalf("the API server and etcd of the joining controller must advertise its address on eno2: %v\n%s", err, config)
	}
	install := slices.IndexFunc(e.Calls, func(call string) bool {
		return strings.HasPrefix(call, "/usr/local/bin/k0s install controller") && strings.Contains(call, "--node-ip=10.0.20.12")
	})
	if install < 0 {
		t.Fatalf("the kubelet must advertise the address on eno2: %v", e.Calls)
	}
}

func workerJoinTokenOn(t *testing.T, iface string) string {
	t.Helper()
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
		ManagementInterface: iface,
	})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func TestRunJoinWorkerAdvertisesItsManagementAddress(t *testing.T) {
	for iface, want := range map[string]string{"bond0.10": "--node-ip=10.0.10.11", "eno2": ""} {
		root, e := fakeHost(t)
		dataDir := filepath.Join(root, "var", "lib", "k0s")
		e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
		e.Errors["ip -json -4 addr show dev eno2"] = &host.ExitError{Code: 1}
		e.ResponsePrefixes = map[string]string{"/usr/local/bin/k0s install worker": ""}
		deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
		var out, errOut bytes.Buffer
		code := RunJoin(context.Background(), []string{"--token", workerJoinTokenOn(t, iface), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
		if code != 0 {
			t.Fatalf("%s: exit %d\nstdout %s\nstderr %s", iface, code, out.String(), errOut.String())
		}
		install := slices.IndexFunc(e.Calls, func(call string) bool { return strings.HasPrefix(call, "/usr/local/bin/k0s install worker") })
		if install < 0 {
			t.Fatalf("%s: no install: %v", iface, e.Calls)
		}
		if got := strings.Contains(e.Calls[install], "--node-ip="); want == "" && got {
			t.Fatalf("a worker without %s keeps the address its kubelet picks: %s", iface, e.Calls[install])
		}
		if want != "" && !strings.Contains(e.Calls[install], want) {
			t.Fatalf("%s: the kubelet of a worker must advertise its management address: %s", iface, e.Calls[install])
		}
		if want == "" && !strings.Contains(errOut.String(), "no management address on eno2") {
			t.Fatalf("a worker without the interface must warn: %s", errOut.String())
		}
	}
}

func TestRunJoinControlPlaneRefusesAHostWithoutTheClusterInterface(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t), NewClient: clusterWith(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", controlPlaneJoinTokenOn(t, "eno2"), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "[fail] management-interface: interface eno2 not found") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if k0sInstallCalled(e) {
		t.Fatal("k0s must not be installed on a host without the cluster interface")
	}
}

func TestJoinVIPInterfaceKeepsTheDefaultRouteForWorkers(t *testing.T) {
	facts := host.Facts{DefaultInterface: "bond0.10"}
	token := k0s.Token{ManagementInterface: "eno2"}
	if got := joinVIPInterface(token, []string{"workload"}, facts); got != "bond0.10" {
		t.Fatalf("worker interface %q", got)
	}
	if got := joinVIPInterface(k0s.Token{}, []string{"control-plane"}, facts); got != "bond0.10" {
		t.Fatalf("a token without the interface keeps the default route, got %q", got)
	}
}

func TestRunJoinRefusesAHostInsideTheNetworksOfTheToken(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
		PodCIDR: "10.0.0.0/16", ServiceCIDR: "172.21.0.0/16", JoinCIDR: "172.22.0.0/16",
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), "pod network 10.0.0.0/16") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if k0sInstallCalled(e) {
		t.Fatal("k0s must not be installed on a host inside a cluster network")
	}
}

func TestRunJoinRecordsTheKubeletSettingsOfTheHost(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	values := map[string]string{"kubelet.system-reserved-memory": "512Mi", "kubelet.kube-reserved-memory": "1Gi", "kubelet.eviction-memory-available": "256Mi"}
	kubeletArgs, err := k0s.InstallKubeletArgs(root, values)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: kubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	install := "/usr/local/bin/k0s " + strings.Join(installArgs, " ")
	e.Responses[install] = ""
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	args := []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}
	for key, value := range values {
		args = append(args, "--kubelet-setting", key+"="+value)
	}
	var out, errOut bytes.Buffer
	if code := RunJoin(context.Background(), args, deps, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if !slices.Contains(e.Calls, install) {
		t.Fatalf("k0s install did not get the join kubelet flags: %v", e.Calls)
	}
}

// F-reboot-hang of S1-C: the kubelet reads --config-dir, so the drop-in of the
// graceful node shutdown and the logind delay must be there before k0s starts.
func TestRunJoinSetsUpTheGracefulShutdownBeforeK0s(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	install := "/usr/local/bin/k0s " + strings.Join(installArgs, " ")
	e.Responses[install] = ""
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	if code := RunJoin(context.Background(), []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if !slices.Contains(installArgs, "--kubelet-extra-args") || !strings.Contains(strings.Join(installArgs, " "), "--config-dir="+host.KubeletConfigDir) {
		t.Fatalf("the kubelet flags lack --config-dir: %v", installArgs)
	}
	if _, err := os.Stat(filepath.Join(root, host.KubeletConfigDir, "50-graceful-shutdown.conf")); err != nil {
		t.Fatal(err)
	}
	logind, volumes, installed := slices.Index(e.Calls, "systemctl try-restart systemd-logind.service"), slices.Index(e.Calls, "systemctl enable --now bedrock-volumes.service"), slices.Index(e.Calls, install)
	if logind < 0 || volumes < 0 || installed < logind || installed < volumes {
		t.Fatalf("logind and the volume unit must be set up before k0s: %v", e.Calls)
	}
}

func TestRunJoinRefusesDedicatedCPUsOverAnOldCPUManagerState(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	dir := filepath.Join(root, "var", "lib", "kubelet")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu_manager_state"), []byte(`{"policyName":"none"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	args := []string{"--token", joinToken(t), "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s", "--kubelet-setting", "kubelet.cpu-manager-policy=static"}
	if code := RunJoin(context.Background(), args, deps, &out, &errOut); code != 1 || !strings.Contains(out.String(), "cpu_manager_state") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if k0sInstallCalled(e) {
		t.Fatal("k0s must not be installed over the state of another CPU manager policy")
	}
}

func TestRunJoinRefusesAHostWithoutNftForTenantLegs(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["nft --version"] = &host.ExitError{Code: 127}
	token, err := k0s.EncodeToken(k0s.Token{
		Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok",
		VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"},
		TenantLegs: []platformv1.TenantLegSpec{{Interface: "br-public.30"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut)
	if code == 0 || !strings.Contains(out.String(), "[fail] nftables: ") {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
}

// Without the drop-in the first registry entry of the agent would need a
// restart of containerd.
func TestRunJoinWritesTheRegistryPathWithoutAMirror(t *testing.T) {
	root, e := fakeHost(t)
	dataDir := filepath.Join(root, "var", "lib", "k0s")
	e.Errors["/usr/local/bin/k0s status -o json"] = &host.ExitError{Code: 1}
	tokenPath := filepath.Join(root, "etc", "k0s", "join-token")
	installArgs := k0s.InstallArgs(k0s.InstallOptions{Role: "worker", Force: true, TokenFile: tokenPath, Labels: roles.Labels([]string{"workload"}), KubeletExtraArgs: defaultKubeletArgs, DataDir: dataDir, KubeletRootDir: k0s.DefaultKubeletRootDir})
	e.Responses["/usr/local/bin/k0s "+strings.Join(installArgs, " ")] = ""
	token, err := k0s.EncodeToken(k0s.Token{Version: "v0.1.0-test", Roles: []string{"workload"}, K0sToken: "tok", VIP: "10.0.10.10", K0sVersion: "1.36.3+k0s.0", SupportedOS: []string{"ubuntu-24.04"}})
	if err != nil {
		t.Fatal(err)
	}
	deps := InitDeps{Exec: e, Uid: 0, FreeBytes: func(string) (uint64, error) { return 100 << 30, nil }, Root: root, Executable: fakeExecutable(t)}
	var out, errOut bytes.Buffer
	if code := RunJoin(context.Background(), []string{"--token", token, "--data-dir", dataDir, "--k0s-bin", "/usr/local/bin/k0s"}, deps, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\nstdout %s\nstderr %s", code, out.String(), errOut.String())
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "k0s", "containerd.d", "cri-registry.toml")); err != nil {
		t.Fatal(err)
	}
}
