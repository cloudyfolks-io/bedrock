package host

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func gracefulShutdownExec() *FakeExec {
	return &FakeExec{Responses: map[string]string{
		"systemctl try-restart systemd-logind.service":   "",
		"systemctl daemon-reload":                        "",
		"systemctl enable --now bedrock-volumes.service": "",
		"systemctl disable bedrock-volumes.service":      "",
	}}
}

func readHostFile(t *testing.T, root string, parts ...string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{root}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestEnsureGracefulShutdownSetsUpTheHost(t *testing.T) {
	root := t.TempDir()
	e := gracefulShutdownExec()
	if err := EnsureGracefulShutdown(context.Background(), e, root); err != nil {
		t.Fatal(err)
	}
	kubelet := readHostFile(t, root, "etc", "bedrock", "kubelet.conf.d", "50-graceful-shutdown.conf")
	for _, want := range []string{"kind: KubeletConfiguration", "shutdownGracePeriod: 60s", "shutdownGracePeriodCriticalPods: 20s"} {
		if !strings.Contains(kubelet, want) {
			t.Fatalf("kubelet drop-in lacks %q:\n%s", want, kubelet)
		}
	}
	// The logind drop-in must sort after Ubuntu's unattended-upgrades file
	// (30 s) and the 99-kubelet.conf of the kubelet.
	name := filepath.Base(logindShutdownPath(root))
	for _, other := range []string{"unattended-upgrades-logind-maxdelay.conf", "99-kubelet.conf"} {
		if name <= other {
			t.Fatalf("logind drop-in %s sorts before %s", name, other)
		}
	}
	if logind := readHostFile(t, root, "etc", "systemd", "logind.conf.d", name); !strings.Contains(logind, "InhibitDelayMaxSec=90") {
		t.Fatalf("logind drop-in:\n%s", logind)
	}
	unit := readHostFile(t, root, "etc", "systemd", "system", VolumesUnitName)
	for _, want := range []string{"After=network-online.target k0scontroller.service k0sworker.service", "ExecStop=/usr/local/bin/bedrock reset --volumes-only --unmount-only", "RemainAfterExit=yes", "WantedBy=multi-user.target"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit lacks %q:\n%s", want, unit)
		}
	}
	if watchdog := readHostFile(t, root, "etc", "systemd", "system.conf.d", "bedrock-shutdown-watchdog.conf"); !strings.Contains(watchdog, "RebootWatchdogSec=3min") {
		t.Fatalf("watchdog drop-in:\n%s", watchdog)
	}
	for _, unit := range []string{"k0scontroller.service", "k0sworker.service"} {
		dropIn := readHostFile(t, root, "etc", "systemd", "system", unit+".d", "zz-bedrock-shutdown.conf")
		if !strings.Contains(dropIn, "[Service]\nExecStopPost=-/usr/local/bin/bedrock reset --leftover-processes\n") {
			t.Fatalf("%s drop-in:\n%s", unit, dropIn)
		}
		// The drop-in must not touch what a restart of k0s keeps.
		for _, banned := range []string{"KillMode", "TimeoutStopSec", "ExecStop="} {
			if strings.Contains(dropIn, banned) {
				t.Fatalf("%s drop-in sets %s:\n%s", unit, banned, dropIn)
			}
		}
	}
	want := []string{"systemctl try-restart systemd-logind.service", "systemctl daemon-reload", "systemctl enable --now bedrock-volumes.service"}
	if !slices.Equal(e.Calls, want) {
		t.Fatalf("calls %v, want %v", e.Calls, want)
	}
}

// F-shutdown-linger: a host of lab.35 has every file but the k0s drop-in.
// The upgrade adds it and reloads systemd; logind, the volume unit and k0s
// keep running.
func TestEnsureGracefulShutdownAddsTheK0sDropInToAnOlderHost(t *testing.T) {
	root := t.TempDir()
	if err := EnsureGracefulShutdown(context.Background(), gracefulShutdownExec(), root); err != nil {
		t.Fatal(err)
	}
	for _, path := range k0sShutdownDropInPaths(root) {
		if err := os.RemoveAll(filepath.Dir(path)); err != nil {
			t.Fatal(err)
		}
	}
	e := gracefulShutdownExec()
	if err := EnsureGracefulShutdown(context.Background(), e, root); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.Calls, []string{"systemctl daemon-reload"}) {
		t.Fatalf("calls %v, want only a daemon-reload", e.Calls)
	}
	for _, path := range k0sShutdownDropInPaths(root) {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnsureGracefulShutdownTouchesNothingTheSecondTime(t *testing.T) {
	root := t.TempDir()
	if err := EnsureGracefulShutdown(context.Background(), gracefulShutdownExec(), root); err != nil {
		t.Fatal(err)
	}
	e := gracefulShutdownExec()
	if err := EnsureGracefulShutdown(context.Background(), e, root); err != nil {
		t.Fatal(err)
	}
	if len(e.Calls) != 0 {
		t.Fatalf("an unchanged host restarted logind or reloaded systemd: %v", e.Calls)
	}
}

func TestRemoveHostUnitsTakesTheGracefulShutdownOff(t *testing.T) {
	root := t.TempDir()
	if err := EnsureGracefulShutdown(context.Background(), gracefulShutdownExec(), root); err != nil {
		t.Fatal(err)
	}
	e := gracefulShutdownExec()
	if err := RemoveHostUnits(context.Background(), e, root); err != nil {
		t.Fatal(err)
	}
	for _, path := range append([]string{volumesUnitPath(root), kubeletShutdownPath(root), logindShutdownPath(root), systemShutdownPath(root)}, k0sShutdownDropInPaths(root)...) {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", path, err)
		}
	}
	if !slices.Contains(e.Calls, "systemctl disable bedrock-volumes.service") {
		t.Fatalf("calls %v", e.Calls)
	}
}

// The upgrade of a worker runs K0sUpdate with the old agent and no
// K0sReconfigure: the new agent adds the k0s drop-in when it starts.
func TestEnsureK0sShutdownDropInOnAWorkerOfAnOlderRelease(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "etc", "systemd", "system", "k0sworker.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Service]\nKillMode=process\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := gracefulShutdownExec()
	if err := EnsureK0sShutdownDropIn(context.Background(), e, root); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.Calls, []string{"systemctl daemon-reload"}) {
		t.Fatalf("calls %v", e.Calls)
	}
	if dropIn := readHostFile(t, root, "etc", "systemd", "system", "k0sworker.service.d", "zz-bedrock-shutdown.conf"); !strings.Contains(dropIn, "ExecStopPost=-"+LeftoverKillCommand) {
		t.Fatalf("drop-in:\n%s", dropIn)
	}
	e = gracefulShutdownExec()
	if err := EnsureK0sShutdownDropIn(context.Background(), e, root); err != nil || len(e.Calls) != 0 {
		t.Fatalf("second run: calls %v, %v", e.Calls, err)
	}
}

func TestEnsureK0sShutdownDropInWithoutK0sWritesNothing(t *testing.T) {
	root := t.TempDir()
	e := gracefulShutdownExec()
	if err := EnsureK0sShutdownDropIn(context.Background(), e, root); err != nil || len(e.Calls) != 0 {
		t.Fatalf("calls %v, %v", e.Calls, err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc", "systemd", "system", "k0sworker.service.d")); !os.IsNotExist(err) {
		t.Fatalf("drop-in directory written on a host without k0s: %v", err)
	}
}
