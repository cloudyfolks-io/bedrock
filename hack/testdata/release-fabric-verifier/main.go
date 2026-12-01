// Fixture driver for the production VerifyFabricPair API. Used only by tests.
package main

import (
	"fmt"
	"os"

	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func main() {
	args := os.Args[1:]
	if len(args) != 6 || args[0] != "release" || args[1] != "verify-fabric" || args[2] != "--release" || args[4] != "--image" {
		fmt.Fprintln(os.Stderr, "expected release verify-fabric --release DIR --image REF")
		os.Exit(2)
	}
	bundle, err := release.Load(os.DirFS(args[3]))
	if err == nil {
		err = release.VerifyFabricPair(bundle, args[5])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
