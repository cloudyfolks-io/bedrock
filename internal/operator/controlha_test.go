package operator

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func haDeployment(namespace, name string) *appsv1.Deployment {
	one := int32(1)
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: appsv1.DeploymentSpec{Replicas: &one}}
}

func haNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"bedrock.cloudyfolks.io/role-control-plane": "true"}}}
}

func replicasOfDeployment(t *testing.T, c client.Client, namespace, name string) int32 {
	t.Helper()
	var deployment appsv1.Deployment
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &deployment); err != nil {
		t.Fatal(err)
	}
	return *deployment.Spec.Replicas
}

func TestControlReplicasFollowTheControllerCount(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().WithObjects(haDeployment("bedrock-system", "bedrock-operator"), haDeployment("cert-manager", "cert-manager-webhook"), haNode("n1")).Build()
	if err := reconcileControlReplicas(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := replicasOfDeployment(t, c, "bedrock-system", "bedrock-operator"); got != 1 {
		t.Fatalf("single node: %d replicas", got)
	}
	for _, name := range []string{"n2", "n3"} {
		if err := c.Create(ctx, haNode(name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := reconcileControlReplicas(ctx, c); err != nil {
		t.Fatal(err)
	}
	if replicasOfDeployment(t, c, "bedrock-system", "bedrock-operator") != 2 || replicasOfDeployment(t, c, "cert-manager", "cert-manager-webhook") != 2 {
		t.Fatal("three controllers must scale the control components to 2")
	}
	if err := c.Delete(ctx, haNode("n3")); err != nil {
		t.Fatal(err)
	}
	if err := reconcileControlReplicas(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got := replicasOfDeployment(t, c, "bedrock-system", "bedrock-operator"); got != 1 {
		t.Fatalf("back to two controllers: %d replicas", got)
	}
}

func TestStatusCollectorExportsOnlyOnTheLeader(t *testing.T) {
	elected := make(chan struct{})
	collector := statusCollector{elected: elected}
	if collector.leading() {
		t.Fatal("a standby replica must not export")
	}
	close(elected)
	if !collector.leading() {
		t.Fatal("the leader must export")
	}
}
