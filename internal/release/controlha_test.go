package release

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func deploymentObject(namespace, name string, replicas int64) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "Deployment", "spec": map[string]any{"replicas": replicas}}}
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func replicasOf(t *testing.T, obj *unstructured.Unstructured) int64 {
	t.Helper()
	replicas, found, err := unstructured.NestedInt64(obj.Object, "spec", "replicas")
	if err != nil || !found {
		t.Fatalf("%s: replicas %v %v", obj.GetName(), found, err)
	}
	return replicas
}

func TestControlReplicasNeedThreeControllers(t *testing.T) {
	for controllers, want := range map[int]int{0: 1, 1: 1, 2: 1, 3: 2, 5: 2} {
		if got := ControlReplicas(controllers); got != want {
			t.Errorf("%d controllers: %d replicas, want %d", controllers, got, want)
		}
	}
}

func TestSetControlReplicasScalesOnlyTheLeaderElectedComponents(t *testing.T) {
	operator := deploymentObject(SystemNamespace, "bedrock-operator", 1)
	webhook := deploymentObject("cert-manager", "cert-manager-webhook", 1)
	other := deploymentObject(SystemNamespace, "bedrock-authn", 2)
	bundle := Bundle{Groups: []Group{{Name: "bedrock", Objects: []*unstructured.Unstructured{operator, other}}, {Name: "cert-manager", Objects: []*unstructured.Unstructured{webhook}}}}
	scaled := SetControlReplicas(bundle, map[string]string{VarControlReplicas: "2"})
	if replicasOf(t, scaled.Groups[0].Objects[0]) != 2 || replicasOf(t, scaled.Groups[1].Objects[0]) != 2 {
		t.Fatal("the control components must get 2 replicas")
	}
	if replicasOf(t, scaled.Groups[0].Objects[1]) != 2 || scaled.Groups[0].Objects[1] != other {
		t.Fatal("other Deployments must stay as they are")
	}
	if replicasOf(t, operator) != 1 {
		t.Fatal("the input bundle must not change")
	}
	same := SetControlReplicas(bundle, map[string]string{})
	if replicasOf(t, same.Groups[0].Objects[0]) != 1 {
		t.Fatal("without the var the bundle keeps its replicas")
	}
}

func controlNode(name string, controller bool) *corev1.Node {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{}}}
	if controller {
		node.Labels[controlPlaneRoleLabel] = "true"
	}
	return node
}

func TestVarsCountTheControllers(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{controlNode("n1", true), controlNode("n2", true), controlNode("w1", false)}
	vars, err := Vars(ctx, fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), "10.0.0.250")
	if err != nil {
		t.Fatal(err)
	}
	if vars[VarControlReplicas] != "1" {
		t.Fatalf("two controllers: %q", vars[VarControlReplicas])
	}
	objects = append(objects, controlNode("n3", true))
	vars, err = Vars(ctx, fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), "10.0.0.250")
	if err != nil {
		t.Fatal(err)
	}
	if vars[VarControlReplicas] != "2" {
		t.Fatalf("three controllers: %q", vars[VarControlReplicas])
	}
}

func TestOperatorHasABudgetThatNeverBlocksADrainAndSpreadsOverHosts(t *testing.T) {
	objects, err := loadObjects(os.DirFS("../.."), "manifests/90-bedrock", "bedrock")
	if err != nil {
		t.Fatal(err)
	}
	budget := objectNamed(objects, "PodDisruptionBudget", "bedrock-operator")
	if budget == nil {
		t.Fatal("missing PodDisruptionBudget bedrock-operator")
	}
	spec := budget.Object["spec"].(map[string]any)
	if spec["maxUnavailable"] != int64(1) || spec["unhealthyPodEvictionPolicy"] != "AlwaysAllow" || spec["minAvailable"] != nil {
		t.Fatalf("budget %v: a single replica must stay evictable", spec)
	}
	deployment := objectNamed(objects, "Deployment", "bedrock-operator")
	terms, _, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
	if len(terms) != 1 {
		t.Fatalf("anti-affinity %v", terms)
	}
	term := terms[0].(map[string]any)["podAffinityTerm"].(map[string]any)
	if term["topologyKey"] != "kubernetes.io/hostname" {
		t.Fatalf("term %v", term)
	}
}

func TestCertManagerRendersBudgetsAndScalesWithTheControllers(t *testing.T) {
	bundle, _ := buildReal(t, "cert-manager")
	objects := groupObjects(bundle, "cert-manager")
	for _, name := range []string{"cert-manager", "cert-manager-webhook", "cert-manager-cainjector"} {
		budget := objectNamed(objects, "PodDisruptionBudget", name)
		if budget == nil {
			t.Errorf("missing PodDisruptionBudget %s", name)
			continue
		}
		spec := budget.Object["spec"].(map[string]any)
		if spec["maxUnavailable"] != int64(1) || spec["unhealthyPodEvictionPolicy"] != "AlwaysAllow" || spec["minAvailable"] != nil {
			t.Errorf("%s budget %v", name, spec)
		}
		deployment := objectNamed(objects, "Deployment", name)
		if deployment == nil {
			t.Errorf("missing Deployment %s", name)
			continue
		}
		if _, found, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution"); !found {
			t.Errorf("%s has no anti-affinity", name)
		}
	}
	scaled := SetControlReplicas(bundle, map[string]string{VarControlReplicas: "2"})
	for _, name := range []string{"cert-manager", "cert-manager-webhook", "cert-manager-cainjector"} {
		if deployment := objectNamed(groupObjects(scaled, "cert-manager"), "Deployment", name); deployment == nil || replicasOf(t, deployment) != 2 {
			t.Errorf("%s did not scale", name)
		}
	}
}

func TestSetControlReplicasScalesPrometheusAndAlertmanager(t *testing.T) {
	prometheus := deploymentObject("monitoring", "kube-prometheus-stack-prometheus", 1)
	prometheus.SetKind(KindPrometheus)
	alertmanager := deploymentObject("monitoring", "kube-prometheus-stack-alertmanager", 1)
	alertmanager.SetKind(KindAlertmanager)
	lookalike := deploymentObject("monitoring", "kube-prometheus-stack-prometheus", 1)
	bundle := Bundle{Groups: []Group{{Name: "kube-prometheus-stack", Objects: []*unstructured.Unstructured{prometheus, alertmanager, lookalike}}}}
	scaled := SetControlReplicas(bundle, map[string]string{VarControlReplicas: "2"})
	objects := scaled.Groups[0].Objects
	if replicasOf(t, objects[0]) != 2 || replicasOf(t, objects[1]) != 2 {
		t.Fatal("Prometheus and Alertmanager must get 2 replicas")
	}
	if replicasOf(t, objects[2]) != 1 {
		t.Fatal("a Deployment with the name of the Prometheus is not a control component")
	}
}

func maxUnavailableBudget(t *testing.T, objects []*unstructured.Unstructured, name string) map[string]any {
	t.Helper()
	budget := objectNamed(objects, "PodDisruptionBudget", name)
	if budget == nil {
		t.Fatalf("missing PodDisruptionBudget %s", name)
	}
	spec := budget.Object["spec"].(map[string]any)
	if spec["maxUnavailable"] != int64(1) || spec["unhealthyPodEvictionPolicy"] != "AlwaysAllow" || spec["minAvailable"] != nil {
		t.Fatalf("%s budget %v: a single replica must stay evictable", name, spec)
	}
	return spec
}

func TestPrometheusAndAlertmanagerHaveBudgetsAndSpreadOverHosts(t *testing.T) {
	bundle, _ := buildStack(t)
	objects := groupObjects(bundle, "kube-prometheus-stack")
	for _, budget := range []struct{ name, selects string }{
		{"kube-prometheus-stack-prometheus", "prometheus"},
		{"kube-prometheus-stack-alertmanager", "alertmanager"},
	} {
		spec := maxUnavailableBudget(t, objects, budget.name)
		if labels, _, _ := unstructured.NestedStringMap(spec, "selector", "matchLabels"); labels["app.kubernetes.io/name"] != budget.selects {
			t.Errorf("%s budget selects %v", budget.name, labels)
		}
	}
	for _, kind := range []string{KindPrometheus, KindAlertmanager} {
		var cr *unstructured.Unstructured
		for _, obj := range objects {
			if obj.GetKind() == kind {
				cr = obj
			}
		}
		if cr == nil {
			t.Fatalf("missing %s", kind)
		}
		if !slices.Contains(ControlComponents, ControlComponent{kind, cr.GetNamespace(), cr.GetName()}) {
			t.Errorf("%s %s/%s is not a control component: the operator would not scale it", kind, cr.GetNamespace(), cr.GetName())
		}
		terms, _, _ := unstructured.NestedSlice(cr.Object, "spec", "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution")
		if len(terms) != 1 || terms[0].(map[string]any)["podAffinityTerm"].(map[string]any)["topologyKey"] != "kubernetes.io/hostname" {
			t.Errorf("%s anti-affinity %v", kind, terms)
		}
	}
	service := objectNamed(objects, "Service", "kube-prometheus-stack-prometheus")
	if affinity, _, _ := unstructured.NestedString(service.Object, "spec", "sessionAffinity"); affinity != "ClientIP" {
		t.Errorf("a client must stay on one Prometheus replica, sessionAffinity %q", affinity)
	}
	scaled := SetControlReplicas(bundle, map[string]string{VarControlReplicas: "2"})
	if replicasOf(t, objectNamed(groupObjects(scaled, "kube-prometheus-stack"), KindPrometheus, "kube-prometheus-stack-prometheus")) != 2 {
		t.Error("Prometheus did not scale")
	}
}

// The Alertmanager replicas gossip on port 9094 (TCP and UDP). No policy in
// the monitoring namespace may select them, or the policy has to allow it.
func TestNoNetworkPolicyCutsTheAlertmanagerGossip(t *testing.T) {
	bundle, _ := buildStack(t)
	alertmanager := map[string]string{"app.kubernetes.io/name": "alertmanager", "alertmanager": "kube-prometheus-stack-alertmanager"}
	for _, obj := range groupObjects(bundle, "kube-prometheus-stack") {
		if obj.GetKind() != "NetworkPolicy" {
			continue
		}
		selector, _, _ := unstructured.NestedMap(obj.Object, "spec", "podSelector")
		raw, err := json.Marshal(selector)
		if err != nil {
			t.Fatal(err)
		}
		var parsed metav1.LabelSelector
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		matcher, err := metav1.LabelSelectorAsSelector(&parsed)
		if err != nil {
			t.Fatal(err)
		}
		if matcher.Matches(labels.Set(alertmanager)) {
			t.Errorf("NetworkPolicy %s selects the Alertmanager pods: allow port 9094 between them", obj.GetName())
		}
	}
}

func TestMetricsServerHasABudgetAndSpreadsOverHosts(t *testing.T) {
	bundle, _ := buildReal(t, "monitoring")
	objects := groupObjects(bundle, "monitoring")
	maxUnavailableBudget(t, objects, "monitoring-metrics-server")
	deployment := objectNamed(objects, "Deployment", "monitoring-metrics-server")
	if deployment == nil || deployment.GetNamespace() != "kube-system" {
		t.Fatal("missing Deployment kube-system/monitoring-metrics-server")
	}
	if !slices.Contains(ControlComponents, ControlComponent{KindDeployment, deployment.GetNamespace(), deployment.GetName()}) {
		t.Fatal("the rendered metrics-server Deployment is not a control component")
	}
	if _, found, _ := unstructured.NestedSlice(deployment.Object, "spec", "template", "spec", "affinity", "podAntiAffinity", "preferredDuringSchedulingIgnoredDuringExecution"); !found {
		t.Error("metrics-server has no anti-affinity")
	}
	scaled := SetControlReplicas(bundle, map[string]string{VarControlReplicas: "2"})
	if replicasOf(t, objectNamed(groupObjects(scaled, "monitoring"), "Deployment", "monitoring-metrics-server")) != 2 {
		t.Error("metrics-server did not scale")
	}
}

func TestCDIHasBudgetsAndTheOperatorSpreadsOverHosts(t *testing.T) {
	objects, err := loadObjects(os.DirFS("../.."), "manifests/50-kubevirt", "kubevirt")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cdi-operator", "cdi-deployment", "cdi-apiserver", "cdi-uploadproxy"} {
		budget := objectNamed(objects, "PodDisruptionBudget", name)
		if budget == nil || budget.GetNamespace() != "cdi" {
			t.Fatalf("missing PodDisruptionBudget cdi/%s", name)
		}
		maxUnavailableBudget(t, objects, name)
	}
	operator := objectNamed(objects, "Deployment", "cdi-operator")
	if !slices.Contains(ControlComponents, ControlComponent{KindDeployment, operator.GetNamespace(), operator.GetName()}) {
		t.Fatal("cdi-operator is not a control component")
	}
	affinity, _, _ := unstructured.NestedMap(operator.Object, "spec", "template", "spec", "affinity")
	if _, together := affinity["podAffinity"]; together {
		t.Fatal("the cdi-operator replicas must not prefer the same host")
	}
	if _, apart := affinity["podAntiAffinity"]; !apart {
		t.Fatalf("cdi-operator affinity %v", affinity)
	}
}

// The Rook and nmstate operators run without leader election: a second
// replica would reconcile next to the first. They stay at 1 replica.
func TestOperatorsWithoutLeaderElectionKeepOneReplica(t *testing.T) {
	for _, component := range ControlComponents {
		if component.Name == "rook-ceph-operator" || component.Name == "nmstate-operator" {
			t.Errorf("%s has no leader election and must not be a control component", component.Name)
		}
	}
	objects, err := loadObjects(os.DirFS("../.."), "manifests/30-nmstate", "nmstate")
	if err != nil {
		t.Fatal(err)
	}
	if replicasOf(t, objectNamed(objects, "Deployment", "nmstate-operator")) != 1 {
		t.Error("nmstate-operator must keep 1 replica")
	}
}
