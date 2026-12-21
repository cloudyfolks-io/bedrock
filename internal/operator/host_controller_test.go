package operator

import (
	"context"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/roles"
)

func TestHostReconcilerLabelsNode(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&HostReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1", Labels: map[string]string{"kubernetes.io/hostname": "node-1"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane, v1alpha1.RoleCephOSD}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		var got corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &got); err != nil {
			return false
		}
		return got.Labels["bedrock.cloudyfolks.io/role-ceph-osd"] == "true" && len(got.Spec.Taints) == 1
	})
	waitFor(t, func() bool {
		var got v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &got); err != nil {
			return false
		}
		return v1alpha1.IsConditionTrue(got.Status.Conditions, v1alpha1.ConditionReady) && got.Status.ObservedGeneration == got.Generation
	})

	var current v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Roles = []string{v1alpha1.RoleWorkload}
	if err := c.Update(ctx, &current); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &got); err != nil {
			return false
		}
		_, stale := got.Labels["bedrock.cloudyfolks.io/role-ceph-osd"]
		return !stale && len(got.Spec.Taints) == 0 && got.Labels["kubernetes.io/hostname"] == "node-1"
	})
}

func TestHostReconcilerWithoutNode(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&HostReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "ghost"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "ghost"}, &got); err != nil {
			return false
		}
		return len(got.Status.Conditions) == 1 && got.Status.Conditions[0].Reason == "NodeMissing"
	})
}

func TestHostReconcilerCreatesHostFromNodeLabels(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&HostReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "joined-1", Labels: map[string]string{"bedrock.cloudyfolks.io/role-workload": "true", "bedrock.cloudyfolks.io/role-ceph-osd": "true"}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "joined-1"}, &got); err != nil {
			return false
		}
		return len(got.Spec.Roles) == 2 && got.Spec.Roles[0] == v1alpha1.RoleCephOSD && got.Spec.Roles[1] == v1alpha1.RoleWorkload && got.Labels[v1alpha1.LabelKind] == "Host"
	})

	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "plain-1"}}
	if err := c.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	var ghost v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "plain-1"}, &ghost); err == nil {
		t.Fatal("node without role labels must not get a Host")
	}
}

func TestHostReconcileRendersHostConfigAndManagedLabel(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{DesiredVersion: "v0.1.0", API: v1alpha1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}, NodeConcurrency: 1}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "hc-node", Labels: roles.Labels([]string{v1alpha1.RoleWorkload})}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "hc-node"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}, Management: v1alpha1.ManagementSpec{Enabled: true}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	r := &HostReconciler{Client: c, APIReader: c}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "hc-node"}}); err != nil {
		t.Fatal(err)
	}
	var hc v1alpha1.HostConfig
	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &hc); err != nil {
		t.Fatal(err)
	}
	if len(hc.Spec.Modules) != 4 || len(hc.OwnerReferences) != 1 || hc.OwnerReferences[0].Name != "hc-node" {
		t.Fatalf("hostconfig %+v", hc)
	}
	if hc.Labels[v1alpha1.LabelKind] != "HostConfig" || hc.Labels[v1alpha1.LabelName] != "hc-node" {
		t.Fatalf("hostconfig labels %v", hc.Labels)
	}
	var got corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1alpha1.LabelManaged] != "true" || got.Labels[v1alpha1.LabelNetworkManager] != "false" {
		t.Fatalf("labels %v (no inventory: no NetworkManager)", got.Labels)
	}

	var current v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &current); err != nil {
		t.Fatal(err)
	}
	current.Status.Inventory.NetworkManager = true
	if err := c.Status().Update(ctx, &current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "hc-node"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1alpha1.LabelNetworkManager] != "true" {
		t.Fatalf("labels %v: the agent reports NetworkManager", got.Labels)
	}

	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Management.Enabled = false
	if err := c.Update(ctx, &current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "hc-node"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "hc-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1alpha1.LabelManaged] != "false" {
		t.Fatalf("labels after disable %v", got.Labels)
	}
}

func TestHostReconcileRendersMirrorFromCluster(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{DesiredVersion: "v0.1.0", API: v1alpha1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}, NodeConcurrency: 1, Registry: v1alpha1.RegistrySpec{Mirror: "https://m.example"}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "mirror-node", Labels: roles.Labels([]string{v1alpha1.RoleWorkload})}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "mirror-node"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	r := &HostReconciler{Client: c, APIReader: c}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "mirror-node"}}); err != nil {
		t.Fatal(err)
	}
	var hc v1alpha1.HostConfig
	if err := c.Get(ctx, client.ObjectKey{Name: "mirror-node"}, &hc); err != nil {
		t.Fatal(err)
	}
	if len(hc.Spec.ContainerdMirrors) != 1 || hc.Spec.ContainerdMirrors[0].Endpoint != "https://m.example" {
		t.Fatalf("mirrors %+v", hc.Spec.ContainerdMirrors)
	}
	var got corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "mirror-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[v1alpha1.LabelManaged] != "false" {
		t.Fatalf("labels %v", got.Labels)
	}
}

func TestHostReconcileGrantsOneAuthnRestartAtATime(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	r := &HostReconciler{Client: c, APIReader: c}
	names := []string{"cp-a", "cp-b"}
	for _, name := range names {
		host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane}}}
		if err := c.Create(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	setPending := func(name string, pending bool) {
		t.Helper()
		var host v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
			t.Fatal(err)
		}
		host.Status.Authn = &v1alpha1.AuthnFilesStatus{WebhookRestartPending: pending}
		if err := c.Status().Update(ctx, &host); err != nil {
			t.Fatal(err)
		}
	}
	reconcileAll := func() {
		t.Helper()
		for _, name := range names {
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	granted := func(name string) bool {
		var host v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
			t.Fatal(err)
		}
		return v1alpha1.AuthnRestartGrantFresh(host, time.Now())
	}

	setPending("cp-a", true)
	setPending("cp-b", true)
	reconcileAll()
	reconcileAll()
	if !granted("cp-a") || granted("cp-b") {
		t.Fatalf("exactly the lowest pending host holds the grant: a=%v b=%v", granted("cp-a"), granted("cp-b"))
	}

	setPending("cp-a", false)
	reconcileAll()
	var first v1alpha1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "cp-a"}, &first); err != nil {
		t.Fatal(err)
	}
	if _, held := first.Annotations[v1alpha1.AnnotationAuthnRestart]; held || !granted("cp-b") {
		t.Fatalf("the grant moves to the next host when the first restarted: %v", first.Annotations)
	}
}

func TestHostReconcileGivesAdoptDevicesToHostsWithoutDevices(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	adopt := &v1alpha1.AdoptSpec{
		FSID:     "7e1b4a3c-5d2f-4c8e-9a61-0b3f2d8c4e57",
		Monitors: []v1alpha1.AdoptMonitor{{ID: "a", Node: "adopt-1", Address: "10.0.10.11"}},
		Hosts: []v1alpha1.AdoptHost{
			{Node: "adopt-1", Devices: []string{"/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"}},
			{Node: "adopt-2", Devices: []string{"/dev/disk/by-id/wwn-0x3"}},
			{Node: "adopt-3", Devices: []string{"/dev/disk/by-id/wwn-0x4"}},
		},
		Pools: v1alpha1.AdoptPools{Block: "storage-block", Filesystem: "filesystem-data", ObjectStore: "objectstore"},
	}
	cluster := &v1alpha1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ClusterName}, Spec: v1alpha1.ClusterSpec{DesiredVersion: "v0.1.0", API: v1alpha1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}, NodeConcurrency: 1, Storage: v1alpha1.ClusterStorageSpec{Adopt: adopt}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	nodeRoles := roles.Labels([]string{v1alpha1.RoleCephOSD, v1alpha1.RoleWorkload})
	for _, name := range []string{"adopt-1", "adopt-2", "adopt-3", "other-1"} {
		if err := c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeRoles}}); err != nil {
			t.Fatal(err)
		}
	}
	hosts := []*v1alpha1.Host{
		{ObjectMeta: metav1.ObjectMeta{Name: "adopt-2"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleCephOSD}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "adopt-3"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleCephOSD}, Storage: v1alpha1.HostStorageSpec{Devices: []string{"/dev/disk/by-id/manual"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other-1"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleCephOSD}}},
	}
	for _, host := range hosts {
		if err := c.Create(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	r := &HostReconciler{Client: c, APIReader: c}
	for range 2 {
		for _, name := range []string{"adopt-1", "adopt-2", "adopt-3", "other-1"} {
			if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: name}}); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := map[string][]string{
		"adopt-1": {"/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"},
		"adopt-2": {"/dev/disk/by-id/wwn-0x3"},
		"adopt-3": {"/dev/disk/by-id/manual"},
		"other-1": nil,
	}
	for name, devices := range want {
		var got v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &got); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !slices.Equal(got.Spec.Storage.Devices, devices) {
			t.Fatalf("%s: devices %v, want %v", name, got.Spec.Storage.Devices, devices)
		}
	}
}

func TestImportsSettledKeepsTheTaintWhileTheAgentReportsTheImport(t *testing.T) {
	created := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	tainted := corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "e2e-1", CreationTimestamp: metav1.NewTime(created)},
		Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: roles.ImagesImportingTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule}}}}
	at := func(d time.Duration) *metav1.Time { reported := metav1.NewTime(created.Add(d)); return &reported }
	importing := []metav1.Condition{{Type: v1alpha1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonImagesImporting}}
	failed := []metav1.Condition{{Type: v1alpha1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: "ImportFailed"}}
	cases := map[string]struct {
		node   corev1.Node
		status v1alpha1.HostStatus
		now    time.Duration
		lift   bool
		wait   bool
	}{
		"no taint":                    {node: corev1.Node{}, now: time.Minute},
		"no report yet":               {node: tainted, now: time.Minute, wait: true},
		"report of an older node":     {node: tainted, status: v1alpha1.HostStatus{ReportedAt: at(-time.Hour)}, now: time.Minute, wait: true},
		"importing":                   {node: tainted, status: v1alpha1.HostStatus{ReportedAt: at(time.Minute), Conditions: importing}, now: 2 * time.Minute, wait: true},
		"imported":                    {node: tainted, status: v1alpha1.HostStatus{ReportedAt: at(5 * time.Minute)}, now: 5 * time.Minute, lift: true},
		"an upgrade import failure":   {node: tainted, status: v1alpha1.HostStatus{ReportedAt: at(time.Minute), Conditions: failed}, now: time.Minute, lift: true},
		"the agent never reports":     {node: tainted, now: time.Hour, lift: true},
		"importing for more than 1 h": {node: tainted, status: v1alpha1.HostStatus{ReportedAt: at(time.Hour), Conditions: importing}, now: time.Hour, lift: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lift, wait := importsSettled(tc.node, v1alpha1.Host{Status: tc.status}, created.Add(tc.now))
			if lift != tc.lift || (wait > 0) != tc.wait {
				t.Fatalf("importsSettled = %v, %s", lift, wait)
			}
		})
	}
}

func TestHostReconcilerLiftsTheImportTaintWhenTheAgentReportsTheImages(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := (&HostReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: corev1.NodeSpec{Taints: []corev1.Taint{{Key: roles.ImagesImportingTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule}}}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	host := &v1alpha1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	report := func(conditions []metav1.Condition) {
		t.Helper()
		waitFor(t, func() bool {
			var current v1alpha1.Host
			if err := c.Get(ctx, client.ObjectKey{Name: "node-2"}, &current); err != nil {
				return false
			}
			now := metav1.NewTime(time.Now().Add(time.Second))
			current.Status.ReportedAt = &now
			current.Status.Conditions = append(slices.DeleteFunc(current.Status.Conditions, func(c metav1.Condition) bool {
				return c.Type == v1alpha1.ConditionImagesImported
			}), conditions...)
			return c.Status().Update(ctx, &current) == nil
		})
	}
	tainted := func() bool {
		var got corev1.Node
		if err := c.Get(ctx, client.ObjectKey{Name: "node-2"}, &got); err != nil {
			return true
		}
		return slices.ContainsFunc(got.Spec.Taints, func(t corev1.Taint) bool { return t.Key == roles.ImagesImportingTaint })
	}
	report([]metav1.Condition{{Type: v1alpha1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: v1alpha1.ReasonImagesImporting, Message: "3 of the 69 images", LastTransitionTime: metav1.Now()}})
	time.Sleep(2 * time.Second)
	if !tainted() {
		t.Fatal("the taint must stay while the agent reports the import")
	}
	// The network DaemonSet pods tolerate the taint and started before the
	// import: their first pulls failed and kubelet backs off for minutes.
	pod := func(name, reason string) *corev1.Pod {
		t.Helper()
		controller := true
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "DaemonSet", Name: "fabric-cni", UID: "u1", Controller: &controller}}},
			Spec:       corev1.PodSpec{NodeName: "node-2", Containers: []corev1.Container{{Name: "c", Image: "localhost:5001/fabric:v1"}}},
		}
		if err := c.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason}}}}
		if err := c.Status().Update(ctx, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stuck := pod("fabric-cni-stuck", "ImagePullBackOff")
	fine := pod("fabric-cni-fine", "PodInitializing")
	report(nil)
	waitFor(t, func() bool { return !tainted() })
	waitFor(t, func() bool {
		return apierrors.IsNotFound(c.Get(ctx, client.ObjectKeyFromObject(stuck), &corev1.Pod{}))
	})
	if err := c.Get(ctx, client.ObjectKeyFromObject(fine), &corev1.Pod{}); err != nil {
		t.Fatalf("a pod that does not wait for a pull must stay: %v", err)
	}
}
