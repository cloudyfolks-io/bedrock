package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/host"
)

const (
	newRelease = "v2.0.0"
	oldRelease = "v1.0.0"
	newK0s     = "v1.36.3+k0s.1"
	oldK0s     = "v1.35.4+k0s.0"
	newImage   = "ghcr.io/cloudyfolks-io/bedrock:v2.0.0"
)

const rolloutReleaseYAML = `version: ` + newRelease + `
image: ` + newImage + `
k0sVersion: ` + newK0s + `
`

const rolloutCRD = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: rolloutwidgets.rollout.test
spec:
  group: rollout.test
  names: {plural: rolloutwidgets, singular: rolloutwidget, kind: RolloutWidget}
  scope: Cluster
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema: {type: object}
`

const rolloutOperator = `apiVersion: rollout.test/v1
kind: RolloutWidget
metadata:
  name: rollout-widget
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: bedrock-operator
  namespace: bedrock-system
spec:
  selector:
    matchLabels: {app: bedrock-operator}
  template:
    metadata:
      labels: {app: bedrock-operator}
    spec:
      containers:
        - name: operator
          image: ` + newImage + `
`

type rolloutHost struct {
	name       string
	controller bool
	agent, k0s string
	// maintenance is a phase, or "asked" before the operator wrote one.
	maintenance string
}

func upgradedHost(name string, controller bool) rolloutHost {
	return rolloutHost{name: name, controller: controller, agent: newRelease, k0s: newK0s}
}

func maintainedUpgradedHost(name string, controller bool, phase string) rolloutHost {
	h := upgradedHost(name, controller)
	h.maintenance = phase
	return h
}

func oldHost(name string, controller bool) rolloutHost {
	return rolloutHost{name: name, controller: controller, agent: oldRelease, k0s: oldK0s}
}

type rolloutFixture struct {
	deps    Deps
	rollout *CoreRollout
	lines   *[]string
	client  client.Client
	calls   *[]string
	fail    map[string]error
}

func writeRolloutFile(t *testing.T, root, name, content string) {
	t.Helper()
	file := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func rolloutRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeRolloutFile(t, root, adminKubeconfig, "admin")
	dir := filepath.Join(ReleaseDir, newRelease)
	writeRolloutFile(t, root, filepath.Join(dir, "release.yaml"), rolloutReleaseYAML)
	writeRolloutFile(t, root, filepath.Join(dir, "images.txt"), newImage+"\n")
	writeRolloutFile(t, root, filepath.Join(dir, "manifests/00-crds/widgets.yaml"), rolloutCRD)
	writeRolloutFile(t, root, filepath.Join(dir, "manifests/90-bedrock/operator.yaml"), rolloutOperator)
	return root
}

func resetRolloutCluster(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	widget := &unstructured.Unstructured{}
	widget.SetAPIVersion("rollout.test/v1")
	widget.SetKind("RolloutWidget")
	widget.SetName("rollout-widget")
	for _, obj := range []client.Object{
		&v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}},
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "bedrock-system", Name: "bedrock-operator"}},
		widget,
	} {
		_ = k8sClient.Delete(ctx, obj)
	}
	if err := k8sClient.DeleteAllOf(ctx, &v1alpha1.Host{}); err != nil {
		t.Fatal(err)
	}
}

func newRolloutFixture(t *testing.T, recorded string, hosts ...rolloutHost) *rolloutFixture {
	t.Helper()
	ctx := context.Background()
	resetRolloutCluster(t)
	t.Cleanup(func() { resetRolloutCluster(t) })
	err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "bedrock-system"}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{API: v1alpha1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}}}
	if err := k8sClient.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Version = recorded
	if err := k8sClient.Status().Update(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	for _, h := range hosts {
		roles := []string{v1alpha1.RoleWorkload}
		if h.controller {
			roles = append(roles, v1alpha1.RoleControlPlane)
		}
		object := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: h.name}, Spec: v1alpha1.HostSpec{Roles: roles, Maintenance: h.maintenance != "" && h.maintenance != v1alpha1.MaintenancePhaseLeaving}}
		if err := k8sClient.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
		object.Status.AgentVersion, object.Status.K0sVersion = h.agent, h.k0s
		if h.maintenance != "" && h.maintenance != "asked" {
			object.Status.Maintenance = &v1alpha1.HostMaintenanceStatus{Phase: h.maintenance, StartedAt: metav1.Now()}
		}
		if err := k8sClient.Status().Update(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	f := &rolloutFixture{lines: &[]string{}, calls: &[]string{}, fail: map[string]error{}}
	record := func(call string) error {
		*f.calls = append(*f.calls, call)
		return f.fail[call]
	}
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	f.client = interceptor.NewClient(watching, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := record("get " + kindName(obj)); err != nil {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if err := record("list " + kindName(list)); err != nil {
				return err
			}
			return c.List(ctx, list, opts...)
		},
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			kind := "unknown"
			if named, ok := obj.(interface{ GetKind() string }); ok {
				kind = named.GetKind()
			}
			if err := record("apply " + kind); err != nil {
				return err
			}
			return c.Apply(ctx, obj, opts...)
		},
	})
	f.deps = Deps{Root: rolloutRoot(t), Version: newRelease, Node: "cp-0", AdminClient: func(string) (client.Client, error) { return f.client, nil }}
	f.rollout = &CoreRollout{Log: func(line string) { *f.lines = append(*f.lines, line) }}
	return f
}

func kindName(obj any) string {
	switch obj.(type) {
	case *v1alpha1.Cluster:
		return "Cluster"
	case *v1alpha1.HostList:
		return "Hosts"
	case *appsv1.Deployment:
		return "Deployment"
	}
	return "other"
}

func (f *rolloutFixture) run(t *testing.T) {
	t.Helper()
	if err := f.rollout.Run(context.Background(), f.deps); err != nil {
		t.Fatal(err)
	}
}

func (f *rolloutFixture) writes() []string {
	var writes []string
	for _, call := range *f.calls {
		if strings.HasPrefix(call, "apply ") {
			writes = append(writes, call)
		}
	}
	return writes
}

func operatorOfRollout(t *testing.T) (appsv1.Deployment, bool) {
	t.Helper()
	var deployment appsv1.Deployment
	err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: "bedrock-system", Name: "bedrock-operator"}, &deployment)
	if apierrors.IsNotFound(err) {
		return deployment, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return deployment, true
}

func (f *rolloutFixture) requireApplied(t *testing.T) {
	t.Helper()
	deployment, found := operatorOfRollout(t)
	if !found || deployment.Spec.Template.Spec.Containers[0].Image != newImage {
		t.Fatalf("the operator of the release is not applied; lines %v", *f.lines)
	}
}

func (f *rolloutFixture) requireNothing(t *testing.T) {
	t.Helper()
	if writes := f.writes(); len(writes) > 0 {
		t.Fatalf("applied %v; lines %v", writes, *f.lines)
	}
}

func TestCoreRolloutAppliesTheCRDsThenTheOperator(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
	f.run(t)
	f.requireApplied(t)
	want := []string{"apply CustomResourceDefinition", "apply RolloutWidget", "apply Deployment"}
	if writes := f.writes(); !slices.Equal(writes, want) {
		t.Fatalf("writes %v", writes)
	}
	deployment, _ := operatorOfRollout(t)
	if managers := deployment.ManagedFields; len(managers) != 1 || managers[0].Manager != "bedrock-release" {
		t.Fatalf("managed fields %+v", managers)
	}
	if !slices.Equal(*f.lines, []string{"release v2.0.0 applies over v1.0.0"}) {
		t.Fatalf("lines %q", *f.lines)
	}
}

func TestCoreRolloutWaitsForTheHosts(t *testing.T) {
	agentOnly := rolloutHost{name: "cp-1", controller: true, agent: newRelease, k0s: oldK0s}
	k0sOnly := rolloutHost{name: "cp-1", controller: true, agent: oldRelease, k0s: newK0s}
	silent := rolloutHost{name: "cp-1", controller: true, agent: "", k0s: ""}
	for name, test := range map[string]struct {
		hosts   []rolloutHost
		applies bool
		line    string
	}{
		"one controller":                     {hosts: []rolloutHost{upgradedHost("cp-0", true)}, applies: true},
		"one controller that is old":         {hosts: []rolloutHost{oldHost("cp-0", true)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-0; 0 of 1 hosts upgraded"},
		"two controllers":                    {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("cp-1", true)}, applies: true},
		"two controllers, one old":           {hosts: []rolloutHost{upgradedHost("cp-0", true), oldHost("cp-1", true)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 1 of 2 hosts upgraded"},
		"three controllers":                  {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("cp-1", true), upgradedHost("cp-2", true)}, applies: true},
		"three controllers, one old":         {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("cp-1", true), oldHost("cp-2", true), upgradedHost("w-0", false), upgradedHost("w-1", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-2; 4 of 5 hosts upgraded"},
		"a new agent on an old k0s":          {hosts: []rolloutHost{upgradedHost("cp-0", true), agentOnly, upgradedHost("w-0", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 2 of 3 hosts upgraded"},
		"a new k0s with an old agent":        {hosts: []rolloutHost{upgradedHost("cp-0", true), k0sOnly, upgradedHost("w-0", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 2 of 3 hosts upgraded"},
		"a controller without a report":      {hosts: []rolloutHost{upgradedHost("cp-0", true), silent, upgradedHost("w-0", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 2 of 3 hosts upgraded"},
		"exactly half of the hosts":          {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("w-0", false), oldHost("w-1", false), oldHost("w-2", false)}, line: "release v2.0.0 waits: 2 of 4 hosts upgraded"},
		"more than half of the hosts":        {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("w-0", false), upgradedHost("w-1", false), oldHost("w-2", false)}, applies: true},
		"workers with a new agent only":      {hosts: []rolloutHost{upgradedHost("cp-0", true), {name: "w-0", agent: newRelease, k0s: oldK0s}}, line: "release v2.0.0 waits: 1 of 2 hosts upgraded"},
		"the last controller in maintenance": {hosts: []rolloutHost{upgradedHost("cp-0", true), maintainedUpgradedHost("cp-1", true, v1alpha1.MaintenancePhaseInMaintenance), upgradedHost("w-0", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 2 of 3 hosts upgraded"},
		"a controller that enters":           {hosts: []rolloutHost{upgradedHost("cp-0", true), maintainedUpgradedHost("cp-1", true, "asked"), upgradedHost("w-0", false)}, line: "release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 2 of 3 hosts upgraded"},
		"the deciding worker that leaves":    {hosts: []rolloutHost{upgradedHost("cp-0", true), maintainedUpgradedHost("w-0", false, v1alpha1.MaintenancePhaseLeaving)}, line: "release v2.0.0 waits: 1 of 2 hosts upgraded"},
		"a broken worker in maintenance":     {hosts: []rolloutHost{upgradedHost("cp-0", true), upgradedHost("w-0", false), {name: "w-1", agent: oldRelease, k0s: oldK0s, maintenance: v1alpha1.MaintenancePhaseInMaintenance}}, applies: true},
		"no host with the controller role":   {hosts: []rolloutHost{upgradedHost("w-0", false)}, line: "release v2.0.0 waits: no host has the control-plane role"},
		"no hosts":                           {line: "release v2.0.0 waits: no host has the control-plane role"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRolloutFixture(t, oldRelease, test.hosts...)
			f.run(t)
			f.run(t)
			if test.applies {
				f.requireApplied(t)
				return
			}
			f.requireNothing(t)
			if !slices.Equal(*f.lines, []string{test.line}) {
				t.Fatalf("lines %q", *f.lines)
			}
		})
	}
}

func TestCoreRolloutLogsWhenTheReasonToWaitChanges(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true), oldHost("cp-1", true), oldHost("w-0", false), oldHost("w-1", false), oldHost("w-2", false))
	f.run(t)
	f.run(t)
	var host v1alpha1.Host
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "cp-1"}, &host); err != nil {
		t.Fatal(err)
	}
	host.Status.AgentVersion, host.Status.K0sVersion = newRelease, newK0s
	if err := k8sClient.Status().Update(context.Background(), &host); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.run(t)
	want := []string{"release v2.0.0 waits: controllers not upgraded or in maintenance: cp-1; 1 of 5 hosts upgraded", "release v2.0.0 waits: 2 of 5 hosts upgraded"}
	if !slices.Equal(*f.lines, want) {
		t.Fatalf("lines %q", *f.lines)
	}
}

func TestCoreRolloutNeedsTheKeptReleaseDirectory(t *testing.T) {
	releaseYAML := filepath.Join(ReleaseDir, newRelease, "release.yaml")
	for name, test := range map[string]struct {
		change func(t *testing.T, root string)
		fails  bool
	}{
		"no directory": {change: func(t *testing.T, root string) {
			if err := os.RemoveAll(filepath.Join(root, ReleaseDir)); err != nil {
				t.Fatal(err)
			}
		}},
		"another version": {change: func(t *testing.T, root string) {
			writeRolloutFile(t, root, releaseYAML, strings.Replace(rolloutReleaseYAML, "version: "+newRelease, "version: v3.0.0", 1))
		}, fails: true},
		"no k0s version": {change: func(t *testing.T, root string) {
			writeRolloutFile(t, root, releaseYAML, "version: "+newRelease+"\nimage: "+newImage+"\n")
		}, fails: true},
		"no operator image": {change: func(t *testing.T, root string) {
			writeRolloutFile(t, root, releaseYAML, "version: "+newRelease+"\nk0sVersion: "+newK0s+"\n")
		}, fails: true},
		"broken release.yaml": {change: func(t *testing.T, root string) {
			writeRolloutFile(t, root, releaseYAML, ":")
		}, fails: true},
		"broken manifest": {change: func(t *testing.T, root string) {
			writeRolloutFile(t, root, filepath.Join(ReleaseDir, newRelease, "manifests/90-bedrock/operator.yaml"), "kind: [")
		}, fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
			test.change(t, f.deps.Root)
			err := f.rollout.Run(context.Background(), f.deps)
			if (err != nil) != test.fails {
				t.Fatalf("error %v, lines %q", err, *f.lines)
			}
			f.requireNothing(t)
			if !test.fails && len(*f.lines) != 1 {
				t.Fatalf("lines %q", *f.lines)
			}
		})
	}
}

func TestCoreRolloutOnlyFollowsAnOlderRecordedVersion(t *testing.T) {
	for name, test := range map[string]struct {
		recorded string
		fails    bool
		applies  bool
	}{
		"not installed yet":   {recorded: ""},
		"the same":            {recorded: newRelease},
		"newer":               {recorded: "v2.0.1"},
		"a later pre-release": {recorded: "v2.1.0-rc.1"},
		"an earlier rc":       {recorded: "v2.0.0-rc.1", applies: true},
		"not a version":       {recorded: "dev", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRolloutFixture(t, test.recorded, upgradedHost("cp-0", true))
			err := f.rollout.Run(context.Background(), f.deps)
			if (err != nil) != test.fails {
				t.Fatalf("error %v", err)
			}
			if test.applies {
				f.requireApplied(t)
				return
			}
			f.requireNothing(t)
			if !test.fails && !slices.Equal(*f.calls, []string{"get Cluster"}) {
				t.Fatalf("a cluster at rest costs one read, got %v", *f.calls)
			}
		})
	}
}

func TestCoreRolloutDoesNothingOnAWorker(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
	if err := os.Remove(filepath.Join(f.deps.Root, adminKubeconfig)); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	if len(*f.calls) != 0 || len(*f.lines) != 0 {
		t.Fatalf("calls %v, lines %q", *f.calls, *f.lines)
	}
}

func TestCoreRolloutWaitsForAReleaseBeingApplied(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
	var cluster v1alpha1.Cluster
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	v1alpha1.SetCondition(&cluster.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonApplyingRelease})
	if err := k8sClient.Status().Update(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.run(t)
	f.requireNothing(t)
	if !slices.Equal(*f.lines, []string{"release v2.0.0 waits: a release is being applied"}) {
		t.Fatalf("lines %q", *f.lines)
	}
}

func TestCoreRolloutReplacesAReleaseThatFails(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
	var cluster v1alpha1.Cluster
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: v1alpha1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	v1alpha1.SetCondition(&cluster.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionProgressing, Status: metav1.ConditionTrue, Reason: v1alpha1.ReasonApplyingRelease})
	v1alpha1.SetCondition(&cluster.Status.Conditions, metav1.Condition{Type: v1alpha1.ConditionDegraded, Status: metav1.ConditionTrue, Reason: "GroupFailed"})
	if err := k8sClient.Status().Update(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	f.run(t)
	f.requireApplied(t)
}

func TestCoreRolloutDoesNothingWhenAReadFails(t *testing.T) {
	for _, call := range []string{"get Cluster", "list Hosts", "get Deployment"} {
		t.Run(call, func(t *testing.T) {
			f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
			f.fail[call] = errors.New("injected")
			err := f.rollout.Run(context.Background(), f.deps)
			if err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("error %v", err)
			}
			f.requireNothing(t)
		})
	}
}

func TestCoreRolloutTriesAFailedApplyAgain(t *testing.T) {
	for _, call := range []string{"apply CustomResourceDefinition", "apply Deployment"} {
		t.Run(call, func(t *testing.T) {
			f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true))
			f.fail[call] = errors.New("injected")
			if err := f.rollout.Run(context.Background(), f.deps); err == nil {
				t.Fatal("the failed apply is not reported")
			}
			if _, found := operatorOfRollout(t); found {
				t.Fatal("the operator is applied after a failed step")
			}
			delete(f.fail, call)
			f.run(t)
			f.requireApplied(t)
			if len(*f.lines) != 1 {
				t.Fatalf("lines %q", *f.lines)
			}
		})
	}
}

func TestCoreRolloutOfASecondControllerChangesNothing(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true), upgradedHost("cp-1", true))
	f.run(t)
	before, _ := operatorOfRollout(t)
	*f.calls = nil
	second := &CoreRollout{Log: func(string) {}}
	deps := f.deps
	deps.Root, deps.Node = rolloutRoot(t), "cp-1"
	if err := second.Run(context.Background(), deps); err != nil {
		t.Fatal(err)
	}
	f.requireNothing(t)
	if after, _ := operatorOfRollout(t); after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("resourceVersion %s became %s", before.ResourceVersion, after.ResourceVersion)
	}
}

func TestRunMovesTheClusterToItsReleaseBesideTheAgentLoop(t *testing.T) {
	f := newRolloutFixture(t, oldRelease, upgradedHost("cp-0", true), oldHost("node-a", false), upgradedHost("w-0", false))
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	if err != nil {
		t.Fatal(err)
	}
	var beats atomic.Int32
	deps := newDeps(&host.FakeExec{}, time.Now())
	deps.Root, deps.Version, deps.Interval = f.deps.Root, newRelease, 20*time.Millisecond
	deps.Inventory = func(ctx context.Context, exec host.Exec, root string) (v1alpha1.Inventory, error) {
		beats.Add(1)
		return fakeInventory(ctx, exec, root)
	}
	slow := make(chan struct{})
	deps.AdminClient = func(string) (client.Client, error) {
		<-slow
		return f.client, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, watching, deps) }()
	unblock := sync.OnceFunc(func() { close(slow) })
	stop := sync.OnceFunc(func() {
		unblock()
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	defer stop()
	await := func(what string, ok func() bool) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for !ok() {
			if time.Now().After(deadline) {
				t.Fatal(what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	await("a slow rollout holds the agent loop back", func() bool { return beats.Load() >= 3 })
	unblock()
	await("Run does not apply the release", func() bool {
		_, found := operatorOfRollout(t)
		return found
	})
}
