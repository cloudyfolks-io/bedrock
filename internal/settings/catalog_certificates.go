package settings

const (
	CertificatesAutoRenew        = "certificates.auto-renew"
	ClustersCertificateAutoRenew = "clusters.certificate-auto-renew"
	OVNTLSAutoRenew              = "network.ovn-tls-auto-renew"
)

func certificateDefinitions() []Definition {
	return []Definition{
		{CertificatesAutoRenew, "true", "Restart k0s on one controller at a time, 60 days before its k0s certificates expire, so k0s signs them again for a year. Waits for a healthy etcd, no upgrade and the maintenance window of the host.", boolean},
		{ClustersCertificateAutoRenew, "true", "Renew the control plane certificates of a KubernetesCluster 60 days before they expire: k0smotron signs the etcd certificates again, then Bedrock replaces the etcd pods and the control plane pods one at a time while a quorum is ready. One cluster at a time. A cluster with one replica has no API for about a minute.", boolean},
		{OVNTLSAutoRenew, "true", "Renew the OVN TLS certificate in fabric-tls from the kept OVN CA, and move a cluster whose OVN CA key is not kept to a new CA in three steps without a break of the OVN connections.", boolean},
	}
}
