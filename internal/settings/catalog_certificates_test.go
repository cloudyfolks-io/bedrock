package settings

import "testing"

func TestCatalogCertificatesAutoRenew(t *testing.T) {
	def, ok := Lookup(CertificatesAutoRenew)
	if !ok || def.Default != "true" {
		t.Fatalf("definition %+v %v", def, ok)
	}
	for _, valid := range []string{"true", "false"} {
		if err := def.Validate(valid); err != nil {
			t.Errorf("%q must be valid: %v", valid, err)
		}
	}
	if err := def.Validate("sometimes"); err == nil {
		t.Error("a word must be invalid")
	}
}

func TestCatalogCertificateRenewalSettingsOfClustersAndOVN(t *testing.T) {
	for _, key := range []string{ClustersCertificateAutoRenew, OVNTLSAutoRenew} {
		def, ok := Lookup(key)
		if !ok || def.Default != "true" {
			t.Fatalf("%s: definition %+v %v", key, def, ok)
		}
		if err := def.Validate("false"); err != nil {
			t.Errorf("%s: false must be valid: %v", key, err)
		}
		if err := def.Validate("maybe"); err == nil {
			t.Errorf("%s: a word must be invalid", key)
		}
	}
}
