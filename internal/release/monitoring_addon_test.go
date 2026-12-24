package release

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// stackObjects are the objects of the addon monitoring, in the order in which
// it applies them.
func stackObjects(bundle Bundle) []*unstructured.Unstructured {
	return bundle.Addons["monitoring"]["92.1"]
}

func scaledStack(bundle Bundle) []*unstructured.Unstructured {
	return SetControlReplicas(Bundle{Groups: []Group{{Objects: stackObjects(bundle)}}}, map[string]string{VarControlReplicas: "2"}).Groups[0].Objects
}

func TestMonitoringIsAnAddonNamedAfterItsChartLine(t *testing.T) {
	cfg, err := LoadBuildConfig("../../release/components.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range cfg.Components {
		if component.Name == "kube-prometheus-stack" {
			t.Fatal("kube-prometheus-stack is still a core component")
		}
	}
	versions := componentNamed(t, "monitoring").Versions
	if len(versions) != 1 || len(versions[0].Parts) != 2 {
		t.Fatalf("monitoring versions %+v", versions)
	}
	stack := versions[0].Parts[0]
	if stack.Name != "kube-prometheus-stack" || versions[0].Parts[1].Name != "monitoring" {
		t.Fatalf("parts %+v", versions[0].Parts)
	}
	if line := versions[0].Version + "."; !strings.HasPrefix(stack.Version, line) || !strings.HasPrefix(chartVersion(t, stack.Chart), line) {
		t.Errorf("version %s, part %s, chart %s", versions[0].Version, stack.Version, chartVersion(t, stack.Chart))
	}
}

func TestMonitoringAddonKeepsItsData(t *testing.T) {
	bundle, _ := buildReal(t, "monitoring")
	objects := bundle.Addons["monitoring"]["92.1"]
	if objectNamed(objects, "Deployment", "monitoring-metrics-server") == nil {
		t.Fatal("the addon has no metrics-server")
	}
	// The volume claims are named after these objects: another name starts on
	// empty volumes.
	for kind, name := range map[string]string{"Prometheus": "kube-prometheus-stack-prometheus", "Alertmanager": "kube-prometheus-stack-alertmanager"} {
		if objectNamed(objects, kind, name) == nil {
			t.Errorf("the addon has no %s %s", kind, name)
		}
	}
	for _, obj := range objects {
		switch obj.GetKind() {
		// The addon never applies what it would prune with the data.
		case "CustomResourceDefinition", "PersistentVolumeClaim":
			t.Errorf("the addon applies %s %s", obj.GetKind(), obj.GetName())
		case "Secret":
			if obj.GetName() == "bedrock-grafana-admin" {
				t.Error("the addon applies the Grafana password, so a prune would delete it")
			}
		case "Prometheus", "Alertmanager":
			if _, found, _ := unstructured.NestedFieldNoCopy(obj.Object, "spec", "persistentVolumeClaimRetentionPolicy"); found {
				t.Errorf("%s sets a retention of its volumes", obj.GetKind())
			}
		}
	}
	for _, group := range bundle.Groups {
		if group.Name != "crds" {
			t.Errorf("core group %s", group.Name)
		}
	}
}
