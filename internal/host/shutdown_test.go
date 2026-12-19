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
	want := []string{"systemctl try-restart systemd-logind.service", "systemctl daemon-reload", "systemctl enable --now bedrock-volumes.service"}
	if !slices.Equal(e.Calls, want) {
		t.Fatalf("calls %v, want %v", e.Calls, want)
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
	for _, path := range []string{volumesUnitPath(root), kubeletShutdownPath(root), logindShutdownPath(root), systemShutdownPath(root)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s is still there: %v", path, err)
		}
	}
	if !slices.Contains(e.Calls, "systemctl disable bedrock-volumes.service") {
		t.Fatalf("calls %v", e.Calls)
	}
}
