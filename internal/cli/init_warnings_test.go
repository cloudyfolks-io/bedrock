package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestInitWarnsWithoutAnAlertReceiverOrABackupTarget(t *testing.T) {
	var out bytes.Buffer
	printOperationalWarnings(&out, map[string]string{})
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "WARNING: no alert receiver") || !strings.HasPrefix(lines[1], "WARNING: backup.target is not set") {
		t.Fatalf("warnings %q", out.String())
	}
	out.Reset()
	printOperationalWarnings(&out, map[string]string{"alertmanager.webhook-url": "https://hooks.example.test/a", "backup.target": "s3://minio.example.test/b"})
	if out.Len() != 0 {
		t.Fatalf("configured cluster warned: %q", out.String())
	}
}
