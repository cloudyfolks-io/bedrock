package settings

import (
	"strings"
	"testing"
)

func TestRegistryCatalogKeysAndDefaults(t *testing.T) {
	want := map[string]string{
		"registry.enabled":         "false",
		"registry.host":            "",
		"registry.replicas":        "2",
		"registry.bucket":          "bedrock-registry",
		"registry.mirror-bucket":   "bedrock-registry-mirrors",
		"registry.mirror-max-size": "100Gi",
		"registry.gc-schedule":     "0 3 * * *",
		"registry.max-size":        "",

		"registry.webhook-blocked-cidrs": "",
	}
	for key, def := range want {
		got, ok := Lookup(key)
		if !ok || got.Default != def || got.Description == "" {
			t.Fatalf("setting %q: %+v", key, got)
		}
		if err := got.Validate(got.Default); err != nil {
			t.Fatalf("the default of %q is invalid: %v", key, err)
		}
	}
	for _, def := range Catalog() {
		if _, known := want[def.Key]; !known && strings.HasPrefix(def.Key, "registry") {
			t.Errorf("unexpected registry setting %s", def.Key)
		}
	}
}

func TestRegistrySettingsValidate(t *testing.T) {
	cases := []struct {
		key   string
		value string
		valid bool
	}{
		{"registry.host", "registry.example.com", true},
		{"registry.host", "registry", false},
		{"registry.host", "Registry.example.com", false},
		{"registry.replicas", "1", true},
		{"registry.replicas", "5", true},
		{"registry.replicas", "0", false},
		{"registry.replicas", "6", false},
		{"registry.replicas", "two", false},
		{"registry.bucket", "bedrock-registry", true},
		{"registry.bucket", "Bad", false},
		{"registry.mirror-bucket", "registry-cache", true},
		{"registry.mirror-bucket", "Bad", false},
		{"registry.mirror-max-size", "500Gi", true},
		{"registry.mirror-max-size", "", true},
		{"registry.mirror-max-size", "0", false},
		{"registry.max-size", "500Gi", true},
		{"registry.max-size", "0", false},
		{"registry.max-size", "-1Gi", false},
		{"registry.max-size", "lots", false},
		{"registry.gc-schedule", "", true},
		{"registry.gc-schedule", "30 2 * * 0", true},
		{"registry.gc-schedule", "nightly", false},
		{"registry.gc-schedule", "never", true},
		{"registry.gc-schedule", "0 0 29 2 *", true},
		{"registry.gc-schedule", "0 0 30 2 *", false},
		{"registry.gc-schedule", "0 3 31 4 *", false},
		{"registry.webhook-blocked-cidrs", "", true},
		{"registry.webhook-blocked-cidrs", "203.0.113.0/24,198.51.100.7/32", true},
		{"registry.webhook-blocked-cidrs", "198.51.100.7", false},
		{"registry.webhook-blocked-cidrs", "fd00::/8", false},
	}
	for _, c := range cases {
		def, ok := Lookup(c.key)
		if !ok {
			t.Fatalf("missing %s", c.key)
		}
		if err := def.Validate(c.value); (err == nil) != c.valid {
			t.Errorf("%s=%q: valid=%v err=%v", c.key, c.value, c.valid, err)
		}
	}
}
