package settings

const CertificatesAutoRenew = "certificates.auto-renew"

func certificateDefinitions() []Definition {
	return []Definition{
		{CertificatesAutoRenew, "true", "Restart k0s on one controller at a time, 60 days before its k0s certificates expire, so k0s signs them again for a year. Waits for a healthy etcd, no upgrade and the maintenance window of the host.", boolean},
	}
}
