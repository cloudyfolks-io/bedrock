package store

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/zitadel/oidc/v3/pkg/oidc"
	"github.com/zitadel/oidc/v3/pkg/op"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	serviceAccountSecretPrefix = "brs_"
	serviceAccountSecretLength = len(serviceAccountSecretPrefix) + 40
	serviceAccountSecrets      = 2
	lastUsedInterval           = time.Minute
)

var errServiceAccountExchange = errors.New("the token server issues the tokens of service accounts")

// ServiceAccountTokenRequest is the token that a signed-in ServiceAccount gets.
type ServiceAccountTokenRequest struct {
	subject  string
	groups   []string
	secretID string
}

func (r *ServiceAccountTokenRequest) GetSubject() string    { return r.subject }
func (r *ServiceAccountTokenRequest) GetAudience() []string { return []string{audienceBedrock} }
func (r *ServiceAccountTokenRequest) GetScopes() []string   { return nil }

func (r *ServiceAccountTokenRequest) claims() map[string]any {
	return map[string]any{"groups": append([]string{}, r.groups...), iamv1.ClaimServiceAccountSecret: r.secretID}
}

// ServiceAccountClient is a ServiceAccount that showed its secret.
type ServiceAccountClient struct {
	Client
	token *ServiceAccountTokenRequest
}

func (c ServiceAccountClient) TokenRequest() op.TokenRequest {
	return c.token
}

// ClientCredentials signs in the ServiceAccount <namespace>/<name>.
func (s *Store) ClientCredentials(ctx context.Context, clientID, clientSecret string) (op.Client, error) {
	account, found, err := s.serviceAccount(ctx, clientID)
	if err != nil {
		return nil, err
	}
	now := s.clock()
	// A missing account costs the same comparisons as one with two secrets.
	hash, id := secret.SHA256Hex(clientSecret), ""
	for i := range serviceAccountSecrets {
		stored := iamv1.ServiceAccountSecret{SHA256: strings.Repeat("-", len(hash))}
		if i < len(account.Spec.Secrets) {
			stored = account.Spec.Secrets[i]
		}
		if secret.Equal(stored.SHA256, hash) && policy.SecretUsable(stored, now) {
			id = policy.SecretID(stored.SHA256)
		}
	}
	long := len(clientSecret) >= serviceAccountSecretLength && strings.HasPrefix(clientSecret, serviceAccountSecretPrefix)
	if !found || account.Spec.Disabled || id == "" || !long {
		return nil, oidc.ErrInvalidClient()
	}
	if err := s.checkServiceAccountRole(ctx, account); err != nil {
		return nil, err
	}
	if account.Status.LastUsed == nil || now.Sub(account.Status.LastUsed.Time) >= lastUsedInterval {
		if err := s.touchServiceAccount(ctx, account); err != nil {
			slog.WarnContext(ctx, "write the last use of a service account", "account", clientID, "error", err)
		}
	}
	return ServiceAccountClient{
		Client: ToClient(iamv1.OAuthClient{Spec: iamv1.OAuthClientSpec{ClientID: clientID, GrantTypes: []string{iamv1.GrantClientCredentials}}}),
		token: &ServiceAccountTokenRequest{
			subject:  iamv1.SubjectServiceAccount + account.Namespace + ":" + account.Name,
			groups:   policy.ServiceAccountGroups(account),
			secretID: id,
		},
	}, nil
}

// ClientCredentialsTokenRequest is never called: the token server builds the
// token from the client, which knows the secret that was shown.
func (s *Store) ClientCredentialsTokenRequest(context.Context, string, []string) (op.TokenRequest, error) {
	return nil, errServiceAccountExchange
}

func (s *Store) serviceAccount(ctx context.Context, clientID string) (iamv1.ServiceAccount, bool, error) {
	namespace, name, _ := strings.Cut(clientID, "/")
	if len(validation.IsDNS1123Label(namespace)) > 0 || len(validation.IsDNS1123Subdomain(name)) > 0 {
		return iamv1.ServiceAccount{}, false, nil
	}
	var account iamv1.ServiceAccount
	err := s.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &account)
	if isNotFound(err) {
		return iamv1.ServiceAccount{}, false, nil
	}
	return account, err == nil, err
}

// checkServiceAccountRole refuses an account outside bedrock-system and outside
// a project, and one with a role that its project does not have.
func (s *Store) checkServiceAccountRole(ctx context.Context, account iamv1.ServiceAccount) error {
	if account.Namespace == release.SystemNamespace {
		return nil
	}
	refused := oidc.ErrInvalidGrant().WithDescription("the account has no role in a project")
	// A tenant name has no hyphen.
	tenant, name, _ := strings.Cut(account.Namespace, "-")
	var project iamv1.Project
	err := s.reader.Get(ctx, client.ObjectKey{Name: name}, &project)
	if isNotFound(err) || name == "" || err == nil && project.Spec.TenantRef != tenant {
		return refused
	}
	if err != nil {
		return err
	}
	switch account.Spec.Role {
	case iamv1.MemberRoleOwner, iamv1.MemberRoleEditor, iamv1.MemberRoleViewer:
		return nil
	case "":
		return refused
	}
	var role iamv1.Role
	err = s.reader.Get(ctx, client.ObjectKey{Name: account.Spec.Role}, &role)
	if isNotFound(err) || err == nil && (role.Spec.TenantRef != "" && role.Spec.TenantRef != tenant || !role.DeletionTimestamp.IsZero()) {
		return refused
	}
	return err
}

func (s *Store) touchServiceAccount(ctx context.Context, account iamv1.ServiceAccount) error {
	used := metav1.NewTime(s.clock())
	return ssa.ApplyStatus(ctx, s.client, &iamv1.ServiceAccount{
		TypeMeta:   metav1.TypeMeta{APIVersion: iamv1.GroupVersion.String(), Kind: "ServiceAccount"},
		ObjectMeta: metav1.ObjectMeta{Name: account.Name, Namespace: account.Namespace},
		Status:     iamv1.ServiceAccountStatus{LastUsed: &used},
	}, iamv1.AuthnFieldManager)
}
