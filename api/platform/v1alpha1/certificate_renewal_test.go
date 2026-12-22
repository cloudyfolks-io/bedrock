package v1alpha1

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestCertificateRenewGrant(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	host := Host{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationCertificateRenew: now.Add(-time.Minute).Format(time.RFC3339)}}}
	if !CertificateRenewGrantFresh(host, now) {
		t.Fatal("a grant of a minute ago is fresh")
	}
	if CertificateRenewGrantFresh(host, now.Add(CertificateRenewGrantLifetime)) {
		t.Fatal("a grant older than its lifetime is not fresh")
	}
	if CertificateRenewGrantFresh(Host{}, now) {
		t.Fatal("no annotation, no grant")
	}
}

func TestCertificateRenewDue(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(d time.Duration) Host {
		notAfter := metav1.NewTime(now.Add(d))
		return Host{Status: HostStatus{Checks: &HostChecks{RenewableCertificatesNotAfter: &notAfter}}}
	}
	if !CertificateRenewDue(at(CertificateRenewBefore-time.Hour), now) || CertificateRenewDue(at(CertificateRenewBefore+time.Hour), now) {
		t.Fatal("due exactly within CertificateRenewBefore")
	}
	if CertificateRenewDue(Host{}, now) || CertificateRenewDue(Host{Status: HostStatus{Checks: &HostChecks{}}}, now) {
		t.Fatal("a host without renewable certificates is never due")
	}
}
