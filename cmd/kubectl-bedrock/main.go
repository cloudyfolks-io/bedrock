package main

import (
	"context"
	"os"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/cloudyfolks-io/bedrock/internal/plugin"
)

func main() {
	ctrl.SetLogger(logr.Discard())
	os.Exit(plugin.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
