package v1alpha1

import (
	"time"
)

// Automatic renewal of the k0s certificates. k0s signs its control-plane
// and etcd certificates for one year (spec.api.ca.certificatesExpireAfter)
// and creates them again from its CAs at every start of the controller. The
// operator grants a restart of k0s to one controller at a time, when its
// renewable certificates expire in less than CertificateRenewBefore, etcd
// has all its members healthy and no upgrade or other restart runs.
const (
	// AnnotationCertificateRenew holds the time (RFC 3339) the operator
	// granted the restart. The agent of the Host restarts k0s once per grant.
	AnnotationCertificateRenew = "bedrock.cloudyfolks.io/certificate-renew"
	// AnnotationCertificateRenewLast holds the time of the last grant after
	// the operator removed it. The operator waits CertificateRenewRetry
	// before it grants the same Host again.
	AnnotationCertificateRenewLast = "bedrock.cloudyfolks.io/certificate-renew-last"

	CertificateRenewBefore        = 60 * 24 * time.Hour
	CertificateRenewRetry         = 24 * time.Hour
	CertificateRenewGrantLifetime = 20 * time.Minute
)

func CertificateRenewGrantTime(host Host) (time.Time, bool) {
	granted, err := time.Parse(time.RFC3339, host.Annotations[AnnotationCertificateRenew])
	return granted, err == nil
}

func CertificateRenewGrantFresh(host Host, now time.Time) bool {
	granted, ok := CertificateRenewGrantTime(host)
	return ok && now.Before(granted.Add(CertificateRenewGrantLifetime))
}

// CertificateRenewDue says whether the renewable certificates of the Host
// expire within CertificateRenewBefore.
func CertificateRenewDue(host Host, now time.Time) bool {
	checks := host.Status.Checks
	return checks != nil && checks.RenewableCertificatesNotAfter != nil && checks.RenewableCertificatesNotAfter.Time.Before(now.Add(CertificateRenewBefore))
}
