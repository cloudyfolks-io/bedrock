package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

var wantedKubeletArgs = k0s.KubeletArgs(k0s.KubeletConfigFrom(nil), 0)

const bareKubeletUnit = "[Service]\nExecStart=/usr/local/bin/k0s controller --config=/etc/k0s/k0s.yaml --kubelet-extra-args=--node-status-update-frequency=4s --enable-worker\n"

func TestWithKubeletArgsReplacesAnOldInstallFlag(t *testing.T) {
	got, changed := withKubeletArgs(bareKubeletUnit, wantedKubeletArgs)
	if !changed {
		t.Fatal("an old unit must change")
	}
	for _, want := range []string{"--system-reserved=cpu=500m,memory=2Gi", "--kube-reserved=cpu=1,memory=4Gi", "nodefs.available<10%%", "--node-status-update-frequency=4s", "--enable-worker"} {
		if !strings.Contains(got, want) {
			t.Errorf("unit lacks %q:\n%s", want, got)
		}
	}
	if strings.Count(got, "--node-status-update-frequency") != 1 {
		t.Fatalf("the flag must not repeat:\n%s", got)
	}
	again, changed := withKubeletArgs(got, wantedKubeletArgs)
	if changed || again != got {
		t.Fatalf("a second pass must not change the unit:\n%s", again)
	}
}

func TestWithKubeletArgsAddsTheFlagWhenMissing(t *testing.T) {
	unit := "[Service]\nExecStart=/usr/local/bin/k0s worker --token-file=/t\nRestart=always\n"
	got, changed := withKubeletArgs(unit, wantedKubeletArgs)
	if !changed || !strings.Contains(got, "--token-file=/t --kubelet-extra-args=\"--node-status-update-frequency=4s --config-dir=/etc/bedrock/kubelet.conf.d --system-reserved") || !strings.HasSuffix(got, "\nRestart=always\n") {
		t.Fatalf("changed %v:\n%s", changed, got)
	}
}

func TestWithKubeletArgsKeepsFlagsOfTheAdminAndChangesManagedOnes(t *testing.T) {
	unit := "ExecStart=/k0s worker --kubelet-extra-args=\"--max-pods=200 --resolv-conf=/etc/custom.conf --kube-reserved=cpu=9,memory=9Gi\"\n"
	got, _ := withKubeletArgs(unit, wantedKubeletArgs)
	if !strings.Contains(got, "--max-pods=200") || !strings.Contains(got, "--resolv-conf=/etc/custom.conf") || strings.Contains(got, "memory=9Gi") {
		t.Fatalf("unit:\n%s", got)
	}
}

// k0s install writes the kubelet flags as one systemd word with the spaces
// escaped as \x20 (unit written by bedrock init and join on the lab).
const k0sInstalledKubeletUnit = "[Service]\nExecStart=/usr/local/bin/k0s controller --config=/etc/k0s/k0s.yaml --enable-worker=true --kubelet-extra-args=--node-status-update-frequency=4s\\x20--system-reserved=cpu=500m,memory=2Gi\\x20--kube-reserved=cpu=1,memory=4205820416\\x20--eviction-hard=memory.available<1Gi,nodefs.available<10%%,nodefs.inodesFree<5%%,imagefs.available<15%%\\x20--max-pods=200 --kubelet-root-dir=/var/lib/kubelet --no-taints=true\n"

func TestWithKubeletArgsReadsTheFlagsThatK0sInstallEscaped(t *testing.T) {
	got, changed := withKubeletArgs(k0sInstalledKubeletUnit, wantedKubeletArgs)
	if !changed {
		t.Fatal("the escaped form must be rewritten in the quoted form")
	}
	if !strings.Contains(got, "--max-pods=200") {
		t.Fatalf("the flag of the admin was dropped:\n%s", got)
	}
	for _, flag := range []string{"--node-status-update-frequency", "--system-reserved", "--kube-reserved", "--eviction-hard"} {
		if n := strings.Count(got, flag); n != 1 {
			t.Errorf("%s appears %d times:\n%s", flag, n, got)
		}
	}
	if strings.Contains(got, `\x20`) || !strings.Contains(got, " --kubelet-root-dir=/var/lib/kubelet --no-taints=true\n") {
		t.Fatalf("unit:\n%s", got)
	}
	if again, changed := withKubeletArgs(got, wantedKubeletArgs); changed || again != got {
		t.Fatalf("a second pass must not change the unit:\n%s", again)
	}
}

func TestWithKubeletArgsLeavesAUnitWithoutExecStart(t *testing.T) {
	if got, changed := withKubeletArgs("[Service]\n", wantedKubeletArgs); changed || got != "[Service]\n" {
		t.Fatalf("changed %v: %q", changed, got)
	}
}

func TestK0sReconfigureAppliesTheKubeletSettingsOfTheCluster(t *testing.T) {
	env, fake := k0sStepEnv(t, "k0s-kubelet-a", v1alpha1.RoleControlPlane)
	root := env.Deps.Root
	writeFixtureFile(t, filepath.Join(root, "usr/local/bin/k0s"), "new k0s")
	fake.running = newK0s
	writeFixtureFile(t, filepath.Join(root, "etc/k0s/k0s.yaml"), "apiVersion: k0s.k0sproject.io/v1beta1\n")
	const resolver = "/run/systemd/resolve/resolv.conf"
	writeFixtureFile(t, filepath.Join(root, resolver), "nameserver 192.0.2.53\n")
	unit, _ := withKubeletArgs(strings.Replace(controllerUnit, "helm ", "helm,coredns,endpoint-reconciler ", 1), []string{"--max-pods=200", "--resolv-conf=/etc/custom.conf"})
	writeFixtureFile(t, controllerUnitPath(root), unit)
	for name, value := range map[string]string{"kubelet.kube-reserved-memory": "6Gi", "kubelet.max-pods": "220", "kubelet.resolv-conf": resolver} {
		createSetting(t, name, value)
	}
	outcome, err := k0sReconfigure(context.Background(), env)
	if err != nil || outcome.Message != "k0scontroller.service reconfigured and restarted" {
		t.Fatalf("outcome %+v %v", outcome, err)
	}
	if unit := readFixtureFile(t, controllerUnitPath(root)); !strings.Contains(unit, "--kube-reserved=cpu=1,memory=6Gi") ||
		!strings.Contains(unit, "--max-pods=220") || strings.Count(unit, "--max-pods=") != 1 ||
		!strings.Contains(unit, "--resolv-conf="+resolver) || strings.Count(unit, "--resolv-conf=") != 1 {
		t.Fatalf("unit:\n%s", unit)
	}
	if !slices.Contains(fake.calls, "systemctl daemon-reload") {
		t.Fatalf("calls %v", fake.calls)
	}
}

// F2 of the A5 rehearsal: the first upgrade replaced the reservations that
// bedrock join --kubelet-setting gave a host with the cluster defaults.
func TestK0sReconfigureKeepsTheKubeletSettingsTheHostWasJoinedWith(t *testing.T) {
	env, fake := k0sStepEnv(t, "k0s-kubelet-join", v1alpha1.RoleControlPlane)
	root := env.Deps.Root
	writeFixtureFile(t, filepath.Join(root, "usr/local/bin/k0s"), "new k0s")
	fake.running = newK0s
	writeFixtureFile(t, filepath.Join(root, "etc/k0s/k0s.yaml"), "apiVersion: k0s.k0sproject.io/v1beta1\n")
	joined := map[string]string{"kubelet.system-reserved-memory": "512Mi", "kubelet.kube-reserved-memory": "1Gi", "kubelet.eviction-memory-available": "256Mi"}
	if err := k0s.WriteHostKubeletSettings(root, joined); err != nil {
		t.Fatal(err)
	}
	joinArgs, err := k0s.InstallKubeletArgs(root, joined)
	if err != nil {
		t.Fatal(err)
	}
	unit, _ := withKubeletArgs(strings.Replace(controllerUnit, "helm ", "helm,coredns,endpoint-reconciler ", 1), joinArgs)
	writeFixtureFile(t, controllerUnitPath(root), unit)
	createSetting(t, "kubelet.system-reserved-cpu", "750m")
	if _, err := k0sReconfigure(context.Background(), env); err != nil {
		t.Fatal(err)
	}
	got := readFixtureFile(t, controllerUnitPath(root))
	for _, want := range []string{"--system-reserved=cpu=750m,memory=512Mi", "--kube-reserved=cpu=1,memory=1Gi", "memory.available<256Mi"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the join kubelet settings were replaced, want %s in:\n%s", want, got)
		}
	}
}

func TestKubeletValuesRefuseABrokenHostRecord(t *testing.T) {
	root := t.TempDir()
	writeFixtureFile(t, filepath.Join(root, k0s.HostKubeletSettingsFile), `{"kubelet.unknown": "1"}`)
	if _, err := k0s.ReadHostKubeletSettings(root); err == nil || !strings.Contains(err.Error(), "unknown kubelet setting") {
		t.Fatalf("err %v", err)
	}
}
