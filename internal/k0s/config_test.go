package k0s

import (
	"reflect"
	"strings"
	"testing"

	sigyaml "sigs.k8s.io/yaml"
)

func TestRenderConfig(t *testing.T) {
	raw, err := RenderConfig(Config{VIP: "10.0.10.10", SANs: []string{"10.0.10.10", "api.lab.example"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12"})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)
	api := spec["api"].(map[string]any)
	if api["externalAddress"] != "10.0.10.10" || api["address"] != nil {
		t.Fatalf("api %v", api)
	}
	network := spec["network"].(map[string]any)
	if network["provider"] != "custom" || network["podCIDR"] != "10.16.0.0/16" {
		t.Fatalf("network %v", network)
	}
	if !strings.Contains(string(raw), "kind: ClusterConfig") || !strings.Contains(string(raw), "node-monitor-grace-period") {
		t.Fatalf("raw %s", raw)
	}
}

func TestRenderConfigMergesAPIExtraArgs(t *testing.T) {
	raw, err := RenderConfig(Config{VIP: "10.0.10.10", SANs: []string{"10.0.10.10"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12", APIExtraArgs: map[string]string{"authentication-config": "/etc/bedrock/authn/authentication.yaml", "authentication-token-webhook-cache-ttl": "30s"}})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	args := doc["spec"].(map[string]any)["api"].(map[string]any)["extraArgs"].(map[string]any)
	want := map[string]any{
		"default-not-ready-toleration-seconds":   "30",
		"default-unreachable-toleration-seconds": "30",
		"authentication-config":                  "/etc/bedrock/authn/authentication.yaml",
		"authentication-token-webhook-cache-ttl": "30s",
	}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("extraArgs %v", args)
	}
	plain, err := RenderConfig(Config{VIP: "10.0.10.10", PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "authentication") {
		t.Fatalf("no authn flags without APIExtraArgs: %s", plain)
	}
}

func TestAPIExtraArg(t *testing.T) {
	withArg, err := RenderConfig(Config{APIExtraArgs: map[string]string{"encryption-provider-config": "/x"}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := APIExtraArg(withArg, "encryption-provider-config")
	if err != nil || got != "/x" {
		t.Fatalf("got %q err %v", got, err)
	}
	plain, err := RenderConfig(Config{})
	if err != nil {
		t.Fatal(err)
	}
	got, err = APIExtraArg(plain, "encryption-provider-config")
	if err != nil || got != "" {
		t.Fatalf("got %q err %v", got, err)
	}
	if _, err := APIExtraArg([]byte("{"), "encryption-provider-config"); err == nil {
		t.Fatal("want parse error")
	}
}

func TestRenderConfigScopesNodePorts(t *testing.T) {
	raw, err := RenderConfig(Config{PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12", NodePortAddresses: []string{"10.0.10.0/24"}})
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"mode":               "iptables",
		"nodePortAddresses":  []any{"10.0.10.0/24"},
		"metricsBindAddress": "0.0.0.0:10249",
		"healthzBindAddress": "0.0.0.0:10256",
	}
	got := doc["spec"].(map[string]any)["network"].(map[string]any)["kubeProxy"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("kubeProxy %v", got)
	}
}

func TestRenderConfigLeavesKubeProxyAloneWithoutNodePortAddresses(t *testing.T) {
	raw, err := RenderConfig(Config{PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "kubeProxy") {
		t.Fatalf("raw %s", raw)
	}
}

func TestRenderConfigAdvertisesTheManagementAddress(t *testing.T) {
	raw, err := RenderConfig(Config{VIP: "10.0.10.10", Address: "10.0.10.11", SANs: []string{"10.0.10.10"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12"})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Spec struct {
			API struct {
				Address         string `json:"address"`
				ExternalAddress string `json:"externalAddress"`
			} `json:"api"`
			Storage struct {
				Type string `json:"type"`
				Etcd struct {
					PeerAddress string `json:"peerAddress"`
				} `json:"etcd"`
			} `json:"storage"`
		} `json:"spec"`
	}
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Spec.API.Address != "10.0.10.11" || doc.Spec.API.ExternalAddress != "10.0.10.10" || doc.Spec.Storage.Type != "etcd" || doc.Spec.Storage.Etcd.PeerAddress != "10.0.10.11" {
		t.Fatalf("the API server and etcd must advertise the management address:\n%s", raw)
	}
}

func TestWithNodeAddressKeepsTheClusterConfig(t *testing.T) {
	cluster, err := RenderConfig(Config{VIP: "10.0.10.10", Address: "10.0.10.11", SANs: []string{"10.0.10.10"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12", APIExtraArgs: map[string]string{"encryption-provider-config": "/etc/bedrock/encryption/encryption.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := WithNodeAddress(cluster, "10.0.10.12")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	spec := doc["spec"].(map[string]any)
	api := spec["api"].(map[string]any)
	etcd := spec["storage"].(map[string]any)["etcd"].(map[string]any)
	if api["address"] != "10.0.10.12" || etcd["peerAddress"] != "10.0.10.12" || api["externalAddress"] != "10.0.10.10" {
		t.Fatalf("a joining controller advertises its own address:\n%s", raw)
	}
	if named, _ := APIExtraArg(raw, "encryption-provider-config"); named != "/etc/bedrock/encryption/encryption.yaml" {
		t.Fatalf("the cluster config must stay:\n%s", raw)
	}
	if _, err := WithNodeAddress([]byte("apiVersion: k0s.k0sproject.io/v1beta1\nkind: ClusterConfig\n"), "10.0.10.12"); err != nil {
		t.Fatalf("a config without spec: %v", err)
	}
}
