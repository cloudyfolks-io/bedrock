package container

import (
	"cmp"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const (
	quotaGate      = "ApplicationAwareQuotaGate"
	quotaGateGrace = 30 * time.Second

	waitingImagePullBackOff     = "ImagePullBackOff"
	waitingErrImagePull         = "ErrImagePull"
	waitingInvalidImageName     = "InvalidImageName"
	waitingConfigError          = "CreateContainerConfigError"
	waitingCreateContainerError = "CreateContainerError"
)

type DeploymentStatus struct {
	Exists           bool
	Desired          int32
	Replicas         int32
	Updated          int32
	Ready            int32
	Settled          bool
	ProgressingFalse bool
	ProgressMessage  string
	QuotaMessage     string
}

type PodView struct {
	Name           string
	Phase          string
	Node           string
	StartedAt      *metav1.Time
	Ready          bool
	Terminating    bool
	Address        string
	WaitingReason  string
	WaitingMessage string
	QuotaGated     bool
}

type Status struct {
	Phase     string
	Reason    string
	Message   string
	Replicas  int32
	Ready     int32
	Addresses []string
	Pods      []computev1.ContainerPodStatus
}

func Decide(deployment DeploymentStatus, pods []PodView) Status {
	status := Status{
		Replicas:  deployment.Replicas,
		Ready:     deployment.Ready,
		Addresses: addressesOf(pods),
		Pods:      podStatusesOf(pods),
	}
	if deployment.Desired == 0 {
		status.Phase, status.Reason, status.Message = computev1.ContainerPhaseStopped, ReasonStopped, "the container is stopped"
		return status
	}
	if deployment.QuotaMessage != "" {
		status.Phase, status.Reason, status.Message = computev1.ContainerPhasePending, ReasonQuotaExceeded, deployment.QuotaMessage
		return status
	}
	if gated, ok := firstQuotaGated(pods); ok {
		status.Phase, status.Reason, status.Message = computev1.ContainerPhasePending, ReasonQuotaExceeded, fmt.Sprintf("the quota of the project holds the pod %s: read the events of the pod", gated.Name)
		return status
	}
	fatal, hasFatal := firstFatal(pods)
	switch {
	case deployment.ProgressingFalse:
		status.Phase, status.Reason, status.Message = computev1.ContainerPhaseFailed, ReasonFailed, deployment.ProgressMessage
		if hasFatal {
			status.Reason, status.Message = fatalReason(fatal), fatal.WaitingMessage
		}
	case hasFatal:
		status.Phase, status.Reason, status.Message = computev1.ContainerPhasePending, fatalReason(fatal), fatal.WaitingMessage
	case deployment.Exists && deployment.Settled && deployment.Ready == deployment.Desired && deployment.Updated == deployment.Desired && deployment.Replicas == deployment.Desired:
		status.Phase, status.Reason, status.Message = computev1.ContainerPhaseRunning, ReasonRunning, fmt.Sprintf("%d of %d replicas are ready", deployment.Ready, deployment.Desired)
	default:
		status.Phase, status.Reason, status.Message = computev1.ContainerPhasePending, ReasonDeploying, fmt.Sprintf("%d of %d replicas are ready", deployment.Ready, deployment.Desired)
	}
	return status
}

const maxListedPods = 50

func podStatusesOf(pods []PodView) []computev1.ContainerPodStatus {
	ordered := slices.SortedFunc(slices.Values(pods), func(a, b PodView) int { return cmp.Compare(a.Name, b.Name) })
	if len(ordered) > maxListedPods {
		ordered = ordered[:maxListedPods]
	}
	var out []computev1.ContainerPodStatus
	for _, pod := range ordered {
		out = append(out, computev1.ContainerPodStatus{Name: pod.Name, Phase: pod.Phase, Ready: pod.Ready, Node: pod.Node, StartedAt: pod.StartedAt})
	}
	return out
}

func fatalReason(pod PodView) string {
	if pod.WaitingReason == waitingConfigError {
		return ReasonContainerConfigError
	}
	return ReasonImagePullFailed
}

func isFatalWaiting(reason string) bool {
	switch reason {
	case waitingImagePullBackOff, waitingErrImagePull, waitingInvalidImageName, waitingConfigError:
		return true
	}
	return false
}

func firstQuotaGated(pods []PodView) (PodView, bool) {
	ordered := slices.SortedFunc(slices.Values(pods), func(a, b PodView) int { return cmp.Compare(a.Name, b.Name) })
	for _, pod := range ordered {
		if !pod.Terminating && pod.QuotaGated {
			return pod, true
		}
	}
	return PodView{}, false
}

func firstFatal(pods []PodView) (PodView, bool) {
	ordered := slices.SortedFunc(slices.Values(pods), func(a, b PodView) int { return cmp.Compare(a.Name, b.Name) })
	for _, pod := range ordered {
		if !pod.Terminating && isFatalWaiting(pod.WaitingReason) {
			return pod, true
		}
	}
	return PodView{}, false
}

func addressesOf(pods []PodView) []string {
	var out []string
	for _, pod := range pods {
		if pod.Ready && !pod.Terminating && pod.Address != "" {
			out = append(out, pod.Address)
		}
	}
	sort.Strings(out)
	return out
}

func DeploymentStatusOf(c computev1.Container, deployment *appsv1.Deployment) DeploymentStatus {
	status := DeploymentStatus{Desired: desiredOf(c, deployment)}
	if deployment == nil {
		return status
	}
	status.Exists = true
	status.Replicas = deployment.Status.Replicas
	status.Updated = deployment.Status.UpdatedReplicas
	status.Ready = deployment.Status.ReadyReplicas
	status.Settled = deployment.Status.ObservedGeneration >= deployment.Generation
	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentProgressing && condition.Status == corev1.ConditionFalse {
			status.ProgressingFalse, status.ProgressMessage = true, condition.Message
		}
		if condition.Type == appsv1.DeploymentReplicaFailure && condition.Status == corev1.ConditionTrue && strings.Contains(condition.Message, "exceeded quota") {
			status.QuotaMessage = condition.Message
		}
	}
	return status
}

func desiredOf(c computev1.Container, deployment *appsv1.Deployment) int32 {
	if c.Spec.Autoscale == nil {
		if c.Spec.Replicas == nil {
			return 1
		}
		return *c.Spec.Replicas
	}
	if deployment != nil && deployment.Spec.Replicas != nil {
		return max(*deployment.Spec.Replicas, c.Spec.Autoscale.Min)
	}
	return c.Spec.Autoscale.Min
}

// QuotaHolds tells whether the project quota keeps a pod from being scheduled.
// Every pod of a project starts with the gate, so a new one does not count.
func QuotaHolds(pod corev1.Pod, now time.Time) bool {
	held := slices.ContainsFunc(pod.Spec.SchedulingGates, func(gate corev1.PodSchedulingGate) bool { return gate.Name == quotaGate })
	return held && now.Sub(pod.CreationTimestamp.Time) > quotaGateGrace
}

func PodViewOf(pod corev1.Pod, subnet string, now time.Time) PodView {
	view := PodView{Name: pod.Name, Phase: string(pod.Status.Phase), Node: pod.Spec.NodeName, StartedAt: pod.Status.StartTime, Terminating: pod.DeletionTimestamp != nil, Address: podAddress(pod, subnet), QuotaGated: QuotaHolds(pod, now)}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue {
			view.Ready = true
		}
	}
	for _, state := range pod.Status.ContainerStatuses {
		if state.State.Waiting != nil && view.WaitingReason == "" {
			view.WaitingReason, view.WaitingMessage = state.State.Waiting.Reason, state.State.Waiting.Message
		}
	}
	return view
}

func podAddress(pod corev1.Pod, subnet string) string {
	if pod.Labels[network.NetworkClassLabel] != "" {
		return network.PodVPCAddress(pod)
	}
	for key := range pod.Annotations {
		if strings.HasPrefix(key, "vpc.kube-system.fabric.cloudyfolks.io/") {
			return network.PodVPCAddress(pod)
		}
	}
	prefix := network.SubnetProvider(pod.Namespace, subnet) + ".cloudyfolks.io/"
	if address := strings.TrimSpace(pod.Annotations[prefix+"ip_address"]); address != "" && pod.Annotations[prefix+"allocated"] == "true" {
		return strings.TrimSpace(strings.Split(address, ",")[0])
	}
	return pod.Status.PodIP
}

func readyCondition(status Status, gate *Gate) metav1.Condition {
	if gate != nil {
		return metav1.Condition{Type: commonv1.ConditionReady, Status: metav1.ConditionFalse, Reason: gate.Reason, Message: gate.Message}
	}
	ready := metav1.ConditionFalse
	if status.Phase == computev1.ContainerPhaseRunning || status.Phase == computev1.ContainerPhaseStopped {
		ready = metav1.ConditionTrue
	}
	return metav1.Condition{Type: commonv1.ConditionReady, Status: ready, Reason: status.Reason, Message: status.Message}
}

func StatusOf(c computev1.Container, gate *Gate, decided Status, deploymentName string, now time.Time) computev1.ContainerStatus {
	phase := decided.Phase
	if gate != nil {
		phase = computev1.ContainerPhasePending
	}
	condition := readyCondition(decided, gate)
	condition.ObservedGeneration = c.Generation
	condition.LastTransitionTime = metav1.NewTime(now)
	for _, previous := range c.Status.Conditions {
		if previous.Type == condition.Type && previous.Status == condition.Status {
			condition.LastTransitionTime = previous.LastTransitionTime
		}
	}
	return computev1.ContainerStatus{
		CommonStatus:  commonv1.CommonStatus{ObservedGeneration: c.Generation, Conditions: []metav1.Condition{condition}},
		Phase:         phase,
		Replicas:      decided.Replicas,
		ReadyReplicas: decided.Ready,
		Addresses:     decided.Addresses,
		Deployment:    deploymentName,
		Pods:          decided.Pods,
	}
}
