package nodecmd

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const nodeFenceUsage = `usage: bedrock node fence NAME [--confirm-powered-off] [--yes] [--wait 10m] [--kubeconfig FILE]
       bedrock node unfence NAME [--yes] [--wait 10m] [--kubeconfig FILE]`

type nodeFenceOptions struct {
	program    string
	flags      string
	name       string
	kubeconfig string
	wait       time.Duration
	interval   time.Duration
	confirmOff bool
	yes        bool
	unfence    bool
}

// NodeFenceDeps are the outside dependencies of bedrock node fence and
// unfence.
type NodeFenceDeps struct {
	Client   func(kubeconfig string) (client.Client, error)
	Now      func() time.Time
	Who      func() string
	Stdin    io.Reader
	Interval time.Duration
}

// WhoAmI names the admin for the audit: the sudo user if there is one, and
// the machine.
func WhoAmI() string {
	name := os.Getenv("SUDO_USER")
	if name == "" {
		if current, err := user.Current(); err == nil {
			name = current.Username
		}
	}
	host, _ := os.Hostname()
	return strings.TrimSpace(name + "@" + host)
}

func parseNodeFenceFlags(program, command string, args []string, stderr io.Writer) (nodeFenceOptions, error) {
	flags := flag.NewFlagSet("node "+command, flag.ContinueOnError)
	flags.SetOutput(stderr)
	o := nodeFenceOptions{program: program, unfence: command == "unfence"}
	kubeconfigFlag(flags, program, &o.kubeconfig)
	flags.DurationVar(&o.wait, "wait", 10*time.Minute, "how long to follow the progress; 0 returns at once")
	flags.BoolVar(&o.yes, "yes", false, "do not ask for confirmation")
	if !o.unfence {
		flags.BoolVar(&o.confirmOff, "confirm-powered-off", false, "you checked that the host is powered off (or cut from the network and storage); Bedrock fences it without a BMC")
	}
	var positional []string
	for len(args) > 0 {
		if err := flags.Parse(args); err != nil {
			return o, err
		}
		args = flags.Args()
		if len(args) > 0 {
			positional = append(positional, args[0])
			args = args[1:]
		}
	}
	if len(positional) != 1 {
		fmt.Fprintln(stderr, usageOf(program, nodeFenceUsage))
		return o, errors.New("one host name is required")
	}
	o.name = strings.ToLower(positional[0])
	return o, nil
}

// RunNodeFence writes the fence or unfence request on the Host and follows
// the fencing status. The operator does the work.
func RunNodeFence(ctx context.Context, o nodeFenceOptions, deps NodeFenceDeps, stdout, stderr io.Writer) int {
	program := programOr(o.program)
	c, err := deps.Client(o.kubeconfig)
	if err != nil {
		return fail(stderr, clientError(program, err))
	}
	var host platformv1.Host
	if err := c.Get(ctx, client.ObjectKey{Name: o.name}, &host); err != nil {
		return fail(stderr, fmt.Errorf("host %s: %w", o.name, err))
	}
	var node corev1.Node
	nodeErr := c.Get(ctx, client.ObjectKey{Name: o.name}, &node)
	if nodeErr != nil {
		return fail(stderr, fmt.Errorf("node %s: %w", o.name, nodeErr))
	}
	ready := nodeIsReady(node)
	var annotations map[string]string
	var prompt string
	now := deps.Now().UTC().Format(time.RFC3339)
	switch {
	case o.unfence:
		if host.Status.Fencing == nil || host.Status.Fencing.Phase != platformv1.FencePhaseFenced {
			return fail(stderr, fmt.Errorf("%s is not fenced (phase %q); nothing to release", o.name, phaseOf(host)))
		}
		if !leaseFresh(ctx, c, o.name, deps.Now()) {
			return fail(stderr, fmt.Errorf("%s does not run (its Node lease is not renewed): start the host first", o.name))
		}
		annotations = map[string]string{platformv1.AnnotationUnfence: now}
		prompt = fmt.Sprintf("Release %s although it did not report a new boot ID? Its Ceph blocklist and its out-of-service taint go, and pods start on it again. Do this only when you know that nothing of its old VMs and pods runs on it (it was restarted, or you stopped them). Type the host name to confirm: ", o.name)
	case ready:
		return fail(stderr, fmt.Errorf("%s is Ready: fencing is for a dead host. To take a working host out of service, drain it or use %s node remove %s%s", o.name, program, o.name, o.flags))
	case o.confirmOff:
		annotations = map[string]string{platformv1.AnnotationFenceConfirmedOff: now, platformv1.AnnotationFenceConfirmedBy: deps.Who()}
		prompt = fmt.Sprintf("Confirm that %s is POWERED OFF (or cut from the network and the storage) and stays so until you start it again. Bedrock then restarts its VMs and pods on other hosts. If %s still runs, two copies of a VM write the same disk and corrupt it. Type the host name to confirm: ", o.name, o.name)
	default:
		if host.Spec.BMC == nil {
			return fail(stderr, fmt.Errorf("%s has no BMC (spec.bmc). Make sure that it is powered off, then run %s node fence %s --confirm-powered-off%s", o.name, program, o.name, o.flags))
		}
		annotations = map[string]string{platformv1.AnnotationFenceRequested: now}
		prompt = fmt.Sprintf("Power off %s now through its BMC (%s) and restart its VMs and pods on other hosts? Type the host name to confirm: ", o.name, host.Spec.BMC.Address)
	}
	if !o.yes && !confirmName(ctx, deps.Stdin, stdout, prompt, o.name) {
		fmt.Fprintln(stderr, "aborted")
		return 1
	}
	patched := host.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	for key, value := range annotations {
		patched.Annotations[key] = value
	}
	if err := c.Patch(ctx, patched, client.MergeFrom(&host)); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "requested; the operator reports the progress in the status of Host %s (kubectl get host %s -o yaml%s)\n", o.name, o.name, o.flags)
	if o.wait <= 0 {
		return 0
	}
	return followFence(ctx, c, o, deps, stdout, stderr)
}

func leaseFresh(ctx context.Context, c client.Client, name string, now time.Time) bool {
	var lease coordinationv1.Lease
	if err := c.Get(ctx, client.ObjectKey{Namespace: "kube-node-lease", Name: name}, &lease); err != nil || lease.Spec.RenewTime == nil {
		return false
	}
	age := now.Sub(lease.Spec.RenewTime.Time)
	return age < time.Minute && age > -30*time.Second
}

func nodeIsReady(node corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func phaseOf(host platformv1.Host) string {
	if host.Status.Fencing == nil {
		return ""
	}
	return host.Status.Fencing.Phase
}

// confirmName reads the answer in a goroutine: a signal ends ctx, it does
// not end a read from the terminal.
func confirmName(ctx context.Context, stdin io.Reader, stdout io.Writer, prompt, name string) bool {
	fmt.Fprint(stdout, prompt)
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdin).ReadString('\n')
		answer <- line
	}()
	select {
	case line := <-answer:
		return strings.TrimSpace(line) == name
	case <-ctx.Done():
		fmt.Fprintln(stdout)
		return false
	}
}

// ended tells why a follow loop stopped.
func ended(ctx context.Context, timeout time.Duration) string {
	if errors.Is(ctx.Err(), context.Canceled) {
		return "when you interrupted"
	}
	return "after " + timeout.String()
}

func clientError(program string, err error) error {
	if program == hostProgram {
		return fmt.Errorf("run this on a controller with the admin kubeconfig: %w", err)
	}
	return fmt.Errorf("check --kubeconfig and --context, or sign in with %s login: %w", program, err)
}

func followFence(ctx context.Context, c client.Client, o nodeFenceOptions, deps NodeFenceDeps, stdout, stderr io.Writer) int {
	interval := deps.Interval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, o.wait)
	defer cancel()
	last := ""
	for {
		var host platformv1.Host
		if err := c.Get(ctx, client.ObjectKey{Name: o.name}, &host); err != nil && ctx.Err() == nil {
			return fail(stderr, err)
		}
		phase := phaseOf(host)
		message := ""
		if host.Status.Fencing != nil {
			message = host.Status.Fencing.Message
		}
		if line := phase + ": " + message; line != last && phase != "" {
			fmt.Fprintf(stdout, "%s %s\n", deps.Now().UTC().Format(time.TimeOnly), line)
			last = line
		}
		switch {
		case o.unfence && host.Status.Fencing == nil:
			fmt.Fprintf(stdout, "%s is released\n", o.name)
			return 0
		case !o.unfence && phase == platformv1.FencePhaseFenced:
			fmt.Fprintf(stdout, "%s is fenced\n", o.name)
			return 0
		case !o.unfence && phase == platformv1.FencePhaseFailed:
			return fail(stderr, fmt.Errorf("the fence of %s failed: %s", o.name, message))
		}
		select {
		case <-ctx.Done():
			return fail(stderr, fmt.Errorf("still %q %s; the operator goes on. Follow it with kubectl get host %s -o yaml%s", phase, ended(ctx, o.wait), o.name, o.flags))
		case <-time.After(interval):
		}
	}
}
