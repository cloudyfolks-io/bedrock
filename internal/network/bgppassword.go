package network

import (
	"context"
	"fmt"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// BGPPasswordNamespace holds the Secret that network.bgp.password-secret
	// names; its key BGPPasswordKey is the TCP-MD5 password of every peer.
	BGPPasswordNamespace = "bedrock-system"
	BGPPasswordKey       = "password"
	// Linux refuses a TCP-MD5 key longer than 80 bytes, and FRR takes the
	// password as one word.
	maxBGPPasswordBytes = 80
	bgpPasswordRecheck  = 5 * 60 // seconds
)

// Password holds a secret value. It never prints: the reconciler, its
// events and its errors only ever show the name of the Secret.
type Password string

func (Password) String() string   { return "<redacted>" }
func (Password) GoString() string { return "<redacted>" }

// ValidBGPPassword checks the rules of FRR and Linux for a TCP-MD5 password.
// The error never contains the password.
func ValidBGPPassword(value string) error {
	switch {
	case value == "":
		return fmt.Errorf("the password is empty")
	case len(value) > maxBGPPasswordBytes:
		return fmt.Errorf("the password has %d bytes, Linux accepts at most %d", len(value), maxBGPPasswordBytes)
	}
	for _, r := range value {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == unicode.ReplacementChar {
			return fmt.Errorf("the password must be one word without spaces or control characters")
		}
	}
	return nil
}

// bgpPassword reads the password that the Setting names. The error names
// the Secret and the rule, never the value.
func bgpPassword(ctx context.Context, c client.Reader, name string) (Password, error) {
	var secret corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: BGPPasswordNamespace, Name: name}, &secret)
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("network.bgp.password-secret names the Secret %s/%s, which does not exist", BGPPasswordNamespace, name)
	}
	if err != nil {
		return "", fmt.Errorf("read the Secret %s/%s of network.bgp.password-secret: %s", BGPPasswordNamespace, name, apierrors.ReasonForError(err))
	}
	value, found := secret.Data[BGPPasswordKey]
	if !found {
		return "", fmt.Errorf("the Secret %s/%s of network.bgp.password-secret has no key %s", BGPPasswordNamespace, name, BGPPasswordKey)
	}
	if err := ValidBGPPassword(string(value)); err != nil {
		return "", fmt.Errorf("the Secret %s/%s of network.bgp.password-secret: %w", BGPPasswordNamespace, name, err)
	}
	return Password(value), nil
}
