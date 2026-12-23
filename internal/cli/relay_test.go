package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/relay"
)

func TestRelayDialReportsOnItsOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := Run([]string{"relay", "dial", "127.0.0.1:1"}, &stdout, &stderr)
	if code != 1 || !strings.HasPrefix(stdout.String(), relay.StatusFailed) {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestRelayNeedsAKnownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"relay", "dial"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), relayUsage) {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}
