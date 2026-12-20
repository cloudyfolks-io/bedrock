package operator

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// DefaultShutdownPodInterval is how often the operator deletes the pods that
// a node shutdown left behind.
const DefaultShutdownPodInterval = time.Minute

// shutdownPodBatch caps the deletes of one run, so a backlog does not burst
// the API server.
const shutdownPodBatch = 500

// shutdownPodPage is the page size of the list: the lab.30 operator, with a
// limit of 256 MiB, ran out of memory listing 1,500 Failed pods at once.
const shutdownPodPage = 100

// Reasons the kubelet gives a pod that its graceful node shutdown stopped or
// refused.
const (
	podReasonNodeShutdown = "NodeShutdown"
	podReasonTerminated   = "Terminated"
)

// ShutdownPodCollector deletes the Failed pods that a graceful node shutdown
// leaves. During the shutdown the kubelet refuses every new pod with the
// reason NodeShutdown, but a DaemonSet or a Deployment whose pods tolerate
// every taint (Traefik, ovn-central) gets the next pod scheduled to the same
// host right away: S1-C left 1,700 Failed pods after two reboots. The
// controllers have replaced each of them, and the pod garbage collector of
// Kubernetes keeps 12,500. Pods without a controller are left for their
// owner to see.
type ShutdownPodCollector struct {
	Client   client.Client
	Reader   client.Reader
	Interval time.Duration
}

func (c *ShutdownPodCollector) NeedLeaderElection() bool { return true }

func (c *ShutdownPodCollector) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("shutdown-pods")
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultShutdownPodInterval
	}
	for {
		if n, err := c.Collect(ctx); err != nil {
			log.Error(err, "delete the pods of a node shutdown")
		} else if n > 0 {
			log.Info("deleted the pods of a node shutdown", "pods", n)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// Collect deletes the pods once and returns how many it deleted.
func (c *ShutdownPodCollector) Collect(ctx context.Context) (int, error) {
	reader := c.Reader
	if reader == nil {
		reader = c.Client
	}
	deleted := 0
	opts := []client.ListOption{
		client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("status.phase", string(corev1.PodFailed))},
		client.Limit(shutdownPodPage),
	}
	for {
		var pods corev1.PodList
		if err := reader.List(ctx, &pods, opts...); err != nil {
			return deleted, err
		}
		for i := range pods.Items {
			pod := &pods.Items[i]
			if !leftByNodeShutdown(pod) {
				continue
			}
			if deleted == shutdownPodBatch {
				return deleted, nil
			}
			if err := c.Client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
				return deleted, err
			}
			deleted++
		}
		if pods.Continue == "" {
			return deleted, nil
		}
		opts = append(opts[:2:2], client.Continue(pods.Continue))
	}
}

func leftByNodeShutdown(pod *corev1.Pod) bool {
	if pod.Status.Phase != corev1.PodFailed || metav1.GetControllerOf(pod) == nil {
		return false
	}
	switch pod.Status.Reason {
	case podReasonNodeShutdown:
		return true
	case podReasonTerminated:
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.DisruptionTarget && condition.Status == corev1.ConditionTrue && condition.Reason == "TerminationByKubelet" {
				return true
			}
		}
	}
	return false
}
