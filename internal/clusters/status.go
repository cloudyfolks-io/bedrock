package clusters

import (
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	vmPhaseRunning   = "Running"
	vmPhaseMigrating = "Migrating"
	vmPhaseStopped   = "Stopped"
	vmPhaseFailed    = "Failed"
	workerPending    = "Pending"
)

type ControlPlaneView struct {
	Ready         bool
	Replicas      int32
	ReadyReplicas int32
}

type WorkerView struct {
	Name   string
	Exists bool
	Phase  string
	// Reason and Message are the Ready condition of the VM, or why the
	// worker has no VM of the cluster.
	Reason  string
	Message string
}

// workerDetailLimit is the count of workers whose problem the Ready message
// names; workerMessageLimit cuts the message of one VM.
const (
	workerDetailLimit  = 3
	workerMessageLimit = 240
)

// workerDetails names why the workers that fail the test are not there yet,
// such as "worker a: VM Starting: NameConflict: ...".
func workerDetails(workers []WorkerView, test func(WorkerView) bool) string {
	var parts []string
	more := 0
	for _, worker := range workers {
		if !test(worker) {
			continue
		}
		if len(parts) == workerDetailLimit {
			more++
			continue
		}
		parts = append(parts, workerDetail(worker))
	}
	if more > 0 {
		parts = append(parts, fmt.Sprintf("%d more", more))
	}
	return strings.Join(parts, "; ")
}

func workerDetail(worker WorkerView) string {
	detail := "worker " + worker.Name + ": "
	switch {
	case !worker.Exists && worker.Message != "":
		detail += "no VM: " + worker.Message
	case !worker.Exists:
		detail += "no VM yet"
	default:
		phase := worker.Phase
		if phase == "" {
			phase = "without a phase"
		}
		detail += "VM " + phase
		if worker.Reason != "" && worker.Reason != phase {
			detail += ": " + worker.Reason
		}
		if worker.Message != "" {
			detail += ": " + worker.Message
		}
	}
	if len(detail) > workerMessageLimit {
		detail = strings.ToValidUTF8(detail[:workerMessageLimit-3], "") + "..."
	}
	return detail
}

func withDetails(message, details string) string {
	if details == "" {
		return message
	}
	return message + ": " + details
}

type Status struct {
	Phase   string
	Reason  string
	Message string
}

func isUp(worker WorkerView) bool {
	return worker.Exists && (worker.Phase == vmPhaseRunning || worker.Phase == vmPhaseMigrating)
}

func isStopped(worker WorkerView) bool {
	return worker.Exists && worker.Phase == vmPhaseStopped
}

func count(workers []WorkerView, test func(WorkerView) bool) int {
	total := 0
	for _, worker := range workers {
		if test(worker) {
			total++
		}
	}
	return total
}

func DecideCluster(controlPlane ControlPlaneView, workers []WorkerView, suspended bool) Status {
	if !controlPlane.Ready {
		if controlPlane.Replicas > 1 {
			return Status{computev1.KubernetesClusterPhaseProvisioning, ReasonControlPlaneNotReady, fmt.Sprintf("%d of %d control plane pods are ready, or etcd or the kubeconfig is not ready: the control plane needs %d", controlPlane.ReadyReplicas, controlPlane.Replicas, Quorum(controlPlane.Replicas))}
		}
		return Status{computev1.KubernetesClusterPhaseProvisioning, ReasonControlPlaneNotReady, "the control plane pod is not ready"}
	}
	isFailed := func(w WorkerView) bool { return w.Exists && w.Phase == vmPhaseFailed }
	if failed := count(workers, isFailed); failed > 0 {
		return Status{computev1.KubernetesClusterPhaseFailed, ReasonWorkerFailed, withDetails(fmt.Sprintf("%d of %d workers failed", failed, len(workers)), workerDetails(workers, isFailed))}
	}
	if suspended {
		return decideSuspended(workers)
	}
	if up := count(workers, isUp); up < len(workers) {
		notUp := func(w WorkerView) bool { return !isUp(w) }
		return Status{computev1.KubernetesClusterPhaseProvisioning, ReasonWorkersNotReady, withDetails(fmt.Sprintf("%d of %d workers are running", up, len(workers)), workerDetails(workers, notUp))}
	}
	if controlPlane.ReadyReplicas < controlPlane.Replicas {
		return Status{computev1.KubernetesClusterPhaseReady, ReasonReady, fmt.Sprintf("the control plane (%d of %d pods) and %d workers are ready", controlPlane.ReadyReplicas, controlPlane.Replicas, len(workers))}
	}
	return Status{computev1.KubernetesClusterPhaseReady, ReasonReady, fmt.Sprintf("the control plane and %d workers are ready", len(workers))}
}

func decideSuspended(workers []WorkerView) Status {
	if stopped := count(workers, isStopped); stopped < len(workers) {
		return Status{computev1.KubernetesClusterPhaseProvisioning, ReasonSuspending, fmt.Sprintf("%d of %d workers are stopped", stopped, len(workers))}
	}
	return Status{computev1.KubernetesClusterPhaseSuspended, ReasonSuspended, "every worker is stopped and the control plane runs"}
}

func readyCondition(decided Status, gate *Gate) metav1.Condition {
	if gate != nil {
		return metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: gate.Reason, Message: gate.Message}
	}
	status := metav1.ConditionFalse
	if decided.Phase == computev1.KubernetesClusterPhaseReady || decided.Phase == computev1.KubernetesClusterPhaseSuspended {
		status = metav1.ConditionTrue
	}
	return metav1.Condition{Type: commonv1.ConditionReady, Status: status, Reason: decided.Reason, Message: decided.Message}
}

type Observed struct {
	ControlPlane     ControlPlaneView
	KubeconfigSecret string
	Workers          []WorkerView
	VMNames          map[string]string
	Certificates     CertificatesObserved
	// ProjectSuspended is true in a suspended project: its workers stop as with
	// spec.suspended, and the compute controller stops them.
	ProjectSuspended bool
}

func StatusOf(cluster computev1.KubernetesCluster, gate *Gate, observed Observed, address string, now time.Time) computev1.KubernetesClusterStatus {
	decided := DecideCluster(observed.ControlPlane, observed.Workers, cluster.Spec.Suspended || observed.ProjectSuspended)
	if observed.ProjectSuspended && (decided.Reason == ReasonSuspending || decided.Reason == ReasonSuspended) {
		decided.Reason = commonv1.ReasonProjectSuspended
	}
	phase := decided.Phase
	if gate != nil {
		phase = computev1.KubernetesClusterPhasePending
	}
	condition := readyCondition(decided, gate)
	condition.ObservedGeneration = cluster.Generation
	condition.LastTransitionTime = metav1.NewTime(now)
	for _, previous := range cluster.Status.Conditions {
		if previous.Type == condition.Type && previous.Status == condition.Status {
			condition.LastTransitionTime = previous.LastTransitionTime
		}
	}
	status := computev1.KubernetesClusterStatus{
		CommonStatus: commonv1.CommonStatus{ObservedGeneration: cluster.Generation, Conditions: []metav1.Condition{condition}},
		Phase:        phase,
		ControlPlane: computev1.KubernetesControlPlaneStatus{
			Address: address, PodAddresses: cluster.Status.ControlPlane.PodAddresses,
			Ready: observed.ControlPlane.Ready, ReadyReplicas: observed.ControlPlane.ReadyReplicas,
		},
		Workers: workerStatuses(observed),
	}
	if address != "" {
		status.Endpoint = fmt.Sprintf("https://%s:%d", address, APIPort)
	}
	if observed.ControlPlane.Ready {
		status.KubeconfigSecret = observed.KubeconfigSecret
	}
	certificateStatus(&status, cluster, observed.Certificates, now)
	return status
}

// certificateStatus writes the certificates and the renewal. Without a new
// observation it keeps what the status holds.
func certificateStatus(status *computev1.KubernetesClusterStatus, cluster computev1.KubernetesCluster, observed CertificatesObserved, now time.Time) {
	previous := cluster.Status
	if !observed.Observed {
		status.Certificates, status.CertificateRenewal, status.CertificatesRenewedAt = previous.Certificates, previous.CertificateRenewal, previous.CertificatesRenewedAt
		for _, condition := range previous.Conditions {
			if condition.Type == computev1.ConditionCertificatesRenewing {
				status.Conditions = append(status.Conditions, condition)
			}
		}
		return
	}
	status.Certificates, status.CertificateRenewal, status.CertificatesRenewedAt = observed.Certificates, observed.Renewal, observed.RenewedAt
	if observed.Condition == nil {
		return
	}
	condition := *observed.Condition
	condition.ObservedGeneration = cluster.Generation
	condition.LastTransitionTime = metav1.NewTime(now)
	for _, old := range previous.Conditions {
		if old.Type == condition.Type && old.Status == condition.Status {
			condition.LastTransitionTime = old.LastTransitionTime
		}
	}
	status.Conditions = append(status.Conditions, condition)
}

func workerStatuses(observed Observed) []computev1.KubernetesWorkerStatus {
	statuses := make([]computev1.KubernetesWorkerStatus, 0, len(observed.Workers))
	for _, worker := range observed.Workers {
		status := computev1.KubernetesWorkerStatus{Name: worker.Name, Phase: workerPending}
		if worker.Exists {
			status.VM = observed.VMNames[worker.Name]
			if worker.Phase != "" {
				status.Phase = worker.Phase
			}
		}
		statuses = append(statuses, status)
	}
	return statuses
}
