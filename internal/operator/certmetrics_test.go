package operator

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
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
	worker := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{CertificatesNotAfter: &expiry}}}
	worker.Name = "w1"
	unknown := v1alpha1.Host{Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{}}}
	unknown.Name = "w2"
	values := notAfterValues(hostSamples([]v1alpha1.Host{worker, unknown}))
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
	if got := values["Secret kube-system/fabric-tls"]; got < tenYears-4*86400 || got > tenYears {
		t.Errorf("fabric-tls %v, want about %v", got, tenYears)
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
	controller := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{RenewableCertificatesNotAfter: &expiry}}}
	controller.Name = "c1"
	worker := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{RenewableCertificatesNotAfter: &expiry}}}
	worker.Name = "w1"
	values := map[string]float64{}
	for _, s := range hostSamples([]v1alpha1.Host{controller, worker}) {
		if strings.Contains(s.desc.String(), `"bedrock_certificate_renewable_not_after_timestamp_seconds"`) {
			values[s.labels[0]] = s.value
		}
	}
	if len(values) != 1 || values["c1"] != float64(expiry.Unix()) {
		t.Fatalf("values %v", values)
	}
	if len(notAfterValues(hostSamples([]v1alpha1.Host{controller}))) != 0 {
		t.Fatal("the renewable expiry must not add a second series to the expiry alerts")
	}
}
