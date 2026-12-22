package k0s

import (
	"encoding/base64"
	"encoding/json"
	"fmt"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

type Token struct {
	Version      string            `json:"version"`
	Roles        []string          `json:"roles"`
	K0sToken     string            `json:"k0sToken"`
	K0sConfig    []byte            `json:"k0sConfig,omitempty"`
	VIP          string            `json:"vip"`
	K0sVersion   string            `json:"k0sVersion"`
	K0sChecksums map[string]string `json:"k0sChecksums"`
	SupportedOS  []string          `json:"supportedOS"`
	Mirror       string            `json:"mirror,omitempty"`
	CephxCipher  string            `json:"cephxCipher,omitempty"`
	AuthnFiles   map[string][]byte `json:"authnFiles,omitempty"`
	// ManagementInterface is the kube-vip interface of the cluster. A
	// control-plane join puts the boot-time VIP on it instead of the
	// interface of the default route. Every join advertises the address of
	// the host on it (in ManagementCIDR when set) as its node address.
	ManagementInterface string `json:"managementInterface,omitempty"`
	ManagementCIDR      string `json:"managementCIDR,omitempty"`
	// PodCIDR, ServiceCIDR and JoinCIDR are the networks of the cluster. The
	// join preflight refuses a host inside them. A token without them is
	// from a cluster with the default networks.
	PodCIDR     string `json:"podCIDR,omitempty"`
	ServiceCIDR string `json:"serviceCIDR,omitempty"`
	JoinCIDR    string `json:"joinCIDR,omitempty"`
	// TenantLegs are the tenant legs of the cluster. The join preflight
	// refuses a host that cannot guard them.
	TenantLegs []platformv1.TenantLegSpec `json:"tenantLegs,omitempty"`
}

func EncodeToken(t Token) (string, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func DecodeToken(s string) (Token, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return Token{}, fmt.Errorf("decode token: %w", err)
	}
	var t Token
	if err := json.Unmarshal(raw, &t); err != nil {
		return Token{}, fmt.Errorf("parse token: %w", err)
	}
	if t.Version == "" || t.K0sToken == "" || len(t.Roles) == 0 {
		return Token{}, fmt.Errorf("token is missing required fields")
	}
	return t, nil
}
