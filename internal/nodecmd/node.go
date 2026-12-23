package nodecmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

const nodeUsage = "usage: bedrock node remove NAME [--dead --confirm-powered-off] [--yes] [--timeout 6h] [--kubeconfig FILE]\n" + nodeFenceUsage + "\n" + nodeMaintenanceUsage

// hostProgram is the command of the host binary. The kubectl plugin runs
// the same code under its own name, with the kubeconfig of the user.
const hostProgram = "bedrock"

// usageOf is a usage text with the name of the program that shows it.
func usageOf(program, usage string) string {
	if program == "" {
		return usage
	}
	return strings.ReplaceAll(usage, hostProgram+" node", program+" node")
}

func programOr(program string) string {
	if program == "" {
		return hostProgram
	}
	return program
}

func kubeconfigFlag(flags *flag.FlagSet, program string, target *string) {
	if programOr(program) == hostProgram {
		flags.StringVar(target, "kubeconfig", hostpaths.AdminKubeconfig(hostpaths.K0sDataDir), "admin kubeconfig of this controller")
		return
	}
	flags.StringVar(target, "kubeconfig", "", "kubeconfig file, as in kubectl")
}

type nodeRemoveOptions struct {
	program    string
	flags      string
	name       string
	kubeconfig string
	timeout    time.Duration
	interval   time.Duration
	yes        bool
	dead       bool
	confirmOff bool
}

type NodeRemoveDeps struct {
	Env      func(kubeconfig string, interval time.Duration, log func(string)) (operator.RemoveEnv, error)
	Remove   func(ctx context.Context, env operator.RemoveEnv, name string) error
	Hostname func() (string, error)
	// Stat and Hostname guard the run on a controller. Both are nil for
	// the plugin, which runs on a workstation.
	Stat  func(string) (os.FileInfo, error)
	Stdin io.Reader
}

// Command is "node ..." with its outside dependencies.
type Command struct {
	Program string
	// Flags select the cluster. They go behind each suggested command, with
	// a space in front, so that it reaches the same one.
	Flags       string
	Maintenance NodeMaintenanceDeps
	Fence       NodeFenceDeps
	Remove      NodeRemoveDeps
}

// Run runs "node <args>". The caller ends ctx on a signal.
func (c Command) Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "maintenance" {
		o, err := parseNodeMaintenanceFlags(c.Program, args[1:], stderr)
		if err != nil {
			return 2
		}
		o.flags = c.Flags
		return RunNodeMaintenance(ctx, o, c.Maintenance, stdout, stderr)
	}
	if len(args) > 0 && (args[0] == "fence" || args[0] == "unfence") {
		o, err := parseNodeFenceFlags(c.Program, args[0], args[1:], stderr)
		if err != nil {
			return 2
		}
		o.flags = c.Flags
		return RunNodeFence(ctx, o, c.Fence, stdout, stderr)
	}
	if len(args) == 0 || args[0] != "remove" {
		fmt.Fprintln(stderr, usageOf(c.Program, nodeUsage))
		return 2
	}
	o, err := parseNodeRemoveFlags(c.Program, args[1:], stderr)
	if err != nil {
		return 2
	}
	o.flags = c.Flags
	return RunNodeRemove(ctx, o, c.Remove, stdout, stderr)
}

func parseNodeRemoveFlags(program string, args []string, stderr io.Writer) (nodeRemoveOptions, error) {
	flags := flag.NewFlagSet("node remove", flag.ContinueOnError)
	flags.SetOutput(stderr)
	o := nodeRemoveOptions{program: program}
	kubeconfigFlag(flags, program, &o.kubeconfig)
	flags.DurationVar(&o.timeout, "timeout", 6*time.Hour, "overall timeout; run the command again to resume")
	flags.DurationVar(&o.interval, "interval", 10*time.Second, "poll interval")
	flags.BoolVar(&o.yes, "yes", false, "do not ask for confirmation")
	flags.BoolVar(&o.dead, "dead", false, "the host is down: remove it even when that leaves the cluster degraded until the replacement joins")
	flags.BoolVar(&o.confirmOff, "confirm-powered-off", false, "you checked that the host is powered off (or cut from every network); needed with --dead")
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
		fmt.Fprintln(stderr, usageOf(program, nodeUsage))
		return o, errors.New("one host name is required")
	}
	o.name = strings.ToLower(positional[0])
	return o, nil
}

func RunNodeRemove(ctx context.Context, o nodeRemoveOptions, deps NodeRemoveDeps, stdout, stderr io.Writer) int {
	program := programOr(o.program)
	if deps.Stat != nil {
		if _, err := deps.Stat(o.kubeconfig); err != nil {
			return fail(stderr, fmt.Errorf("run this on a controller that stays in the cluster: %w", err))
		}
	}
	if deps.Hostname != nil {
		if self, err := deps.Hostname(); err == nil && strings.EqualFold(strings.TrimSpace(self), o.name) {
			return fail(stderr, fmt.Errorf("%s is this host: run the removal on another controller", o.name))
		}
	}
	if o.dead && !o.confirmOff {
		return fail(stderr, fmt.Errorf("--dead removes a host that is down. Make sure that %s is powered off (or cut from every network), then run %s node remove %s --dead --confirm-powered-off%s", o.name, program, o.name, o.flags))
	}
	if o.confirmOff && !o.dead {
		return fail(stderr, errors.New("--confirm-powered-off goes with --dead"))
	}
	if !o.yes && !confirmName(ctx, deps.Stdin, stdout, removalPrompt(o), o.name) {
		fmt.Fprintln(stderr, "aborted")
		return 1
	}
	log := func(line string) { fmt.Fprintf(stdout, "%s %s\n", time.Now().UTC().Format(time.TimeOnly), line) }
	env, err := deps.Env(o.kubeconfig, o.interval, log)
	if err != nil {
		return fail(stderr, err)
	}
	env.Dead = o.dead
	// The hints of the operator put the flags right behind the program,
	// where the plugin takes them too.
	env.Program = program + o.flags
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	if err := deps.Remove(ctx, env, o.name); err != nil {
		var refused *operator.RemovalRefusedError
		var incomplete *operator.RemovalIncompleteError
		switch {
		case errors.As(err, &refused):
			// A refusal changed nothing and cannot be continued: each
			// problem names its fix.
			if len(refused.Hints) > 0 {
				fmt.Fprintf(stderr, "%v\nNothing was changed.\n", err)
			} else {
				fmt.Fprintf(stderr, "%v\nNothing was changed. Fix the problems above before you remove %s.\n", err, o.name)
			}
		case errors.As(err, &incomplete):
			fmt.Fprintf(stderr, "%v\nThe removal of %s has started. Run `%s node remove %s%s` again to continue.\n", err, o.name, program, o.name, o.flags)
		default:
			fmt.Fprintf(stderr, "%v\nThe removal of %s did not start.\n", err, o.name)
		}
		return 1
	}
	return 0
}

func removalPrompt(o nodeRemoveOptions) string {
	if o.dead {
		return fmt.Sprintf("Confirm that %s is POWERED OFF (or cut from every network) and stays so. Bedrock removes it from etcd, Ceph and OVN, and the cluster stays degraded until the replacement joins. If %s still runs, its VMs run twice once Bedrock starts them on other hosts, and their disks get corrupted. Type the host name to confirm: ", o.name, o.name)
	}
	return fmt.Sprintf("Remove %s from the cluster? Its VMs move, its OSDs are purged and it leaves etcd and OVN. Type the host name to confirm: ", o.name)
}

func fail(w io.Writer, err error) int {
	fmt.Fprintln(w, err)
	return 1
}
