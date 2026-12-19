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

// ShutdownUncordonRetry is how often the agent tries to uncordon the node
// after a boot while the API is out of reach.
const ShutdownUncordonRetry = 10 * time.Second

// LogindShutdownSignals returns a channel that gets a value each time logind
// announces a shutdown or reboot (PrepareForShutdown true). It reads the
// signal from gdbus, which every host with systemd-logind has.
func LogindShutdownSignals(ctx context.Context) (<-chan struct{}, error) {
	cmd := exec.CommandContext(ctx, "gdbus", "monitor", "--system", "--dest", "org.freedesktop.login1", "--object-path", "/org/freedesktop/login1")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	signals := make(chan struct{}, 1)
	go func() {
		defer close(signals)
		scanner := bufio.NewScanner(out)
		for scanner.Scan() {
			if isPrepareForShutdown(scanner.Text()) {
				select {
				case signals <- struct{}{}:
				default:
				}
			}
		}
		_ = cmd.Wait()
	}()
	return signals, nil
}

func isPrepareForShutdown(line string) bool {
	return strings.Contains(line, ".PrepareForShutdown (true,)")
}

// watchShutdown cordons the node when the host begins to shut down. The
// kubelet's graceful node shutdown refuses every new pod from then on; a
// DaemonSet or a Deployment whose pods tolerate every taint would otherwise
// get its next pod scheduled to this host at once, and again, until the
// host is down (S1-C: 1,700 Failed pods after two reboots). logind holds
// the shutdown for the kubelet's delay lock, so the API and the network are
// still up.
func watchShutdown(ctx context.Context, c client.Client, deps Deps) {
	if deps.ShutdownSignals == nil {
		return
	}
	for ctx.Err() == nil {
		signals, err := deps.ShutdownSignals(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "agent: shutdown signals: %v\n", err)
		} else {
			for range signals {
				if err := CordonForShutdown(ctx, c, deps.Node, deps.Now()); err != nil {
					fmt.Fprintf(os.Stderr, "agent: cordon for the shutdown: %v\n", err)
				} else {
					logLine("host shuts down: node cordoned")
				}
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(ShutdownUncordonRetry):
		}
	}
}

// CordonForShutdown marks the node unschedulable unless it already is (a
// maintenance or an operator cordoned it; that stays theirs).
func CordonForShutdown(ctx context.Context, c client.Client, name string, now time.Time) error {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return err
	}
	if node.Spec.Unschedulable {
		return nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = true
	if node.Annotations == nil {
		node.Annotations = map[string]string{}
	}
	node.Annotations[AnnotationShutdownCordon] = now.UTC().Format(time.RFC3339)
	return c.Patch(ctx, &node, patch)
}

// UncordonAfterShutdown takes back the cordon of CordonForShutdown. It
// reports whether it is done (nothing to take back counts as done).
func UncordonAfterShutdown(ctx context.Context, c client.Client, name string) (bool, error) {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	if _, ok := node.Annotations[AnnotationShutdownCordon]; !ok {
		return true, nil
	}
	patch := client.MergeFrom(node.DeepCopy())
	node.Spec.Unschedulable = false
	delete(node.Annotations, AnnotationShutdownCordon)
	if err := c.Patch(ctx, &node, patch); err != nil {
		return false, err
	}
	logLine("host is back: shutdown cordon taken off")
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
