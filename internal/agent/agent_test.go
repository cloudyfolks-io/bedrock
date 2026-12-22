package agent

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
)

func fakeInventory(ctx context.Context, _ host.Exec, _ string) (platformv1.Inventory, error) {
	return platformv1.Inventory{CPU: platformv1.CPUInfo{Cores: 4}, MemoryBytes: 1 << 30}, nil
}

func newDeps(exec *host.FakeExec, now time.Time) Deps {
	return Deps{Exec: exec, Root: "/nonexistent", Node: "node-a", Now: func() time.Time { return now }, Interval: time.Hour, Inventory: fakeInventory, Apply: hostruntime.Apply, Guard: hostruntime.GuardLegs, KeepGuard: hostruntime.KeepGuard, Version: "test", Hostname: func() (string, error) { return "node-a", nil }, DiskSpace: func(string) (host.Space, error) { return host.Space{}, nil }, HTTP: &http.Client{}, ProbeTimeout: time.Minute, AuthnOwner: apiserver.KeepOwner}
}

func createHost(t *testing.T, name string, managed bool) {
	t.Helper()
	h := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{"workload"}, Management: platformv1.ManagementSpec{Enabled: managed}}}
	if err := k8sClient.Create(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), h) })
}

func getHost(t *testing.T, name string) platformv1.Host {
	t.Helper()
	var h platformv1.Host
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: name}, &h); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestTickReportsEtcdHealth(t *testing.T) {
	createHost(t, "node-etcd", false)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Node = "node-etcd"
	if err := os.MkdirAll(filepath.Join(deps.Root, "var/lib/k0s/pki/etcd"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps.Exec = &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/k0s etcd member-list": `{"members":{"a":"https://10.0.0.1:2380"}}`,
		"/usr/local/bin/k0s kubectl --kubeconfig " + filepath.Join(deps.Root, "var/lib/k0s/pki/admin.conf") + " --request-timeout=10s get --raw /readyz/etcd": "ok",
	}}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if checks := getHost(t, "node-etcd").Status.Checks; checks == nil || checks.EtcdMembers != 1 || !checks.EtcdHealthy {
		t.Fatalf("checks %+v", checks)
	}
}

type hungExec struct{}

func (hungExec) Run(ctx context.Context, _ string, _ ...string) (string, error) {
	<-ctx.Done()
	return "", context.Cause(ctx)
}

func lscpuInventory(ctx context.Context, e host.Exec, root string) (platformv1.Inventory, error) {
	if _, err := e.Run(ctx, "lscpu", "-J"); err != nil {
		return platformv1.Inventory{}, err
	}
	return fakeInventory(ctx, e, root)
}

func hungNodeReads(t *testing.T) client.Client {
	t.Helper()
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	return interceptor.NewClient(watching, interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*corev1.Node); ok {
			<-ctx.Done()
			return context.Cause(ctx)
		}
		return inner.Get(ctx, key, obj, opts...)
	}})
}

func TestTickBoundsHungProbes(t *testing.T) {
	createHost(t, "node-hung", false)
	createNode(t, "node-hung", "10.0.0.13")
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Node = "node-hung"
	deps.Inventory = lscpuInventory
	if err := os.MkdirAll(filepath.Join(deps.Root, "var/lib/k0s/pki/etcd"), 0o755); err != nil {
		t.Fatal(err)
	}
	deps.Exec = &host.FakeExec{Responses: map[string]string{
		"lscpu -J":                                    "{}",
		"/usr/local/bin/k0s status -o json":           `{"Version":"v1.36.3+k0s.0"}`,
		"timedatectl show -p NTPSynchronized --value": "yes\n",
		"/usr/local/bin/k0s etcd member-list":         `{"members":{"a":"https://10.0.0.1:2380","b":"https://10.0.0.2:2380","c":"https://10.0.0.3:2380"}}`,
		"/usr/local/bin/k0s kubectl --kubeconfig " + filepath.Join(deps.Root, "var/lib/k0s/pki/admin.conf") + " --request-timeout=10s get --raw /readyz/etcd": "ok",
	}}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if status := getHost(t, "node-hung").Status; status.K0sVersion == "" || !status.Checks.TimeSynced || status.Checks.EtcdMembers != 3 || !status.Checks.EtcdHealthy || status.Inventory.CPU.Cores != 4 {
		t.Fatalf("the first tick must report good facts: %+v %+v", status, status.Checks)
	}
	deps.Exec = hungExec{}
	deps.ProbeTimeout = 50 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Tick(ctx, hungNodeReads(t), deps); err == nil || err.Error() != "timed out after 50ms" {
		t.Fatalf("hung probes must stop at their limit and not hold the tick: %v", err)
	}
	status := getHost(t, "node-hung").Status
	if status.K0sVersion != "" || status.Checks.TimeSynced || status.Checks.EtcdMembers != 0 || status.Checks.EtcdHealthy {
		t.Fatalf("a probe that timed out must report unknown, not the last value: %+v %+v", status, status.Checks)
	}
	if status.Inventory.CPU.Cores != 4 {
		t.Fatalf("an inventory that timed out keeps the last inventory: %+v", status.Inventory)
	}
}

func TestTickWritesInventoryOnly(t *testing.T) {
	createHost(t, "node-a", false)
	exec := &host.FakeExec{}
	if err := Tick(context.Background(), k8sClient, newDeps(exec, time.Now())); err != nil {
		t.Fatal(err)
	}
	h := getHost(t, "node-a")
	if h.Status.Inventory.CPU.Cores != 4 || h.Status.Inventory.MemoryBytes != 1<<30 {
		t.Fatalf("inventory %+v", h.Status.Inventory)
	}
	if commonv1.IsConditionTrue(h.Status.Conditions, platformv1.ConditionManagementApplied) {
		t.Fatal("management must not be applied")
	}
	if changes := hostChanges(exec.Calls); len(changes) != 0 {
		t.Fatalf("no host command may change the host when management is off: %v", changes)
	}
}

var readOnlyFacts = []string{"/usr/local/bin/k0s status -o json", "timedatectl show -p NTPSynchronized --value", "/usr/local/bin/k0s etcd member-list"}

func hostChanges(calls []string) []string {
	var changes []string
	for _, call := range calls {
		if !slices.Contains(readOnlyFacts, call) {
			changes = append(changes, call)
		}
	}
	return changes
}

func TestTickReportsHostFacts(t *testing.T) {
	createHost(t, "node-a", false)
	exec := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s status -o json": `{"Version":"v1.36.3+k0s.0"}`, "/usr/local/bin/k0s version": "v1.36.2+k0s.0\n", "timedatectl show -p NTPSynchronized --value": "yes\n"}}
	deps := newDeps(exec, time.Now())
	deps.Version = "v0.3.0"
	deps.Hostname = func() (string, error) { return "Node-A", nil }
	deps.DiskSpace = func(string) (host.Space, error) { return host.Space{FreeBytes: 42 << 30, SizeBytes: 100 << 30}, nil }
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	status := getHost(t, "node-a").Status
	if status.AgentVersion != "v0.3.0" || status.K0sVersion != "v1.36.3+k0s.0" || status.Hostname != "node-a" {
		t.Fatalf("versions and hostname: %+v", status)
	}
	if status.Checks == nil || !status.Checks.TimeSynced || status.Checks.VarLibFreeBytes != 42<<30 || status.Checks.VarLibSizeBytes != 100<<30 {
		t.Fatalf("checks %+v", status.Checks)
	}
}

func createNode(t *testing.T, name, internalIP string) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
	if err := k8sClient.Create(context.Background(), node); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), node) })
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: internalIP}}
	if err := k8sClient.Status().Update(context.Background(), node); err != nil {
		t.Fatal(err)
	}
}

func TestTickOmitsAppliedWhenUnmanaged(t *testing.T) {
	createHost(t, "node-a", false)
	if err := Tick(context.Background(), k8sClient, newDeps(&host.FakeExec{}, time.Now())); err != nil {
		t.Fatal(err)
	}
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(platformv1.GroupVersion.WithKind("Host"))
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "node-a"}, live); err != nil {
		t.Fatal(err)
	}
	if applied, found, _ := unstructured.NestedFieldNoCopy(live.Object, "status", "applied"); found {
		t.Fatalf("status.applied must be absent for an unmanaged host, got %v", applied)
	}
}

func createCluster(t *testing.T, spec platformv1.ClusterSpec) {
	t.Helper()
	spec.API = platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: spec}
	if err := k8sClient.Create(context.Background(), cluster); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { k8sClient.Delete(context.Background(), cluster) })
}

func updateCluster(t *testing.T, change func(*platformv1.ClusterSpec)) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cluster platformv1.Cluster
		if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
			return err
		}
		change(&cluster.Spec)
		return k8sClient.Update(context.Background(), &cluster)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func managedEnv(t *testing.T, node string) (Deps, *host.FakeExec) {
	t.Helper()
	createHost(t, node, true)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""}}
	deps := newDeps(exec, time.Now())
	deps.Node = node
	deps.Root = t.TempDir()
	return deps, exec
}

func tickHost(t *testing.T, deps Deps) platformv1.Host {
	t.Helper()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	return getHost(t, deps.Node)
}

func TestTickAppliesTheClusterConfigWhenManaged(t *testing.T) {
	createCluster(t, platformv1.ClusterSpec{})
	deps, exec := managedEnv(t, "node-apply")
	h := tickHost(t, deps)
	if !commonv1.IsConditionTrue(h.Status.Conditions, platformv1.ConditionManagementApplied) {
		t.Fatalf("conditions %+v", h.Status.Conditions)
	}
	if h.Status.Applied == nil {
		t.Fatalf("applied %+v", h.Status.Applied)
	}
	if info, err := os.Stat(filepath.Join(deps.Root, hostRuntimeRecord)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("record of the input %v %v", info, err)
	}
	want := []string{"modules", "sysctls", "tenantLegs", "containerdMirrors", "containerdDevices", "containerdAppArmor", "lvmFilter"}
	var names []string
	for _, step := range h.Status.Applied.Steps {
		names = append(names, step.Name)
	}
	if !slices.Equal(names, want) {
		t.Fatalf("applied steps %v, want %v", names, want)
	}
	calls := len(hostChanges(exec.Calls))
	restarted := deps
	tickHost(t, restarted)
	if len(hostChanges(exec.Calls)) != calls {
		t.Fatalf("a second tick with the same input must not apply again: %v", hostChanges(exec.Calls))
	}
}

func record(t *testing.T, deps Deps) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(deps.Root, hostRuntimeRecord))
	if errors.Is(err, fs.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mirrorOf(t *testing.T, deps Deps) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func setMirror(t *testing.T, endpoint string) {
	t.Helper()
	updateCluster(t, func(spec *platformv1.ClusterSpec) { spec.Registry.Mirror = endpoint })
}

// tickAndLoseTheStatus runs a tick whose status write fails.
func tickAndLoseTheStatus(t *testing.T, deps Deps) {
	t.Helper()
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	lossy := interceptor.NewClient(watching, interceptor.Funcs{SubResourceApply: func(context.Context, client.Client, string, runtime.ApplyConfiguration, ...client.SubResourceApplyOption) error {
		return errors.New("the status write is lost")
	}})
	if err := Tick(context.Background(), lossy, deps); err == nil {
		t.Fatal("the status write must fail")
	}
}

func TestTickAppliesAgainWhenTheInputChanges(t *testing.T) {
	createCluster(t, platformv1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-input")
	tickHost(t, deps)
	first := record(t, deps)
	setMirror(t, "https://m.example")
	tickHost(t, deps)
	second := record(t, deps)
	if first == second || !strings.Contains(mirrorOf(t, deps), "https://m.example") {
		t.Fatalf("a new mirror must be applied: %q %q", first, second)
	}
	deps.Version = "next"
	tickHost(t, deps)
	if record(t, deps) == second {
		t.Fatal("a new release of the agent must apply again")
	}
}

func TestTickAppliesARevertedInputAfterALostStatusWrite(t *testing.T) {
	createCluster(t, platformv1.ClusterSpec{Registry: platformv1.RegistrySpec{Mirror: "https://x.example"}})
	deps, _ := managedEnv(t, "node-revert")
	tickHost(t, deps)
	setMirror(t, "https://y.example")
	tickAndLoseTheStatus(t, deps)
	setMirror(t, "https://x.example")
	tickHost(t, deps)
	if got := mirrorOf(t, deps); !strings.Contains(got, "https://x.example") {
		t.Fatalf("the host keeps the reverted input: %s", got)
	}
}

func TestTickRestoresTheGuardAfterALostStatusWrite(t *testing.T) {
	deps, _ := legsGuardEnv(t, "node-revert-legs")
	tickHost(t, deps)
	var legs []platformv1.TenantLegSpec
	updateCluster(t, func(spec *platformv1.ClusterSpec) { legs, spec.TenantLegs = spec.TenantLegs, nil })
	tickAndLoseTheStatus(t, deps)
	updateCluster(t, func(spec *platformv1.ClusterSpec) { spec.TenantLegs = legs })
	tickHost(t, deps)
	if _, err := os.Stat(filepath.Join(deps.Root, "etc/systemd/system/bedrock-tenant-legs.service")); err != nil {
		t.Fatalf("the guard must be back: %v", err)
	}
}

func TestTickKeepsNoRecordOfAFailedApply(t *testing.T) {
	createCluster(t, platformv1.ClusterSpec{})
	deps, exec := managedEnv(t, "node-record")
	tickHost(t, deps)
	exec.Errors = map[string]error{"modprobe kvm": errors.New("module not found")}
	setMirror(t, "https://m.example")
	tickHost(t, deps)
	if got := record(t, deps); got != "" {
		t.Fatalf("a failed apply leaves no record: %q", got)
	}
}

// The guard is a firewall: an agent that cannot read the Cluster must not
// take an empty Cluster for one without tenant legs.
func TestTickKeepsTheHostWhenTheClusterCannotBeRead(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-keep")
	before := tickHost(t, deps).Status.Applied
	var cluster platformv1.Cluster
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Delete(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	exec.Calls = nil
	deps.Version = "next"
	h := tickHost(t, deps)
	cond := requireCondition(t, "node-keep", platformv1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "ClusterUnreadable" {
		t.Fatalf("condition %+v", cond)
	}
	if h.Status.Applied == nil || !slices.Equal(h.Status.Applied.Steps, before.Steps) {
		t.Fatalf("applied must stay: %+v", h.Status.Applied)
	}
	if changes := hostChanges(exec.Calls); !slices.Equal(changes, []string{"nft list table inet bedrock_legs"}) {
		t.Fatalf("an intact guard is only read: %v", changes)
	}
	for _, path := range []string{"etc/bedrock/tenant-legs.nft", "etc/systemd/system/bedrock-tenant-legs.service"} {
		if _, err := os.Stat(filepath.Join(deps.Root, path)); err != nil {
			t.Fatalf("the guard must stay: %v", err)
		}
	}
}

func TestTickRepairsTheGuardWhileTheClusterCannotBeRead(t *testing.T) {
	restart := "systemctl restart bedrock-tenant-legs.service"
	for name, lose := range map[string]func(t *testing.T) client.Client{
		"missing": func(t *testing.T) client.Client {
			cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}}
			if err := k8sClient.Delete(context.Background(), cluster); err != nil {
				t.Fatal(err)
			}
			return k8sClient
		},
		"forbidden": func(t *testing.T) client.Client {
			watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			if err != nil {
				t.Fatal(err)
			}
			return interceptor.NewClient(watching, interceptor.Funcs{Get: func(ctx context.Context, inner client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if _, ok := obj.(*platformv1.Cluster); ok {
					return apierrors.NewForbidden(platformv1.GroupVersion.WithResource("clusters").GroupResource(), key.Name, errors.New("no right"))
				}
				return inner.Get(ctx, key, obj, opts...)
			}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			node := "node-unreadable-" + name
			deps, exec := legsGuardEnv(t, node)
			tickHost(t, deps)
			rules, err := os.ReadFile(filepath.Join(deps.Root, "etc/bedrock/tenant-legs.nft"))
			if err != nil {
				t.Fatal(err)
			}
			c := lose(t)
			exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
			exec.Calls = nil
			if err := Tick(context.Background(), c, deps); err != nil {
				t.Fatal(err)
			}
			if countCalls(exec, restart) != 1 {
				t.Fatalf("a changed table must be loaded again: %v", exec.Calls)
			}
			for _, call := range exec.Calls {
				if strings.HasPrefix(call, "systemctl disable") || strings.HasPrefix(call, "nft delete") {
					t.Fatalf("the guard must stay: %v", exec.Calls)
				}
			}
			if after, err := os.ReadFile(filepath.Join(deps.Root, "etc/bedrock/tenant-legs.nft")); err != nil || string(after) != string(rules) {
				t.Fatalf("the rules must not change: %v", err)
			}
			exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n}\n"
			exec.Errors = map[string]error{restart: errors.New("unit failed")}
			if err := Tick(context.Background(), c, deps); err != nil {
				t.Fatal(err)
			}
			cond := requireCondition(t, node, platformv1.ConditionManagementApplied)
			if cond.Reason != "ClusterUnreadable" || !strings.Contains(cond.Message, "unit failed") {
				t.Fatalf("condition %+v", cond)
			}
		})
	}
}

// While the API server is away, nothing else puts the guard back.
func TestTickKeepsTheGuardWhileTheHostCannotBeRead(t *testing.T) {
	restart := "systemctl restart bedrock-tenant-legs.service"
	deps, exec := legsGuardEnv(t, "node-api-away")
	tickHost(t, deps)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	away := interceptor.NewClient(watching, interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("connection refused")
	}})
	exec.Calls = nil
	if err := Tick(context.Background(), away, deps); err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("error %v", err)
	}
	if countCalls(exec, restart) != 0 {
		t.Fatalf("a guard that is whole needs no change: %v", exec.Calls)
	}
	exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
	if err := Tick(context.Background(), away, deps); err == nil {
		t.Fatal("expected the failed read")
	}
	if countCalls(exec, restart) != 1 {
		t.Fatalf("a changed table must be loaded again: %v", exec.Calls)
	}
}

// A new agent under the old access rules may not watch the Cluster.
func TestWatchOwnKeepsTheHostWhenTheClusterWatchIsRefused(t *testing.T) {
	retry := clusterWatchRetry
	clusterWatchRetry = 50 * time.Millisecond
	t.Cleanup(func() { clusterWatchRetry = retry })
	createCluster(t, platformv1.ClusterSpec{})
	createHost(t, "node-refused", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var allowed atomic.Bool
	refusing := interceptor.NewClient(watching, interceptor.Funcs{Watch: func(ctx context.Context, inner client.WithWatch, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
		if _, ok := list.(*platformv1.ClusterList); ok && !allowed.Load() {
			return nil, apierrors.NewForbidden(platformv1.GroupVersion.WithResource("clusters").GroupResource(), "", errors.New("no right"))
		}
		return inner.Watch(ctx, list, opts...)
	}})
	events, stop, err := watchOwn(context.Background(), refusing, "node-refused")
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	expect := func(what string) {
		t.Helper()
		select {
		case _, open := <-events:
			if !open {
				t.Fatalf("%s: the watch ended", what)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no event for %s", what)
		}
	}
	quiet := func() {
		for {
			select {
			case <-events:
			case <-time.After(500 * time.Millisecond):
				return
			}
		}
	}
	expect("the Host that exists")
	quiet()
	enableManagement(t, "node-refused")
	expect("a change of the Host")
	quiet()
	allowed.Store(true)
	expect("the Cluster once it may be watched")
}

func TestRunAppliesAChangeOfTheClusterAtOnce(t *testing.T) {
	createCluster(t, platformv1.ClusterSpec{})
	deps, _ := managedEnv(t, "node-watch")
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, watching, deps) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	waitFor := func(what string, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timeout: %s", what)
			}
		}
	}
	waitFor("the first apply", func() bool { return getHost(t, "node-watch").Status.Applied != nil })
	setMirror(t, "https://m.example")
	waitFor("the apply of the new mirror, with an interval of one hour", func() bool {
		_, err := os.Stat(filepath.Join(deps.Root, "etc", "k0s", "containerd.d", "certs.d", "_default", "hosts.toml"))
		return err == nil
	})
}

func TestApplyStatusKeepsOtherManagersFields(t *testing.T) {
	createHost(t, "node-a", false)
	h := getHost(t, "node-a")
	h.Status.KubernetesVersion = "v1.36.3"
	if err := k8sClient.Status().Update(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
	if err := ApplyStatus(context.Background(), k8sClient, "node-a", platformv1.HostStatus{Inventory: platformv1.Inventory{MemoryBytes: 42}}); err != nil {
		t.Fatal(err)
	}
	h = getHost(t, "node-a")
	if h.Status.KubernetesVersion != "v1.36.3" || h.Status.Inventory.MemoryBytes != 42 {
		t.Fatalf("status %+v", h.Status)
	}
}

func enableManagement(t *testing.T, name string) {
	t.Helper()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		h := getHost(t, name)
		h.Spec.Management.Enabled = true
		return k8sClient.Update(context.Background(), &h)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func requireCondition(t *testing.T, name, conditionType string) metav1.Condition {
	t.Helper()
	h := getHost(t, name)
	cond := apimeta.FindStatusCondition(h.Status.Conditions, conditionType)
	if cond == nil {
		t.Fatalf("no %s condition in %+v", conditionType, h.Status.Conditions)
	}
	return *cond
}

func backdateConditions(t *testing.T, name string, at time.Time) {
	t.Helper()
	h := getHost(t, name)
	for i := range h.Status.Conditions {
		h.Status.Conditions[i].LastTransitionTime = metav1.NewTime(at)
	}
	if err := k8sClient.Status().Update(context.Background(), &h); err != nil {
		t.Fatal(err)
	}
}

func TestTickKeepsTransitionTimeUntilStatusChanges(t *testing.T) {
	createHost(t, "node-stable", false)
	exec := &host.FakeExec{ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""}}
	deps := newDeps(exec, time.Now())
	deps.Node = "node-stable"
	deps.Root = t.TempDir()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	backdated := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	backdateConditions(t, "node-stable", backdated)
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-stable", platformv1.ConditionManagementApplied)
	if cond.Reason != "ManagementDisabled" || !cond.LastTransitionTime.Time.Equal(backdated) {
		t.Fatalf("transition time must survive an unchanged condition: %+v", cond)
	}
	enableManagement(t, "node-stable")
	createCluster(t, platformv1.ClusterSpec{})
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond = requireCondition(t, "node-stable", platformv1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionTrue || cond.LastTransitionTime.Time.Equal(backdated) {
		t.Fatalf("a status flip must move the transition time: %+v", cond)
	}
}

func TestTickReportsFirstFailedStep(t *testing.T) {
	createHost(t, "node-failing", true)
	createCluster(t, platformv1.ClusterSpec{})
	exec := &host.FakeExec{
		Responses:        map[string]string{"modprobe kvm": ""},
		ResponsePrefixes: map[string]string{"sysctl -p ": "", "modprobe ": ""},
		Errors:           map[string]error{"modprobe kvm": errors.New("module not found")},
	}
	deps := newDeps(exec, time.Now())
	deps.Node = "node-failing"
	deps.Root = t.TempDir()
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-failing", platformv1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "StepFailed" || cond.Message != "modules: kvm: module not found" {
		t.Fatalf("condition %+v", cond)
	}
}

func TestTickReturnsInventoryErrorAndStillWritesStatus(t *testing.T) {
	createHost(t, "node-noinv", false)
	gather := errors.New("gather failed")
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Node = "node-noinv"
	deps.Inventory = func(context.Context, host.Exec, string) (platformv1.Inventory, error) {
		return platformv1.Inventory{}, gather
	}
	if err := Tick(context.Background(), k8sClient, deps); !errors.Is(err, gather) {
		t.Fatalf("err %v", err)
	}
	cond := requireCondition(t, "node-noinv", platformv1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "ManagementDisabled" {
		t.Fatalf("condition %+v", cond)
	}
}

type flakyWatchClient struct {
	client.WithWatch
	failures  *atomic.Int32
	successes *atomic.Int32
}

func (f flakyWatchClient) Watch(ctx context.Context, list client.ObjectList, opts ...client.ListOption) (watch.Interface, error) {
	if f.failures.Add(-1) >= 0 {
		return nil, errors.New("no matching kind")
	}
	w, err := f.WithWatch.Watch(ctx, list, opts...)
	if err == nil {
		f.successes.Add(1)
	}
	return w, err
}

func TestRunRetriesTheWatchUntilItSucceeds(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var failures, successes atomic.Int32
	failures.Store(2)
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Interval = 20 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, flakyWatchClient{WithWatch: watching, failures: &failures, successes: &successes}, deps)
	}()
	deadline := time.After(5 * time.Second)
	for successes.Load() < 2 {
		select {
		case err := <-done:
			t.Fatalf("Run returned before the watch succeeded: %v", err)
		case <-deadline:
			t.Fatalf("watch never succeeded, successes %d", successes.Load())
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

type closedResultWatch struct{}

func (closedResultWatch) Stop() {}

func (closedResultWatch) ResultChan() <-chan watch.Event {
	events := make(chan watch.Event)
	close(events)
	return events
}

type closingWatchClient struct {
	client.WithWatch
	calls *atomic.Int32
}

func (c closingWatchClient) Watch(context.Context, client.ObjectList, ...client.ListOption) (watch.Interface, error) {
	c.calls.Add(1)
	return closedResultWatch{}, nil
}

func TestRunWaitsATickBeforeRewatching(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root = t.TempDir()
	deps.Interval = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, closingWatchClient{WithWatch: watching, calls: &calls}, deps) }()
	time.Sleep(500 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	got := calls.Load()
	if got < 2 {
		t.Fatalf("watch calls %d, the fake watch was never used", got)
	}
	if got > 36 {
		t.Fatalf("watch calls %d, a closed watch must wait a tick before the next attempt", got)
	}
}

func legsGuardEnv(t *testing.T, node string) (Deps, *host.FakeExec) {
	t.Helper()
	createHost(t, node, true)
	createCluster(t, platformv1.ClusterSpec{TenantLegs: []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}})
	exec := &host.FakeExec{
		Responses:        map[string]string{"nft list table inet bedrock_legs": "table inet bedrock_legs {\n}\n"},
		ResponsePrefixes: map[string]string{"systemctl ": "", "nft ": "", "sysctl -p ": "", "modprobe ": ""},
	}
	deps := newDeps(exec, time.Now())
	deps.Node = node
	deps.Root = t.TempDir()
	return deps, exec
}

func countCalls(exec *host.FakeExec, call string) int {
	n := 0
	for _, c := range exec.Calls {
		if c == call {
			n++
		}
	}
	return n
}

func TestTickRepairsTheLegsGuardAtTheSameGeneration(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-guard-a")
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	restart := "systemctl restart bedrock-tenant-legs.service"
	apply := "modprobe overlay"
	restarts, applies := countCalls(exec, restart), countCalls(exec, apply)
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if countCalls(exec, restart) != restarts || countCalls(exec, apply) != applies {
		t.Fatalf("an intact guard needs no action: %v", exec.Calls)
	}
	exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	if countCalls(exec, restart) != restarts+1 || countCalls(exec, apply) != applies {
		t.Fatalf("a changed table must be loaded again without a new apply: %v", exec.Calls)
	}
}

func TestTickReportsAGuardThatCannotBeRepaired(t *testing.T) {
	deps, exec := legsGuardEnv(t, "node-guard-b")
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	exec.Responses["nft list table inet bedrock_legs"] = "table inet bedrock_legs {\n\tchain other {\n\t}\n}\n"
	exec.Errors = map[string]error{"systemctl restart bedrock-tenant-legs.service": errors.New("unit failed")}
	if err := Tick(context.Background(), k8sClient, deps); err != nil {
		t.Fatal(err)
	}
	cond := requireCondition(t, "node-guard-b", platformv1.ConditionManagementApplied)
	if cond.Status != metav1.ConditionFalse || cond.Reason != "GuardFailed" {
		t.Fatalf("condition %+v", cond)
	}
}

func TestOnlyReportsChangedWakesForSpecAndFencingChanges(t *testing.T) {
	before := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}}
	changed := before.DeepCopy()
	changed.Spec.Management.Enabled = true
	if onlyReportsChanged(before, changed) {
		t.Fatal("a spec change must wake the agent")
	}
	fenced := before.DeepCopy()
	fenced.Status.Fencing = &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseSuspected}
	if onlyReportsChanged(before, fenced) || onlyReportsChanged(nil, before) {
		t.Fatal("other status changes and the first event must wake the agent")
	}
}

// Round 5: the agent of e2e-0 wrote its Host every 1.4 s, and each write
// woke it again, because the free space of /var/lib (etcd, containerd)
// differed on every read; the loop ran back to back and the agent used
// more than one core. Its own reports must not wake it.
func TestOnlyReportsChangedIgnoresTheOwnReportsOfTheAgent(t *testing.T) {
	reported := metav1.Now()
	before := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-a", ResourceVersion: "1"}, Status: platformv1.HostStatus{
		Checks:    &platformv1.HostChecks{VarLibFreeBytes: 42 << 30, TimeSynced: true},
		Inventory: platformv1.Inventory{MemoryBytes: 8 << 30},
	}}
	written := before.DeepCopy()
	written.ResourceVersion = "2"
	written.Status.Checks.VarLibFreeBytes -= 4096
	written.Status.Inventory.MemoryBytes = 16 << 30
	written.Status.ReportedAt = &reported
	if !onlyReportsChanged(before, written) {
		t.Fatal("the own status write of the agent must not wake it")
	}
	labelled := written.DeepCopy()
	labelled.Labels = map[string]string{"a": "b"}
	conditioned := written.DeepCopy()
	conditioned.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionManagementApplied, Status: metav1.ConditionTrue}}
	if onlyReportsChanged(written, labelled) || onlyReportsChanged(written, conditioned) {
		t.Fatal("metadata and other status changes must wake the agent")
	}
}

// F-shutdown-linger: a worker gets the new agent after K0sUpdate and has no
// K0sReconfigure step, so the agent writes the k0s drop-in when it starts.
func TestRunAddsTheK0sShutdownDropIn(t *testing.T) {
	createHost(t, "node-a", false)
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	deps := newDeps(&host.FakeExec{Responses: map[string]string{"systemctl daemon-reload": ""}}, time.Now())
	deps.Root = t.TempDir()
	writeFixtureFile(t, filepath.Join(deps.Root, "etc/systemd/system/k0sworker.service"), "[Service]\nKillMode=process\n")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, watching, deps) }()
	dropIn := filepath.Join(deps.Root, "etc/systemd/system/k0sworker.service.d/zz-bedrock-shutdown.conf")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if raw, err := os.ReadFile(dropIn); err == nil && strings.Contains(string(raw), "ExecStopPost=-"+host.LeftoverKillCommand) {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("no k0s drop-in at %s", dropIn)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
