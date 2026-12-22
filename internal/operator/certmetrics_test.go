package operator

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func notAfterValues(samples []sample) map[string]float64 {
	values := map[string]float64{}
	for _, s := range samples {
		if strings.Contains(s.desc.String(), `"bedrock_certificate_not_after_timestamp_seconds"`) {
			values[s.labels[0]+" "+s.labels[1]] = s.value
		}
	}
	return values
}

func TestHostSamplesExportTheEarliestCertificateOfEveryHost(t *testing.T) {
	expiry := metav1.NewTime(time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC))
	worker := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{CertificatesNotAfter: &expiry}}}
	worker.Name = "w1"
	unknown := platformv1.Host{Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{}}}
	unknown.Name = "w2"
	values := notAfterValues(hostSamples([]platformv1.Host{worker, unknown}))
	if len(values) != 1 || values["Host w1"] != float64(expiry.Unix()) {
		t.Fatalf("values %v", values)
	}
}

func TestSecretSamplesExportThePlatformCAs(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	certPEM, keyPEM, err := apiserver.NewCA(rand.Reader, now)
	if err != nil {
		t.Fatal(err)
	}
	ovn, err := network.OVNTLSSecret(now)
	if err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithObjects(apiserver.CASecret(certPEM, keyPEM), ovn).Build()
	values := notAfterValues(secretSamples(context.Background(), reader))
	tenYears := float64(now.AddDate(10, 0, 0).Unix())
	if values["Secret cert-manager/bedrock-ca"] != tenYears {
		t.Errorf("bedrock-ca %v, want %v", values["Secret cert-manager/bedrock-ca"], tenYears)
	}
	// The earliest certificate of fabric-tls is the OVN certificate: 2 years.
	if got, want := values["Secret kube-system/fabric-tls"], float64(now.Add(network.OVNLeafLifetime).Unix()); got != want {
		t.Errorf("fabric-tls %v, want %v", got, want)
	}
	if empty := secretSamples(context.Background(), fake.NewClientBuilder().Build()); len(empty) != 0 {
		t.Fatalf("missing Secrets must export nothing: %v", empty)
	}
}

func TestEarliestNotAfterReadsEveryCertificateOfABundle(t *testing.T) {
	early, _, err := apiserver.NewCA(rand.Reader, time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	late, _, err := apiserver.NewCA(rand.Reader, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	got, ok := earliestNotAfter(append(append(late, []byte("junk\n")...), early...))
	if !ok || !got.Equal(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("earliest %v %v", got, ok)
	}
	if _, ok := earliestNotAfter([]byte("no pem")); ok {
		t.Fatal("no certificate must report nothing")
	}
}

func TestHostSamplesExportTheRenewableCertificatesOfControllers(t *testing.T) {
	expiry := metav1.NewTime(time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC))
	controller := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{RenewableCertificatesNotAfter: &expiry}}}
	controller.Name = "c1"
	worker := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{RenewableCertificatesNotAfter: &expiry}}}
	worker.Name = "w1"
	values := map[string]float64{}
	for _, s := range hostSamples([]platformv1.Host{controller, worker}) {
		if strings.Contains(s.desc.String(), `"bedrock_certificate_renewable_not_after_timestamp_seconds"`) {
			values[s.labels[0]] = s.value
		}
	}
	if len(values) != 1 || values["c1"] != float64(expiry.Unix()) {
		t.Fatalf("values %v", values)
	}
	if len(notAfterValues(hostSamples([]platformv1.Host{controller}))) != 0 {
		t.Fatal("the renewable expiry must not add a second series to the expiry alerts")
	}
}

func TestKubernetesClusterSamplesExportTheChildCertificatesAndTheRenewal(t *testing.T) {
	end := metav1.NewTime(time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC))
	caEnd := metav1.NewTime(time.Date(2036, 6, 1, 0, 0, 0, 0, time.UTC))
	phaseStart := metav1.NewTime(time.Date(2027, 4, 2, 10, 0, 0, 0, time.UTC))
	cluster := computev1.KubernetesCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "t-acme-web", Name: "prod"}}
	cluster.Status.Certificates = []computev1.KubernetesCertificateStatus{
		{Name: "prod-etcd-server", Kind: computev1.KubernetesCertificateSecret, NotAfter: end},
		{Name: "prod-etcd", Kind: computev1.KubernetesCertificateSecret, NotAfter: caEnd},
		{Name: "kmc-prod-0", Kind: computev1.KubernetesCertificatePod, NotAfter: end},
	}
	cluster.Status.CertificateRenewal = &computev1.KubernetesCertificateRenewal{Phase: computev1.KubernetesRenewalEtcd, StartedAt: metav1.NewTime(phaseStart.Add(-time.Hour)), PhaseStartedAt: &phaseStart}
	got := map[string]float64{}
	for _, s := range kubernetesClusterSamples([]computev1.KubernetesCluster{cluster, {}}) {
		got[strings.Join(s.labels, " ")] = s.value
	}
	want := map[string]float64{
		"t-acme-web prod Secret prod-etcd-server": float64(end.Unix()),
		"t-acme-web prod CA prod-etcd":            float64(caEnd.Unix()),
		"t-acme-web prod Pod kmc-prod-0":          float64(end.Unix()),
		"t-acme-web prod RollEtcd":                float64(phaseStart.Unix()),
	}
	if len(got) != len(want) {
		t.Fatalf("samples %v", got)
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (all %v)", key, got[key], value, got)
		}
	}
}

func TestOVNTLSSamplesExportTheKeptKeyTheEndsAndTheRotation(t *testing.T) {
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	fabricTLS, ca, err := network.OVNTLSSecrets(now)
	if err != nil {
		t.Fatal(err)
	}
	reader := fake.NewClientBuilder().WithObjects(fabricTLS, ca).Build()
	state, found := network.ReadOVNTLSState(context.Background(), reader)
	if !found {
		t.Fatal("fabric-tls is there")
	}
	got := map[string]float64{}
	for _, s := range ovnTLSSamples(state) {
		got[fmt.Sprint(s.labels)] = s.value
	}
	if got["[]"] != 1 || got["[leaf]"] != float64(now.Add(network.OVNLeafLifetime).Unix()) || got["[ca]"] != float64(now.Add(network.OVNCALifetime).Unix()) {
		t.Fatalf("samples %v", got)
	}
	ca.Annotations = map[string]string{network.AnnotationOVNCARotation: network.OVNRotationNewLeaf, network.AnnotationOVNCARotationStarted: now.Format(time.RFC3339)}
	reader = fake.NewClientBuilder().WithObjects(fabricTLS, ca).Build()
	state, _ = network.ReadOVNTLSState(context.Background(), reader)
	got = map[string]float64{}
	for _, s := range ovnTLSSamples(state) {
		got[fmt.Sprint(s.labels)] = s.value
	}
	if got["[]"] != 0 || got["[NewLeaf]"] != float64(now.Unix()) {
		t.Fatalf("during a rotation %v", got)
	}
}
