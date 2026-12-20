package agent

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

// F-reboot-hang of S1-C: a plain reboot waited 7 to 8.5 minutes in
// systemd-shutdown for the kernel Ceph clients, because the kubelet left its
// CephFS mounts and RBD devices and k0s took the network down. An upgrade
// sets the graceful node shutdown up on a host that was joined without it.
func TestK0sReconfigureSetsUpTheGracefulShutdown(t *testing.T) {
	env, fake := k0sStepEnv(t, "k0s-shutdown-a", v1alpha1.RoleControlPlane)
	root := env.Deps.Root
	// A host of an older release: no drop-ins, no unit, no --config-dir.
	for _, path := range []string{"etc/bedrock/kubelet.conf.d", "etc/systemd/logind.conf.d", "etc/systemd/system.conf.d", "etc/systemd/system/bedrock-volumes.service"} {
		if err := os.RemoveAll(filepath.Join(root, path)); err != nil {
			t.Fatal(err)
		}
	}
	writeFixtureFile(t, filepath.Join(root, "usr/local/bin/k0s"), "new k0s")
	fake.running = newK0s
	writeFixtureFile(t, filepath.Join(root, "etc/k0s/k0s.yaml"), "apiVersion: k0s.k0sproject.io/v1beta1\n")
	unit, _ := withKubeletArgs(strings.Replace(controllerUnit, "helm ", "helm,coredns,endpoint-reconciler ", 1), []string{"--node-status-update-frequency=4s", "--node-ip=172.31.10.11"})
	writeFixtureFile(t, controllerUnitPath(root), unit)

	outcome, err := k0sReconfigure(context.Background(), env)
	if err != nil || outcome.Message != "k0scontroller.service reconfigured and restarted" {
		t.Fatalf("outcome %+v %v", outcome, err)
	}
	if unit := readFixtureFile(t, controllerUnitPath(root)); !strings.Contains(unit, `--config-dir=/etc/bedrock/kubelet.conf.d`) || !strings.Contains(unit, "--node-ip=172.31.10.11") {
		t.Fatalf("unit:\n%s", unit)
	}
	if dropIn := readFixtureFile(t, filepath.Join(root, "etc/bedrock/kubelet.conf.d/50-graceful-shutdown.conf")); !strings.Contains(dropIn, "shutdownGracePeriod: 60s") {
		t.Fatalf("kubelet drop-in:\n%s", dropIn)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system/bedrock-volumes.service")); err != nil {
		t.Fatal(err)
	}
	// F-shutdown-linger: the k0s drop-in that kills what outlived the kubelet.
	if dropIn := readFixtureFile(t, filepath.Join(root, "etc/systemd/system/k0scontroller.service.d/zz-bedrock-shutdown.conf")); !strings.Contains(dropIn, "ExecStopPost=-/usr/local/bin/bedrock reset --leftover-processes") {
		t.Fatalf("k0s drop-in:\n%s", dropIn)
	}
	logind := slices.Index(fake.calls, "systemctl try-restart systemd-logind.service")
	volumes := slices.Index(fake.calls, "systemctl enable --now bedrock-volumes.service")
	restart := slices.Index(fake.calls, "systemctl restart --no-block k0scontroller.service")
	if logind < 0 || volumes < 0 || restart < logind || restart < volumes {
		t.Fatalf("logind and the volume unit must be ready before k0s restarts with --config-dir: %v", fake.calls)
	}
}
