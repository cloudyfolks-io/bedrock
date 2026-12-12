package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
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
	check      bool
	sentinel   string
}

const (
	// rebootSentinel is the file whose existence means that the host
	// needs a reboot (kured --reboot-sentinel, pkgmgr.Sentinel).
	rebootSentinel = "/var/run/reboot-required"
	// rebootCheckWait bounds the wait of --check for a check of the
	// operator, which checks every 10 seconds while the host needs a
	// reboot.
	rebootCheckWait = 45 * time.Second
	// Exit codes of --check. kured's sentinel command reports a reboot on
	// 0 only. On 1 it logs nothing; on any other code it logs a warning
	// with the output of the command, so a held reboot says why.
	rebootCheckNeeded = 0
	rebootCheckNone   = 1
	rebootCheckHeld   = 2
)

// rebootGateCommand with --check is the sentinel command of kured, which
// kured runs before it takes its lock and drains the host: it exits 0 only
// when the sentinel exists and the operator, in a check made after this
// command started, finds the reboot safe (status.rebootPrecheck). Without a
// sentinel it exits 1; while the reboot is held, or when it cannot tell, it
// exits 2 and kured reports no reboot.
//
// Without --check it is the reboot command of kured, before systemctl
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
	flags.BoolVar(&o.check, "check", false, "sentinel command of kured: exit 0 only when the sentinel exists and the operator allows the reboot before the lock")
	flags.StringVar(&o.sentinel, "sentinel", rebootSentinel, "reboot sentinel file for --check")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	then := flags.Args()
	if o.check {
		if len(then) > 0 {
			fmt.Fprintln(stderr, "reboot gate: --check runs no command")
			return 2
		}
		waitSet := false
		flags.Visit(func(f *flag.Flag) { waitSet = waitSet || f.Name == "wait" })
		if !waitSet {
			o.wait = rebootCheckWait
		}
		if _, err := os.Stat(o.sentinel); errors.Is(err, fs.ErrNotExist) {
			return rebootCheckNone
		} else if err != nil {
			fmt.Fprintf(stderr, "reboot gate: %v\n", err)
			return rebootCheckHeld
		}
	}
	if o.node == "" {
		name, err := os.Hostname()
		if err != nil {
			return fail(stderr, err)
		}
		o.node = strings.ToLower(name)
	}
	c, err := newClusterClient(o.kubeconfig)
	if err != nil {
		if o.check {
			fmt.Fprintf(stderr, "reboot gate: %v\n", err)
			return rebootCheckHeld
		}
		return fail(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if o.check {
		return RunRebootCheck(ctx, c, o, stdout, stderr)
	}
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

// RunRebootCheck waits for a pre-lock check of the operator that differs
// from the one at the start, so it was made after the start whatever the
// clocks of the host and the operator say. It exits 0 when that check
// allows the reboot and 2 when it holds it, when no check comes within
// --wait (an operator or a CRD older than the check, an agent that does
// not report the sentinel yet), or when the Host cannot be read.
func RunRebootCheck(ctx context.Context, c client.Reader, o rebootGateOptions, stdout, stderr io.Writer) int {
	read := func() (*v1alpha1.Host, error) {
		var host v1alpha1.Host
		err := c.Get(ctx, client.ObjectKey{Name: o.node}, &host)
		return &host, err
	}
	held := func(why string) int {
		fmt.Fprintf(stderr, "reboot gate: %s needs a reboot, held before the lock: %s\n", o.node, why)
		return rebootCheckHeld
	}
	host, err := read()
	if err != nil {
		return held(err.Error())
	}
	start := host.Status.RebootPrecheck
	ctx, cancel := context.WithTimeout(ctx, o.wait)
	defer cancel()
	last := ""
	for {
		switch host, err = read(); {
		case err != nil:
			last = err.Error()
		case !host.Status.RebootRequired:
			last = "the agent does not report the sentinel (status.rebootRequired)"
		default:
			if check := host.Status.RebootPrecheck; check != nil && (start == nil || !check.CheckedAt.Equal(&start.CheckedAt)) {
				if !check.Allowed {
					return held(check.Message)
				}
				fmt.Fprintf(stdout, "reboot gate: %s needs a reboot and may take the lock (checked %s)\n", o.node, check.CheckedAt.UTC().Format(time.RFC3339))
				return rebootCheckNeeded
			}
			last = "the operator made no check"
		}
		select {
		case <-ctx.Done():
			return held(fmt.Sprintf("no check within %s: %s", o.wait, last))
		case <-time.After(o.interval):
		}
	}
}
