package release

import (
	"context"
	"os"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
