package network

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

// fabric-tls holds the CA (cacert), the certificate (cert) and the key that
// every OVN member uses: ovn-central, ovn-controller in ovs-ovn and the
// Fabric controller. Bedrock keeps the key of the OVN CA in its own Secret
// in the namespace bedrock-pki, where only the operator has a role, so it
// renews the certificate from the same CA.
//
// Lifetimes:
//   - CA: 10 years, like the k0s CAs and bedrock-ca. Bedrock signs the CA
//     certificate again for its kept key 2 years before it ends (same
//     subject, key and subject key ID), so every member keeps trusting it.
//   - Certificate: 2 years, renewed 14 months before it ends, so about once a
//     year. Each renewal makes every ovn-controller restart once inside its
//     pod (Fabric reloads the files that way), so a yearly renewal keeps that
//     rare while the renewal still runs every year. A leak of the key, which
//     sits on every node, is good for 2 years, not 10. The renewal comes 2
//     months before half of the life, where the rotation of the Fabric
//     controller would make a whole new CA (Bedrock turns that rotation off).
const (
	OVNTLSSecretName      = "fabric-tls"
	OVNTLSSecretNamespace = "kube-system"
	OVNCASecretName       = "fabric-tls-ca"
	OVNCASecretNamespace  = "bedrock-pki"

	OVNCALifetime       = 10 * 365 * 24 * time.Hour
	OVNCARenewBefore    = 2 * 365 * 24 * time.Hour
	OVNLeafLifetime     = 2 * 365 * 24 * time.Hour
	OVNLeafRenewBefore  = 425 * 24 * time.Hour
	ovnTLSKeyBits       = 2048
	ovnTLSCommon        = "ovn"
	ovnCACommon         = "ovn-ca"
	ovnCertificateBlock = "CERTIFICATE"
)

func randomSerial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func pemBlock(kind string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})
}

// NewOVNCA makes a CA certificate and key for OVN.
func NewOVNCA(now time.Time) (certPEM, keyPEM []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, ovnTLSKeyBits)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	public := x509.MarshalPKCS1PublicKey(&key.PublicKey)
	keyID := sha1.Sum(public) // #nosec G401 -- the subject key ID of RFC 5280 4.2.1.2, not a security function.
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: ovnCACommon},
		SubjectKeyId:          keyID[:],
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(OVNCALifetime),
		BasicConstraintsValid: true,
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	return pemBlock(ovnCertificateBlock, der), pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)), nil
}

// SignOVNCertificate signs the OVN certificate (server and client) with
// the CA. It never ends after the CA.
func SignOVNCertificate(caCertPEM, caKeyPEM []byte, now time.Time) (certPEM, keyPEM []byte, err error) {
	ca, err := parseCertificatePEM(caCertPEM)
	if err != nil {
		return nil, nil, err
	}
	caKey, err := k0s.ParsePrivateKey(caKeyPEM)
	if err != nil {
		return nil, nil, err
	}
	key, err := rsa.GenerateKey(rand.Reader, ovnTLSKeyBits)
	if err != nil {
		return nil, nil, err
	}
	serial, err := randomSerial()
	if err != nil {
		return nil, nil, err
	}
	notAfter := now.Add(OVNLeafLifetime)
	if notAfter.After(ca.NotAfter) {
		notAfter = ca.NotAfter
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: ovnTLSCommon},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	return pemBlock(ovnCertificateBlock, der), pemBlock("RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)), nil
}

func parseCertificatePEM(data []byte) (*x509.Certificate, error) {
	certs := parseCertificates(data)
	if len(certs) == 0 {
		return nil, fmt.Errorf("no PEM certificate")
	}
	return certs[0], nil
}

// parseCertificates reads every certificate of a PEM bundle.
func parseCertificates(data []byte) []*x509.Certificate {
	var certs []*x509.Certificate
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return certs
		}
		if block.Type != ovnCertificateBlock {
			continue
		}
		if cert, err := x509.ParseCertificate(block.Bytes); err == nil {
			certs = append(certs, cert)
		}
	}
}

func encodeCertificates(certs []*x509.Certificate) []byte {
	var out bytes.Buffer
	for _, cert := range certs {
		out.Write(pemBlock(ovnCertificateBlock, cert.Raw))
	}
	return out.Bytes()
}

func ovnTLSSecret(cacert, cert, key []byte) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: OVNTLSSecretName, Namespace: OVNTLSSecretNamespace},
		Data:       map[string][]byte{"cacert": cacert, "cert": cert, "key": key},
	}
}

// OVNCASecret holds the OVN CA and its key.
func OVNCASecret(certPEM, keyPEM []byte) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Name: OVNCASecretName, Namespace: OVNCASecretNamespace},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM},
	}
}

// OVNTLSSecrets makes a new OVN CA, its Secret and fabric-tls.
func OVNTLSSecrets(now time.Time) (fabricTLS, ca *corev1.Secret, err error) {
	caCert, caKey, err := NewOVNCA(now)
	if err != nil {
		return nil, nil, err
	}
	cert, key, err := SignOVNCertificate(caCert, caKey, now)
	if err != nil {
		return nil, nil, err
	}
	return ovnTLSSecret(caCert, cert, key), OVNCASecret(caCert, caKey), nil
}

// OVNTLSSecret makes fabric-tls with a new CA whose key it drops. Tests
// use it for a cluster made before Bedrock kept the key.
func OVNTLSSecret(now time.Time) (*corev1.Secret, error) {
	secret, _, err := OVNTLSSecrets(now)
	return secret, err
}

// EnsureOVNTLSSecret makes the OVN CA Secret and fabric-tls when they are
// missing and checks fabric-tls.
func EnsureOVNTLSSecret(ctx context.Context, c client.Client, now time.Time) error {
	existing, err := ensureOVNTLS(ctx, c, now)
	if err != nil {
		return err
	}
	return validateOVNTLSSecret(existing, now)
}

// ensureOVNTLS makes fabric-tls when it is missing, from the kept CA or
// from a new one that it keeps first. An existing fabric-tls stays: the
// renewal changes it.
func ensureOVNTLS(ctx context.Context, c client.Client, now time.Time) (corev1.Secret, error) {
	name := client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: OVNTLSSecretName}
	var existing corev1.Secret
	err := c.Get(ctx, name, &existing)
	if err == nil || !apierrors.IsNotFound(err) {
		return existing, err
	}
	caCert, caKey, err := keptOrNewOVNCA(ctx, c, now)
	if err != nil {
		return existing, err
	}
	cert, key, err := SignOVNCertificate(caCert, caKey, now)
	if err != nil {
		return existing, err
	}
	if err := c.Create(ctx, ovnTLSSecret(caCert, cert, key)); err != nil && !apierrors.IsAlreadyExists(err) {
		return existing, err
	}
	err = c.Get(ctx, name, &existing)
	return existing, err
}

func ensureOVNCANamespace(ctx context.Context, c client.Client) error {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: OVNCASecretNamespace, Labels: map[string]string{"app.kubernetes.io/managed-by": "bedrock"}}}
	if err := c.Create(ctx, ns); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("make the namespace %s: %w", OVNCASecretNamespace, err)
	}
	return nil
}

func keptOrNewOVNCA(ctx context.Context, c client.Client, now time.Time) ([]byte, []byte, error) {
	var kept corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: OVNCASecretNamespace, Name: OVNCASecretName}, &kept)
	found := err == nil
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, nil, err
	}
	if _, problem := keptCA(kept); found && problem == "" {
		return kept.Data[corev1.TLSCertKey], kept.Data[corev1.TLSPrivateKeyKey], nil
	}
	caCert, caKey, err := NewOVNCA(now)
	if err != nil {
		return nil, nil, err
	}
	if err := ensureOVNCANamespace(ctx, c); err != nil {
		return nil, nil, err
	}
	secret := OVNCASecret(caCert, caKey)
	if found {
		kept.Data = secret.Data
		err = c.Update(ctx, &kept)
	} else {
		err = c.Create(ctx, secret)
	}
	return caCert, caKey, err
}

// keptCA parses the CA of the CA Secret and checks that the key belongs to
// it.
func keptCA(secret corev1.Secret) (*x509.Certificate, string) {
	ca, err := parseCertificatePEM(secret.Data[corev1.TLSCertKey])
	if err != nil {
		return nil, "the CA Secret has no certificate"
	}
	key, err := k0s.ParsePrivateKey(secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil {
		return nil, "the CA Secret has no key"
	}
	if !ca.IsCA || !k0s.SamePublicKey(ca.PublicKey, key.Public()) {
		return nil, "the key of the CA Secret does not belong to its certificate"
	}
	return ca, ""
}

func validateOVNTLSSecret(secret corev1.Secret, now time.Time) error {
	name := client.ObjectKeyFromObject(&secret)
	if !secret.DeletionTimestamp.IsZero() {
		return fmt.Errorf("OVN TLS secret %s is marked for deletion", name)
	}
	pair, err := tls.X509KeyPair(secret.Data["cert"], secret.Data["key"])
	if err != nil {
		return fmt.Errorf("OVN TLS secret %s has an invalid certificate or key: %w", name, err)
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return fmt.Errorf("parse the certificate in OVN TLS secret %s: %w", name, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(secret.Data["cacert"]) {
		return fmt.Errorf("OVN TLS secret %s has no valid CA certificate", name)
	}
	intermediates := x509.NewCertPool()
	for _, raw := range pair.Certificate[1:] {
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			return fmt.Errorf("parse the certificate chain in OVN TLS secret %s: %w", name, err)
		}
		intermediates.AddCert(cert)
	}
	for _, usage := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		if _, err := leaf.Verify(x509.VerifyOptions{CurrentTime: now, Roots: roots, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{usage}}); err != nil {
			return fmt.Errorf("verify the certificate in OVN TLS secret %s: %w", name, err)
		}
	}
	return nil
}
