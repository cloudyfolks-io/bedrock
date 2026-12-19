package agent

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// AnnotationShutdownCordon on a Node records that the agent cordoned it when
// the host began to shut down; the agent of the next boot uncordons it.
const AnnotationShutdownCordon = "bedrock.cloudyfolks.io/shutdown-cordoned-at"

// LabelShuttingDown on a Node holds the boot ID (status.nodeInfo.bootID) of
// the boot that is shutting down. The ValidatingAdmissionPolicy
// bedrock-node-shutdown (manifests/90-bedrock/node-shutdown-policy.yaml)
// refuses to bind a pod to the Node while the label matches the boot ID the
// kubelet reports: the kubelet would refuse the pod (NodeShutdown), and its
// controller would make the next one at once. A boot that follows reports a
// new boot ID, so a label that stayed behind refuses nothing. The node's own
// credentials may set a label, not a taint (NodeRestriction).
const LabelShuttingDown = "bedrock.cloudyfolks.io/shutting-down"

// ShutdownUncordonRetry is how often the agent tries to uncordon the node
// after a boot while the API is out of reach.
const ShutdownUncordonRetry = 10 * time.Second

// LogindShutdownSignals returns a channel that gets true each time logind
// announces a shutdown or reboot (PrepareForShutdown true), and false when
// logind takes such an announcement back (PrepareForShutdown false). It reads
// the signal from gdbus, which every host with systemd-logind has.
func LogindShutdownSignals(ctx context.Context) (<-chan bool, error) {
	cmd := exec.CommandContext(ctx, "gdbus", "monitor", "--system", "--dest", "org.freedesktop.login1", "--object-path", "/org/freedesktop/login1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	signals := make(chan bool, 1)
	go func() {
		defer close(signals)
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			if active, ok := prepareForShutdown(scanner.Text()); ok {
				select {
				case signals <- active:
				case <-ctx.Done():
				}
			}
		}
		_ = cmd.Wait()
	}()
	return signals, nil
}

// prepareForShutdown reads a PrepareForShutdown signal of gdbus monitor: ok
// is false for any other line.
func prepareForShutdown(line string) (active, ok bool) {
	switch {
	case strings.Contains(line, ".PrepareForShutdown (true,)"):
		return true, true
	case strings.Contains(line, ".PrepareForShutdown (false,)"):
		return false, true
	}
	return false, false
}

// watchShutdown marks the node when the host begins to shut down: a cordon,
// and LabelShuttingDown, with which the API server binds no pod to the node.
// The kubelet's graceful node shutdown refuses every new pod from then on; a
// DaemonSet (its pods tolerate the cordon) or a Deployment whose pods
// tolerate every taint (ovn-central, fabric-controller) would otherwise get
// its next pod on this host at once, and again, until the host is down
// (S1-C: 1,700 Failed pods after two reboots; lab.34: 346 in one reboot with
// the cordon). logind holds the shutdown for the kubelet's delay lock, so the
// API and the network are still up. When logind takes the shutdown back,
// the marks go too, as the kubelet admits pods again.
func watchShutdown(ctx context.Context, c client.Client, deps Deps) {
	if deps.ShutdownSignals == nil {
		return
	}
	for ctx.Err() == nil {
		signals, err := deps.ShutdownSignals(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent: shutdown signals: %v\n", err)
		} else {
			for active := range signals {
				if !active {
					if _, err := UncordonAfterShutdown(ctx, c, deps.Node); err != nil {
						fmt.Fprintf(os.Stderr, "agent: shutdown taken back: %v\n", err)
					}
					continue
				}
				if err := CordonForShutdown(ctx, c, deps.Node, deps.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "agent: cordon for the shutdown: %v\n", err)
				} else {
					logLine("host shuts down: node cordoned, no pod is bound to it")
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(ShutdownUncordonRetry):
		}
	}
}

// CordonForShutdown sets LabelShuttingDown to the boot ID that the kubelet
// reports, and marks the node unschedulable unless it already is (a
// maintenance or an operator cordoned it; that cordon stays theirs, the
// label is set all the same).
func CordonForShutdown(ctx context.Context, c client.Client, name string, now time.Time) error {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return err
	}
	bootID := node.Status.NodeInfo.BootID
	labelled := bootID == "" || node.Labels[LabelShuttingDown] == bootID
	if node.Spec.Unschedulable && labelled {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if !labelled {
		if node.Labels == nil {
			node.Labels = map[string]string{}
		}
		node.Labels[LabelShuttingDown] = bootID
	}
	if !node.Spec.Unschedulable {
		node.Spec.Unschedulable = true
		if node.Annotations == nil {
			node.Annotations = map[string]string{}
		}
		node.Annotations[AnnotationShutdownCordon] = now.UTC().Format(time.RFC3339)
	}
	return c.Patch(ctx, &node, patch)
}

// UncordonAfterShutdown takes back the marks of CordonForShutdown: its
// cordon and LabelShuttingDown. It reports whether it is done (nothing to
// take back counts as done).
func UncordonAfterShutdown(ctx context.Context, c client.Client, name string) (bool, error) {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	_, cordoned := node.Annotations[AnnotationShutdownCordon]
	_, labelled := node.Labels[LabelShuttingDown]
	if !cordoned && !labelled {
		return true, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	if cordoned {
		node.Spec.Unschedulable = false
		delete(node.Annotations, AnnotationShutdownCordon)
	}
	delete(node.Labels, LabelShuttingDown)
	if err := c.Patch(ctx, &node, patch); err != nil {
		return false, err
	}
	logLine("shutdown marks taken off the node")
	return true, nil
}

func uncordonAfterBoot(ctx context.Context, c client.Client, node string) {
	for {
		done, err := UncordonAfterShutdown(ctx, c, node)
		if done {
			return
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent: shutdown uncordon: %v\n", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(ShutdownUncordonRetry):
		}
	}
}
