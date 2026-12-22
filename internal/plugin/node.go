package plugin

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/nodecmd"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

type interruptibleNode struct{ command nodecmd.Command }

// Run ends a wait on Ctrl-C. The operator goes on with what was asked.
func (n interruptibleNode) Run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return n.command.Run(ctx, args, stdout, stderr)
}

// nodeCommand is "bedrock node" of the hosts with the kubeconfig of the
// user.
func nodeCommand(conn Connection, stdin *os.File) interruptibleNode {
	newClient := func(string) (client.Client, error) {
		cfg, _, err := conn.load()
		if err != nil {
			return nil, err
		}
		scheme, err := operator.Scheme()
		if err != nil {
			return nil, err
		}
		return client.New(cfg, client.Options{Scheme: scheme})
	}
	removeEnv := func(_ string, interval time.Duration, log func(string)) (operator.RemoveEnv, error) {
		cfg, _, err := conn.load()
		if err != nil {
			return operator.RemoveEnv{}, err
		}
		c, err := newClient("")
		if err != nil {
			return operator.RemoveEnv{}, err
		}
		return operator.NewRemoveEnv(cfg, c, nil, interval, log)
	}
	return interruptibleNode{nodecmd.Command{
		Program:     program,
		Flags:       conn.hintFlags(),
		Maintenance: nodecmd.NodeMaintenanceDeps{Client: newClient, Now: time.Now},
		Fence:       nodecmd.NodeFenceDeps{Client: newClient, Now: time.Now, Who: nodecmd.WhoAmI, Stdin: stdin},
		Remove:      nodecmd.NodeRemoveDeps{Env: removeEnv, Remove: operator.RemoveHost, Stdin: stdin},
	}}
}
