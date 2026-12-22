package clusters

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

const day = 24 * time.Hour

func testCertPEM(t *testing.T, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: notAfter.Add(-365 * day), NotAfter: notAfter}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func leaf(name string, created, notAfter time.Time) secretCert {
	return secretCert{Name: name, Exists: true, Owned: true, Created: created, NotAfter: notAfter}
}

func pods(prefix string, created time.Time, ready ...bool) []podState {
	var states []podState
	for ordinal, isReady := range ready {
		name := prefix + "-" + string(rune('0'+ordinal))
		states = append(states, podState{Name: name, UID: name + "@" + created.Format(time.RFC3339), Exists: true, Ready: isReady, Created: created, Started: created})
	}
	return states
}

// haInputAt is a highly available cluster made at epoch whose certificates
// expire one year later, seen at now.
func haInputAt(now time.Time) renewalInput {
	expiry := epoch.Add(K0sCertificateLifetime)
	return renewalInput{
		Now: now, Enabled: true, HighlyAvailable: true, Replicas: 3, Healthy: true,
		View: certificateView{
			Leaf:               []secretCert{leaf("prod-apiserver-etcd-client", epoch, expiry), leaf("prod-etcd-peer", epoch, expiry), leaf("prod-etcd-server", epoch, expiry)},
			ControlPlane:       pods("kmc-prod", epoch, true, true, true),
			Etcd:               pods("kmc-prod-etcd", epoch, true, true, true),
			K0smotronAvailable: true,
		},
	}
}

func dueAt() time.Time {
	return epoch.Add(K0sCertificateLifetime - CertificateRenewBefore + time.Hour)
}

func TestNothingIsDueBeforeSixtyDays(t *testing.T) {
	in := haInputAt(epoch.Add(K0sCertificateLifetime - CertificateRenewBefore - time.Hour))
	if reason := dueReason(in); reason != "" {
		t.Fatalf("due: %s", reason)
	}
	if step := nextRenewal(in); step.Renewal != nil || step.Waiting != "" || step.Evict != "" {
		t.Fatalf("step %+v", step)
	}
}

func TestADueClusterFirstRecordsTheRenewalAndActsLater(t *testing.T) {
	in := haInputAt(dueAt())
	step := nextRenewal(in)
	if step.Renewal == nil || step.Renewal.Phase != computev1.KubernetesRenewalSecrets || !step.Renewal.StartedAt.Time.Equal(in.Now) {
		t.Fatalf("step %+v", step)
	}
	if len(step.Delete) > 0 || step.Evict != "" || step.Poke || !step.changed(nil) {
		t.Fatalf("the start only records the phase: %+v", step)
	}
}

func TestTheRenewalWaitsForItsGates(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*renewalInput)
		want   string
	}{
		"disabled":         {func(in *renewalInput) { in.Enabled = false }, "clusters.certificate-auto-renew is false"},
		"not ready":        {func(in *renewalInput) { in.Healthy = false }, "the cluster is not ready"},
		"another cluster":  {func(in *renewalInput) { in.OtherRenewing = "t-other/db" }, "the cluster t-other/db renews"},
		"k0smotron is off": {func(in *renewalInput) { in.View.K0smotronAvailable = false }, "k0smotron controller is not available"},
	} {
		t.Run(name, func(t *testing.T) {
			in := haInputAt(dueAt())
			tc.change(&in)
			step := nextRenewal(in)
			if step.Renewal != nil || !strings.Contains(step.Waiting, tc.want) {
				t.Fatalf("step %+v", step)
			}
			if condition := renewalCondition(step); condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != ReasonRenewalWaiting {
				t.Fatalf("condition %+v", condition)
			}
		})
	}
}

func running(phase string, started time.Time) *computev1.KubernetesCertificateRenewal {
	at := metav1.NewTime(started)
	return &computev1.KubernetesCertificateRenewal{Phase: phase, StartedAt: at, PhaseStartedAt: &at}
}

func TestRenewSecretsDeletesTheDueSecretsAndAsksK0smotron(t *testing.T) {
	in := haInputAt(dueAt())
	in.Current = running(computev1.KubernetesRenewalSecrets, in.Now)
	in.View.Leaf[1].Owned = false
	step := nextRenewal(in)
	if !slices.Equal(step.Delete, []string{"prod-apiserver-etcd-client", "prod-etcd-server"}) || !step.Poke || step.changed(in.Current) {
		t.Fatalf("only owned Secrets are deleted: %+v", step)
	}
}

func TestRenewSecretsAsksK0smotronOncePerMinuteUntilTheSecretsAreBack(t *testing.T) {
	in := haInputAt(dueAt())
	in.Current = running(computev1.KubernetesRenewalSecrets, in.Now)
	for index := range in.View.Leaf {
		in.View.Leaf[index].Exists = false
	}
	in.View.LastPoke = in.Now.Add(-30 * time.Second)
	if step := nextRenewal(in); step.Poke || len(step.Delete) > 0 || !strings.Contains(step.Waiting, "has not signed") {
		t.Fatalf("step %+v", step)
	}
	in.Now = in.Now.Add(time.Minute)
	if step := nextRenewal(in); !step.Poke {
		t.Fatalf("a minute later it asks again: %+v", step)
	}
	renewed := in.Now.Add(time.Minute)
	for index := range in.View.Leaf {
		in.View.Leaf[index] = leaf(in.View.Leaf[index].Name, renewed, renewed.Add(K0sCertificateLifetime))
	}
	in.Now = renewed
	step := nextRenewal(in)
	if step.Renewal.Phase != computev1.KubernetesRenewalEtcd || !step.changed(in.Current) || step.Evict != "" {
		t.Fatalf("the fresh Secrets move it to the etcd roll: %+v", step)
	}
}

func renewedEtcdInput() renewalInput {
	in := haInputAt(dueAt())
	renewed := in.Now.Add(2 * time.Minute)
	in.Current = running(computev1.KubernetesRenewalEtcd, in.Now)
	in.Current.Pods = uidsOf(in.View.Etcd, allPods)
	for index := range in.View.Leaf {
		in.View.Leaf[index] = leaf(in.View.Leaf[index].Name, renewed, renewed.Add(K0sCertificateLifetime))
	}
	in.Now = renewed.Add(time.Minute)
	return in
}

func TestRollEtcdNeedsAllMembersReadyBeforeEachEviction(t *testing.T) {
	in := renewedEtcdInput()
	in.View.Etcd[2].Ready = false
	if step := nextRenewal(in); step.Evict != "" || !strings.Contains(step.Waiting, "2 of 3 etcd members are ready") {
		t.Fatalf("two of three must not lose another member: %+v", step)
	}
	in.View.Etcd[2].Ready = true
	in.View.Etcd[1].Terminating = true
	if step := nextRenewal(in); step.Evict != "" {
		t.Fatalf("a terminating member does not count: %+v", step)
	}
	in.View.Etcd[1].Terminating = false
	if step := nextRenewal(in); step.Evict != "kmc-prod-etcd-0" {
		t.Fatalf("step %+v", step)
	}
}

func TestRollEtcdReplacesEachOldMemberThenMovesToTheControlPlane(t *testing.T) {
	in := renewedEtcdInput()
	for ordinal := range 3 {
		step := nextRenewal(in)
		if want := in.View.Etcd[ordinal].Name; step.Evict != want {
			t.Fatalf("member %d: %+v", ordinal, step)
		}
		in.View.Etcd[ordinal].Exists = false
		if step := nextRenewal(in); step.Evict != "" {
			t.Fatalf("no eviction while a member is gone: %+v", step)
		}
		in.Now = in.Now.Add(time.Minute)
		in.View.Etcd[ordinal] = podState{Name: in.View.Etcd[ordinal].Name, UID: "new-" + in.View.Etcd[ordinal].Name, Exists: true, Ready: true, Created: in.Now, Started: in.Now}
	}
	step := nextRenewal(in)
	if step.Renewal.Phase != computev1.KubernetesRenewalControlPlane || step.Evict != "" {
		t.Fatalf("step %+v", step)
	}
	if want := uidsOf(in.View.ControlPlane, allPods); !slices.Equal(step.Renewal.Pods, want) || len(want) != 3 {
		t.Fatalf("the control plane phase replaces the pods it finds: %v", step.Renewal.Pods)
	}
}

func TestTheRollPhasesWaitForARolloutOfEitherStatefulSet(t *testing.T) {
	for _, phase := range []string{computev1.KubernetesRenewalEtcd, computev1.KubernetesRenewalControlPlane} {
		for _, set := range []string{"etcd", "control plane"} {
			in := renewedEtcdInput()
			in.Current = running(phase, in.Now)
			in.Current.Pods = uidsOf(slices.Concat(in.View.Etcd, in.View.ControlPlane), allPods)
			in.View.EtcdRolling, in.View.ControlPlaneRolling = set == "etcd", set == "control plane"
			if step := nextRenewal(in); step.Evict != "" || step.changed(in.Current) || !strings.Contains(step.Waiting, "rolls out a new revision") {
				t.Errorf("%s while the %s rolls out: %+v", phase, set, step)
			}
		}
	}
}

func TestRollControlPlaneWaitsForEtcdAndFinishes(t *testing.T) {
	in := renewedEtcdInput()
	in.Current.Phase = computev1.KubernetesRenewalControlPlane
	in.Current.Pods = uidsOf(in.View.ControlPlane, allPods)
	in.View.Etcd = pods("kmc-prod-etcd", in.Now, true, false, true)
	if step := nextRenewal(in); step.Evict != "" || !strings.Contains(step.Waiting, "etcd members") {
		t.Fatalf("step %+v", step)
	}
	in.View.Etcd = pods("kmc-prod-etcd", in.Now, true, true, true)
	if step := nextRenewal(in); step.Evict != "kmc-prod-0" {
		t.Fatalf("step %+v", step)
	}
	in.View.ControlPlane = pods("kmc-prod", in.Now, true, true, true)
	step := nextRenewal(in)
	if !step.Finished || !step.changed(in.Current) || renewalCondition(step) != nil {
		t.Fatalf("step %+v", step)
	}
}

func TestATurnedOffSettingPausesARunningRenewal(t *testing.T) {
	in := renewedEtcdInput()
	in.Enabled = false
	step := nextRenewal(in)
	if step.Evict != "" || step.Renewal == nil || step.Renewal.Phase != computev1.KubernetesRenewalEtcd || step.changed(in.Current) {
		t.Fatalf("step %+v", step)
	}
}

func TestASingleReplicaRenewsByReplacingItsPod(t *testing.T) {
	started := epoch
	in := renewalInput{Now: started.Add(K0sCertificateLifetime - CertificateRenewBefore + time.Minute), Enabled: true, Replicas: 1, Healthy: true,
		View: certificateView{ControlPlane: pods("kmc-dev", started, true)}}
	step := nextRenewal(in)
	if step.Renewal == nil || step.Renewal.Phase != computev1.KubernetesRenewalControlPlane {
		t.Fatalf("one replica has no etcd Secrets: %+v", step)
	}
	in.Current = step.Renewal
	if step := nextRenewal(in); step.Evict != "kmc-dev-0" {
		t.Fatalf("step %+v", step)
	}
	in.View.ControlPlane = pods("kmc-dev", in.Now.Add(-time.Hour), true)
	if step := nextRenewal(in); !step.Finished {
		t.Fatalf("a new pod is not replaced again, even with an earlier clock: %+v", step)
	}
}

func TestTheEtcdPhaseReplacesOnlyMembersOlderThanTheSecrets(t *testing.T) {
	in := haInputAt(dueAt())
	in.Current = running(computev1.KubernetesRenewalSecrets, in.Now)
	renewed := in.Now.Add(time.Minute)
	for index := range in.View.Leaf {
		in.View.Leaf[index] = leaf(in.View.Leaf[index].Name, renewed, renewed.Add(K0sCertificateLifetime))
	}
	in.View.Etcd[1] = pods("kmc-prod-etcd", renewed.Add(time.Second), true, true)[1]
	step := nextRenewal(in)
	if want := []string{in.View.Etcd[0].UID, in.View.Etcd[2].UID}; !slices.Equal(step.Renewal.Pods, want) {
		t.Fatalf("pods %v, want %v", step.Renewal.Pods, want)
	}
}

func TestAControlPlanePodWithAnOlderEtcdClientCopyIsDue(t *testing.T) {
	in := haInputAt(epoch.Add(30 * day))
	in.View.Leaf[0].Created = epoch.Add(10 * day)
	if reason := dueReason(in); !strings.Contains(reason, "older copy of the Secret prod-apiserver-etcd-client") {
		t.Fatalf("reason %q", reason)
	}
}

func TestCertificateStatusesListSecretsAndPods(t *testing.T) {
	in := haInputAt(epoch)
	in.View.CAs = []secretCert{{Name: "prod-ca", Exists: true, NotAfter: epoch.Add(3650 * day)}, {Name: "prod-proxy"}}
	statuses := certificateStatuses(in.View)
	var names []string
	for _, status := range statuses {
		names = append(names, status.Kind+"/"+status.Name)
	}
	want := []string{"Secret/prod-apiserver-etcd-client", "Secret/prod-ca", "Secret/prod-etcd-peer", "Secret/prod-etcd-server", "Pod/kmc-prod-0", "Pod/kmc-prod-1", "Pod/kmc-prod-2"}
	slices.Sort(want)
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Fatalf("names %v", names)
	}
}

func TestTheK0smotronSourceFactsThatTheRenewalRestsOn(t *testing.T) {
	if CertificateRenewBefore != 60*day {
		t.Fatal("the alert BedrockClusterCertificateRenewalStalled at 45 days assumes the renewal at 60 days")
	}
	if K0sCertificateLifetime != 8760*time.Hour {
		t.Fatal("k0s and cfssl sign for 8760h")
	}
	if !slices.Equal(EtcdLeafSecretNames("c"), []string{"c-apiserver-etcd-client", "c-etcd-peer", "c-etcd-server"}) {
		t.Fatal("k0smotron names the etcd Secrets <cluster>-<purpose>")
	}
}

// Reconcile-level flow with the fake client.

func k0smotronDeploymentObject(available int32) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: K0smotronNamespace, Name: K0smotronDeployment}, Status: appsv1.DeploymentStatus{AvailableReplicas: available}}
}

func (h *harness) k0sOwner(name string) []metav1.OwnerReference {
	h.t.Helper()
	obj, found := h.k0smotronCluster(name)
	if !found {
		h.t.Fatal("no control plane")
	}
	return []metav1.OwnerReference{{APIVersion: "k0smotron.io/v1beta2", Kind: "Cluster", Name: name, UID: obj.GetUID(), Controller: ptr.To(true)}}
}

// signEtcd plays k0smotron: it makes the missing etcd Secrets of a cluster,
// valid for a year from now.
func (h *harness) signEtcd(name string) {
	h.t.Helper()
	for _, secretName := range EtcdLeafSecretNames(name) {
		if _, found := h.secret(secretName); found {
			continue
		}
		h.create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: secretName, OwnerReferences: h.k0sOwner(name)},
			Data:       map[string][]byte{corev1.TLSCertKey: testCertPEM(h.t, h.now.Add(K0sCertificateLifetime))},
		})
	}
}

// replacePods plays the StatefulSet controller: it makes the missing pods
// of a StatefulSet again, ready.
func (h *harness) replacePods(set string, names []string) {
	h.t.Helper()
	var sts appsv1.StatefulSet
	if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: set}, &sts); err != nil {
		h.t.Fatal(err)
	}
	for _, name := range names {
		var pod corev1.Pod
		if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: name}, &pod); err == nil {
			continue
		}
		h.create(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: fixtureNamespace, Name: name, OwnerReferences: []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: set, UID: sts.UID, Controller: ptr.To(true)}}},
			Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
		})
	}
}

func (h *harness) renewal(name string) *computev1.KubernetesCertificateRenewal {
	return h.cluster(name).Status.CertificateRenewal
}

func readyHACluster(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, append(haObjects(3, true), k0smotronDeploymentObject(1))...)
	cluster := testCluster2("prod")
	cluster.Spec.Workers = nil
	h.create(cluster)
	h.reconcile("prod")
	vip, _ := h.vip("prod")
	if err := fabrictest.MarkVipAllocated(context.Background(), h.client, vip.GetName(), testVIP); err != nil {
		t.Fatal(err)
	}
	h.reconcile("prod")
	h.makeHAPods("prod", []int{0, 1, 2}, []int{0, 1, 2})
	h.signEtcd("prod")
	h.reconcile("prod")
	if status := h.cluster("prod").Status; status.Phase != computev1.KubernetesClusterPhaseReady || len(status.Certificates) != 6 {
		t.Fatalf("status %+v", status)
	}
	return h
}

func TestReconcileReportsTheCertificatesOfAHighlyAvailableCluster(t *testing.T) {
	h := readyHACluster(t)
	status := h.cluster("prod").Status
	for _, cert := range status.Certificates {
		if !cert.NotAfter.Time.Equal(epoch.Add(K0sCertificateLifetime)) {
			t.Errorf("%s/%s ends at %s", cert.Kind, cert.Name, cert.NotAfter)
		}
	}
	if status.CertificateRenewal != nil || slices.ContainsFunc(status.Conditions, func(c metav1.Condition) bool { return c.Type == computev1.ConditionCertificatesRenewing }) {
		t.Fatalf("nothing is due: %+v", status)
	}
}

// podTemplateInputs is what k0smotron v2.1.0 copies from its Cluster into
// the pod template of the control plane (generateStatefulSet: the labels
// and AnnotationsForK0smotronCluster). A change of it rolls the control
// plane through the StatefulSet controller, around the disruption budget.
func podTemplateInputs(t *testing.T, h *harness, name string) (map[string]string, map[string]string) {
	t.Helper()
	obj, found := h.k0smotronCluster(name)
	if !found {
		t.Fatal("no control plane")
	}
	return obj.GetAnnotations(), obj.GetLabels()
}

func etcdRequested(t *testing.T, h *harness, name string) string {
	t.Helper()
	var sts appsv1.StatefulSet
	if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: EtcdStatefulSetName(name)}, &sts); err != nil {
		t.Fatal(err)
	}
	return sts.Annotations[AnnotationEtcdCertificatesRequested]
}

func TestReconcileRenewsAHighlyAvailableClusterAndResumesAfterARestart(t *testing.T) {
	h := readyHACluster(t)
	annotations, labels := podTemplateInputs(t, h, "prod")
	h.now = dueAt()
	mark := len(*h.events)
	h.reconcile("prod")
	if renewal := h.renewal("prod"); renewal == nil || renewal.Phase != computev1.KubernetesRenewalSecrets {
		t.Fatalf("renewal %+v", renewal)
	}
	if slices.ContainsFunc(h.eventsSince(mark), func(e string) bool { return strings.HasPrefix(e, "delete:") }) {
		t.Fatal("the first reconcile only records the phase")
	}
	h.reconcile("prod")
	for _, name := range EtcdLeafSecretNames("prod") {
		if _, found := h.secret(name); found {
			t.Fatalf("the Secret %s must be deleted", name)
		}
	}
	if got := etcdRequested(t, h, "prod"); got != h.now.UTC().Format(time.RFC3339) {
		t.Fatalf("k0smotron is not asked through the etcd StatefulSet: %q", got)
	}
	h.r = h.newReconciler()
	h.now = h.now.Add(30 * time.Second)
	h.reconcile("prod")
	if got := etcdRequested(t, h, "prod"); got != h.now.Add(-30*time.Second).UTC().Format(time.RFC3339) {
		t.Fatalf("a new leader asks again within a minute: %q", got)
	}
	h.now = h.now.Add(90 * time.Second)
	h.reconcile("prod")
	if cond := h.cluster("prod").Status.Conditions; !slices.ContainsFunc(cond, func(c metav1.Condition) bool {
		return c.Type == computev1.ConditionCertificatesRenewing && c.Status == metav1.ConditionTrue && strings.Contains(c.Message, "has not signed")
	}) {
		t.Fatalf("conditions %+v", cond)
	}
	if got := etcdRequested(t, h, "prod"); got != h.now.UTC().Format(time.RFC3339) {
		t.Fatalf("k0smotron is asked again after a minute: %q", got)
	}
	h.signEtcd("prod")
	h.reconcile("prod")
	if renewal := h.renewal("prod"); renewal.Phase != computev1.KubernetesRenewalEtcd {
		t.Fatalf("renewal %+v", renewal)
	}
	evicted := func() []string {
		var names []string
		for _, pod := range EtcdPodNames("prod", 3) {
			var obj corev1.Pod
			if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: pod}, &obj); err != nil {
				names = append(names, pod)
			}
		}
		return names
	}
	for ordinal, pod := range EtcdPodNames("prod", 3) {
		h.reconcile("prod")
		if got := evicted(); !slices.Equal(got, []string{pod}) {
			t.Fatalf("step %d evicted %v", ordinal, got)
		}
		h.r = h.newReconciler()
		h.reconcile("prod")
		if got := evicted(); len(got) != 1 {
			t.Fatalf("a second member left while one is away: %v", got)
		}
		h.now = h.now.Add(time.Minute)
		h.replacePods(EtcdStatefulSetName("prod"), EtcdPodNames("prod", 3))
	}
	h.reconcile("prod")
	if renewal := h.renewal("prod"); renewal.Phase != computev1.KubernetesRenewalControlPlane {
		t.Fatalf("renewal %+v", renewal)
	}
	for range 3 {
		h.reconcile("prod")
		h.now = h.now.Add(time.Minute)
		h.replacePods(StatefulSetName("prod"), ControlPlanePodNames("prod", 3))
	}
	h.reconcile("prod")
	status := h.cluster("prod").Status
	if status.CertificateRenewal != nil || status.CertificatesRenewedAt == nil || !status.CertificatesRenewedAt.Time.Equal(h.now) {
		t.Fatalf("status %+v", status)
	}
	for _, cert := range status.Certificates {
		if cert.Kind == computev1.KubernetesCertificateSecret && strings.Contains(cert.Name, "etcd-") && cert.NotAfter.Time.Before(h.now.Add(300*day)) {
			t.Errorf("%s was not renewed: %s", cert.Name, cert.NotAfter)
		}
	}
	// Round 3 (T7c): an annotation on the k0smotron Cluster reached the pod
	// template and rolled the control plane during RenewSecrets and
	// RollEtcd. The renewal must leave what k0smotron copies untouched.
	if gotAnnotations, gotLabels := podTemplateInputs(t, h, "prod"); !maps.Equal(gotAnnotations, annotations) || !maps.Equal(gotLabels, labels) {
		t.Fatalf("the renewal changed the k0smotron Cluster metadata: annotations %v (was %v), labels %v (was %v)", gotAnnotations, annotations, gotLabels, labels)
	}
}

// setRollout plays the StatefulSet controller in the middle of a rollout
// of a new template revision, or at its end.
func (h *harness) setRollout(set string, rolling bool) {
	h.t.Helper()
	var sts appsv1.StatefulSet
	if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: set}, &sts); err != nil {
		h.t.Fatal(err)
	}
	sts.Status.CurrentRevision, sts.Status.UpdateRevision = set+"-a", set+"-a"
	if rolling {
		sts.Status.UpdateRevision = set + "-b"
	}
	if err := h.client.Status().Update(context.Background(), &sts); err != nil {
		h.t.Fatal(err)
	}
}

func TestTheRollPhasesEvictNothingWhileAStatefulSetRollsOut(t *testing.T) {
	h := readyHACluster(t)
	h.now = dueAt()
	h.reconcile("prod")
	h.reconcile("prod")
	h.signEtcd("prod")
	h.reconcile("prod")
	if renewal := h.renewal("prod"); renewal.Phase != computev1.KubernetesRenewalEtcd {
		t.Fatalf("renewal %+v", renewal)
	}
	missing := func(names []string) []string {
		var gone []string
		for _, pod := range names {
			var obj corev1.Pod
			if err := h.client.Get(context.Background(), client.ObjectKey{Namespace: fixtureNamespace, Name: pod}, &obj); err != nil {
				gone = append(gone, pod)
			}
		}
		return gone
	}
	for _, set := range []string{StatefulSetName("prod"), EtcdStatefulSetName("prod")} {
		h.setRollout(set, true)
		h.reconcile("prod")
		if gone := missing(slices.Concat(EtcdPodNames("prod", 3), ControlPlanePodNames("prod", 3))); len(gone) != 0 {
			t.Fatalf("evicted %v while %s rolls out", gone, set)
		}
		if renewal := h.renewal("prod"); !strings.Contains(renewal.Message, "rolls out a new revision") {
			t.Fatalf("renewal %+v", renewal)
		}
		h.setRollout(set, false)
	}
	h.reconcile("prod")
	if gone := missing(EtcdPodNames("prod", 3)); !slices.Equal(gone, []string{EtcdPodNames("prod", 3)[0]}) {
		t.Fatalf("after the rollout the roll goes on: %v", gone)
	}
}

func TestOnlyOneClusterRenewsAtATime(t *testing.T) {
	h := newHarness(t, k0smotronDeploymentObject(1))
	for _, name := range []string{"one", "two"} {
		cluster := testCluster2(name)
		cluster.Spec.Workers = nil
		h.create(cluster)
		provisioned(t, h, name)
		h.reconcile(name)
	}
	h.now = epoch.Add(K0sCertificateLifetime - CertificateRenewBefore + time.Hour)
	h.reconcile("one")
	h.reconcile("two")
	if renewal := h.renewal("one"); renewal == nil || renewal.Phase != computev1.KubernetesRenewalControlPlane {
		t.Fatalf("one: %+v", renewal)
	}
	if renewal := h.renewal("two"); renewal != nil {
		t.Fatalf("two must wait: %+v", renewal)
	}
	conditions := h.cluster("two").Status.Conditions
	if !slices.ContainsFunc(conditions, func(c metav1.Condition) bool {
		return c.Type == computev1.ConditionCertificatesRenewing && c.Reason == ReasonRenewalWaiting && strings.Contains(c.Message, "the cluster "+fixtureNamespace+"/one renews")
	}) {
		t.Fatalf("conditions %+v", conditions)
	}
	h.reconcile("one")
	if _, found := h.object(corev1.SchemeGroupVersion.WithKind("Pod"), ControlPlanePodName("one")); found {
		t.Fatal("the single pod of one must be evicted")
	}
}

func TestTheSettingStopsTheRenewalOfAChildCluster(t *testing.T) {
	h := newHarness(t, &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: certificateSettingKey}, Spec: platformv1.SettingSpec{Value: "false"}})
	cluster := testCluster2("dev")
	cluster.Spec.Workers = nil
	h.create(cluster)
	provisioned(t, h, "dev")
	h.now = epoch.Add(K0sCertificateLifetime - CertificateRenewBefore + time.Hour)
	h.reconcile("dev")
	if h.renewal("dev") != nil {
		t.Fatal("the Setting is false")
	}
	if _, found := h.object(corev1.SchemeGroupVersion.WithKind("Pod"), ControlPlanePodName("dev")); !found {
		t.Fatal("the pod must stay")
	}
}
