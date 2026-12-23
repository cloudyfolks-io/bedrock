package settings

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/url"
	"strings"
	"unicode"
)

const (
	AuditExportURL     = "audit.export-url"
	AuditExportCA      = "audit.export-ca"
	AuditExportObjects = "audit.export-objects"
)

func auditExportDefinitions() []Definition {
	return []Definition{
		{AuditExportURL, "", "HTTPS URL that receives the audit log of the API server. Empty means no export. A bearer token comes from the key token of the Secret bedrock-audit-export in bedrock-system.", httpsURL},
		{AuditExportCA, "", "PEM certificates that sign the certificate of the audit receiver, besides the system CAs and platform.additional-ca.", certificateBundle},
		{AuditExportObjects, "false", "Export the objects of the requests too, as they were sent and stored. They can hold secrets of users, such as the user data of a virtual machine or the environment of a container.", boolean},
	}
}

func httpsURL(v string) error {
	if v == "" {
		return nil
	}
	invalid := errors.New("value is not an https URL with a host, without user information and without control characters")
	if strings.ContainsFunc(v, unicode.IsControl) {
		return invalid
	}
	parsed, err := url.Parse(v)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return invalid
	}
	return nil
}

func certificateBundle(v string) error {
	if v == "" {
		return nil
	}
	invalid := errors.New("value is not a bundle of PEM certificates")
	rest := []byte(v)
	for len(bytes.TrimSpace(rest)) > 0 {
		block, next := pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return invalid
		}
		if _, err := x509.ParseCertificate(block.Bytes); err != nil {
			return invalid
		}
		rest = next
	}
	return nil
}
