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

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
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
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane, platformv1.RoleCephOSD}}}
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
		var got platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &got); err != nil {
			return false
		}
		return commonv1.IsConditionTrue(got.Status.Conditions, commonv1.ConditionReady) && got.Status.ObservedGeneration == got.Generation
	})

	var current platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "node-1"}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Roles = []string{platformv1.RoleWorkload}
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

	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "ghost"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		var got platformv1.Host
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
		var got platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: "joined-1"}, &got); err != nil {
			return false
		}
		return len(got.Spec.Roles) == 2 && got.Spec.Roles[0] == platformv1.RoleCephOSD && got.Spec.Roles[1] == platformv1.RoleWorkload && got.Labels[commonv1.LabelKind] == "Host"
	})

	plain := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "plain-1"}}
	if err := c.Create(ctx, plain); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	var ghost platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "plain-1"}, &ghost); err == nil {
		t.Fatal("node without role labels must not get a Host")
	}
}

func TestHostReconcileLabelsTheManagedNode(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "managed-node", Labels: roles.Labels([]string{platformv1.RoleWorkload})}}
	if err := c.Create(ctx, node); err != nil {
		t.Fatal(err)
	}
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "managed-node"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}, Management: platformv1.ManagementSpec{Enabled: true}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	r := &HostReconciler{Client: c, APIReader: c}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "managed-node"}}); err != nil {
		t.Fatal(err)
	}
	var got corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: "managed-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[platformv1.LabelManaged] != "true" {
		t.Fatalf("labels %v", got.Labels)
	}

	var current platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "managed-node"}, &current); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "managed-node"}, &current); err != nil {
		t.Fatal(err)
	}
	current.Spec.Management.Enabled = false
	if err := c.Update(ctx, &current); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Name: "managed-node"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, client.ObjectKey{Name: "managed-node"}, &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[platformv1.LabelManaged] != "false" {
		t.Fatalf("labels after disable %v", got.Labels)
	}
}

func TestHostReconcileGrantsOneAuthnRestartAtATime(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	r := &HostReconciler{Client: c, APIReader: c}
	names := []string{"cp-a", "cp-b"}
	for _, name := range names {
		host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}}
		if err := c.Create(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	setPending := func(name string, pending bool) {
		t.Helper()
		var host platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
			t.Fatal(err)
		}
		host.Status.Authn = &platformv1.AuthnFilesStatus{WebhookRestartPending: pending}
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
		var host platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: name}, &host); err != nil {
			t.Fatal(err)
		}
		return platformv1.AuthnRestartGrantFresh(host, time.Now())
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
	var first platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: "cp-a"}, &first); err != nil {
		t.Fatal(err)
	}
	if _, held := first.Annotations[platformv1.AnnotationAuthnRestart]; held || !granted("cp-b") {
		t.Fatalf("the grant moves to the next host when the first restarted: %v", first.Annotations)
	}
}

func TestHostReconcileGivesAdoptDevicesToHostsWithoutDevices(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	adopt := &platformv1.AdoptSpec{
		FSID:     "7e1b4a3c-5d2f-4c8e-9a61-0b3f2d8c4e57",
		Monitors: []platformv1.AdoptMonitor{{ID: "a", Node: "adopt-1", Address: "10.0.10.11"}},
		Hosts: []platformv1.AdoptHost{
			{Node: "adopt-1", Devices: []string{"/dev/disk/by-id/wwn-0x1", "/dev/disk/by-id/wwn-0x2"}},
			{Node: "adopt-2", Devices: []string{"/dev/disk/by-id/wwn-0x3"}},
			{Node: "adopt-3", Devices: []string{"/dev/disk/by-id/wwn-0x4"}},
		},
		Pools: platformv1.AdoptPools{Block: "storage-block", Filesystem: "filesystem-data", ObjectStore: "objectstore"},
	}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10", VIPMode: "arp"}, Storage: platformv1.ClusterStorageSpec{Adopt: adopt}}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	nodeRoles := roles.Labels([]string{platformv1.RoleCephOSD, platformv1.RoleWorkload})
	for _, name := range []string{"adopt-1", "adopt-2", "adopt-3", "other-1"} {
		if err := c.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: nodeRoles}}); err != nil {
			t.Fatal(err)
		}
	}
	hosts := []*platformv1.Host{
		{ObjectMeta: metav1.ObjectMeta{Name: "adopt-2"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "adopt-3"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}, Storage: platformv1.HostStorageSpec{Devices: []string{"/dev/disk/by-id/manual"}}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "other-1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleCephOSD}}},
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
		var got platformv1.Host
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
	importing := []metav1.Condition{{Type: platformv1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: platformv1.ReasonImagesImporting}}
	failed := []metav1.Condition{{Type: platformv1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: "ImportFailed"}}
	cases := map[string]struct {
		node   corev1.Node
		status platformv1.HostStatus
		now    time.Duration
		lift   bool
		wait   bool
	}{
		"no taint":                    {node: corev1.Node{}, now: time.Minute},
		"no report yet":               {node: tainted, now: time.Minute, wait: true},
		"report of an older node":     {node: tainted, status: platformv1.HostStatus{ReportedAt: at(-time.Hour)}, now: time.Minute, wait: true},
		"importing":                   {node: tainted, status: platformv1.HostStatus{ReportedAt: at(time.Minute), Conditions: importing}, now: 2 * time.Minute, wait: true},
		"imported":                    {node: tainted, status: platformv1.HostStatus{ReportedAt: at(5 * time.Minute)}, now: 5 * time.Minute, lift: true},
		"an upgrade import failure":   {node: tainted, status: platformv1.HostStatus{ReportedAt: at(time.Minute), Conditions: failed}, now: time.Minute, lift: true},
		"the agent never reports":     {node: tainted, now: time.Hour, lift: true},
		"importing for more than 1 h": {node: tainted, status: platformv1.HostStatus{ReportedAt: at(time.Hour), Conditions: importing}, now: time.Hour, lift: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lift, wait := importsSettled(tc.node, platformv1.Host{Status: tc.status}, created.Add(tc.now))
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
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}}
	if err := c.Create(ctx, host); err != nil {
		t.Fatal(err)
	}
	report := func(conditions []metav1.Condition) {
		t.Helper()
		waitFor(t, func() bool {
			var current platformv1.Host
			if err := c.Get(ctx, client.ObjectKey{Name: "node-2"}, &current); err != nil {
				return false
			}
			now := metav1.NewTime(time.Now().Add(time.Second))
			current.Status.ReportedAt = &now
			current.Status.Conditions = append(slices.DeleteFunc(current.Status.Conditions, func(c metav1.Condition) bool {
				return c.Type == platformv1.ConditionImagesImported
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
	report([]metav1.Condition{{Type: platformv1.ConditionImagesImported, Status: metav1.ConditionFalse, Reason: platformv1.ReasonImagesImporting, Message: "3 of the 69 images", LastTransitionTime: metav1.Now()}})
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
