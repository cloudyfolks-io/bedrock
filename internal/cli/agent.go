package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/agent"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/hostruntime"
	"github.com/cloudyfolks-io/bedrock/internal/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

type agentOptions struct {
	kubeconfig string
	node       string
	root       string
	interval   time.Duration
}

type agentDeps struct {
	Exec host.Exec
	Load func(path string) (client.WithWatch, time.Time, error)
	Run  func(ctx context.Context, c client.WithWatch, deps agent.Deps) error
}

func agentCommand(args []string, _, stderr io.Writer) int {
	flags := flag.NewFlagSet("agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var o agentOptions
	flags.StringVar(&o.kubeconfig, "kubeconfig", hostpaths.KubeletKubeconfig(hostpaths.K0sDataDir), "kubelet kubeconfig with the node identity")
	flags.StringVar(&o.node, "node", "", "node name, default is the lowercase hostname")
	flags.StringVar(&o.root, "root", "/", "host root")
	flags.DurationVar(&o.interval, "interval", platformv1.AgentReportInterval, "reconcile interval")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if o.interval <= 0 {
		fmt.Fprintln(stderr, "agent: --interval must be greater than zero")
		return 2
	}
	if o.node == "" {
		name, err := os.Hostname()
		if err != nil {
			return fail(stderr, err)
		}
		o.node = strings.ToLower(name)
	}
	scheme, err := operator.Scheme()
	if err != nil {
		return fail(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	load := func(path string) (client.WithWatch, time.Time, error) { return agent.LoadClient(path, scheme) }
	deps := agentDeps{
		Exec: host.RealExec{},
		Load: load,
		Run:  agent.Run,
	}
	if err := runAgent(ctx, o, deps, stderr); err != nil {
		return fail(stderr, err)
	}
	return 0
}

func runAgent(ctx context.Context, o agentOptions, deps agentDeps, stderr io.Writer) error {
	loopDeps := agent.Deps{
		Exec:            deps.Exec,
		Root:            o.root,
		Node:            o.node,
		Now:             time.Now,
		Interval:        o.interval,
		Inventory:       inventory.Gather,
		Apply:           hostruntime.Apply,
		Guard:           hostruntime.GuardLegs,
		KeepGuard:       hostruntime.KeepGuard,
		Version:         Version,
		Hostname:        os.Hostname,
		DiskSpace:       host.DiskSpace,
		HTTP:            &http.Client{},
		K0sTimeout:      agent.K0sRestartTimeout,
		K0sPoll:         agent.K0sRestartPoll,
		ProbeTimeout:    agent.FactProbeTimeout,
		AuthnOwner:      apiserver.APIServerOwner(),
		Stat:            os.Stat,
		ShutdownSignals: agent.LogindShutdownSignals,
		AdminClient: func(kubeconfig string) (client.Client, error) {
			c, _, err := deps.Load(kubeconfig)
			return c, err
		},
	}
	for {
		changed, err := runUntilKubeconfigChanges(ctx, o, deps, loopDeps, stderr)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
	}
}

func runUntilKubeconfigChanges(ctx context.Context, o agentOptions, deps agentDeps, loopDeps agent.Deps, stderr io.Writer) (bool, error) {
	c, loaded, err := deps.Load(o.kubeconfig)
	if err != nil {
		return false, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- deps.Run(runCtx, c, loopDeps) }()
	ticker := time.NewTicker(o.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			cancel()
			reportExit(stderr, <-done)
			return false, nil
		case err := <-done:
			if err != nil {
				return false, err
			}
			if ctx.Err() != nil {
				return false, nil
			}
			return false, errors.New("agent loop exited")
		case <-ticker.C:
			info, err := os.Stat(o.kubeconfig)
			if err != nil || info.ModTime().Equal(loaded) {
				continue
			}
			cancel()
			reportExit(stderr, <-done)
			return true, nil
		}
	}
}

func reportExit(stderr io.Writer, err error) {
	if err != nil {
		fmt.Fprintf(stderr, "agent: %v\n", err)
	}
}
