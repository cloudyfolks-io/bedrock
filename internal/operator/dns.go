package operator

import (
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	bedrockconfig "github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	dnsGroup        = "coredns"
	dnsNamespace    = "kube-system"
	dnsName         = "coredns"
	keyDNSUpstreams = "dns.upstreams"
	maxDNSReplicas  = 2
)

var dnsAddon = Addon{Name: "dns", Condition: platformv1.ConditionDNSReady, Render: RenderDNS}

func RenderDNS(in AddonInput) (Rendered, error) {
	if err := validateSettings(in.Settings, keyDNSUpstreams); err != nil {
		return Rendered{}, err
	}
	config, found, err := bundleObject(in.Bundle, dnsGroup, configMapGVK, client.ObjectKey{Namespace: dnsNamespace, Name: dnsName}, release.SettingVars(in.Settings, in.Cluster.Spec.API.VIP, bedrockconfig.ClusterNetworksOf(in.Cluster.Spec)))
	if err != nil {
		return Rendered{}, err
	}
	if !found {
		return Rendered{SkipReason: "DNSNotInRelease", SkipMessage: fmt.Sprintf("ConfigMap %s/%s is not in the release", dnsNamespace, dnsName)}, nil
	}
	probe := Probe{GVK: deploymentGVK, Key: client.ObjectKey{Namespace: dnsNamespace, Name: dnsName}, Gate: release.DefaultGate}
	return Rendered{Objects: []*unstructured.Unstructured{config, dnsReplicas(len(in.Hosts))}, Probes: []Probe{probe}}, nil
}

func dnsReplicas(hosts int) *unstructured.Unstructured {
	replicas := int64(min(max(hosts, 1), maxDNSReplicas))
	return object("apps/v1", "Deployment", dnsNamespace, dnsName, map[string]any{"replicas": replicas})
}
