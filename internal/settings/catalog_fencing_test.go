package settings

import "testing"

func TestCatalogFencingKeys(t *testing.T) {
	for key, want := range map[string]string{FencingAutomatic: "true", FencingGracePeriod: "5m", FencingMaxUnhealthyHosts: "1"} {
		def, ok := Lookup(key)
		if !ok || def.Default != want {
			t.Fatalf("%s: definition %+v %v", key, def, ok)
		}
		if err := def.Validate(want); err != nil {
			t.Errorf("%s: default must be valid: %v", key, err)
		}
	}
	grace, _ := Lookup(FencingGracePeriod)
	if grace.Validate("30s") == nil || grace.Validate("abc") == nil {
		t.Error("a grace period below 1m must be invalid")
	}
	limit, _ := Lookup(FencingMaxUnhealthyHosts)
	if limit.Validate("0") == nil {
		t.Error("0 unhealthy hosts must be invalid")
	}
	automatic, _ := Lookup(FencingAutomatic)
	if automatic.Validate("maybe") == nil {
		t.Error("automatic must be a boolean")
	}
}
