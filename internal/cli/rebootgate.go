package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

type rebootGateOptions struct {
	kubeconfig string
	node       string
	wait       time.Duration
	interval   time.Duration
}

// rebootGateCommand is the reboot command of kured, before systemctl
// reboot: kured runs it on the host after it took the lock and drained the
// Node. It exits 0 once the operator, in a check made after this command
// started, finds Ceph HEALTH_OK and no other host down, cordoned or fenced.
// It exits 1 when that does not happen within --wait; kured then restarts,
// uncordons the Node and releases the lock, and tries again later. The
// arguments after -- are the reboot command it runs once allowed.
func rebootGateCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("reboot-gate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o rebootGateOptions
	flags.StringVar(&o.kubeconfig, "kubeconfig", filepath.Join("/var/lib/k0s", "kubelet.conf"), "kubelet kubeconfig with the node identity")
	flags.StringVar(&o.node, "node", "", "node name, default is the lowercase hostname")
	flags.DurationVar(&o.wait, "wait", 15*time.Minute, "how long to wait for the gate")
	flags.DurationVar(&o.interval, "interval", 2*time.Second, "poll interval")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	then := flags.Args()
	if o.node == "" {
		name, err := os.Hostname()
		if err != nil {
			return fail(stderr, err)
		}
		o.node = strings.ToLower(name)
	}
	c, err := newClusterClient(o.kubeconfig)
	if err != nil {
		return fail(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if code := RunRebootGate(ctx, c, o, stdout, stderr); code != 0 || len(then) == 0 {
		return code
	}
	command := exec.Command(then[0], then[1:]...)
	command.Stdout, command.Stderr = stdout, stderr
	if err := command.Run(); err != nil {
		return fail(stderr, fmt.Errorf("reboot gate: %s: %w", strings.Join(then, " "), err))
	}
	return 0
}

// RunRebootGate waits for a reboot gate check of the operator that differs
// from the one at the start, so it was made after the start whatever the
// clocks of the host and the operator say, and allows the reboot.
func RunRebootGate(ctx context.Context, c client.Reader, o rebootGateOptions, stdout, stderr io.Writer) int {
	read := func() (*v1alpha1.RebootGateStatus, error) {
		var host v1alpha1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: o.node}, &host); err != nil {
			return nil, err
		}
		return host.Status.RebootGate, nil
	}
	start, err := read()
	if err != nil {
		return fail(stderr, fmt.Errorf("reboot gate: %w", err))
	}
	ctx, cancel := context.WithTimeout(ctx, o.wait)
	defer cancel()
	last := ""
	for {
		gate, err := read()
		switch {
		case err != nil:
			last = err.Error()
		case gate != nil && (start == nil || !gate.CheckedAt.Equal(&start.CheckedAt)):
			if gate.Allowed {
				fmt.Fprintf(stdout, "reboot gate: %s may reboot (checked %s)\n", o.node, gate.CheckedAt.UTC().Format(time.RFC3339))
				return 0
			}
			if gate.Message != last {
				fmt.Fprintf(stderr, "reboot gate: %s waits: %s\n", o.node, gate.Message)
			}
			last = gate.Message
		}
		select {
		case <-ctx.Done():
			fmt.Fprintf(stderr, "reboot gate: no reboot of %s within %s: %s\n", o.node, o.wait, cmp.Or(last, "the operator made no check"))
			return 1
		case <-time.After(o.interval):
		}
	}
}
