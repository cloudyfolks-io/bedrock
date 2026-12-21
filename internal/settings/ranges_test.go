package settings

import "testing"

func TestRangeConflict(t *testing.T) {
	cases := []struct {
		name   string
		values map[string]string
		bad    bool
	}{
		{"defaults", map[string]string{}, false},
		{"disjoint", map[string]string{"database.vip-range": "203.0.113.128/26", "network.services.identity-range": "203.0.113.240/29"}, false},
		{"vip contains identity", map[string]string{"database.vip-range": "203.0.113.0/24", "network.services.identity-range": "203.0.113.240/29"}, true},
		{"identity inside vip partially", map[string]string{"database.vip-range": "203.0.113.128/25", "network.services.identity-range": "203.0.113.128/29"}, true},
		{"vip on the default load balancer range", map[string]string{"database.vip-range": "100.69.0.0/24"}, true},
		{"identity on a set load balancer range", map[string]string{"network.load-balancer.cidr": "198.51.100.0/24", "network.services.identity-range": "198.51.100.8/29"}, true},
		{"tenant workload range on the default load balancer range", map[string]string{"network.tenant-management.enabled": "true", "network.tenant-management.workload-cidr": "100.69.0.0/24"}, true},
		{"tenant ranges overlap", map[string]string{"network.tenant-management.enabled": "true", "network.tenant-management.workload-cidr": "100.72.0.0/12"}, true},
		{"vip inside the managed range", map[string]string{"network.tenant-management.enabled": "true", "database.vip-range": "100.80.1.0/24"}, true},
		{"identity range empty", map[string]string{"database.vip-range": "203.0.113.128/26", "network.services.identity-range": ""}, false},
	}
	for _, c := range cases {
		if err := RangeConflict(c.values); (err != nil) != c.bad {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestRangeConflictTenantManagementSwitch(t *testing.T) {
	vip := map[string]string{"database.vip-range": "100.77.0.0/24"}
	if err := RangeConflict(vip); err != nil {
		t.Fatal(err)
	}
	vip["network.tenant-management.enabled"] = "true"
	err := RangeConflict(vip)
	if err == nil || err.Error() != "the ranges database.vip-range 100.77.0.0/24 and network.tenant-management.workload-cidr 100.72.0.0/13 overlap" {
		t.Fatalf("got %v", err)
	}
}

func TestRangeConflictEgressManagedCIDR(t *testing.T) {
	values := map[string]string{"database.vip-range": "100.88.1.0/24"}
	if err := RangeConflict(values); err != nil {
		t.Fatal(err)
	}
	values["network.egress.addresses"] = "192.0.2.2"
	for _, key := range []string{"network.egress.addresses", "network.egress.managed-cidr", "database.vip-range"} {
		if err := Conflict(key, values); err == nil {
			t.Errorf("%s missed the default managed egress range", key)
		}
	}
	values["network.egress.managed-cidr"] = "100.80.1.0/24"
	values["network.tenant-management.enabled"] = "true"
	if err := RangeConflict(values); err == nil {
		t.Fatal("an overlap with tenant management was accepted")
	}
}

func TestBucketConflict(t *testing.T) {
	if err := BucketConflict(map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if err := BucketConflict(map[string]string{"registry.bucket": "bedrock-database-backups"}); err == nil {
		t.Fatal("the same bucket for the registry and the database backups was accepted")
	}
	if err := Conflict("registry.bucket", map[string]string{"registry.bucket": "same", "database.backup.bucket": "same"}); err == nil {
		t.Fatal("Conflict missed the bucket clash")
	}
	if err := Conflict("storage.replicas", map[string]string{"registry.bucket": "same", "database.backup.bucket": "same"}); err != nil {
		t.Fatal("an unrelated key was refused")
	}
}

func TestRetentionConflict(t *testing.T) {
	if err := RetentionConflict(map[string]string{}); err != nil {
		t.Fatal(err)
	}
	if err := RetentionConflict(map[string]string{"database.backup.retention-days-min": "10", "database.backup.retention-days-max": "10"}); err != nil {
		t.Fatal(err)
	}
	if err := RetentionConflict(map[string]string{"database.backup.retention-days-min": "11", "database.backup.retention-days-max": "10"}); err == nil {
		t.Fatal("a minimum above the maximum was accepted")
	}
	if err := Conflict("database.backup.retention-days-max", map[string]string{"database.backup.retention-days-min": "20", "database.backup.retention-days-max": "10"}); err == nil {
		t.Fatal("Conflict ignores the retention keys")
	}
}
