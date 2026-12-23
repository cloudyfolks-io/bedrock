package forward

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

func TestTheAlertsAskForMetricsThatExist(t *testing.T) {
	const dir = "../../../manifests/71-kube-prometheus-stack/"
	rules, err := os.ReadFile(dir + "44-audit-export-alerts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f, err := New(Config{Dir: t.TempDir(), StateFile: t.TempDir() + "/position.json", URL: "https://receiver.example"})
	if err != nil {
		t.Fatal(err)
	}
	families, err := f.Gatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var exported []string
	for _, family := range families {
		exported = append(exported, family.GetName())
	}
	asked := regexp.MustCompile(`bedrock_audit_forward_[a-z_]+`).FindAllString(string(rules), -1)
	if len(asked) == 0 {
		t.Fatal("no alert reads the forwarder")
	}
	for _, name := range asked {
		if !slices.Contains(exported, name) {
			t.Errorf("no metric %s", name)
		}
	}
	monitor, err := os.ReadFile(dir + "09-bedrock-audit-forward-podmonitor.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"app: bedrock-audit-forward", "replacement: bedrock-audit-forward", "port: metrics"} {
		if !regexp.MustCompile(want).Match(monitor) {
			t.Errorf("the PodMonitor lacks %q", want)
		}
	}
}
