package cli

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"k8s.io/client-go/tools/clientcmd"

	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/nodecmd"
	"github.com/cloudyfolks-io/bedrock/internal/operator"
)

func nodeCommand(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	command := nodecmd.Command{
		Maintenance: nodecmd.NodeMaintenanceDeps{Client: newClusterClient, Now: time.Now},
		Fence:       nodecmd.NodeFenceDeps{Client: newClusterClient, Now: time.Now, Who: nodecmd.WhoAmI, Stdin: os.Stdin},
		Remove:      nodecmd.NodeRemoveDeps{Env: defaultRemoveEnv, Remove: operator.RemoveHost, Hostname: os.Hostname, Stat: os.Stat, Stdin: os.Stdin},
	}
	return command.Run(ctx, args, stdout, stderr)
}

func defaultRemoveEnv(kubeconfig string, interval time.Duration, log func(string)) (operator.RemoveEnv, error) {
	config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		return operator.RemoveEnv{}, err
	}
	c, err := newClusterClient(kubeconfig)
	if err != nil {
		return operator.RemoveEnv{}, err
	}
	local := func(ctx context.Context, name string, args ...string) (string, error) {
		return host.RealExec{}.Run(ctx, name, args...)
	}
	return operator.NewRemoveEnv(config, c, local, interval, log)
}
