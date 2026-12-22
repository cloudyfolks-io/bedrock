package cliauth

import (
	"os"
	"os/exec"
	"testing"
)

// The kubectl plugin runs on Windows too.
func TestPackageBuildsForWindows(t *testing.T) {
	build := exec.Command("go", "build", ".")
	build.Env = append(os.Environ(), "GOOS=windows", "GOARCH=amd64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
