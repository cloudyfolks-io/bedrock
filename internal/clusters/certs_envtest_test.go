package clusters

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

var (
	envOnce   sync.Once
	envServer *envtest.Environment
	envClient client.Client
	envErr    error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if envServer != nil {
		_ = envServer.Stop()
	}
	os.Exit(code)
}

func apiServer(t *testing.T) client.Client {
	t.Helper()
	envOnce.Do(func() {
		scheme := runtime.NewScheme()
		if envErr = clientgoscheme.AddToScheme(scheme); envErr != nil {
			return
		}
		if envErr = bedrockapi.AddToScheme(scheme); envErr != nil {
			return
		}
		envServer = &envtest.Environment{CRDDirectoryPaths: testenv.CRDPaths(), ErrorIfCRDPathMissing: true}
		cfg, err := envServer.Start()
		if err != nil {
			envErr = err
			return
		}
		envClient, envErr = client.New(cfg, client.Options{Scheme: scheme})
	})
	if envErr != nil {
		t.Fatal(envErr)
	}
	return envClient
}

// apiFixture is a highly available cluster on a real API server: the
// k0smotron Cluster, the etcd Secrets that expire in 30 days, both
// StatefulSets with three ready pods each, and their disruption budgets.
type apiFixture struct {
	t         *testing.T
	c         client.Client
	namespace string
	cluster   computev1.KubernetesCluster
	k0s       *unstructured.Unstructured
	sets      map[string]*appsv1.StatefulSet
	now       time.Time
}

func (f *apiFixture) create(obj client.Object) {
	f.t.Helper()
	if err := f.c.Create(context.Background(), obj); err != nil {
		f.t.Fatalf("create %T %s: %v", obj, obj.GetName(), err)
	}
}

func (f *apiFixture) secret(name string, notAfter time.Time) {
	f.t.Helper()
	f.create(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(f.k0s, clusterGVK)}},
		Data:       map[string][]byte{corev1.TLSCertKey: testCertPEM(f.t, notAfter)},
	})
}

func (f *apiFixture) pod(set, name string) {
	f.t.Helper()
	sts := f.sets[set]
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name, Labels: sts.Spec.Template.Labels,
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(sts, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}},
		Spec: sts.Spec.Template.Spec,
	}
	f.create(pod)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Now()}}
	pod.Status.Phase = corev1.PodRunning
	if err := f.c.Status().Update(context.Background(), pod); err != nil {
		f.t.Fatal(err)
	}
}

func (f *apiFixture) statefulSet(name, component string) {
	f.t.Helper()
	labels := PodLabels(f.cluster.Name, component)
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name, OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(f.k0s, clusterGVK)}},
		Spec: appsv1.StatefulSetSpec{
			Replicas: ptr.To[int32](3), ServiceName: name, Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: controlPlaneContainer, Image: "k0s"}}}},
		},
	}
	f.create(sts)
	f.sets[name] = sts
	minimum := intstr.FromInt32(2)
	budget := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Namespace: f.namespace, Name: name},
		Spec:       policyv1.PodDisruptionBudgetSpec{MinAvailable: &minimum, Selector: &metav1.LabelSelector{MatchLabels: labels}},
	}
	f.create(budget)
	f.allowDisruptions(name, 1)
	for ordinal := range 3 {
		f.pod(name, name+"-"+string(rune('0'+ordinal)))
	}
}

// allowDisruptions plays the disruption controller, which envtest does
// not run.
func (f *apiFixture) allowDisruptions(name string, allowed int32) {
	f.t.Helper()
	var budget policyv1.PodDisruptionBudget
	if err := f.c.Get(context.Background(), client.ObjectKey{Namespace: f.namespace, Name: name}, &budget); err != nil {
		f.t.Fatal(err)
	}
	budget.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: budget.Generation, DisruptionsAllowed: allowed, CurrentHealthy: 2 + allowed, DesiredHealthy: 2, ExpectedPods: 3}
	if err := f.c.Status().Update(context.Background(), &budget); err != nil {
		f.t.Fatal(err)
	}
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	c := apiServer(t)
	ctx := context.Background()
	f := &apiFixture{t: t, c: c, namespace: "t-renew-" + strings.ToLower(strings.ReplaceAll(t.Name(), "_", "-"))[len("Test"):], sets: map[string]*appsv1.StatefulSet{}}
	if len(f.namespace) > 63 {
		f.namespace = f.namespace[:63]
	}
	f.namespace = strings.TrimRight(f.namespace, "-")
	f.create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: f.namespace, Labels: map[string]string{commonv1.LabelTenant: "t", commonv1.LabelProject: "renew"}}})
	cluster := testCluster2("prod")
	cluster.Namespace, cluster.UID, cluster.CreationTimestamp, cluster.ResourceVersion = f.namespace, "", metav1.Time{}, ""
	cluster.Spec.Workers = nil
	cluster.Spec.ControlPlane.Replicas = ptr.To(computev1.ControlPlaneReplicasHighlyAvailable)
	f.create(cluster)
	f.cluster = *cluster
	k0s := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": k0smotronGroup + "/" + k0smotronVersion, "kind": "Cluster",
		"metadata": map[string]any{"name": cluster.Name, "namespace": f.namespace},
		"spec":     map[string]any{"replicas": int64(3)},
	}}
	k0s.SetOwnerReferences([]metav1.OwnerReference{OwnerRef(*cluster)})
	f.create(k0s)
	f.k0s = k0s
	if err := c.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: K0smotronNamespace}}); client.IgnoreAlreadyExists(err) != nil {
		t.Fatal(err)
	}
	expiry := time.Now().Add(30 * day)
	for _, name := range append(EtcdLeafSecretNames(cluster.Name), CASecretNames(cluster.Name, true)...) {
		notAfter := expiry
		if strings.HasSuffix(name, "-ca") || strings.HasSuffix(name, "-proxy") || strings.HasSuffix(name, "-etcd") {
			notAfter = time.Now().Add(3650 * day)
		}
		f.secret(name, notAfter)
	}
	f.statefulSet(EtcdStatefulSetName(cluster.Name), EtcdComponent)
	f.statefulSet(StatefulSetName(cluster.Name), k0smotronControlPlane)
	// The API server stamps whole seconds: the renewal starts in a later
	// second than the pods it replaces.
	time.Sleep(1100 * time.Millisecond)
	f.now = time.Now()
	return f
}

func (f *apiFixture) k0smotronAvailable() {
	f.t.Helper()
	labels := map[string]string{"app": "k0smotron"}
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: K0smotronNamespace, Name: K0smotronDeployment},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "manager", Image: "k0smotron"}}},
		}},
	}
	ctx := context.Background()
	if err := f.c.Delete(ctx, deployment); client.IgnoreNotFound(err) != nil {
		f.t.Fatal(err)
	}
	f.create(deployment)
	deployment.Status = appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, AvailableReplicas: 1}
	if err := f.c.Status().Update(ctx, deployment); err != nil {
		f.t.Fatal(err)
	}
}

func (f *apiFixture) reconciler() *Reconciler {
	return &Reconciler{Client: f.c, Reader: f.c, Secrets: f.c, Now: func() time.Time { return f.now }}
}

// step runs the certificate part of one reconcile and writes the status.
func (f *apiFixture) step() computev1.KubernetesClusterStatus {
	f.t.Helper()
	ctx := context.Background()
	r := f.reconciler()
	var cluster computev1.KubernetesCluster
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(&f.cluster), &cluster); err != nil {
		f.t.Fatal(err)
	}
	observed := Observed{ControlPlane: ControlPlaneView{Ready: true, Replicas: 3, ReadyReplicas: 3}}
	certs, err := r.certificates(ctx, cluster, nil, observed)
	if err != nil {
		f.t.Fatal(err)
	}
	observed.Certificates = certs
	if err := r.writeStatus(ctx, cluster, nil, observed); err != nil {
		f.t.Fatalf("the API refuses the status: %v", err)
	}
	if err := f.c.Get(ctx, client.ObjectKeyFromObject(&f.cluster), &cluster); err != nil {
		f.t.Fatal(err)
	}
	return cluster.Status
}

func (f *apiFixture) exists(obj client.Object, name string) bool {
	f.t.Helper()
	err := f.c.Get(context.Background(), client.ObjectKey{Namespace: f.namespace, Name: name}, obj)
	if err != nil && !apierrors.IsNotFound(err) {
		f.t.Fatal(err)
	}
	return err == nil
}

func (f *apiFixture) missingPods(set string) []string {
	var missing []string
	for ordinal := range 3 {
		name := set + "-" + string(rune('0'+ordinal))
		if !f.exists(&corev1.Pod{}, name) {
			missing = append(missing, name)
		}
	}
	return missing
}

// replacePod plays the StatefulSet controller and the disruption
// controller: the pod is back and ready, and the budget allows one
// disruption again.
func (f *apiFixture) replacePod(set, name string) {
	f.t.Helper()
	f.pod(set, name)
	f.allowDisruptions(set, 1)
}

func (f *apiFixture) k0smotronGone() {
	f.t.Helper()
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: K0smotronNamespace, Name: K0smotronDeployment}}
	if err := f.c.Delete(context.Background(), deployment); client.IgnoreNotFound(err) != nil {
		f.t.Fatal(err)
	}
}

func TestEnvtestRenewalOfAHighlyAvailableClusterKeepsTheQuorum(t *testing.T) {
	f := newAPIFixture(t)
	f.k0smotronGone()
	status := f.step()
	if status.CertificateRenewal != nil || !slices.ContainsFunc(status.Conditions, func(c metav1.Condition) bool {
		return c.Type == computev1.ConditionCertificatesRenewing && c.Reason == ReasonRenewalWaiting && strings.Contains(c.Message, "k0smotron controller is not available")
	}) {
		t.Fatalf("without k0smotron nothing starts: %+v", status)
	}
	if len(status.Certificates) != 9 {
		t.Fatalf("certificates %+v", status.Certificates)
	}
	f.k0smotronAvailable()
	if status = f.step(); status.CertificateRenewal == nil || status.CertificateRenewal.Phase != computev1.KubernetesRenewalSecrets {
		t.Fatalf("status %+v", status)
	}
	f.step()
	for _, name := range EtcdLeafSecretNames(f.cluster.Name) {
		if f.exists(&corev1.Secret{}, name) {
			t.Fatalf("the Secret %s must be deleted", name)
		}
	}
	for _, name := range CASecretNames(f.cluster.Name, true) {
		if !f.exists(&corev1.Secret{}, name) {
			t.Fatalf("the CA Secret %s must stay", name)
		}
	}
	k0s := &unstructured.Unstructured{}
	k0s.SetGroupVersionKind(clusterGVK)
	if !f.exists(k0s, f.cluster.Name) || len(k0s.GetAnnotations()) != 0 {
		t.Fatalf("k0smotron copies the annotations of its Cluster into the pod template: %v", k0s.GetAnnotations())
	}
	etcdSet := &appsv1.StatefulSet{}
	if !f.exists(etcdSet, EtcdStatefulSetName(f.cluster.Name)) || etcdSet.Annotations[AnnotationEtcdCertificatesRequested] == "" {
		t.Fatalf("k0smotron is not asked through the etcd StatefulSet: %v", etcdSet.Annotations)
	}
	// k0smotron signs the Secrets again for a year.
	for _, name := range EtcdLeafSecretNames(f.cluster.Name) {
		f.secret(name, time.Now().Add(K0sCertificateLifetime))
	}
	if status = f.step(); status.CertificateRenewal.Phase != computev1.KubernetesRenewalEtcd || len(status.CertificateRenewal.Pods) != 3 {
		t.Fatalf("status %+v", status.CertificateRenewal)
	}
	etcd := EtcdStatefulSetName(f.cluster.Name)
	// The budget allows no disruption: the eviction is refused and the
	// member stays.
	f.allowDisruptions(etcd, 0)
	status = f.step()
	if missing := f.missingPods(etcd); len(missing) != 0 || !strings.Contains(status.CertificateRenewal.Message, "disruption budget refuses") {
		t.Fatalf("missing %v, renewal %+v", missing, status.CertificateRenewal)
	}
	f.allowDisruptions(etcd, 1)
	for ordinal := range 3 {
		f.step()
		missing := f.missingPods(etcd)
		if want := etcd + "-" + string(rune('0'+ordinal)); !slices.Equal(missing, []string{want}) {
			t.Fatalf("round %d: missing %v", ordinal, missing)
		}
		// Two of three: the next reconcile must not evict.
		if status := f.step(); !strings.Contains(status.CertificateRenewal.Message, "2 of 3 etcd members are ready") || len(f.missingPods(etcd)) != 1 {
			t.Fatalf("round %d: %+v", ordinal, status.CertificateRenewal)
		}
		f.replacePod(etcd, missing[0])
	}
	if status = f.step(); status.CertificateRenewal.Phase != computev1.KubernetesRenewalControlPlane {
		t.Fatalf("status %+v", status.CertificateRenewal)
	}
	controlPlane := StatefulSetName(f.cluster.Name)
	for ordinal := range 3 {
		f.step()
		missing := f.missingPods(controlPlane)
		if len(missing) != 1 {
			t.Fatalf("round %d: missing %v", ordinal, missing)
		}
		f.replacePod(controlPlane, missing[0])
	}
	status = f.step()
	if status.CertificateRenewal != nil || status.CertificatesRenewedAt == nil {
		t.Fatalf("status %+v", status)
	}
	if slices.ContainsFunc(status.Conditions, func(c metav1.Condition) bool { return c.Type == computev1.ConditionCertificatesRenewing }) {
		t.Fatalf("conditions %+v", status.Conditions)
	}
}

func TestEnvtestARestartedOperatorResumesFromTheStatus(t *testing.T) {
	f := newAPIFixture(t)
	f.k0smotronAvailable()
	f.step()
	f.step()
	for _, name := range EtcdLeafSecretNames(f.cluster.Name) {
		f.secret(name, time.Now().Add(K0sCertificateLifetime))
	}
	f.step()
	etcd := EtcdStatefulSetName(f.cluster.Name)
	f.step()
	missing := f.missingPods(etcd)
	if len(missing) != 1 {
		t.Fatalf("missing %v", missing)
	}
	f.replacePod(etcd, missing[0])
	// Every step builds a new reconciler: the state is only in the API.
	before := f.step().CertificateRenewal
	if before.Phase != computev1.KubernetesRenewalEtcd || len(f.missingPods(etcd)) != 1 || f.missingPods(etcd)[0] == missing[0] {
		t.Fatalf("the resumed roll must take the next old member: %+v %v", before, f.missingPods(etcd))
	}
}
