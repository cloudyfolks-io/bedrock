package methods

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	oidcclient "github.com/zitadel/oidc/v3/pkg/client"
	"github.com/zitadel/oidc/v3/pkg/client/rp"
	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	"golang.org/x/oauth2"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

type RelyingParties func(ctx context.Context, provider iamv1.IdentityProvider, redirectURI string) (rp.RelyingParty, error)

type expectedNonceKey struct{}

func withExpectedNonce(ctx context.Context, nonce string) context.Context {
	return context.WithValue(ctx, expectedNonceKey{}, nonce)
}

func expectedNonce(ctx context.Context) string {
	nonce, _ := ctx.Value(expectedNonceKey{}).(string)
	return nonce
}

func DefaultRelyingParties(httpClient func(caBundle []byte) *http.Client, clientSecret func(ctx context.Context, provider iamv1.IdentityProvider) (string, error)) RelyingParties {
	return func(ctx context.Context, provider iamv1.IdentityProvider, redirectURI string) (rp.RelyingParty, error) {
		secret, err := clientSecret(ctx, provider)
		if err != nil {
			return nil, err
		}
		return rp.NewRelyingPartyOIDC(
			ctx, provider.Spec.OIDC.Issuer, provider.Spec.OIDC.ClientID, secret, redirectURI, oidcScopes(*provider.Spec.OIDC),
			rp.WithHTTPClient(httpClient([]byte(provider.Spec.CABundle))),
			rp.WithVerifierOpts(rp.WithNonce(expectedNonce)),
		)
	}
}

func oidcScopes(spec iamv1.OIDCProvider) []string {
	if len(spec.Scopes) > 0 {
		return spec.Scopes
	}
	return []string{"openid", "profile", "email", "groups"}
}

// askOfflineAccess adds the scope that brings a refresh token, which lets
// Bedrock see later that the account is still there.
func askOfflineAccess(ctx context.Context, party rp.RelyingParty) error {
	discovered, err := oidcclient.Discover(ctx, party.Issuer(), party.HttpClient())
	if err != nil {
		return err
	}
	if slices.Contains(discovered.ScopesSupported, oidc.ScopeOfflineAccess) {
		config := party.OAuthConfig()
		config.Scopes = append(slices.Clone(config.Scopes), oidc.ScopeOfflineAccess)
	}
	return nil
}

func UpstreamRedirectURI(issuer, provider string) string {
	return issuer + "/api/v1/login/providers/" + provider + "/callback"
}

type UpstreamCookie struct {
	Verifier string `json:"verifier"`
	Nonce    string `json:"nonce"`
	State    string `json:"state"`
}

func EncodeUpstream(c UpstreamCookie) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func DecodeUpstream(v string) (UpstreamCookie, error) {
	raw, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil {
		return UpstreamCookie{}, err
	}
	var c UpstreamCookie
	if err := json.Unmarshal(raw, &c); err != nil {
		return UpstreamCookie{}, err
	}
	return c, nil
}

func stringOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func claimStrings(v any) []string {
	items, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func ClaimsIdentity(provider iamv1.OIDCProvider, claims map[string]any) (ExternalIdentity, error) {
	usernameClaim := stringOr(provider.UsernameClaim, "preferred_username")
	emailClaim := stringOr(provider.EmailClaim, "email")
	nameClaim := stringOr(provider.NameClaim, "name")
	groupsClaim := stringOr(provider.GroupsClaim, "groups")
	raw, _ := claims[usernameClaim].(string)
	if raw == "" {
		return ExternalIdentity{}, errors.New("methods: oidc claims missing the username claim")
	}
	username, err := iamv1.NormalizeUsername(raw)
	if err != nil {
		return ExternalIdentity{}, err
	}
	email, _ := claims[emailClaim].(string)
	name, _ := claims[nameClaim].(string)
	subject, _ := claims["sub"].(string)
	return ExternalIdentity{
		Username:    username,
		DisplayName: name,
		Email:       email,
		Subject:     subject,
		Groups:      claimStrings(claims[groupsClaim]),
	}, nil
}

func UpstreamAMR(claims map[string]any) []string {
	return claimStrings(claims["amr"])
}

func codeChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func withNonce(nonce string) rp.AuthURLOpt {
	return func() []oauth2.AuthCodeOption { return []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("nonce", nonce)} }
}

type oidcMethod struct {
	client       client.Client
	relyingParty RelyingParties
}

func NewOIDC(c client.Client, relyingParty RelyingParties) Method {
	return oidcMethod{client: c, relyingParty: relyingParty}
}

func (m oidcMethod) Name() string { return iamv1.MethodOIDC }

func (m oidcMethod) Kind() Kind { return Primary }

func (m oidcMethod) enabledProvider(ctx context.Context, name string) (iamv1.IdentityProvider, error) {
	var provider iamv1.IdentityProvider
	if err := m.client.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &provider); err != nil {
		return iamv1.IdentityProvider{}, err
	}
	oidcConfig := provider.Spec.OIDC
	if provider.Spec.Disabled || provider.DeletionTimestamp != nil || provider.Spec.Type != iamv1.IdentityProviderTypeOIDC || oidcConfig == nil ||
		strings.TrimSpace(oidcConfig.Issuer) == "" || strings.TrimSpace(oidcConfig.ClientID) == "" {
		return iamv1.IdentityProvider{}, errors.New("methods: oidc provider is unavailable")
	}
	return provider, nil
}

func (m oidcMethod) setup(ctx context.Context, flow Flow) (context.Context, iamv1.IdentityProvider, UpstreamCookie, rp.RelyingParty, error) {
	provider, err := m.enabledProvider(ctx, flow.AuthRequest.Status.Login.Provider)
	if err != nil {
		return ctx, iamv1.IdentityProvider{}, UpstreamCookie{}, nil, err
	}
	cookie, err := DecodeUpstream(flow.AuthRequest.Status.Login.Upstream)
	if err != nil {
		return ctx, iamv1.IdentityProvider{}, UpstreamCookie{}, nil, err
	}
	ctx = withExpectedNonce(ctx, cookie.Nonce)
	redirectURI := UpstreamRedirectURI(op.IssuerFromContext(ctx), provider.Name)
	party, err := m.relyingParty(ctx, provider, redirectURI)
	if err != nil {
		return ctx, iamv1.IdentityProvider{}, UpstreamCookie{}, nil, err
	}
	return ctx, provider, cookie, party, nil
}

func (m oidcMethod) Begin(ctx context.Context, flow Flow, user iamv1.User) (Challenge, error) {
	_, provider, cookie, party, err := m.setup(ctx, flow)
	if err != nil {
		return Challenge{}, err
	}
	if len(provider.Spec.OIDC.Scopes) == 0 {
		if err := askOfflineAccess(ctx, party); err != nil {
			return Challenge{}, err
		}
	}
	authURL := rp.AuthURL(cookie.State, party, rp.WithCodeChallenge(codeChallengeS256(cookie.Verifier)), withNonce(cookie.Nonce))
	return Challenge{Type: ChallengeRedirect, Redirect: authURL}, nil
}

func (m oidcMethod) Complete(ctx context.Context, flow Flow, user iamv1.User, answer Answer) (Result, error) {
	setupCtx, provider, cookie, party, err := m.setup(ctx, flow)
	if err != nil {
		return Result{Failure: FailureProviderError}, nil
	}
	tokens, err := rp.CodeExchange[*oidc.IDTokenClaims](setupCtx, answer.Code, party, rp.WithCodeVerifier(cookie.Verifier))
	if err != nil {
		return Result{Failure: FailureProviderError}, nil
	}
	claims := tokens.IDTokenClaims.Claims
	nonce, _ := claims["nonce"].(string)
	if nonce == "" || nonce != cookie.Nonce {
		return Result{Failure: FailureProviderError}, nil
	}
	current, err := m.enabledProvider(ctx, provider.Name)
	if err != nil || provider.UID == "" || provider.Generation < 1 || current.UID != provider.UID || current.Generation != provider.Generation {
		return Result{Failure: FailureProviderError}, nil
	}
	identity, err := ClaimsIdentity(*current.Spec.OIDC, claims)
	if err != nil {
		return Result{Failure: FailureProviderError}, nil
	}
	identity.Groups = policy.MapGroups(current.Spec.GroupMapping, identity.Groups)
	var existing *iamv1.User
	if user.Name != "" {
		existing = &user
	}
	provisioned, err := m.provision(ctx, existing, provider.Name, identity)
	if errors.Is(err, errUserConflict) {
		return Result{Failure: FailureProviderError}, nil
	}
	if err != nil {
		return Result{}, err
	}
	// The grant comes first: a check that sees the new confirmation then also
	// sees the new token.
	if err := KeepUpstreamGrant(ctx, m.client, provisioned, *current.Spec.OIDC, tokens.RefreshToken); err != nil {
		return Result{}, err
	}
	provisioned, err = confirmUpstream(ctx, m.client, provisioned.Name, identity.Subject, flow.Now)
	if err != nil {
		return Result{}, err
	}
	amr := append(UpstreamAMR(claims), "fed")
	return Result{Subject: &Subject{User: provisioned, AMR: amr}}, nil
}

func (m oidcMethod) provision(ctx context.Context, existing *iamv1.User, providerName string, identity ExternalIdentity) (iamv1.User, error) {
	if existing == nil {
		created := ProvisionUser(nil, providerName, identity)
		created.Spec.Methods = appendMethod(created.Spec.Methods, iamv1.MethodOIDC)
		result, existed, err := CreateOrExistingUser(ctx, m.client, created)
		if err != nil {
			return iamv1.User{}, err
		}
		if !existed {
			return result, nil
		}
		existing = &result
	}
	if sourceMismatch(*existing, providerName) || subjectMismatch(*existing, identity.Subject) {
		return iamv1.User{}, errUserConflict
	}
	return m.updateUser(ctx, existing.Name, providerName, identity)
}

func (m oidcMethod) updateUser(ctx context.Context, name, providerName string, identity ExternalIdentity) (iamv1.User, error) {
	var updated iamv1.User
	err := retry.RetryOnConflict(conflictRetryBackoff, func() error {
		var fresh iamv1.User
		if err := m.client.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &fresh); err != nil {
			return err
		}
		next := ProvisionUser(&fresh, providerName, identity)
		next.Spec.Methods = appendMethod(next.Spec.Methods, iamv1.MethodOIDC)
		if err := m.client.Update(ctx, &next, client.FieldOwner(iamv1.AuthnFieldManager)); err != nil {
			return err
		}
		updated = next
		return nil
	})
	if err != nil {
		return iamv1.User{}, err
	}
	return updated, nil
}

func (m oidcMethod) Enroll(ctx context.Context, user iamv1.User, input Answer) (Enrollment, error) {
	return Enrollment{}, errors.New("methods: oidc has no enrollment step")
}
