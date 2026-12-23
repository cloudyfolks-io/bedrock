package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/cloudyfolks-io/bedrock/internal/audit"
	"github.com/cloudyfolks-io/bedrock/internal/audit/forward"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

const auditUsage = "usage: bedrock audit forward"

// auditCommand is what the pods of the audit export run. The host directories
// are mounted at the paths that they have on the host.
func auditCommand(args []string, _, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "forward" {
		fmt.Fprintln(stderr, auditUsage)
		return 2
	}
	forwarder, err := forward.New(forward.Config{
		Dir:       audit.LogDir,
		StateFile: filepath.Join(hostpaths.AuditForwardDir, forward.StateFile),
		URL:       os.Getenv(forward.URLEnv),
		CA:        []byte(os.Getenv(forward.CAEnv)),
		Objects:   os.Getenv(forward.ObjectsEnv) == "true",
		TokenFile: filepath.Join(forward.TokenDir, forward.TokenKey),
	})
	if err != nil {
		return fail(stderr, err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(forwarder.Gatherer(), promhttp.HandlerOpts{}))
	server := &http.Server{Addr: fmt.Sprintf(":%d", forward.MetricsPort), Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	served := make(chan error, 1)
	go func() {
		served <- server.ListenAndServe()
		stop()
	}()
	forwarder.Run(ctx)
	_ = server.Close()
	if err := <-served; !errors.Is(err, http.ErrServerClosed) {
		return fail(stderr, err)
	}
	return 0
}
