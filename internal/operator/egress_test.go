package operator

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func certManagerBundle() release.Bundle {
	controller := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{"namespace": "cert-manager", "name": "cert-manager"},
		"spec": map[string]any{"replicas": int64(1), "template": map[string]any{"spec": map[string]any{"containers": []any{map[string]any{
			"name": "cert-manager-controller",
			"args": []any{"--v=2", "${BEDROCK_DNS01_NAMESERVERS_ARG}", "${BEDROCK_DNS01_ONLY_ARG}"},
			"env": []any{
				map[string]any{"name": "HTTP_PROXY", "value": "${BEDROCK_EGRESS_HTTP_PROXY}"},
				map[string]any{"name": "HTTPS_PROXY", "value": "${BEDROCK_EGRESS_HTTP_PROXY}"},
				map[string]any{"name": "NO_PROXY", "value": "${BEDROCK_EGRESS_NO_PROXY}"},
			},
		}}}}},
	}}
	return release.Bundle{Groups: []release.Group{{Name: "cert-manager", Objects: []*unstructured.Unstructured{controller}}}}
}

func controllerContainer(t *testing.T, rendered Rendered) (args []string, env map[string]string) {
	t.Helper()
	if len(rendered.Objects) != 1 {
		t.Fatalf("objects %d, skip %q", len(rendered.Objects), rendered.SkipReason)
	}
	containers, _, _ := unstructured.NestedSlice(rendered.Objects[0].Object, "spec", "template", "spec", "containers")
	container := containers[0].(map[string]any)
	for _, arg := range container["args"].([]any) {
		args = append(args, arg.(string))
	}
	env = map[string]string{}
	for _, item := range container["env"].([]any) {
		entry := item.(map[string]any)
		value, _ := entry["value"].(string)
		env[entry["name"].(string)] = value
	}
	return args, env
}

func TestRenderEgressWithoutSettingsSetsNoProxyAndNoNameservers(t *testing.T) {
	rendered, err := RenderEgress(AddonInput{Bundle: certManagerBundle(), Settings: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	args, env := controllerContainer(t, rendered)
	want := []string{"--v=2"}
	if strings.Join(args, " ") != strings.Join(want, " ") {
		t.Fatalf("args %v", args)
	}
	if env["HTTP_PROXY"] != "" || env["HTTPS_PROXY"] != "" || env["NO_PROXY"] != "" {
		t.Fatalf("env %v", env)
	}
}

const (
	testVIP        = "10.0.10.10"
	derivedNoProxy = "10.16.0.0/16,10.96.0.0/12,cluster.local,.cluster.local,.svc,localhost,127.0.0.1,10.0.10.10"
)

func testCluster() platformv1.Cluster {
	return platformv1.Cluster{Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: testVIP}}}
}

func TestRenderEgressKeepsClusterTrafficOffTheProxyWithAnEmptySetting(t *testing.T) {
	rendered, err := RenderEgress(AddonInput{Cluster: testCluster(), Bundle: certManagerBundle(), Settings: map[string]string{"egress.http-proxy": "http://proxy.kube-system:10808"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, env := controllerContainer(t, rendered); env["NO_PROXY"] != derivedNoProxy {
		t.Fatalf("NO_PROXY %q", env["NO_PROXY"])
	}
}

func TestRenderEgressAppliesTheProxyAndTheNameservers(t *testing.T) {
	rendered, err := RenderEgress(AddonInput{Cluster: testCluster(), Bundle: certManagerBundle(), Settings: map[string]string{
		"egress.http-proxy":             "http://proxy.kube-system:10808",
		"egress.no-proxy":               "10.0.0.0/8,.cloudyfolks.com,cluster.local,.svc",
		"letsencrypt.dns01-nameservers": "https://one.one.one.one/dns-query",
	}})
	if err != nil {
		t.Fatal(err)
	}
	args, env := controllerContainer(t, rendered)
	if !strings.Contains(strings.Join(args, " "), "--dns01-recursive-nameservers=https://one.one.one.one/dns-query --dns01-recursive-nameservers-only=true") {
		t.Fatalf("args %v", args)
	}
	if env["HTTP_PROXY"] != "http://proxy.kube-system:10808" || env["HTTPS_PROXY"] != "http://proxy.kube-system:10808" || env["NO_PROXY"] != derivedNoProxy+",10.0.0.0/8,.cloudyfolks.com" {
		t.Fatalf("env %v", env)
	}
}

func TestRenderEgressRejectsAnInvalidProxy(t *testing.T) {
	if _, err := RenderEgress(AddonInput{Bundle: certManagerBundle(), Settings: map[string]string{"egress.http-proxy": "proxy:3128"}}); err == nil || !strings.Contains(err.Error(), "egress.http-proxy") {
		t.Fatalf("error %v", err)
	}
}

func TestRenderEgressWaitsForTheReleaseObject(t *testing.T) {
	rendered, err := RenderEgress(AddonInput{Settings: map[string]string{}})
	if err != nil || rendered.SkipReason != "CertManagerNotInRelease" {
		t.Fatalf("rendered %+v, error %v", rendered, err)
	}
}

// The cert-manager controller is a control component: its replicas follow the
// controller count, and the egress addon must not apply the bundle value over
// them (it fought reconcileControlReplicas on a cluster with three controllers).
func TestRenderEgressLeavesTheControlReplicasAlone(t *testing.T) {
	rendered, err := RenderEgress(AddonInput{Bundle: certManagerBundle(), Settings: map[string]string{}})
	if err != nil {
		t.Fatal(err)
	}
	controllerContainer(t, rendered)
	if _, found, _ := unstructured.NestedFieldNoCopy(rendered.Objects[0].Object, "spec", "replicas"); found {
		t.Fatalf("the egress addon must not set the replicas: %v", rendered.Objects[0].Object["spec"])
	}
	bundle := certManagerBundle()
	if replicas, _, _ := unstructured.NestedInt64(bundle.Groups[0].Objects[0].Object, "spec", "replicas"); replicas != 1 {
		t.Fatalf("the bundle object must stay unchanged: %d", replicas)
	}
}
