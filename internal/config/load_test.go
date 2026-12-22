package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestLoadAppliesDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Spec.API.VIPMode != "arp" {
		t.Fatalf("vipMode %q", cfg.Spec.API.VIPMode)
	}
	if cfg.Spec.Platform.TLSMode != "SelfSigned" {
		t.Fatalf("tlsMode %q", cfg.Spec.Platform.TLSMode)
	}
	if cfg.Spec.Network.Fabric.PodCIDR != "10.16.0.0/16" || cfg.Spec.Network.Fabric.ServiceCIDR != "10.96.0.0/12" || cfg.Spec.Network.Fabric.JoinCIDR != "100.64.0.0/16" {
		t.Fatalf("fabric cidrs %+v", cfg.Spec.Network.Fabric)
	}
	if cfg.Spec.Storage.Replicas != 1 {
		t.Fatalf("replicas %d", cfg.Spec.Storage.Replicas)
	}
}

func TestValidateRejectsBadInput(t *testing.T) {
	cases := map[string]func(*platformv1.ClusterConfig){
		"missing vip":      func(c *platformv1.ClusterConfig) { c.Spec.API.VIP = "" },
		"bad vip":          func(c *platformv1.ClusterConfig) { c.Spec.API.VIP = "10.0.10" },
		"bad role":         func(c *platformv1.ClusterConfig) { c.Spec.Roles = []string{"storage"} },
		"no control-plane": func(c *platformv1.ClusterConfig) { c.Spec.Roles = []string{"workload"} },
		"bad eip mode":     func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.EIPMode = "arp" },
		"bgp vip mode":     func(c *platformv1.ClusterConfig) { c.Spec.API.VIPMode = "bgp" },
		"vip off subnet":   func(c *platformv1.ClusterConfig) { c.Spec.Network.ManagementCIDR = "192.168.7.0/24" },
		"management in the service network": func(c *platformv1.ClusterConfig) {
			c.Spec.API.VIP = "10.100.0.10"
			c.Spec.Network.ManagementCIDR = "10.100.0.0/24"
		},
		"provider in the pod network": func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.ProviderNetworks[0].CIDR = "10.16.200.0/24" },
		"bad cidr":                    func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.PodCIDR = "10.16.0.0" },
		"pod overlaps service":        func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.PodCIDR = "10.100.0.0/16" },
		"join overlaps pod":           func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.JoinCIDR = "10.16.128.0/24" },
		"service too large":           func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.ServiceCIDR = "172.0.0.0/11" },
		"pod host bits":               func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.PodCIDR = "172.20.0.1/16" },
		"ipv6 pod network":            func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.PodCIDR = "fd00:10:16::/112" },
		"management in a custom pod network": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.Fabric.PodCIDR = "10.0.0.0/16"
			c.Spec.Network.ManagementCIDR = "10.0.10.0/24"
		},
		"provider in a custom join network": func(c *platformv1.ClusterConfig) { c.Spec.Network.Fabric.JoinCIDR = "91.246.0.0/16" },
		"no version":                        func(c *platformv1.ClusterConfig) { c.Spec.Version = "" },
		"wrong apiVersion":                  func(c *platformv1.ClusterConfig) { c.APIVersion = "bedrock.cloudyfolks.io/v1" },
		"wrong kind":                        func(c *platformv1.ClusterConfig) { c.Kind = "Cluster" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			mutate(&cfg)
			if err := Validate(cfg); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}

func TestValidatePodMTU(t *testing.T) {
	cases := map[int32]bool{-1: false, 0: true, 575: false, 576: true, 1500: true, 9000: true, 9001: false}
	for mtu, valid := range cases {
		cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Spec.Network.PodMTU = mtu
		if err := Validate(cfg); (err == nil) != valid {
			t.Errorf("podMTU %d: valid %v, error %v", mtu, valid, err)
		}
	}
}

func TestLoadReadsPodMTU(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	patched := strings.Replace(string(raw), "  network:\n", "  network:\n    podMTU: 1500\n", 1)
	if patched == string(raw) {
		t.Fatal("the fixture has no network section to patch")
	}
	if err := os.WriteFile(path, []byte(patched), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Spec.Network.PodMTU != 1500 || ToCluster(cfg).Spec.PodMTU != 1500 {
		t.Fatalf("podMTU %d, cluster %d", cfg.Spec.Network.PodMTU, ToCluster(cfg).Spec.PodMTU)
	}
}

func TestToClusterLeavesPodMTUEmptyByDefault(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ToCluster(cfg).Spec.PodMTU; got != 0 {
		t.Fatalf("podMTU %d", got)
	}
}

func TestValidateAllowsNoDevices(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Storage.Devices = nil
	if err := Validate(cfg); err != nil {
		t.Fatalf("no devices must be valid: %v", err)
	}
}

func TestToObjects(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cluster := ToCluster(cfg)
	if cluster.Name != platformv1.ClusterName || cluster.Spec.API.VIP != "10.0.10.10" || cluster.Spec.JoinCIDR != "100.64.0.0/16" {
		t.Fatalf("cluster %+v", cluster.Spec)
	}
	host := ToHost(cfg, "node-1")
	if host.Name != "node-1" || len(host.Spec.Roles) != 4 || host.Spec.Management.Enabled || host.Spec.Storage.Devices[0] != "/dev/nvme1n1" {
		t.Fatalf("host %+v", host.Spec)
	}
	settings := ToSettings(cfg)
	want := map[string]string{"platform.tls-mode": "SelfSigned", "storage.replicas": "1", "kata.enabled": "true", "descheduler.enabled": "false", "platform.host": "cloud.example.com"}
	for _, s := range settings {
		if v, ok := want[s.Name]; ok && s.Spec.Value != v {
			t.Fatalf("setting %s = %q, want %q", s.Name, s.Spec.Value, v)
		}
		delete(want, s.Name)
	}
	if len(want) != 0 {
		t.Fatalf("missing settings %v", want)
	}
}

func TestToSettingsVirtualization(t *testing.T) {
	cfg := platformv1.ClusterConfig{}
	cfg.Spec.Virtualization.Emulation = true
	for _, s := range ToSettings(cfg) {
		if s.Name == "virt.emulation" {
			if s.Spec.Value != "true" {
				t.Fatalf("virt.emulation = %q", s.Spec.Value)
			}
			return
		}
	}
	t.Fatal("virt.emulation setting missing")
}

func TestLoadResolvesBundleBesideConfig(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cases := []struct {
		bundle string
		want   string
	}{
		{"bundle.tar.zst", filepath.Join(dir, "bundle.tar.zst")},
		{"/srv/bedrock/bundle.tar.zst", "/srv/bedrock/bundle.tar.zst"},
		{"", ""},
	}
	for _, tc := range cases {
		cfg, err := Load(writeConfigWithBundle(t, base, dir, tc.bundle))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Spec.Registry.Bundle != tc.want {
			t.Fatalf("bundle %q resolved to %q, want %q", tc.bundle, cfg.Spec.Registry.Bundle, tc.want)
		}
	}
}

func writeConfigWithBundle(t *testing.T, base []byte, dir, bundle string) string {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(base, &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)
	registry, _ := spec["registry"].(map[string]any)
	next := map[string]any{"bundle": bundle}
	for key, value := range registry {
		if key != "bundle" {
			next[key] = value
		}
	}
	spec["registry"] = next
	raw, err := yaml.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cluster.yaml")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestValidatePlatformHost(t *testing.T) {
	cases := []struct {
		name string
		host string
		want string
	}{
		{"empty", "", "spec.platform.host is required: set the domain of the platform, for example cloud.example.com"},
		{"one label", "localhost", `spec.platform.host "localhost" is not a valid DNS name`},
		{"ip address", "192.168.5.250", `spec.platform.host "192.168.5.250" is not a valid DNS name`},
		{"upper case", "UPPER.example.com", `spec.platform.host "UPPER.example.com" is not a valid DNS name`},
		{"leading dash", "-a.example.com", `spec.platform.host "-a.example.com" is not a valid DNS name`},
		{"trailing dash", "a-.example.com", `spec.platform.host "a-.example.com" is not a valid DNS name`},
		{"empty label", "a..example.com", `spec.platform.host "a..example.com" is not a valid DNS name`},
		{"trailing dot", "example.com.", `spec.platform.host "example.com." is not a valid DNS name`},
		{"long label", strings.Repeat("a", 64) + ".example.com", `spec.platform.host "` + strings.Repeat("a", 64) + `.example.com" is not a valid DNS name`},
		{"long name", strings.Repeat("a.", 127) + "aa", `spec.platform.host "` + strings.Repeat("a.", 127) + `aa" is not a valid DNS name`},
		{"underscore", "a_b.example.com", `spec.platform.host "a_b.example.com" is not a valid DNS name`},
		{"valid", "cloud.example.com", ""},
		{"reserved tld", "e2e.bedrock.test", ""},
		{"short", "a-b.c", ""},
		{"longest label", strings.Repeat("a", 63) + ".example.com", ""},
		{"longest name", strings.Repeat("a.", 125) + "aaa", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Spec.Platform.Host = tc.host
			err = Validate(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate = %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Validate = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestToSettingsCarriesProviderNetworks(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, s := range ToSettings(cfg) {
		got[s.Name] = s.Spec.Value
	}
	want := `[{"name":"public","interface":"bond1","vlan":100,"cidr":"91.246.31.0/24","gateway":"91.246.31.1"}]`
	if got["network.eip-mode"] != "l2" || got["network.provider-networks"] != want {
		t.Fatalf("settings %v", got)
	}
}

func TestToSettingsCarriesTheProviderNetworkRole(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Network.Fabric.ProviderNetworks[0].Role = platformv1.ProviderRolePlatform
	for _, s := range ToSettings(cfg) {
		if s.Name == "network.provider-networks" && !strings.Contains(s.Spec.Value, `"role":"platform"`) {
			t.Fatalf("value %q", s.Spec.Value)
		}
	}
}

func TestValidateRejectsAnUnknownProviderNetworkRole(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Network.Fabric.ProviderNetworks[0].Role = "public"
	if err := Validate(cfg); err == nil {
		t.Fatal("an unknown role must be refused")
	}
}

func TestToSettingsWithoutProviderNetworks(t *testing.T) {
	for _, s := range ToSettings(platformv1.ClusterConfig{}) {
		if s.Name == "network.provider-networks" && s.Spec.Value != "" {
			t.Fatalf("value %q", s.Spec.Value)
		}
	}
}

func TestValidateRejectsDuplicateProviderNetworkNames(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Network.Fabric.ProviderNetworks = append(cfg.Spec.Network.Fabric.ProviderNetworks, cfg.Spec.Network.Fabric.ProviderNetworks[0])
	if err := Validate(cfg); err == nil {
		t.Fatal("duplicate provider network names must be refused")
	}
}

func TestValidateRejectsExcludeIPsOutsideTheCIDR(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Network.Fabric.ProviderNetworks[0].ExcludeIPs = []string{"10.0.0.1"}
	if err := Validate(cfg); err == nil {
		t.Fatal("excludeIPs outside the cidr must be refused")
	}
}

func TestValidateKMSEndpoint(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		want     string
	}{
		{"tcp", "tcp://1.2.3.4:1", "encryption.kms.endpoint must be unix:///<absolute socket path>"},
		{"relative", "unix://run/kms.sock", "encryption.kms.endpoint must be unix:///<absolute socket path>"},
		{"parent segment", "unix:///run/../kms.sock", "encryption.kms.endpoint must be unix:///<absolute socket path>"},
		{"root only", "unix:///", "encryption.kms.endpoint must be unix:///<absolute socket path>"},
		{"valid", "unix:///run/kms/kms.sock", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.Spec.Encryption.KMS = &platformv1.KMSSpec{Endpoint: tc.endpoint}
			err = Validate(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Validate = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestToClusterCopiesEncryption(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Encryption.KMS = &platformv1.KMSSpec{Endpoint: "unix:///run/kms/kms.sock"}
	cluster := ToCluster(cfg)
	if !reflect.DeepEqual(cluster.Spec.Encryption, cfg.Spec.Encryption) {
		t.Fatalf("encryption %+v, want %+v", cluster.Spec.Encryption, cfg.Spec.Encryption)
	}
	cfg.Spec.Encryption.KMS.Endpoint = "unix:///run/kms/other.sock"
	if cluster.Spec.Encryption.KMS.Endpoint != "unix:///run/kms/kms.sock" {
		t.Fatal("ToCluster must not share the KMS spec with its input")
	}
}

func loadAdopt(t *testing.T) platformv1.ClusterConfig {
	t.Helper()
	cfg, err := Load(filepath.Join("testdata", "adopt.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestLoadReadsAdopt(t *testing.T) {
	adopt := loadAdopt(t).Spec.Storage.Adopt
	if adopt == nil {
		t.Fatal("adopt is nil")
	}
	if adopt.FSID != "2f3b1c1e-8c5e-4a54-9f41-0c2f6d7a9b10" || adopt.KeyFile != "/root/ceph-keys.yaml" {
		t.Fatalf("adopt %+v", adopt)
	}
	if len(adopt.Monitors) != 3 || adopt.Monitors[1] != (platformv1.AdoptMonitor{ID: "b", Node: "node-2", Address: "10.0.10.12"}) {
		t.Fatalf("monitors %+v", adopt.Monitors)
	}
	if len(adopt.Hosts) != 3 || len(adopt.Hosts[0].Devices) != 2 || adopt.Hosts[2].Node != "node-3" {
		t.Fatalf("hosts %+v", adopt.Hosts)
	}
	if adopt.Pools != (platformv1.AdoptPools{Block: "storage-block", Filesystem: "filesystem-data", ObjectStore: "objectstore"}) {
		t.Fatalf("pools %+v", adopt.Pools)
	}
	if adopt.Cephx == nil {
		t.Fatal("cephx is nil")
	}
	var cephx map[string]any
	if err := yaml.Unmarshal(adopt.Cephx.Raw, &cephx); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"allowedCiphers": []any{"aes256k"},
		"daemon":         map[string]any{"keyGeneration": float64(2)},
		"csi":            map[string]any{"keyType": "aes256k", "keyGeneration": float64(3)},
		"rbdMirrorPeer":  map[string]any{"keyGeneration": float64(2)},
	}
	if !reflect.DeepEqual(cephx, want) {
		t.Fatalf("cephx %v, want %v", cephx, want)
	}
}

func TestValidateAdopt(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*platformv1.ClusterConfig)
		want   string
	}{
		{"valid", func(c *platformv1.ClusterConfig) {}, ""},
		{"one host needs no replica floor", func(c *platformv1.ClusterConfig) {
			a := c.Spec.Storage.Adopt
			a.Monitors = a.Monitors[:1]
			a.Hosts = a.Hosts[:1]
			c.Spec.Storage.Replicas = 1
		}, ""},
		{"no cephx", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Cephx = nil }, ""},
		{"empty pool names", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Pools = platformv1.AdoptPools{} }, ""},
		{"block pool name with a space", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Pools.Block = "storage block" }, "storage.adopt.pools.block is not a valid Ceph name"},
		{"filesystem name with a slash", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Pools.Filesystem = "filesystem/data" }, "storage.adopt.pools.filesystem is not a valid Ceph name"},
		{"object store name with shell text", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Pools.ObjectStore = "$(id)" }, "storage.adopt.pools.objectStore is not a valid Ceph name"},
		{"fsid not a uuid", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.FSID = "not-a-uuid" }, "storage.adopt.fsid: not a lowercase UUID"},
		{"fsid empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.FSID = "" }, "storage.adopt.fsid: not a lowercase UUID"},
		{"fsid uppercase", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.FSID = "2F3B1C1E-8C5E-4A54-9F41-0C2F6D7A9B10"
		}, "storage.adopt.fsid: not a lowercase UUID"},
		{"key file relative", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.KeyFile = "ceph-keys.yaml" }, "storage.adopt.keyFile: not an absolute path"},
		{"key file empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.KeyFile = "" }, "storage.adopt.keyFile: not an absolute path"},
		{"no monitors", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors = nil }, "storage.adopt.monitors: need 1, 3 or 5 monitors, got 0"},
		{"two monitors", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Monitors = c.Spec.Storage.Adopt.Monitors[:2]
		}, "storage.adopt.monitors: need 1, 3 or 5 monitors, got 2"},
		{"monitor id with a digit", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[0].ID = "a1" }, "storage.adopt.monitors[0].id: not made of lowercase letters"},
		{"monitor id empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[2].ID = "" }, "storage.adopt.monitors[2].id: not made of lowercase letters"},
		{"monitor id uppercase", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].ID = "B" }, "storage.adopt.monitors[1].id: not made of lowercase letters"},
		{"monitor address not an address", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Address = "10.0.10" }, "storage.adopt.monitors[1].address: not an IPv4 address"},
		{"monitor address ipv6", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Address = "fd00::12" }, "storage.adopt.monitors[1].address: not an IPv4 address"},
		{"monitor address empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[0].Address = "" }, "storage.adopt.monitors[0].address: not an IPv4 address"},
		{"monitor node unknown", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[2].Node = "node-9" }, `storage.adopt.monitors[2].node: "node-9" is not in storage.adopt.hosts`},
		{"device not by-id", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Hosts[0].Devices[1] = "/dev/sdb" }, "storage.adopt.hosts[0].devices[1]: not a clean path under /dev/disk/by-id/"},
		{"device by-label", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Hosts[1].Devices[0] = "/dev/disk/by-label/osd"
		}, "storage.adopt.hosts[1].devices[0]: not a clean path under /dev/disk/by-id/"},
		{"device escapes by-id", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Hosts[2].Devices[0] = "/dev/disk/by-id/../../sda"
		}, "storage.adopt.hosts[2].devices[0]: not a clean path under /dev/disk/by-id/"},
		{"device is the directory", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Hosts[2].Devices[0] = "/dev/disk/by-id/"
		}, "storage.adopt.hosts[2].devices[0]: not a clean path under /dev/disk/by-id/"},
		{"monitor id duplicate", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].ID = "a" }, `storage.adopt.monitors[1].id: duplicate "a"`},
		{"monitor node duplicate", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[2].Node = "node-1" }, `storage.adopt.monitors[2].node: duplicate "node-1"`},
		{"monitor address duplicate", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[2].Address = "10.0.10.11" }, `storage.adopt.monitors[2].address: duplicate "10.0.10.11"`},
		{"monitor address unspecified", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Address = "0.0.0.0" }, "storage.adopt.monitors[1].address: unspecified, loopback or multicast address"},
		{"monitor address loopback", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Address = "127.0.0.1" }, "storage.adopt.monitors[1].address: unspecified, loopback or multicast address"},
		{"monitor address multicast", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Address = "224.0.0.1" }, "storage.adopt.monitors[1].address: unspecified, loopback or multicast address"},
		{"monitor node uppercase", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Node = "Node-2" }, "storage.adopt.monitors[1].node: not a DNS-1123 label"},
		{"monitor node with a dot", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Monitors[1].Node = "node-2.lab" }, "storage.adopt.monitors[1].node: not a DNS-1123 label"},
		{"host node empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Hosts[2].Node = "" }, "storage.adopt.hosts[2].node: empty"},
		{"host node and monitor node both empty", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Hosts[2].Node = ""
			c.Spec.Storage.Adopt.Monitors[2].Node = ""
		}, "storage.adopt.hosts[2].node: empty"},
		{"host node duplicate", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Hosts[1].Node = "node-1" }, `storage.adopt.hosts[1].node: duplicate "node-1"`},
		{"host node uppercase", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Hosts[1].Node = "Node-2" }, "storage.adopt.hosts[1].node: not a DNS-1123 label"},
		{"host node with a dot", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Hosts[1].Node = "node-2.lab" }, "storage.adopt.hosts[1].node: not a DNS-1123 label"},
		{"device duplicate in one host", func(c *platformv1.ClusterConfig) {
			hosts := c.Spec.Storage.Adopt.Hosts
			hosts[0].Devices[1] = hosts[0].Devices[0]
		}, `storage.adopt.hosts[0].devices[1]: duplicate "/dev/disk/by-id/wwn-0x5002538b10164b70"`},
		{"device duplicate across hosts", func(c *platformv1.ClusterConfig) {
			hosts := c.Spec.Storage.Adopt.Hosts
			hosts[1].Devices[0] = hosts[0].Devices[0]
		}, `storage.adopt.hosts[1].devices[0]: duplicate "/dev/disk/by-id/wwn-0x5002538b10164b70"`},
		{"storage devices with adopt", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Devices = []string{"/dev/nvme1n1"} }, "storage.devices: must be empty when storage.adopt is set"},
		{"cephx a string", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(`"foo"`)}
		}, "storage.adopt.cephx: not a JSON object"},
		{"cephx an array", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(`[1,2]`)}
		}, "storage.adopt.cephx: not a JSON object"},
		{"cephx null", func(c *platformv1.ClusterConfig) {
			c.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(`null`)}
		}, "storage.adopt.cephx: not a JSON object"},
		{"cephx empty", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{} }, "storage.adopt.cephx: not a JSON object"},
		{"replicas 1 with 3 hosts", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Replicas = 1 }, "storage.replicas must be at least 3 to adopt"},
		{"replicas 2 with 3 hosts", func(c *platformv1.ClusterConfig) { c.Spec.Storage.Replicas = 2 }, "storage.replicas must be at least 3 to adopt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadAdopt(t)
			tc.mutate(&cfg)
			err := Validate(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Validate = %v", err)
				}
				return
			}
			if err == nil || err.Error() != tc.want {
				t.Fatalf("Validate = %v, want %s", err, tc.want)
			}
		})
	}
}

func TestValidateAdoptDefaultReplicasFailTheFloor(t *testing.T) {
	cfg := loadAdopt(t)
	cfg.Spec.Storage.Replicas = 0
	err := Validate(WithDefaults(cfg))
	if err == nil || err.Error() != "storage.replicas must be at least 3 to adopt" {
		t.Fatalf("Validate = %v", err)
	}
}

func TestLoadRefusesScalarCephx(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "adopt.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	scalar := strings.Replace(string(base), "      cephx:\n        allowedCiphers: [aes256k]\n        daemon:\n          keyGeneration: 2\n        csi:\n          keyType: aes256k\n          keyGeneration: 3\n        rbdMirrorPeer:\n          keyGeneration: 2\n", "      cephx: foo\n", 1)
	if scalar == string(base) {
		t.Fatal("testdata has no cephx block to replace")
	}
	path := filepath.Join(t.TempDir(), "cluster.yaml")
	if err := os.WriteFile(path, []byte(scalar), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || err.Error() != "storage.adopt.cephx: not a JSON object" {
		t.Fatalf("Load = %v", err)
	}
}

func TestToSettingsIgnoreAdopt(t *testing.T) {
	cfg := loadAdopt(t)
	plain := *cfg.DeepCopy()
	plain.Spec.Storage.Adopt = nil
	if !reflect.DeepEqual(ToSettings(cfg), ToSettings(plain)) {
		t.Fatal("ToSettings differs with adopt set")
	}
	for _, setting := range ToSettings(cfg) {
		if strings.Contains(setting.Spec.Value, "ceph-keys") || strings.Contains(setting.Name, "adopt") {
			t.Fatalf("setting %s carries adopt data", setting.Name)
		}
	}
}

func TestToClusterCopiesAdoptWithoutKeyFile(t *testing.T) {
	cfg := loadAdopt(t)
	adopt := ToCluster(cfg).Spec.Storage.Adopt
	if adopt == nil {
		t.Fatal("adopt is nil")
	}
	want := *cfg.Spec.Storage.Adopt.DeepCopy()
	want.KeyFile = ""
	if !reflect.DeepEqual(*adopt, want) {
		t.Fatalf("adopt %+v, want %+v", *adopt, want)
	}
	if cfg.Spec.Storage.Adopt.KeyFile != "/root/ceph-keys.yaml" {
		t.Fatal("ToCluster changed its input")
	}
	adopt.Hosts[0].Node = "changed"
	if cfg.Spec.Storage.Adopt.Hosts[0].Node != "node-1" {
		t.Fatal("ToCluster shares the adopt hosts with its input")
	}
}

func TestToClusterWithoutAdoptHasNone(t *testing.T) {
	cfg := loadAdopt(t)
	cfg.Spec.Storage.Adopt = nil
	if adopt := ToCluster(cfg).Spec.Storage.Adopt; adopt != nil {
		t.Fatalf("adopt %+v", adopt)
	}
}

func TestToHostTakesTheDevicesOfItsAdoptNode(t *testing.T) {
	cfg := loadAdopt(t)
	want := []string{"/dev/disk/by-id/wwn-0x5002538b10164b70", "/dev/disk/by-id/wwn-0x5002538b101652a0"}
	if got := ToHost(cfg, "node-1").Spec.Storage.Devices; !reflect.DeepEqual(got, want) {
		t.Fatalf("devices %v, want %v", got, want)
	}
	if got := ToHost(cfg, "node-9").Spec.Storage.Devices; len(got) != 0 {
		t.Fatalf("unlisted node got devices %v", got)
	}
}

func adoptConfigWithCephx(cephxJSON string) platformv1.ClusterConfig {
	cfg := platformv1.ClusterConfig{}
	cfg.Spec.Storage.Adopt = &platformv1.AdoptSpec{}
	if cephxJSON != "" {
		cfg.Spec.Storage.Adopt.Cephx = &runtime.RawExtension{Raw: []byte(cephxJSON)}
	}
	return cfg
}

func configWithClusterServices(t *testing.T) platformv1.ClusterConfig {
	t.Helper()
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.DNS.Upstreams = []string{"217.218.127.127", "217.218.155.155"}
	cfg.Spec.Egress = platformv1.EgressSpec{
		HTTPProxy:        "http://proxy.kube-system:10808",
		NoProxy:          []string{"10.0.0.0/8", ".svc"},
		DNS01Nameservers: []string{"https://one.one.one.one/dns-query"},
	}
	return cfg
}

func TestWithCephxCipherPicksByKernelOnAFreshCluster(t *testing.T) {
	cases := map[string]string{"7.0.1": "aes256k", "6.8.0-45-generic": "aes", "": "aes"}
	for kernel, want := range cases {
		if got := WithCephxCipher(platformv1.ClusterConfig{}, kernel).Spec.Storage.CephxCipher; got != want {
			t.Errorf("kernel %q: got %q, want %q", kernel, got, want)
		}
	}
}

func TestSettingValuesCarryDNSAndEgress(t *testing.T) {
	got := SettingValues(configWithClusterServices(t))
	want := map[string]string{
		"dns.upstreams":                 "217.218.127.127 217.218.155.155",
		"egress.http-proxy":             "http://proxy.kube-system:10808",
		"egress.no-proxy":               "10.0.0.0/8,.svc",
		"letsencrypt.dns01-nameservers": "https://one.one.one.one/dns-query",
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %q, want %q", key, got[key], value)
		}
	}
}

func TestWithCephxCipherKeepsTheExplicitChoice(t *testing.T) {
	cfg := platformv1.ClusterConfig{}
	cfg.Spec.Storage.CephxCipher = "aes"
	if got := WithCephxCipher(cfg, "7.0.1").Spec.Storage.CephxCipher; got != "aes" {
		t.Fatalf("got %q", got)
	}
}

func TestWithCephxCipherCopiesTheLiveModeOfAnAdoptedCluster(t *testing.T) {
	live := `{"csi":{"keyType":"aes256k","keyGeneration":3}}`
	if got := WithCephxCipher(adoptConfigWithCephx(live), "5.15.0").Spec.Storage.CephxCipher; got != "aes256k" {
		t.Fatalf("aes256k cluster: got %q", got)
	}
	if got := WithCephxCipher(adoptConfigWithCephx(`{"csi":{"keyType":"aes","keyGeneration":1}}`), "7.0.1").Spec.Storage.CephxCipher; got != "aes" {
		t.Fatalf("aes cluster: got %q", got)
	}
	if got := WithCephxCipher(adoptConfigWithCephx(""), "7.0.1").Spec.Storage.CephxCipher; got != "aes" {
		t.Fatalf("no cephx: got %q", got)
	}
}

func TestWithCephxCipherReadsAllowedCiphers(t *testing.T) {
	raw := `{"allowedCiphers":["aes256k"],"daemon":{"keyGeneration":2}}`
	if got := WithCephxCipher(adoptConfigWithCephx(raw), "5.15.0").Spec.Storage.CephxCipher; got != "aes256k" {
		t.Fatalf("allowedCiphers aes256k: got %q", got)
	}
}

func TestToSettingsCarriesTheCephxCipher(t *testing.T) {
	values := map[string]string{}
	for _, s := range ToSettings(WithCephxCipher(platformv1.ClusterConfig{}, "7.0.1")) {
		values[s.Name] = s.Spec.Value
	}
	if values["storage.cephx-cipher"] != "aes256k" {
		t.Fatalf("settings %v", values)
	}
	for _, s := range ToSettings(platformv1.ClusterConfig{}) {
		if s.Name == "storage.cephx-cipher" && s.Spec.Value != "aes" {
			t.Fatalf("default %q", s.Spec.Value)
		}
	}
}

func TestValidateAdoptCephxNeedsTheGenerationsOfTheOldCluster(t *testing.T) {
	cases := map[string]bool{
		`{"daemon":{"keyType":"aes256k","keyGeneration":2}}`: true,
		`{"daemon":{"keyType":"aes256k"}}`:                   false,
		`{"csi":{"keyType":"aes"}}`:                          false,
		`{"csi":{"keyType":"aes256k","keyGeneration":3},"daemon":{"keyGeneration":2},"rbdMirrorPeer":{"keyGeneration":2}}`: true,
		`{"csi":{"keyType":"aes256k","keyGeneration":3},"daemon":{"keyGeneration":2}}`:                                     false,
		`{"allowedCiphers":["aes256k"],"csi":{"keyType":"aes256k","keyGeneration":3},"rbdMirrorPeer":{"keyGeneration":2}}`: false,
	}
	for raw, valid := range cases {
		err := validateAdoptCephx(&runtime.RawExtension{Raw: []byte(raw)})
		if valid != (err == nil) {
			t.Errorf("%s: err %v, want valid %v", raw, err, valid)
		}
	}
}

func TestToClusterCarriesManagementCIDRAndTenantLegs(t *testing.T) {
	cfg := platformv1.ClusterConfig{}
	cfg.Spec.Network.ManagementCIDR = "10.0.10.0/24"
	cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}
	spec := ToCluster(cfg).Spec
	if spec.ManagementCIDR != "10.0.10.0/24" || len(spec.TenantLegs) != 1 || spec.TenantLegs[0].AllowSources[0] != "100.65.0.1/32" {
		t.Fatalf("spec %+v", spec)
	}
	spec.TenantLegs[0].AllowSources[0] = "changed"
	if cfg.Spec.Network.TenantLegs[0].AllowSources[0] == "changed" {
		t.Fatal("ToCluster must not share leg sources with the config")
	}
}

func TestValidateRejectsBadManagementCIDRAndLegs(t *testing.T) {
	base, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*platformv1.ClusterConfig){
		"management cidr": func(c *platformv1.ClusterConfig) { c.Spec.Network.ManagementCIDR = "10.0.10.1" },
		"leg interface": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "a b"}}
		},
		"leg source": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0", AllowSources: []string{"nope"}}}
		},
		"any source": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0", AllowSources: []string{"::/0"}}}
		},
		"leg is the management interface": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: c.Spec.Network.ManagementInterface}}
		},
		"leg is the vlan parent of the management interface": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.ManagementInterface = "bond0.10"
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "bond0"}}
		},
		"duplicate leg": func(c *platformv1.ClusterConfig) {
			c.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "leg0"}, {Interface: "leg0"}}
		},
	} {
		cfg := *base.DeepCopy()
		mutate(&cfg)
		if err := Validate(cfg); err == nil {
			t.Fatalf("%s: expected an error", name)
		}
	}
	cfg := *base.DeepCopy()
	cfg.Spec.Network.ManagementCIDR = "10.0.10.0/24"
	cfg.Spec.Network.TenantLegs = []platformv1.TenantLegSpec{{Interface: "br-public.30", AllowSources: []string{"100.65.0.1/32"}}}
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestSettingValuesAreEmptyWithoutDNSAndEgress(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	got := SettingValues(cfg)
	for _, key := range []string{"dns.upstreams", "egress.http-proxy", "egress.no-proxy", "letsencrypt.dns01-nameservers"} {
		if value, ok := got[key]; !ok || value != "" {
			t.Errorf("%s = %q (present %v)", key, value, ok)
		}
	}
}

func TestToSettingsCarriesDNSAndEgress(t *testing.T) {
	got := map[string]string{}
	for _, s := range ToSettings(configWithClusterServices(t)) {
		got[s.Name] = s.Spec.Value
	}
	if got["dns.upstreams"] != "217.218.127.127 217.218.155.155" || got["egress.http-proxy"] != "http://proxy.kube-system:10808" {
		t.Fatalf("settings %v", got)
	}
}

func TestValidateRejectsAnInvalidDNSOrEgressValue(t *testing.T) {
	cases := map[string]func(*platformv1.ClusterConfig){
		"spec.dns.upstreams":           func(c *platformv1.ClusterConfig) { c.Spec.DNS.Upstreams = []string{"dns.example.com"} },
		"spec.egress.httpProxy":        func(c *platformv1.ClusterConfig) { c.Spec.Egress.HTTPProxy = "proxy:3128" },
		"spec.egress.noProxy":          func(c *platformv1.ClusterConfig) { c.Spec.Egress.NoProxy = []string{"a b"} },
		"spec.egress.dns01Nameservers": func(c *platformv1.ClusterConfig) { c.Spec.Egress.DNS01Nameservers = []string{"1.1.1.1"} },
	}
	for field, mutate := range cases {
		cfg := configWithClusterServices(t)
		mutate(&cfg)
		if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), field) {
			t.Errorf("%s: error %v", field, err)
		}
	}
}

func TestValidateAcceptsDNSAndEgress(t *testing.T) {
	if err := Validate(configWithClusterServices(t)); err != nil {
		t.Fatal(err)
	}
}

func TestInstallWritesTheOVNTLSSettingOnlyWhenConfigured(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"", "true", "false"} {
		t.Run("mode="+mode, func(t *testing.T) {
			config := string(raw)
			if mode != "" {
				config = strings.Replace(config, "    fabric:\n", "    fabric:\n      ovnTLS: "+mode+"\n", 1)
			}
			path := filepath.Join(t.TempDir(), "cluster.yaml")
			if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			key := "network.ovn-tls"
			value, found := SettingValues(cfg)[key]
			if value != mode || found != (mode != "") {
				t.Fatalf("%s setting = %q, present = %v", key, value, found)
			}
			for _, setting := range ToSettings(cfg) {
				if setting.Name == key {
					if mode == "" || setting.Spec.Value != mode {
						t.Fatalf("unexpected %s setting object with value %q", key, setting.Spec.Value)
					}
					return
				}
			}
			if mode != "" {
				t.Fatalf("missing %s setting object", key)
			}
		})
	}
}

func TestVIPInManagementNetwork(t *testing.T) {
	if err := VIPInManagementNetwork("10.0.10.10", "10.0.10.0/24"); err != nil {
		t.Fatal(err)
	}
	err := VIPInManagementNetwork("10.0.20.10", "10.0.10.0/24")
	if err == nil || !strings.Contains(err.Error(), "outside the management network 10.0.10.0/24") {
		t.Fatalf("err %v", err)
	}
}

func TestNetworksOverlap(t *testing.T) {
	networks := DefaultNetworks()
	if err := networks.Overlap("x", "10.0.10.0/24"); err != nil {
		t.Fatal(err)
	}
	for _, cidr := range []string{"10.16.0.0/24", "10.0.0.0/8", "100.64.10.0/24"} {
		if err := networks.Overlap("x", cidr); err == nil || !strings.Contains(err.Error(), "spec.network.fabric") {
			t.Errorf("%s: %v", cidr, err)
		}
	}
	custom := Networks{Pod: "172.20.0.0/16", Service: "172.21.0.0/16", Join: "172.22.0.0/16"}
	if err := custom.Overlap("x", "10.16.0.0/24"); err != nil {
		t.Fatalf("the default pod network is free once another is configured: %v", err)
	}
	if err := custom.Overlap("x", "172.21.5.0/24"); err == nil || !strings.Contains(err.Error(), "service network 172.21.0.0/16") {
		t.Fatalf("err %v", err)
	}
}

func TestCustomClusterNetworksAreAccepted(t *testing.T) {
	cfg, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Spec.Network.Fabric.PodCIDR = "172.20.0.0/16"
	cfg.Spec.Network.Fabric.ServiceCIDR = "172.21.0.0/16"
	cfg.Spec.Network.Fabric.JoinCIDR = "172.22.0.0/22"
	cfg.Spec.Network.ManagementCIDR = "10.0.10.0/24"
	if err := Validate(cfg); err != nil {
		t.Fatal(err)
	}
	cluster := ToCluster(cfg)
	if cluster.Spec.PodCIDR != "172.20.0.0/16" || cluster.Spec.ServiceCIDR != "172.21.0.0/16" || cluster.Spec.JoinCIDR != "172.22.0.0/22" {
		t.Fatalf("the Cluster must record the networks: %+v", cluster.Spec)
	}
	if got := ClusterNetworksOf(cluster.Spec); got != NetworksOf(cfg) {
		t.Fatalf("networks %v, want %v", got, NetworksOf(cfg))
	}
}

func TestNetworksValidate(t *testing.T) {
	cases := map[string]struct {
		networks Networks
		want     string
	}{
		"defaults":            {DefaultNetworks(), ""},
		"service /28":         {Networks{Pod: "10.16.0.0/16", Service: "10.96.0.0/28", Join: "100.64.0.0/16"}, ""},
		"service /29":         {Networks{Pod: "10.16.0.0/16", Service: "10.96.0.0/29", Join: "100.64.0.0/16"}, "prefix length"},
		"pod /23":             {Networks{Pod: "10.16.0.0/23", Service: "10.96.0.0/12", Join: "100.64.0.0/16"}, "prefix length"},
		"join /25":            {Networks{Pod: "10.16.0.0/16", Service: "10.96.0.0/12", Join: "100.64.0.0/25"}, "prefix length"},
		"not a cidr":          {Networks{Pod: "10.16.0.0", Service: "10.96.0.0/12", Join: "100.64.0.0/16"}, "podCIDR"},
		"service in join":     {Networks{Pod: "10.16.0.0/16", Service: "100.64.0.0/16", Join: "100.64.0.0/12"}, "overlaps the service network"},
		"link-local join":     {Networks{Pod: "10.16.0.0/16", Service: "10.96.0.0/12", Join: "169.254.0.0/16"}, "link-local"},
		"loopback pod":        {Networks{Pod: "127.0.0.0/16", Service: "10.96.0.0/12", Join: "100.64.0.0/16"}, "loopback"},
		"load balancer plane": {Networks{Pod: "10.16.0.0/16", Service: "10.96.0.0/12", Join: "100.69.0.0/16"}, "network.load-balancer.cidr"},
		"tenant management":   {Networks{Pod: "100.72.0.0/16", Service: "10.96.0.0/12", Join: "100.64.0.0/16"}, "network.tenant-management.workload-cidr"},
	}
	for name, tc := range cases {
		err := tc.networks.Validate()
		if tc.want == "" && err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

func TestNetworksChangedFrom(t *testing.T) {
	if err := DefaultNetworks().ChangedFrom(ClusterNetworksOf(platformv1.ClusterSpec{})); err != nil {
		t.Fatalf("a Cluster without recorded networks has the defaults: %v", err)
	}
	custom := Networks{Pod: "172.20.0.0/16", Service: "10.96.0.0/12", Join: "100.64.0.0/16"}
	if err := custom.ChangedFrom(DefaultNetworks()); err == nil || !strings.Contains(err.Error(), "cannot change") {
		t.Fatalf("err %v", err)
	}
}

// P1: Fabric puts a provider interface into an OVS bridge, so a management
// interface on it loses the host at every ovs-ovn restart.
func TestValidateRefusesAManagementInterfaceOnAProviderInterface(t *testing.T) {
	base, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	pool := func(iface string, vlan int32, kept ...string) platformv1.ProviderNetworkSpec {
		return platformv1.ProviderNetworkSpec{Name: "public", Interface: iface, Vlan: vlan, CIDR: "91.246.31.0/24", Gateway: "91.246.31.1", VlanInterfaces: kept}
	}
	for name, tc := range map[string]struct {
		management string
		pool       platformv1.ProviderNetworkSpec
		want       string
	}{
		"same interface":               {"bond0", pool("bond0", 100), "is the interface of provider network public"},
		"vlan of the provider bond":    {"bond0.10", pool("bond0", 100), "add bond0.10 to vlanInterfaces"},
		"kept vlan of another network": {"bond0.10", pool("bond0", 100, "bond0.20"), "is not in its vlanInterfaces"},
		"parent of a provider vlan":    {"bond0", pool("bond0.100", 0), "is under bond0.100"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := *base.DeepCopy()
			cfg.Spec.Network.ManagementInterface = tc.management
			cfg.Spec.Network.Fabric.ProviderNetworks = []platformv1.ProviderNetworkSpec{tc.pool}
			err := Validate(cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "docs/network-reference.md") {
				t.Fatalf("err %v, want %q", err, tc.want)
			}
		})
	}
	for name, tc := range map[string]struct {
		management string
		pool       platformv1.ProviderNetworkSpec
	}{
		"two bonds":                  {"bond0", pool("bond1", 100)},
		"one bond with kept vlan":    {"bond0.10", pool("bond0", 100, "bond0.10")},
		"vlan of another bond":       {"bond0.10", pool("bond1", 100)},
		"no provider network at all": {"bond0", platformv1.ProviderNetworkSpec{}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := *base.DeepCopy()
			cfg.Spec.Network.ManagementInterface = tc.management
			cfg.Spec.Network.Fabric.ProviderNetworks = []platformv1.ProviderNetworkSpec{tc.pool}
			if tc.pool.Name == "" {
				cfg.Spec.Network.Fabric.ProviderNetworks = nil
			}
			if err := Validate(cfg); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestManagementProviderConflictSeesTheBondMembersOfTheHost(t *testing.T) {
	pools := []platformv1.ProviderNetworkSpec{{Name: "public", Interface: "bond1"}}
	lowers := map[string][]string{"bond1": {"eno1", "eno2"}, "mgmt10": {"bond1"}}
	if err := ManagementProviderConflict("eno1", pools, lowers); err == nil || !strings.Contains(err.Error(), "is under bond1") {
		t.Fatalf("a member of the provider bond: %v", err)
	}
	if err := ManagementProviderConflict("mgmt10", pools, lowers); err == nil || !strings.Contains(err.Error(), "sits on bond1") {
		t.Fatalf("a VLAN interface of the provider bond with another name: %v", err)
	}
	if err := ManagementProviderConflict("eno3", pools, lowers); err != nil {
		t.Fatal(err)
	}
}

// P3: storageVlan was accepted and did nothing.
func TestValidateRefusesTheDedicatedStorageVlan(t *testing.T) {
	base, err := Load(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := *base.DeepCopy()
	cfg.Spec.Network.StorageVlan = 20
	if err := Validate(cfg); err == nil || !strings.Contains(err.Error(), "not supported in this release") {
		t.Fatalf("err = %v", err)
	}
	if values := SettingValues(base); values["storage.network"] != "" {
		t.Fatalf("settings %v", values)
	}
}

func TestLoadRefusesTheRemovedMigrationVlan(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "single-node.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	changed := strings.Replace(string(raw), "  network:\n", "  network:\n    migrationVlan: 30\n", 1)
	if err := os.WriteFile(path, []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), `unknown field "migrationVlan"`) {
		t.Fatalf("err = %v", err)
	}
}
