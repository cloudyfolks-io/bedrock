package compute

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func TestPhase(t *testing.T) {
	cases := []struct {
		status  string
		running bool
		want    string
	}{
		{"Running", true, "Running"}, {"Running", false, "Running"}, {"Paused", true, "Running"},
		{"Migrating", true, "Migrating"}, {"Stopped", true, "Starting"}, {"Stopped", false, "Stopped"},
		{"Starting", true, "Starting"}, {"Provisioning", true, "Starting"}, {"WaitingForVolumeBinding", true, "Starting"},
		{"", true, "Starting"}, {"", false, "Stopped"}, {"Stopping", false, "Stopping"}, {"Terminating", false, "Stopping"},
		{"ErrorUnschedulable", true, "Starting"}, {"CrashLoopBackOff", true, "Failed"}, {"ErrImagePull", true, "Failed"},
		{"ImagePullBackOff", true, "Failed"}, {"ErrorPvcNotFound", true, "Failed"}, {"DataVolumeError", true, "Failed"},
		{"Unknown", true, "Failed"}, {"SomethingNew", true, "Failed"},
	}
	for _, tc := range cases {
		if got := Phase(tc.status, tc.running); got != tc.want {
			t.Errorf("%q running=%v gave %q want %q", tc.status, tc.running, got, tc.want)
		}
	}
}

func TestConsolePaths(t *testing.T) {
	want := computev1.VMConsole{
		VNCPath:    "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/virtualmachines/web-1/console/vnc",
		SerialPath: "/apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/virtualmachines/web-1/console/serial",
	}
	if got := ConsolePaths("acme-web", "web-1"); got != want {
		t.Fatalf("%+v", got)
	}
	for _, phase := range []string{"Running", "Migrating"} {
		if got := ConsoleFor(phase, "acme-web", "web-1"); got == nil || *got != want {
			t.Errorf("%s: %+v", phase, got)
		}
	}
	for _, phase := range []string{"Stopped", "Starting", "Stopping", "Failed"} {
		if ConsoleFor(phase, "acme-web", "web-1") != nil {
			t.Errorf("%s must have no console", phase)
		}
	}
}

func launcherPod(node string, annotations map[string]string) corev1.Pod {
	return corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "launcher-" + node, Annotations: annotations}, Spec: corev1.PodSpec{NodeName: node}}
}

func addressAnnotations(subnet, ip, mac string) map[string]string {
	prefix := network.SubnetProvider("acme-web", subnet) + ".cloudyfolks.io/"
	out := map[string]string{prefix + "ip_address": ip, prefix + "allocated": "true"}
	if mac != "" {
		out[prefix+"mac_address"] = mac
	}
	return out
}

func TestAddressesOf(t *testing.T) {
	pod := launcherPod("node-1", addressAnnotations("default", "10.100.0.7", "52:54:00:aa:bb:cc"))
	got := AddressesOf([]corev1.Pod{pod}, "node-1", "acme-web", []string{"default", "db"})
	if len(got) != 1 || got[0] != (computev1.VMAddress{Subnet: "default", IP: "10.100.0.7", MAC: "52:54:00:aa:bb:cc"}) {
		t.Fatalf("%+v", got)
	}
	dual := launcherPod("node-1", addressAnnotations("default", "10.100.0.7,fd00::7", "52:54:00:aa:bb:cc"))
	got = AddressesOf([]corev1.Pod{dual}, "node-1", "acme-web", []string{"default"})
	if len(got) != 2 || got[1].IP != "fd00::7" || got[1].MAC != "52:54:00:aa:bb:cc" || got[1].Subnet != "default" {
		t.Fatalf("%+v", got)
	}
	source := launcherPod("node-1", addressAnnotations("default", "10.100.0.7", ""))
	target := launcherPod("node-2", addressAnnotations("default", "10.100.0.9", ""))
	got = AddressesOf([]corev1.Pod{source, target}, "node-2", "acme-web", []string{"default"})
	if len(got) != 1 || got[0].IP != "10.100.0.9" {
		t.Fatalf("%+v", got)
	}
	now := metav1.NewTime(time.Now())
	dying := launcherPod("node-2", addressAnnotations("default", "10.100.0.9", ""))
	dying.DeletionTimestamp = &now
	got = AddressesOf([]corev1.Pod{dying, source}, "node-2", "acme-web", []string{"default"})
	if len(got) != 1 || got[0].IP != "10.100.0.7" {
		t.Fatalf("%+v", got)
	}
	if AddressesOf(nil, "node-1", "acme-web", []string{"default"}) != nil {
		t.Fatal("no pod, no address")
	}
}

func TestAddressesOfSkipsAnNICThatIsNotAllocated(t *testing.T) {
	requested := launcherPod("node-1", map[string]string{network.SubnetProvider("acme-web", "default") + ".cloudyfolks.io/ip_address": "10.100.0.7"})
	if got := AddressesOf([]corev1.Pod{requested}, "node-1", "acme-web", []string{"default"}); got != nil {
		t.Fatalf("a request that Fabric has not allocated is no address: %+v", got)
	}
	mixed := addressAnnotations("db", "10.101.0.4", "")
	mixed[network.SubnetProvider("acme-web", "default")+".cloudyfolks.io/ip_address"] = "10.100.0.7"
	got := AddressesOf([]corev1.Pod{launcherPod("node-1", mixed)}, "node-1", "acme-web", []string{"default", "db"})
	if len(got) != 1 || got[0].Subnet != "db" {
		t.Fatalf("only the allocated NIC is listed: %+v", got)
	}
}

func TestGuestAgentFrom(t *testing.T) {
	got, err := GuestAgentFrom([]byte(`{"guestAgentVersion":"5.0.0","hostname":"web-1","os":{"prettyName":"Ubuntu 24.04 LTS"}}`))
	if err != nil || got != (computev1.VMGuestAgent{Version: "5.0.0", OS: "Ubuntu 24.04 LTS", Hostname: "web-1"}) {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err := GuestAgentFrom([]byte("{")); err == nil {
		t.Fatal("invalid JSON must fail")
	}
}

func TestUnplaced(t *testing.T) {
	now := time.Now()
	held := func(age time.Duration) corev1.Pod {
		pod := launcherPod("", nil)
		pod.CreationTimestamp = metav1.NewTime(now.Add(-age))
		pod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "ApplicationAwareQuotaGate"}}
		return pod
	}
	full := launcherPod("", nil)
	full.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable, Message: "0/1 nodes are available: 1 Insufficient memory."}}
	dying := *full.DeepCopy()
	dying.DeletionTimestamp = &metav1.Time{Time: now}
	for name, tc := range map[string]struct {
		pods []corev1.Pod
		want string
	}{
		"no pod":               {nil, ""},
		"new and held":         {[]corev1.Pod{held(time.Second)}, ""},
		"held by the quota":    {[]corev1.Pod{held(time.Minute)}, ReasonQuotaExceeded},
		"no host has room":     {[]corev1.Pod{full}, ReasonUnschedulable},
		"placed":               {[]corev1.Pod{launcherPod("node-1", nil)}, ""},
		"only an old pod":      {[]corev1.Pod{dying}, ""},
		"not looked at yet":    {[]corev1.Pod{launcherPod("", nil)}, ""},
		"new next to old pod":  {[]corev1.Pod{dying, held(time.Minute)}, ReasonQuotaExceeded},
		"after a pod that ran": {[]corev1.Pod{launcherPod("node-1", nil), full}, ReasonUnschedulable},
	} {
		got := Unplaced(tc.pods, now)
		if (got == nil) != (tc.want == "") || got != nil && got.Reason != tc.want {
			t.Errorf("%s: %+v, want %q", name, got, tc.want)
		}
	}
	observed := ObservedVM{Unplaced: Unplaced([]corev1.Pod{full}, now)}
	starting := condition(Conditions(1, "Starting", true, nil, observed), commonv1.ConditionReady)
	if starting.Status != metav1.ConditionFalse || starting.Reason != ReasonUnschedulable || !strings.Contains(starting.Message, "Insufficient memory") {
		t.Errorf("%+v", starting)
	}
	if running := condition(Conditions(1, "Running", true, nil, observed), commonv1.ConditionReady); running.Reason != ReasonRunning {
		t.Errorf("a pod for a migration does not change a running VM: %+v", running)
	}
	gated := condition(Conditions(1, "Starting", true, &Gate{Reason: ReasonApplyFailed}, observed), commonv1.ConditionReady)
	if gated.Reason != ReasonApplyFailed {
		t.Errorf("%+v", gated)
	}
}

func condition(conditions []metav1.Condition, name string) *metav1.Condition {
	return meta.FindStatusCondition(conditions, name)
}

func TestConditions(t *testing.T) {
	ready := func(phase string, running bool, gate *Gate, observed ObservedVM) *metav1.Condition {
		return condition(Conditions(7, phase, running, gate, observed), commonv1.ConditionReady)
	}
	for phase, want := range map[string]struct {
		status metav1.ConditionStatus
		reason string
	}{
		"Running": {metav1.ConditionTrue, "Running"}, "Migrating": {metav1.ConditionTrue, "Migrating"},
		"Stopped": {metav1.ConditionTrue, "Stopped"}, "Starting": {metav1.ConditionFalse, "Starting"},
		"Stopping": {metav1.ConditionFalse, "Stopping"}, "Failed": {metav1.ConditionFalse, "Failed"},
	} {
		got := ready(phase, phase != "Stopped", nil, ObservedVM{Message: "boom"})
		if got.Status != want.status || got.Reason != want.reason || got.ObservedGeneration != 7 {
			t.Errorf("%s: %+v", phase, got)
		}
	}
	if got := ready("Failed", true, nil, ObservedVM{Message: "boom"}); got.Message != "the virtual machine failed: boom" {
		t.Errorf("message %q", got.Message)
	}
	if got := condition(Conditions(1, "Running", true, nil, ObservedVM{}), ConditionNetworkReady); got == nil || got.Status != metav1.ConditionTrue {
		t.Errorf("network ready %+v", got)
	}
	secGate := &Gate{Reason: ReasonSecurityGroupNotReady, Message: "no group"}
	got := Conditions(1, "Running", true, secGate, ObservedVM{})
	if r, n := condition(got, commonv1.ConditionReady), condition(got, ConditionNetworkReady); r.Status != metav1.ConditionFalse || r.Reason != ReasonSecurityGroupNotReady || n.Status != metav1.ConditionFalse || n.Reason != ReasonSecurityGroupNotReady {
		t.Errorf("%+v %+v", r, n)
	}
	for _, reason := range []string{ReasonAddressOutsideSubnet, ReasonAddressReserved, ReasonAddressInUse} {
		got = Conditions(1, "Starting", true, &Gate{Reason: reason, Message: "pinned"}, ObservedVM{})
		if r, n := condition(got, commonv1.ConditionReady), condition(got, ConditionNetworkReady); r.Status != metav1.ConditionFalse || r.Reason != reason || n == nil || n.Status != metav1.ConditionFalse || n.Reason != reason {
			t.Errorf("%s: %+v %+v", reason, r, n)
		}
	}
	got = Conditions(1, "Running", true, &Gate{Reason: ReasonImageNotReady}, ObservedVM{})
	if condition(got, ConditionNetworkReady) != nil || condition(got, commonv1.ConditionReady).Reason != ReasonImageNotReady {
		t.Errorf("%+v", got)
	}
	got = Conditions(1, "Running", true, &Gate{Reason: ReasonSSHKeyNotReady}, ObservedVM{})
	if n := condition(got, ConditionNetworkReady); n == nil || n.Status != metav1.ConditionTrue || condition(got, commonv1.ConditionReady).Status != metav1.ConditionFalse {
		t.Errorf("%+v", got)
	}
}

func TestConditionsFromKubeVirt(t *testing.T) {
	absent := Conditions(1, "Running", true, nil, ObservedVM{})
	if condition(absent, ConditionGuestAgent) != nil || condition(absent, ConditionLiveMigratable) != nil || condition(absent, ConditionRestartRequired) != nil {
		t.Fatalf("%+v", absent)
	}
	observed := ObservedVM{
		VMIConditions: map[string]string{"AgentConnected": "True", "LiveMigratable": "False"},
		VMConditions:  map[string]string{"RestartRequired": "True"},
	}
	got := Conditions(3, "Running", true, nil, observed)
	if a := condition(got, ConditionGuestAgent); a.Status != metav1.ConditionTrue || a.ObservedGeneration != 3 {
		t.Errorf("%+v", a)
	}
	if m := condition(got, ConditionLiveMigratable); m.Status != metav1.ConditionFalse {
		t.Errorf("%+v", m)
	}
	if r := condition(got, ConditionRestartRequired); r == nil || r.Status != metav1.ConditionTrue {
		t.Errorf("%+v", r)
	}
	observed.VMConditions["RestartRequired"] = "False"
	if condition(Conditions(3, "Running", true, nil, observed), ConditionRestartRequired) != nil {
		t.Error("RestartRequired appears only when true")
	}
	for index := 1; index < len(got); index++ {
		if got[index-1].Type > got[index].Type {
			t.Errorf("conditions are not sorted: %+v", got)
		}
	}
}
