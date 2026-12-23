package cli

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/relay"
)

const (
	relayUsage   = "usage: bedrock relay wait | dial <address:port>"
	relayTimeout = 10 * time.Second
)

// relayCommand is what the relay pod of a port forward runs: wait keeps the
// pod up, dial is the one connection, run with exec. The end of dial ends the
// pod, so it ends also when the proxy that would delete it is gone, unless the
// VM holds a connection that sends no more. The deadline of the pod ends that.
func relayCommand(args []string, stdout, stderr io.Writer) int {
	switch {
	case len(args) == 1 && args[0] == "wait":
		ended := make(chan os.Signal, 1)
		signal.Notify(ended, syscall.SIGTERM, os.Interrupt)
		<-ended
		return 0
	case len(args) == 2 && args[0] == "dial":
		err := relay.Dial(args[1], os.Stdin, stdout, relayTimeout)
		// Only in the relay pod is process 1 the wait command.
		if os.Getenv(relay.PodEnv) == "true" {
			_ = syscall.Kill(1, syscall.SIGTERM)
		}
		if err != nil {
			return fail(stderr, err)
		}
		return 0
	}
	fmt.Fprintln(stderr, relayUsage)
	return 2
}
