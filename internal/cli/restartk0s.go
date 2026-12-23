package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

type restartK0sOptions struct {
	root               string
	node               string
	timeout            time.Duration
	withoutMaintenance bool
}

type restartK0sDeps struct {
	Uid    int
	Exec   host.Exec
	Client func(kubeconfig string) (client.Client, error)
}

func restartK0sCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("restart-k0s", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o restartK0sOptions
	flags.StringVar(&o.root, "root", "/", "host root that holds "+hostpaths.Rel(hostpaths.K0sDataDir))
	flags.StringVar(&o.node, "node", "", "node name, default is the lowercase hostname")
	flags.DurationVar(&o.timeout, "timeout", agent.K0sRestartTimeout, "time for the restart, and again for k0s to be ready")
	flags.BoolVar(&o.withoutMaintenance, "without-maintenance", false, "restart a host that is not in maintenance and drained; VMs on it can stop")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(stderr, "restart-k0s acts on this host and takes no argument")
		return 2
	}
	if o.node == "" {
		name, err := os.Hostname()
		if err != nil {
			return fail(stderr, err)
		}
		o.node = strings.ToLower(name)
	}
	deps := restartK0sDeps{Uid: os.Getuid(), Exec: host.RealExec{}, Client: newClusterClient}
	return runRestartK0s(context.Background(), o, deps, stdout, stderr)
}

func runRestartK0s(ctx context.Context, o restartK0sOptions, deps restartK0sDeps, stdout, stderr io.Writer) int {
	if err := restartK0s(ctx, o, deps, stdout); err != nil {
		return fail(stderr, fmt.Errorf("restart-k0s: %w", err))
	}
	return 0
}

func restartK0s(ctx context.Context, o restartK0sOptions, deps restartK0sDeps, stdout io.Writer) error {
	if deps.Uid != 0 {
		return errors.New("run this as root on the host")
	}
	controller, err := installedRole(o.root)
	if err != nil {
		return err
	}
	// A worker reads with the identity of its kubelet.
	kubeconfig := hostpaths.Rel(hostpaths.KubeletKubeconfig(hostpaths.K0sDataDir))
	if controller {
		kubeconfig = hostpaths.Rel(hostpaths.AdminKubeconfig(hostpaths.K0sDataDir))
	}
	c, err := deps.Client(filepath.Join(o.root, kubeconfig))
	if err != nil {
		return err
	}
	return agent.RestartK0s(ctx, c, agent.Deps{
		Exec: deps.Exec, Root: o.root, Node: o.node, Now: time.Now,
		K0sTimeout: o.timeout, K0sPoll: agent.K0sRestartPoll, ProbeTimeout: agent.FactProbeTimeout,
	}, controller, o.withoutMaintenance, stdout)
}
