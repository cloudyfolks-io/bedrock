package clusters

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func worker(name, phase string) WorkerView {
	return WorkerView{Name: name, Exists: phase != "", Phase: phase}
}

func TestDecideClusterTable(t *testing.T) {
	cases := []struct {
		name      string
		cp        ControlPlaneView
		workers   []WorkerView
		suspended bool
		phase     string
		reason    string
	}{
		{"control plane pending", ControlPlaneView{}, nil, false, computev1.KubernetesClusterPhaseProvisioning, ReasonControlPlaneNotReady},
		{"control plane pending with workers", ControlPlaneView{}, []WorkerView{worker("a", "Running")}, false, computev1.KubernetesClusterPhaseProvisioning, ReasonControlPlaneNotReady},
		{"no workers", ControlPlaneView{Ready: true}, nil, false, computev1.KubernetesClusterPhaseReady, ReasonReady},
		{"worker without a VM", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "")}, false, computev1.KubernetesClusterPhaseProvisioning, ReasonWorkersNotReady},
		{"worker starting", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Starting")}, false, computev1.KubernetesClusterPhaseProvisioning, ReasonWorkersNotReady},
		{"one of two running", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Running"), worker("b", "Starting")}, false, computev1.KubernetesClusterPhaseProvisioning, ReasonWorkersNotReady},
		{"all running", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Running"), worker("b", "Running")}, false, computev1.KubernetesClusterPhaseReady, ReasonReady},
		{"migrating counts as running", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Migrating")}, false, computev1.KubernetesClusterPhaseReady, ReasonReady},
		{"worker failed", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Running"), worker("b", "Failed")}, false, computev1.KubernetesClusterPhaseFailed, ReasonWorkerFailed},
		{"worker stopped by someone", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Stopped")}, false, computev1.KubernetesClusterPhaseProvisioning, ReasonWorkersNotReady},
		{"suspending", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Stopped"), worker("b", "Stopping")}, true, computev1.KubernetesClusterPhaseProvisioning, ReasonSuspending},
		{"suspended", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Stopped"), worker("b", "Stopped")}, true, computev1.KubernetesClusterPhaseSuspended, ReasonSuspended},
		{"suspended without workers", ControlPlaneView{Ready: true}, nil, true, computev1.KubernetesClusterPhaseSuspended, ReasonSuspended},
		{"suspended with a missing VM", ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Stopped"), worker("b", "")}, true, computev1.KubernetesClusterPhaseProvisioning, ReasonSuspending},
		{"suspended but the control plane is down", ControlPlaneView{}, []WorkerView{worker("a", "Stopped")}, true, computev1.KubernetesClusterPhaseProvisioning, ReasonControlPlaneNotReady},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DecideCluster(tc.cp, tc.workers, tc.suspended)
			if got.Phase != tc.phase || got.Reason != tc.reason || got.Message == "" {
				t.Fatalf("got %+v, want %s %s", got, tc.phase, tc.reason)
			}
		})
	}
}

func TestStatusOfReadyCluster(t *testing.T) {
	cluster := testCluster()
	cluster.Generation = 4
	observed := Observed{
		ControlPlane: ControlPlaneView{Ready: true},
		Workers:      []WorkerView{worker("a", "Running")},
		VMNames:      map[string]string{"a": "prod-a"},
	}
	observed.KubeconfigSecret = "prod-kubeconfig"
	status := StatusOf(cluster, nil, observed, "10.100.0.10", epoch)
	if status.Phase != computev1.KubernetesClusterPhaseReady || status.ObservedGeneration != 4 {
		t.Fatalf("status %+v", status)
	}
	if status.ControlPlane.Address != "10.100.0.10" || !status.ControlPlane.Ready || status.Endpoint != "https://10.100.0.10:6443" || status.KubeconfigSecret != "prod-kubeconfig" {
		t.Errorf("status %+v", status)
	}
	if len(status.Workers) != 1 || status.Workers[0] != (computev1.KubernetesWorkerStatus{Name: "a", Phase: "Running", VM: "prod-a"}) {
		t.Errorf("workers %+v", status.Workers)
	}
	condition := status.Conditions[0]
	if condition.Type != "Ready" || condition.Status != metav1.ConditionTrue || condition.Reason != ReasonReady || condition.ObservedGeneration != 4 {
		t.Errorf("condition %+v", condition)
	}
}

func TestStatusOfAGatedClusterIsPendingAndKeepsTheAddress(t *testing.T) {
	cluster := testCluster()
	status := StatusOf(cluster, &Gate{Reason: ReasonSubnetNotReady, Message: "m"}, Observed{}, "10.100.0.10", epoch)
	if status.Phase != computev1.KubernetesClusterPhasePending || status.ControlPlane.Address != "10.100.0.10" || status.Endpoint == "" {
		t.Fatalf("status %+v", status)
	}
	condition := status.Conditions[0]
	if condition.Status != metav1.ConditionFalse || condition.Reason != ReasonSubnetNotReady || condition.Message != "m" {
		t.Errorf("condition %+v", condition)
	}
}

func TestStatusOfHasNoEndpointWithoutAnAddress(t *testing.T) {
	status := StatusOf(testCluster(), &Gate{Reason: ReasonAddonDisabled, Message: "m"}, Observed{}, "", epoch)
	if status.Endpoint != "" || status.ControlPlane.Address != "" {
		t.Fatalf("status %+v", status)
	}
}

func TestStatusOfHidesTheKubeconfigUntilTheControlPlaneIsReady(t *testing.T) {
	observed := Observed{ControlPlane: ControlPlaneView{}, KubeconfigSecret: "prod-kubeconfig", Workers: []WorkerView{worker("a", "")}}
	status := StatusOf(testCluster(), nil, observed, "10.100.0.10", epoch)
	if status.KubeconfigSecret != "" || status.Workers[0].Phase != "Pending" || status.Workers[0].VM != "" {
		t.Fatalf("status %+v", status)
	}
}

func TestStatusOfKeepsTheTransitionTimeWhileTheStatusHolds(t *testing.T) {
	cluster := testCluster()
	cluster.Status.Conditions = []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, LastTransitionTime: metav1.NewTime(epoch)}}
	observed := Observed{ControlPlane: ControlPlaneView{Ready: true}}
	later := epoch.Add(time.Hour)
	if got := StatusOf(cluster, nil, observed, "10.100.0.10", later).Conditions[0].LastTransitionTime; !got.Time.Equal(epoch) {
		t.Errorf("same status moved the time to %v", got)
	}
	if got := StatusOf(cluster, &Gate{Reason: ReasonApplyFailed}, observed, "10.100.0.10", later).Conditions[0].LastTransitionTime; !got.Time.Equal(later) {
		t.Errorf("a new status keeps the old time %v", got)
	}
}

func TestReasonsAreUnique(t *testing.T) {
	seen := map[string]bool{}
	for _, reason := range Reasons() {
		if seen[reason] {
			t.Errorf("the reason %s is listed twice", reason)
		}
		seen[reason] = true
	}
}

func TestTheReadyMessageNamesWhyAWorkerDoesNotRun(t *testing.T) {
	conflict := WorkerView{Name: "a", Exists: true, Phase: "Starting", Reason: "NameConflict", Message: `the name of the Secret "q2-a-cloudinit" is used by an object that this resource does not own`}
	got := DecideCluster(ControlPlaneView{Ready: true}, []WorkerView{conflict, worker("b", "Running"), worker("c", "")}, false)
	want := `1 of 3 workers are running: worker a: VM Starting: NameConflict: the name of the Secret "q2-a-cloudinit" is used by an object that this resource does not own; worker c: no VM yet`
	if got.Reason != ReasonWorkersNotReady || got.Message != want {
		t.Fatalf("got %q, want %q", got.Message, want)
	}
	foreign := WorkerView{Name: "a", Reason: ReasonNameConflict, Message: "the name of the VirtualMachine \"prod-a\" is used by an object that this resource does not own"}
	if got := DecideCluster(ControlPlaneView{Ready: true}, []WorkerView{foreign}, false); got.Message != `0 of 1 workers are running: worker a: no VM: the name of the VirtualMachine "prod-a" is used by an object that this resource does not own` {
		t.Fatalf("got %q", got.Message)
	}
	failed := WorkerView{Name: "b", Exists: true, Phase: "Failed", Reason: "Failed", Message: "the launcher pod failed"}
	if got := DecideCluster(ControlPlaneView{Ready: true}, []WorkerView{worker("a", "Running"), failed}, false); got.Message != "1 of 2 workers failed: worker b: VM Failed: the launcher pod failed" {
		t.Fatalf("got %q", got.Message)
	}
}

func TestTheReadyMessageStaysShortWithManyWorkers(t *testing.T) {
	long := WorkerView{Name: "a", Exists: true, Phase: "Starting", Reason: "R", Message: strings.Repeat("x", 1000)}
	workers := []WorkerView{long, worker("b", ""), worker("c", ""), worker("d", ""), worker("e", "")}
	got := DecideCluster(ControlPlaneView{Ready: true}, workers, false)
	if !strings.HasSuffix(got.Message, "; 2 more") || len(got.Message) > 400 || strings.Contains(got.Message, "worker d") {
		t.Fatalf("message %q", got.Message)
	}
}

func TestTheClusterConditionCarriesTheReasonOfTheWorkerVM(t *testing.T) {
	h := newHarness(t)
	oneWorker(t, h)
	vm, _ := h.vm("prod-a")
	vm.Status.Phase = "Starting"
	vm.Status.Conditions = []metav1.Condition{{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: "NameConflict", Message: `the name of the Secret "prod-a-cloudinit" is used by an object that this resource does not own`, LastTransitionTime: metav1.Now()}}
	if err := h.client.Status().Update(context.Background(), &vm); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	condition := h.cluster("prod").Status.Conditions[0]
	want := `0 of 1 workers are running: worker a: VM Starting: NameConflict: the name of the Secret "prod-a-cloudinit" is used by an object that this resource does not own`
	if condition.Reason != ReasonWorkersNotReady || condition.Message != want {
		t.Fatalf("condition %s %q", condition.Reason, condition.Message)
	}
}
