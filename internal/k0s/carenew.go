package k0s

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"time"

	"k8s.io/client-go/tools/clientcmd"
)

// The k0s CAs. k0s creates them once with a 10-year lifetime
// (spec.api.ca.expiresAfter, spec.storage.etcd.ca.expiresAfter) and never
// renews them (pkg/certificate/manager.go EnsureCA in k0s: an existing key
// and certificate are kept as they are).
var CAFiles = []string{"ca", "front-proxy-ca", "etcd/ca"}

// CAValidity is the lifetime of a renewed CA, the k0s default.
const CAValidity = 87600 * time.Hour

// RenewCA signs a new certificate for the key of an existing CA: the same
// subject, key and subject key ID, a new serial and new dates. Every
// certificate the old CA certificate signed verifies against the new one,
// and every certificate signed with the new one verifies against the old
// one while the old one is valid. So clients can move to the new CA
// certificate one by one, before the old one expires.
func RenewCA(certPEM, keyPEM []byte, now time.Time, validity time.Duration, random io.Reader) ([]byte, error) {
	old, err := parseCertificate(certPEM)
	if err != nil {
		return nil, err
	}
	if !old.IsCA {
		return nil, fmt.Errorf("the certificate %q is not a CA", old.Subject.CommonName)
	}
	key, err := ParsePrivateKey(keyPEM)
	if err != nil {
		return nil, err
	}
	if !SamePublicKey(old.PublicKey, key.Public()) {
		return nil, fmt.Errorf("the key does not belong to the CA %q", old.Subject.CommonName)
	}
	serial, err := rand.Int(random, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	template := &x509.Certificate{
		SerialNumber:          serial,
		RawSubject:            old.RawSubject,
		SubjectKeyId:          old.SubjectKeyId,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(validity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            old.MaxPathLen,
		MaxPathLenZero:        old.MaxPathLenZero,
		KeyUsage:              old.KeyUsage,
		ExtKeyUsage:           old.ExtKeyUsage,
	}
	if len(template.SubjectKeyId) == 0 {
		return nil, fmt.Errorf("the CA %q has no subject key ID", old.Subject.CommonName)
	}
	der, err := x509.CreateCertificate(random, template, template, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

func parseCertificate(certPEM []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

// ParsePrivateKey reads a PKCS #1 (k0s, cfssl), SEC 1 or PKCS #8 key.
func ParsePrivateKey(keyPEM []byte) (crypto.Signer, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	if key, err := x509.ParseECPrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("unknown key format %q", block.Type)
	}
	signer, ok := parsed.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("unsupported key type %T", parsed)
	}
	return signer, nil
}

func SamePublicKey(a, b crypto.PublicKey) bool {
	switch key := a.(type) {
	case *rsa.PublicKey:
		return key.Equal(b)
	case *ecdsa.PublicKey:
		return key.Equal(b)
	case ed25519.PublicKey:
		return key.Equal(b)
	}
	return false
}

// RenewedCA is one CA file that RenewK0sCAs replaced.
type RenewedCA struct {
	Name     string
	Backup   string
	OldUntil time.Time
	NewUntil time.Time
}

// RenewK0sCAs renews the k0s CA certificates under pkiDir in place with
// RenewCA. It copies each old certificate to backupDir first and keeps the
// keys. A CA without its key (a worker) is an error: run it on a
// controller.
func RenewK0sCAs(pkiDir, backupDir string, now time.Time, validity time.Duration) ([]RenewedCA, error) {
	type planned struct {
		name, certPath string
		old, renewed   []byte
	}
	var plan []planned
	for _, name := range CAFiles {
		certPath := filepath.Join(pkiDir, name+".crt")
		certPEM, err := os.ReadFile(certPath)
		if errors.Is(err, os.ErrNotExist) && name != "ca" {
			continue
		}
		if err != nil {
			return nil, err
		}
		keyPEM, err := os.ReadFile(filepath.Join(pkiDir, name+".key"))
		if err != nil {
			return nil, fmt.Errorf("%s: the CA key is missing, run this on a controller: %w", name, err)
		}
		renewed, err := RenewCA(certPEM, keyPEM, now, validity, rand.Reader)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		plan = append(plan, planned{name, certPath, certPEM, renewed})
	}
	var done []RenewedCA
	for _, step := range plan {
		backup := filepath.Join(backupDir, step.name+".crt")
		if err := writeFile(backup, step.old, 0o600); err != nil {
			return done, err
		}
		if err := writeFile(step.certPath, step.renewed, 0o644); err != nil {
			return done, err
		}
		old, _ := parseCertificate(step.old)
		renewed, _ := parseCertificate(step.renewed)
		done = append(done, RenewedCA{Name: step.name, Backup: backup, OldUntil: old.NotAfter, NewUntil: renewed.NotAfter})
	}
	return done, nil
}

// InstallCA puts a renewed CA certificate on a host. It replaces the CA
// file at certPath and the CA data of the kubeconfig files (the kubelet
// kubeconfig, admin.conf) when they hold a certificate with the same key.
// It refuses a certificate with another key: that is not a renewal.
func InstallCA(caPEM []byte, certPath string, kubeconfigs []string, backupDir string) ([]string, error) {
	renewed, err := parseCertificate(caPEM)
	if err != nil {
		return nil, err
	}
	var changed []string
	if current, err := os.ReadFile(certPath); err == nil {
		old, err := parseCertificate(current)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", certPath, err)
		}
		if !SamePublicKey(old.PublicKey, renewed.PublicKey) || !bytes.Equal(old.RawSubject, renewed.RawSubject) {
			return nil, fmt.Errorf("%s: the new CA has another key or subject; this is not a renewal of the same CA", certPath)
		}
		if !bytes.Equal(current, caPEM) {
			if err := writeFile(filepath.Join(backupDir, filepath.Base(certPath)), current, 0o600); err != nil {
				return nil, err
			}
			if err := writeFile(certPath, caPEM, 0o644); err != nil {
				return nil, err
			}
			changed = append(changed, certPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, path := range kubeconfigs {
		updated, err := installKubeconfigCA(path, renewed, caPEM, backupDir)
		if err != nil {
			return changed, err
		}
		if updated {
			changed = append(changed, path)
		}
	}
	return changed, nil
}

// OwnCA is the k0s CA that every controller makes for itself: a joining
// controller gets the cluster and etcd CAs from the join API, but creates
// its own front proxy CA (different key, same subject).
const OwnCA = "front-proxy-ca"

// RenewOwnCA renews the CA at certPath in place with its own key when it is
// the CA of this controller and not the one of caPEM: the same subject,
// another key, and the key next to it. It renews it until the end of
// caPEM, once: a CA that already lasts as long is left alone. own is false
// for any other CA; InstallCA then decides.
func RenewOwnCA(caPEM []byte, certPath, keyPath, backupDir string, now time.Time) (own, renewed bool, until time.Time, err error) {
	given, err := parseCertificate(caPEM)
	if err != nil {
		return false, false, time.Time{}, err
	}
	currentPEM, err := os.ReadFile(certPath)
	if err != nil {
		return false, false, time.Time{}, nil
	}
	current, err := parseCertificate(currentPEM)
	if err != nil || SamePublicKey(current.PublicKey, given.PublicKey) || !bytes.Equal(current.RawSubject, given.RawSubject) {
		return false, false, time.Time{}, nil
	}
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return false, false, time.Time{}, nil
	}
	if !current.NotAfter.Before(given.NotAfter) {
		return true, false, current.NotAfter, nil
	}
	renewedPEM, err := RenewCA(currentPEM, keyPEM, now, given.NotAfter.Sub(now), rand.Reader)
	if err != nil {
		return true, false, time.Time{}, fmt.Errorf("%s: %w", certPath, err)
	}
	if err := writeFile(filepath.Join(backupDir, filepath.Base(certPath)), currentPEM, 0o600); err != nil {
		return true, false, time.Time{}, err
	}
	if err := writeFile(certPath, renewedPEM, 0o644); err != nil {
		return true, false, time.Time{}, err
	}
	return true, true, given.NotAfter, nil
}

func installKubeconfigCA(path string, renewed *x509.Certificate, caPEM []byte, backupDir string) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	config, err := clientcmd.Load(raw)
	if err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	updated := false
	for name, cluster := range config.Clusters {
		if len(cluster.CertificateAuthorityData) == 0 || bytes.Equal(cluster.CertificateAuthorityData, caPEM) {
			continue
		}
		old, err := parseCertificate(cluster.CertificateAuthorityData)
		if err != nil || !SamePublicKey(old.PublicKey, renewed.PublicKey) {
			continue
		}
		config.Clusters[name].CertificateAuthorityData = caPEM
		updated = true
	}
	if !updated {
		return false, nil
	}
	out, err := clientcmd.Write(*config)
	if err != nil {
		return false, err
	}
	if err := writeFile(filepath.Join(backupDir, filepath.Base(path)), raw, 0o600); err != nil {
		return false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return true, writeFile(path, out, info.Mode().Perm())
}

func writeFile(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temp := path + ".bedrock-new"
	if err := os.WriteFile(temp, content, mode); err != nil {
		return err
	}
	if err := os.Chmod(temp, mode); err != nil {
		return err
	}
	return os.Rename(temp, path)
}
