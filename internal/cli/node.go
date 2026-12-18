package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

const nodeUsage = "usage: bedrock node remove NAME [--yes] [--timeout 6h] [--kubeconfig FILE]\n" + nodeFenceUsage + "\n" + nodeMaintenanceUsage

type nodeRemoveOptions struct {
	name       string
	kubeconfig string
	timeout    time.Duration
	interval   time.Duration
	yes        bool
}

type NodeRemoveDeps struct {
	Env      func(o nodeRemoveOptions, log func(string)) (operator.RemoveEnv, error)
	Remove   func(ctx context.Context, env operator.RemoveEnv, name string) error
	Hostname func() (string, error)
	Stat     func(string) (os.FileInfo, error)
	Stdin    io.Reader
}

func nodeCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "maintenance" {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return nodeMaintenanceCommand(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 && (args[0] == "fence" || args[0] == "unfence") {
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		return nodeFenceCommand(ctx, args[0], args[1:], stdout, stderr)
	}
	if len(args) == 0 || args[0] != "remove" {
		fmt.Fprintln(stderr, nodeUsage)
		return 2
	}
	o, err := parseNodeRemoveFlags(args[1:], stderr)
	if err != nil {
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	deps := NodeRemoveDeps{Env: defaultRemoveEnv, Remove: operator.RemoveHost, Hostname: os.Hostname, Stat: os.Stat, Stdin: os.Stdin}
	return RunNodeRemove(ctx, o, deps, stdout, stderr)
}

func parseNodeRemoveFlags(args []string, stderr io.Writer) (nodeRemoveOptions, error) {
	flags := flag.NewFlagSet("node remove", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o nodeRemoveOptions
	flags.StringVar(&o.kubeconfig, "kubeconfig", "/var/lib/k0s/pki/admin.conf", "admin kubeconfig of this controller")
	flags.DurationVar(&o.timeout, "timeout", 6*time.Hour, "overall timeout; run the command again to resume")
	flags.DurationVar(&o.interval, "interval", 10*time.Second, "poll interval")
	flags.BoolVar(&o.yes, "yes", false, "do not ask for confirmation")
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
		fmt.Fprintln(stderr, nodeUsage)
		return o, errors.New("one host name is required")
	}
	o.name = strings.ToLower(positional[0])
	return o, nil
}

func defaultRemoveEnv(o nodeRemoveOptions, log func(string)) (operator.RemoveEnv, error) {
	config, err := clientcmd.BuildConfigFromFlags("", o.kubeconfig)
	if err != nil {
		return operator.RemoveEnv{}, err
	}
	c, err := newClusterClient(o.kubeconfig)
	if err != nil {
		return operator.RemoveEnv{}, err
	}
	local := func(ctx context.Context, name string, args ...string) (string, error) {
		return host.RealExec{}.Run(ctx, name, args...)
	}
	return operator.NewRemoveEnv(config, c, local, o.interval, log)
}

func RunNodeRemove(ctx context.Context, o nodeRemoveOptions, deps NodeRemoveDeps, stdout, stderr io.Writer) int {
	if _, err := deps.Stat(o.kubeconfig); err != nil {
		return fail(stderr, fmt.Errorf("run this on a controller that stays in the cluster: %w", err))
	}
	if self, err := deps.Hostname(); err == nil && strings.EqualFold(strings.TrimSpace(self), o.name) {
		return fail(stderr, fmt.Errorf("%s is this host: run the removal on another controller", o.name))
	}
	if !o.yes && !confirmRemoval(deps.Stdin, stdout, o.name) {
		fmt.Fprintln(stderr, "aborted")
		return 1
	}
	log := func(line string) { fmt.Fprintf(stdout, "%s %s\n", time.Now().UTC().Format(time.TimeOnly), line) }
	env, err := deps.Env(o, log)
	if err != nil {
		return fail(stderr, err)
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	if err := deps.Remove(ctx, env, o.name); err != nil {
		var refused *operator.RemovalRefusedError
		var incomplete *operator.RemovalIncompleteError
		switch {
		case errors.As(err, &refused):
			// A refusal changed nothing and cannot be continued: each
			// problem names its fix.
			fmt.Fprintf(stderr, "%v\nNothing was changed. Fix the problems above before you remove %s.\n", err, o.name)
		case errors.As(err, &incomplete):
			fmt.Fprintf(stderr, "%v\nThe removal of %s has started. Run `bedrock node remove %s` again to continue.\n", err, o.name, o.name)
		default:
			fmt.Fprintf(stderr, "%v\nThe removal of %s did not start.\n", err, o.name)
		}
		return 1
	}
	return 0
}

func confirmRemoval(stdin io.Reader, stdout io.Writer, name string) bool {
	fmt.Fprintf(stdout, "Remove %s from the cluster? Its VMs move, its OSDs are purged and it leaves etcd and OVN. Type the host name to confirm: ", name)
	line, _ := bufio.NewReader(stdin).ReadString('\n')
	return strings.TrimSpace(line) == name
}
