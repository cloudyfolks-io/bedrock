package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/audit/forward"
)

func TestAuditForwardNeedsAnHTTPSReceiver(t *testing.T) {
	t.Setenv(forward.URLEnv, "http://receiver.example")
	var out, errOut bytes.Buffer
	if code := Run([]string{"audit", "forward"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "https") {
		t.Fatalf("exit code %d, stderr %q", code, errOut.String())
	}
	errOut.Reset()
	if code := Run([]string{"audit"}, &out, &errOut); code != 2 {
		t.Fatalf("exit code %d without a subcommand", code)
	}
}
