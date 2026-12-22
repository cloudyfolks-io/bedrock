package operator

import (
	"context"
	"slices"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/bmc/bmctest"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func waitLong(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestFencingOnAnAPIServer runs the fencing controller in a manager
// against a real API server and a fake Redfish BMC: a dead host is powered
// off, tainted, its pods and VolumeAttachments go, and a restart releases
// it.
func TestFencingOnAnAPIServer(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := bmctest.New(true, &bmctest.System{ID: "1", UUID: "00000000-0000-0000-0000-000000000002", AllowedResets: []string{"On", "ForceOff"}})
	t.Cleanup(server.Close)

	past := time.Now().Add(-10 * time.Minute)
	for _, ns := range []string{release.SystemNamespace, nodeLeaseNamespace, "tenant"} {
		must(t, client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})))
	}
	must(t, c.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "bmc-n2"}, Data: map[string][]byte{"username": []byte(server.Username), "password": []byte(server.Password)}}))
	for i, name := range []string{"n1", "n2"} {
		alive := name == "n1"
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{hostnameLabel: name}}}
		must(t, c.Create(ctx, node))
		status := corev1.ConditionTrue
		since := past
		if !alive {
			status = corev1.ConditionUnknown
		}
		node.Status = corev1.NodeStatus{
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status, LastTransitionTime: metav1.NewTime(since), LastHeartbeatTime: metav1.NewTime(since)}},
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "10.0.0.1" + string(rune('1'+i))}},
			NodeInfo:   corev1.NodeSystemInfo{BootID: "boot-" + name},
		}
		must(t, c.Status().Update(ctx, node))
		renewed := metav1.NewMicroTime(past)
		if alive {
			renewed = metav1.NewMicroTime(time.Now().Add(time.Hour))
		}
		must(t, c.Create(ctx, &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: nodeLeaseNamespace, Name: name}, Spec: coordinationv1.LeaseSpec{RenewTime: &renewed}}))
		host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}}
		if !alive {
			host.Spec.BMC = &platformv1.BMCSpec{Address: server.URL, SecretRef: "bmc-n2", SystemID: "1", InsecureSkipVerify: true}
		}
		must(t, c.Create(ctx, host))
		reported := metav1.NewTime(past)
		host.Status.ReportedAt = &reported
		host.Status.Inventory.Firmware.SystemUUID = "00000000-0000-0000-0000-00000000000" + string(rune('1'+i))
		must(t, c.Status().Update(ctx, host))
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "virt-launcher-vm1"}, Spec: corev1.PodSpec{NodeName: "n2", Containers: []corev1.Container{{Name: "compute", Image: "virt-launcher"}}}}
	must(t, c.Create(ctx, pod))
	other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant", Name: "web"}, Spec: corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "web", Image: "web"}}}}
	must(t, c.Create(ctx, other))
	pv := "pvc-1"
	must(t, c.Create(ctx, &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "csi-n2"}, Spec: storagev1.VolumeAttachmentSpec{Attacher: "rook-ceph.rbd.csi.ceph.com", NodeName: "n2", Source: storagev1.VolumeAttachmentSource{PersistentVolumeName: &pv}}}))

	mgr, err := ctrl.NewManager(cfg, testManagerOptions(t))
	if err != nil {
		t.Fatal(err)
	}
	events := record.NewFakeRecorder(100)
	if err := (&FencingReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), Recorder: events}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	host := func() platformv1.Host {
		var host platformv1.Host
		must(t, c.Get(ctx, client.ObjectKey{Name: "n2"}, &host))
		return host
	}
	waitLong(t, "the fence of n2", func() bool { return fencePhase(host()) == platformv1.FencePhaseFenced })
	if resets := server.SystemState("1").Resets; !slices.Equal(resets, []string{"ForceOff"}) {
		t.Fatalf("resets %v", resets)
	}
	fenced := host()
	if fenced.Status.Fencing.ConfirmedBy != confirmedByBMC || fenced.Status.Fencing.BootID != "boot-n2" || len(fenced.Status.Fencing.Blocklist) != 0 {
		t.Fatalf("fencing %+v (no Ceph, no blocklist)", fenced.Status.Fencing)
	}
	if !commonv1.IsConditionTrue(fenced.Status.Conditions, platformv1.ConditionFenced) || !commonv1.IsConditionTrue(fenced.Status.Conditions, platformv1.ConditionBMCVerified) {
		t.Fatalf("conditions %+v", fenced.Status.Conditions)
	}
	var node corev1.Node
	must(t, c.Get(ctx, client.ObjectKey{Name: "n2"}, &node))
	if !hasOutOfServiceTaint(node) {
		t.Fatalf("taints %+v", node.Spec.Taints)
	}
	if err := c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "virt-launcher-vm1"}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the pod of n2 must be force-deleted: %v", err)
	}
	must(t, c.Get(ctx, client.ObjectKey{Namespace: "tenant", Name: "web"}, &corev1.Pod{}))
	var attachment storagev1.VolumeAttachment
	if err := c.Get(ctx, client.ObjectKey{Name: "csi-n2"}, &attachment); err == nil && attachment.DeletionTimestamp == nil {
		t.Fatal("the VolumeAttachment of n2 must be deleted")
	}

	var lease coordinationv1.Lease
	must(t, c.Get(ctx, client.ObjectKey{Namespace: nodeLeaseNamespace, Name: "n2"}, &lease))
	renewed := metav1.NewMicroTime(time.Now())
	lease.Spec.RenewTime = &renewed
	must(t, c.Update(ctx, &lease))
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse, Reason: "KubeletNotReady", LastTransitionTime: metav1.Now(), LastHeartbeatTime: metav1.Now()}}
	node.Status.NodeInfo.BootID = "boot-n2-after"
	must(t, c.Status().Update(ctx, &node))

	waitLong(t, "the release of n2", func() bool {
		phase := fencePhase(host())
		return phase != platformv1.FencePhaseFenced && phase != platformv1.FencePhaseRecovering
	})
	must(t, c.Get(ctx, client.ObjectKey{Name: "n2"}, &node))
	if hasOutOfServiceTaint(node) {
		t.Fatalf("taints %+v", node.Spec.Taints)
	}
	if commonv1.IsConditionTrue(host().Status.Conditions, platformv1.ConditionFenced) {
		t.Fatalf("conditions %+v", host().Status.Conditions)
	}
	node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now(), LastHeartbeatTime: metav1.Now()}}
	must(t, c.Status().Update(ctx, &node))
	waitLong(t, "the Ready host without fencing status", func() bool { return host().Status.Fencing == nil })
}

// TestHostCRDAcceptsTheFencingFields checks the schema of spec.bmc and
// status.fencing.
func TestHostCRDAcceptsTheFencingFields(t *testing.T) {
	c, _ := StartTestEnv(t)
	ctx := context.Background()
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "h1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}, BMC: &platformv1.BMCSpec{Address: "https://10.1.0.11", SecretRef: "bmc-h1", SystemID: "System.Embedded.1", InsecureSkipVerify: true}}}
	must(t, c.Create(ctx, host))
	now := metav1.NewTime(time.Now().Truncate(time.Second))
	host.Status.Fencing = &platformv1.HostFencingStatus{Phase: platformv1.FencePhaseFenced, ConfirmedAt: &now, ConfirmedBy: "bmc", BootID: "b", Blocklist: []string{"10.0.0.1:0/0"}, Tainted: true, Failures: 1}
	host.Status.Inventory.Firmware.SystemUUID = "u"
	must(t, c.Status().Update(ctx, host))
	var got platformv1.Host
	must(t, c.Get(ctx, client.ObjectKey{Name: "h1"}, &got))
	if got.Spec.BMC.SystemID != "System.Embedded.1" || !got.Spec.BMC.InsecureSkipVerify || got.Status.Fencing == nil || got.Status.Fencing.Blocklist[0] != "10.0.0.1:0/0" || got.Status.Inventory.Firmware.SystemUUID != "u" {
		t.Fatalf("host %+v", got)
	}
	got.Status.Fencing.Phase = "Bogus"
	if err := c.Status().Update(ctx, &got); err == nil {
		t.Fatal("an unknown phase must be refused")
	}
	bad := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "h2"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}, BMC: &platformv1.BMCSpec{Address: "", SecretRef: "x"}}}
	if err := c.Create(ctx, bad); err == nil {
		t.Fatal("an empty BMC address must be refused")
	}
}

// On the 3-node lab a fixed BMC password in the Secret did not clear the
// 401 until the Host changed. The fencing controller watches the metadata
// of the BMC Secrets in bedrock-system and checks the BMC again at once.
func TestFencingChecksTheBMCAgainWhenItsSecretChanges(t *testing.T) {
	c, cfg := StartTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	server := bmctest.New(true, &bmctest.System{ID: "1", UUID: "00000000-0000-0000-0000-000000000001", AllowedResets: []string{"On", "ForceOff"}})
	t.Cleanup(server.Close)
	for _, ns := range []string{release.SystemNamespace, nodeLeaseNamespace} {
		must(t, client.IgnoreAlreadyExists(c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})))
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "bmc-n1"}, Data: map[string][]byte{"username": []byte(server.Username), "password": []byte("wrong")}}
	must(t, c.Create(ctx, secret))
	host := &platformv1.Host{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}, BMC: &platformv1.BMCSpec{Address: server.URL, SecretRef: "bmc-n1", SystemID: "1", InsecureSkipVerify: true}}}
	must(t, c.Create(ctx, host))
	host.Status.Inventory.Firmware.SystemUUID = "00000000-0000-0000-0000-000000000001"
	must(t, c.Status().Update(ctx, host))

	opts := testManagerOptions(t)
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	opts.Cache = managerOptions(scheme).Cache
	mgr, err := ctrl.NewManager(cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&FencingReconciler{Client: mgr.GetClient(), APIReader: mgr.GetAPIReader()}).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	go func() { _ = mgr.Start(ctx) }()

	verified := func() *metav1.Condition {
		var got platformv1.Host
		must(t, c.Get(ctx, client.ObjectKey{Name: "n1"}, &got))
		return meta.FindStatusCondition(got.Status.Conditions, platformv1.ConditionBMCVerified)
	}
	waitLong(t, "the 401 of the wrong password", func() bool {
		condition := verified()
		return condition != nil && condition.Status == metav1.ConditionFalse && condition.Reason == "Unreachable"
	})
	// The password with the newline of `echo secret > file`; the operator
	// drops it.
	must(t, c.Get(ctx, client.ObjectKeyFromObject(secret), secret))
	secret.Data["password"] = []byte(server.Password + "\n")
	must(t, c.Update(ctx, secret))
	deadline := time.Now().Add(20 * time.Second)
	for {
		if condition := verified(); condition != nil && condition.Status == metav1.ConditionTrue {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Secret change did not check the BMC again (the retry is %s): %+v", bmcRetryInterval, verified())
		}
		time.Sleep(250 * time.Millisecond)
	}
}
