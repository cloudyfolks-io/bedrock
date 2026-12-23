package settings

import (
	"encoding/pem"
	"net/http/httptest"
	"testing"
)

func TestAuditExportSettingsRefuseABadReceiver(t *testing.T) {
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	certificate := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	for _, c := range []struct {
		key, value string
		valid      bool
	}{
		{AuditExportURL, "", true},
		{AuditExportURL, "https://siem.example:8443/audit?source=bedrock", true},
		{AuditExportURL, "http://siem.example", false},
		{AuditExportURL, "https://", false},
		{AuditExportURL, "siem.example", false},
		{AuditExportURL, "https://user:password@siem.example", false},
		{AuditExportURL, "https://siem.example\n", false},
		{AuditExportCA, "", true},
		{AuditExportCA, certificate, true},
		{AuditExportCA, certificate + certificate, true},
		{AuditExportCA, "not a certificate", false},
		{AuditExportCA, certificate + "rest", false},
		{AuditExportCA, "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n", false},
		{AuditExportCA, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("key")})), false},
	} {
		def, ok := Lookup(c.key)
		if !ok {
			t.Fatalf("%s is not in the catalog", c.key)
		}
		if err := def.Validate(c.value); (err == nil) != c.valid {
			t.Errorf("%s %q: %v, want valid %t", c.key, c.value, err, c.valid)
		}
	}
}
