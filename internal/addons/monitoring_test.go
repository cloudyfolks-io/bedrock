package addons

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

var (
	prometheusGVK   = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Prometheus"}
	alertmanagerGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Alertmanager"}
	apiServiceGVK   = schema.GroupVersionKind{Group: "apiregistration.k8s.io", Version: "v1", Kind: "APIService"}
)

const testJoinCIDR = "172.22.0.0/22"

// monitoringFixture is a fixture with the addon monitoring on a cluster with
// its own join network.
func monitoringFixture(t *testing.T) (*Reconciler, client.Client) {
	t.Helper()
	r, c := newFixture(t)
	ctx := context.Background()
	if err := c.DeleteAllOf(ctx, &platformv1.Cluster{}); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.250"}, JoinCIDR: testJoinCIDR}}
	if err := c.Create(ctx, cluster); err != nil {
		t.Fatal(err)
	}
	setClusterVersion(t, c, testBundle.Spec.Version)
	t.Cleanup(func() { removeMonitoring(t, c) })
	createAddon(t, c, Monitoring, true, "")
	return r, c
}

// removeMonitoring removes what resetEnv leaves: a later test must not see the
// stack, and the APIService has no server behind it.
func removeMonitoring(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	for _, obj := range testBundle.AddonObjects(Monitoring) {
		if obj.GetKind() != "Namespace" {
			_ = c.Delete(ctx, obj.DeepCopy())
		}
	}
	for _, name := range []string{"prometheus-kube-prometheus-stack-prometheus", "alertmanager-kube-prometheus-stack-alertmanager"} {
		_ = c.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: monitoringNamespace, Name: name}})
	}
	_ = c.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: monitoringNamespace, Name: grafanaAdminSecret}})
}

func liveOf(t *testing.T, c client.Client, gvk schema.GroupVersionKind, namespace, name string) *unstructured.Unstructured {
	t.Helper()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, live); err != nil {
		t.Fatal(err)
	}
	return live
}

// The Grafana password exists before Grafana does, and the policy of the
// metrics readers gets the join network of this cluster.
func TestMonitoringIsAppliedWithItsPasswordAndNetworks(t *testing.T) {
	r, c := monitoringFixture(t)
	withoutSecret := false
	watched, err := client.NewWithWatch(testConfig, client.Options{Scheme: testScheme})
	if err != nil {
		t.Fatal(err)
	}
	r.Client = interceptor.NewClient(watched, interceptor.Funcs{
		Apply: func(ctx context.Context, w client.WithWatch, config runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			if object, ok := config.(interface{ GetName() string }); ok && object.GetName() == "kube-prometheus-stack-grafana" {
				withoutSecret = withoutSecret || !exists(c, &corev1.Secret{}, monitoringNamespace, grafanaAdminSecret)
			}
			return w.Apply(ctx, config, opts...)
		},
	})
	runReconcile(t, r, Monitoring)
	if !exists(c, &appsv1.Deployment{}, monitoringNamespace, "kube-prometheus-stack-grafana") {
		t.Fatalf("Grafana is not applied: %+v", condition(t, c, Monitoring, "Ready"))
	}
	if withoutSecret || !exists(c, &corev1.Secret{}, monitoringNamespace, grafanaAdminSecret) {
		t.Error("Grafana was applied before its password")
	}
	var policy networkingv1.NetworkPolicy
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: monitoringNamespace, Name: "bedrock-metrics-readers"}, &policy); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(policy.Spec.Ingress[0].From, func(peer networkingv1.NetworkPolicyPeer) bool {
		return peer.IPBlock != nil && peer.IPBlock.CIDR == testJoinCIDR
	}) {
		t.Errorf("the readers %+v lack the join network", policy.Spec.Ingress[0].From)
	}
	inventory, err := readInventory(context.Background(), c, Monitoring)
	if err != nil {
		t.Fatal(err)
	}
	for ref := range inventory {
		if ref.Kind == "Secret" && ref.Name == grafanaAdminSecret || ref.Kind == "PersistentVolumeClaim" || ref.Kind == "CustomResourceDefinition" {
			t.Errorf("a prune could delete %s %s", ref.Kind, ref.Name)
		}
	}
	addon := getAddon(t, c, Monitoring)
	if controllerutil.ContainsFinalizer(&addon, Finalizer) {
		t.Error("a required addon has no finalizer")
	}
}

func TestMonitoringKeepsTwoReplicasWithThreeControllers(t *testing.T) {
	r, c := monitoringFixture(t)
	ctx := context.Background()
	for _, name := range []string{"c1", "c2", "c3"} {
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"bedrock.cloudyfolks.io/role-control-plane": "true"}}}
		if err := c.Create(ctx, node); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		runReconcile(t, r, Monitoring)
		for gvk, name := range map[schema.GroupVersionKind]string{prometheusGVK: "kube-prometheus-stack-prometheus", alertmanagerGVK: "kube-prometheus-stack-alertmanager"} {
			replicas, _, _ := unstructured.NestedInt64(liveOf(t, c, gvk, monitoringNamespace, name).Object, "spec", "replicas")
			if replicas != 2 {
				t.Errorf("%s has %d replicas", gvk.Kind, replicas)
			}
		}
		var server appsv1.Deployment
		if err := c.Get(ctx, client.ObjectKey{Namespace: "kube-system", Name: "monitoring-metrics-server"}, &server); err != nil {
			t.Fatal(err)
		}
		if *server.Spec.Replicas != 2 {
			t.Errorf("metrics-server has %d replicas", *server.Spec.Replicas)
		}
	}
}

// statefulSetOf plays the Prometheus operator.
func statefulSetOf(t *testing.T, c client.Client, container, object, image string) {
	t.Helper()
	ctx := context.Background()
	replicas := int32(1)
	labels := map[string]string{"app": object}
	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: monitoringNamespace, Name: container + "-" + object},
		Spec: appsv1.StatefulSetSpec{Replicas: &replicas, Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: container, Image: image}}},
		}},
	}
	if err := c.Create(ctx, set); err != nil {
		t.Fatal(err)
	}
	set.Status = appsv1.StatefulSetStatus{ObservedGeneration: set.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(ctx, set); err != nil {
		t.Fatal(err)
	}
}

func markAllReady(t *testing.T, c client.Client) {
	t.Helper()
	ctx := context.Background()
	for _, obj := range testBundle.AddonObjects(Monitoring) {
		key := client.ObjectKey{Namespace: obj.GetNamespace(), Name: obj.GetName()}
		switch obj.GetKind() {
		case "Deployment":
			var live appsv1.Deployment
			if err := c.Get(ctx, key, &live); err != nil {
				t.Fatal(err)
			}
			n := *live.Spec.Replicas
			live.Status = appsv1.DeploymentStatus{ObservedGeneration: live.Generation, Replicas: n, ReadyReplicas: n, UpdatedReplicas: n, AvailableReplicas: n}
			if err := c.Status().Update(ctx, &live); err != nil {
				t.Fatal(err)
			}
		case "DaemonSet":
			var live appsv1.DaemonSet
			if err := c.Get(ctx, key, &live); err != nil {
				t.Fatal(err)
			}
			live.Status = appsv1.DaemonSetStatus{ObservedGeneration: live.Generation, DesiredNumberScheduled: 1, NumberReady: 1, UpdatedNumberScheduled: 1}
			if err := c.Status().Update(ctx, &live); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// The Prometheus operator makes the StatefulSets, so the version is installed
// only when they run the images of the applied objects.
func TestMonitoringIsInstalledWhenPrometheusAndAlertmanagerRunItsImages(t *testing.T) {
	r, c := monitoringFixture(t)
	runReconcile(t, r, Monitoring)
	markAllReady(t, c)
	image := func(gvk schema.GroupVersionKind, name string) string {
		image, _, _ := unstructured.NestedString(liveOf(t, c, gvk, monitoringNamespace, name).Object, "spec", "image")
		return image
	}
	notInstalled := func(step string) {
		t.Helper()
		runReconcile(t, r, Monitoring)
		if version := getAddon(t, c, Monitoring).Status.Version; version != "" {
			t.Fatalf("%s: version %q is installed", step, version)
		}
	}
	notInstalled("no StatefulSets")
	statefulSetOf(t, c, "prometheus", "kube-prometheus-stack-prometheus", "example.test/prometheus:old")
	statefulSetOf(t, c, "alertmanager", "kube-prometheus-stack-alertmanager", image(alertmanagerGVK, "kube-prometheus-stack-alertmanager"))
	notInstalled("an old Prometheus")
	var set appsv1.StatefulSet
	key := client.ObjectKey{Namespace: monitoringNamespace, Name: "prometheus-kube-prometheus-stack-prometheus"}
	if err := c.Get(context.Background(), key, &set); err != nil {
		t.Fatal(err)
	}
	set.Spec.Template.Spec.Containers[0].Image = image(prometheusGVK, "kube-prometheus-stack-prometheus")
	if err := c.Update(context.Background(), &set); err != nil {
		t.Fatal(err)
	}
	notInstalled("a Prometheus that rolls")
	set.Status = appsv1.StatefulSetStatus{ObservedGeneration: set.Generation, Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1}
	if err := c.Status().Update(context.Background(), &set); err != nil {
		t.Fatal(err)
	}
	runReconcile(t, r, Monitoring)
	if version := getAddon(t, c, Monitoring).Status.Version; version != "92.1" {
		t.Fatalf("version %q: %+v", version, condition(t, c, Monitoring, "Ready"))
	}
}

// without is the release with a monitoring version that lacks the objects of
// one kind.
func without(kind string) release.Bundle {
	bundle := testBundle
	bundle.Addons = maps.Clone(testBundle.Addons)
	versions := map[string][]*unstructured.Unstructured{}
	for version, objects := range testBundle.Addons[Monitoring] {
		versions[version] = slices.DeleteFunc(slices.Clone(objects), func(obj *unstructured.Unstructured) bool { return obj.GetKind() == kind })
	}
	bundle.Addons[Monitoring] = versions
	return bundle
}

func TestMonitoringVersionWithoutItsStackIsNotApplied(t *testing.T) {
	for _, kind := range []string{"Prometheus", "Alertmanager"} {
		t.Run(kind, func(t *testing.T) {
			r, c := monitoringFixture(t)
			runReconcile(t, r, Monitoring)
			r.Bundle = without(kind)
			runReconcile(t, r, Monitoring)
			ready := condition(t, c, Monitoring, "Ready")
			if ready.Reason != "RenderFailed" || !strings.Contains(ready.Message, "renders no "+kind) {
				t.Errorf("Ready %+v", ready)
			}
			liveOf(t, c, prometheusGVK, monitoringNamespace, "kube-prometheus-stack-prometheus")
			liveOf(t, c, alertmanagerGVK, monitoringNamespace, "kube-prometheus-stack-alertmanager")
		})
	}
}

// The release of the kind cluster has the metrics-server part only.
func TestMonitoringOfMetricsServerAloneIsComplete(t *testing.T) {
	alone := platformv1.ReleaseAddonVersion{Version: "3.13", Parts: []platformv1.ReleaseComponent{{Name: Monitoring}}}
	if err := completeMonitoring(alone, nil); err != nil {
		t.Error(err)
	}
	full := testBundle.AddonVersions(Monitoring)[0]
	if err := completeMonitoring(full, testBundle.Addons[Monitoring][full.Version]); err != nil {
		t.Error(err)
	}
	if err := completeMonitoring(full, nil); err == nil {
		t.Error("a version that lists the stack and renders none of it is complete")
	}
}

func TestMonitoringIsSeededEnabledAndRequired(t *testing.T) {
	_, c := newFixture(t)
	if err := Seed(context.Background(), c, testBundle); err != nil {
		t.Fatal(err)
	}
	if !getAddon(t, c, Monitoring).Spec.Enabled {
		t.Error("monitoring is not enabled")
	}
	def, known := Lookup(Monitoring)
	if !known || !def.Required || def.BlocksMaintenance || def.EnabledSetting != "" {
		t.Errorf("definition %+v", def)
	}
	resetAddonsAndSettings(t, c)
	without := testBundle
	without.Addons = nil
	without.Spec.Addons = nil
	if err := Seed(context.Background(), c, without); err != nil {
		t.Fatal(err)
	}
	if exists(c, &platformv1.Addon{}, "", Monitoring) {
		t.Error("a release without monitoring seeds it")
	}
}
