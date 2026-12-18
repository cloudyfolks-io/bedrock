package network

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// apiOVNWorld puts the Fabric workloads, their pods and a fabric-tls without
// a kept CA key on a real API server. The renewal writes the Secrets with
// merge patches, which the fake client does not check like the API server.
func apiOVNWorld(t *testing.T) *ovnWorld {
	t.Helper()
	c, _ := testEnv(t)
	ctx := context.Background()
	containers := func(name string) []corev1.Container {
		return []corev1.Container{{Name: name, Image: "fabric", Env: []corev1.EnvVar{{Name: "ENABLE_SSL", Value: "true"}}}}
	}
	template := func(app, container string) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": app}}, Spec: corev1.PodSpec{Containers: containers(container)}}
	}
	selector := func(app string) *metav1.LabelSelector {
		return &metav1.LabelSelector{MatchLabels: map[string]string{"app": app}}
	}
	central := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "ovn-central"},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](3), Selector: selector("ovn-central"), Template: template("ovn-central", "ovn-central")}}
	controller := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "fabric-controller"},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](1), Selector: selector("fabric-controller"), Template: template("fabric-controller", "fabric-controller")}}
	ovs := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "ovs-ovn"},
		Spec: appsv1.DaemonSetSpec{Selector: selector("ovs"), Template: template("ovs", "openvswitch")}}
	legacy := legacyFabricTLS(t)
	objects := []client.Object{central, controller, ovs, legacy}
	for name, app := range ovnPods {
		container := map[string]string{"ovn-central": "ovn-central", "ovs": "openvswitch", "fabric-controller": "fabric-controller"}[app]
		objects = append(objects, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: name, Labels: map[string]string{"app": app}},
			Spec: corev1.PodSpec{Containers: containers(container)}})
	}
	for _, object := range objects {
		if err := c.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, object := range objects {
			_ = c.Delete(ctx, object, client.GracePeriodSeconds(0))
		}
		_ = c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: OVNCASecretNamespace, Name: OVNCASecretName}})
	})
	central.Status = appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3}
	controller.Status = appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1}
	ovs.Status = appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3, CurrentNumberScheduled: 3}
	for _, object := range []client.Object{central, controller, ovs} {
		if err := c.Status().Update(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	for name := range ovnPods {
		pod := &corev1.Pod{}
		if err := c.Get(ctx, client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: name}, pod); err != nil {
			t.Fatal(err)
		}
		pod.Status.Phase = corev1.PodRunning
		if err := c.Status().Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
	}
	w := &ovnWorld{t: t, c: c, now: ovnEpoch, loaded: map[string]map[string][]byte{}, down: map[string]bool{}}
	w.sync()
	return w
}

func TestEnvtestTheOVNCARotationRunsAgainstTheAPIServer(t *testing.T) {
	w := apiOVNWorld(t)
	oldKey := string(w.fabricTLS()["key"])
	w.tick()
	if w.phase() != OVNRotationTrustBoth {
		t.Fatalf("phase %q", w.phase())
	}
	for _, next := range []string{OVNRotationNewLeaf, OVNRotationNewCAOnly, ""} {
		w.tick() // writes fabric-tls
		w.tick()
		if w.phase() == next {
			t.Fatal("moved on before the members loaded the files")
		}
		w.sync()
		w.talk()
		w.tick()
		if w.phase() != next {
			t.Fatalf("phase %q, want %q", w.phase(), next)
		}
	}
	state, _ := ReadOVNTLSState(context.Background(), w.c)
	if !state.Kept || len(state.CAs) != 1 || string(w.fabricTLS()["key"]) == oldKey {
		t.Fatalf("the cluster ends on the new CA with its key kept: %+v", state)
	}
	if err := validateOVNTLSSecret(corev1.Secret{Data: w.fabricTLS()}, w.now); err != nil {
		t.Fatal(err)
	}
	ca, _ := w.secret(OVNCASecretNamespace, OVNCASecretName)
	if _, found := ca.Annotations[AnnotationOVNCARotationStarted]; found {
		t.Fatal("the rotation annotations go away at the end")
	}
	// Ten months on: the certificate is renewed from the kept CA.
	w.now = w.now.Add(OVNLeafLifetime - OVNLeafRenewBefore + time.Hour)
	before := string(w.fabricTLS()["cert"])
	w.tick()
	if string(w.fabricTLS()["cert"]) == before {
		t.Fatal("the certificate is renewed")
	}
}
