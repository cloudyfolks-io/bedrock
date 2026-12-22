package methods

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/go-ldap/ldap/v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/policy"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func UserFilter(search iamv1.LDAPUserSearch, username string) string {
	filter := search.Filter
	if filter == "" {
		filter = "(objectClass=person)"
	}
	return fmt.Sprintf("(&%s(%s=%s))", filter, search.UsernameAttribute, ldap.EscapeFilter(username))
}

func GroupFilter(search iamv1.LDAPGroupSearch, userDN string) string {
	filter := search.Filter
	if filter == "" {
		filter = "(objectClass=groupOfNames)"
	}
	return fmt.Sprintf("(&%s(%s=%s))", filter, search.MemberAttribute, ldap.EscapeFilter(userDN))
}

func appendMethod(methods []string, method string) []string {
	for _, m := range methods {
		if m == method {
			return methods
		}
	}
	return append(append([]string{}, methods...), method)
}

func providerSecrets(ctx context.Context, c client.Client, provider iamv1.IdentityProvider) ([]byte, string, error) {
	var sec corev1.Secret
	if err := c.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: provider.Spec.SecretRef}, &sec); err != nil {
		return nil, "", err
	}
	return []byte(provider.Spec.CABundle), string(sec.Data["bindPassword"]), nil
}

func commonName(dn string) (string, bool) {
	parsed, err := ldap.ParseDN(dn)
	if err != nil || len(parsed.RDNs) == 0 {
		return "", false
	}
	for _, attr := range parsed.RDNs[0].Attributes {
		if strings.EqualFold(attr.Type, "CN") {
			return attr.Value, true
		}
	}
	return "", false
}

func ldapGroupsFor(conn LDAPConn, provider iamv1.IdentityProvider, entry *ldap.Entry) ([]string, error) {
	if provider.Spec.LDAP.MemberOfAttribute != "" {
		names := make([]string, 0)
		for _, dn := range entry.GetAttributeValues(provider.Spec.LDAP.MemberOfAttribute) {
			if cn, ok := commonName(dn); ok {
				names = append(names, cn)
			}
		}
		return names, nil
	}
	if provider.Spec.LDAP.GroupSearch == nil {
		return nil, nil
	}
	result, err := conn.Search(ldap.NewSearchRequest(
		provider.Spec.LDAP.GroupSearch.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false,
		GroupFilter(*provider.Spec.LDAP.GroupSearch, entry.DN), []string{provider.Spec.LDAP.GroupSearch.NameAttribute}, nil,
	))
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(result.Entries))
	for _, e := range result.Entries {
		names = append(names, e.GetAttributeValue(provider.Spec.LDAP.GroupSearch.NameAttribute))
	}
	return names, nil
}

type ldapMethod struct {
	client client.Client
	dial   LDAPDialer
}

func NewLDAP(c client.Client, dial LDAPDialer) Method {
	return ldapMethod{client: c, dial: dial}
}

func (m ldapMethod) Name() string { return iamv1.MethodLDAP }

func (m ldapMethod) Kind() Kind { return Primary }

func (m ldapMethod) Begin(ctx context.Context, flow Flow, user iamv1.User) (Challenge, error) {
	return Challenge{Type: ChallengePassword, Username: flow.AuthRequest.Status.Login.Username}, nil
}

func (m ldapMethod) Complete(ctx context.Context, flow Flow, user iamv1.User, answer Answer) (Result, error) {
	if answer.Password == "" {
		return Result{Failure: FailureInvalidCredentials}, nil
	}
	providerName := flow.AuthRequest.Status.Login.Provider
	var provider iamv1.IdentityProvider
	if err := m.client.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: providerName}, &provider); err != nil {
		return Result{Failure: FailureProviderError}, nil
	}
	identity, ok, err := m.authenticate(ctx, provider, flow.AuthRequest.Status.Login.Username, answer.Password)
	if err != nil {
		return Result{Failure: FailureProviderError}, nil
	}
	if !ok {
		return Result{Failure: FailureInvalidCredentials}, nil
	}
	var existing *iamv1.User
	if user.Name != "" {
		existing = &user
	}
	provisioned, err := m.provision(ctx, existing, providerName, identity)
	if errors.Is(err, errUserConflict) {
		return Result{Failure: FailureInvalidCredentials}, nil
	}
	if err != nil {
		return Result{}, err
	}
	provisioned, err = confirmUpstream(ctx, m.client, provisioned.Name, "", flow.Now)
	if err != nil {
		return Result{}, err
	}
	return Result{Subject: &Subject{User: provisioned, AMR: []string{"pwd"}}}, nil
}

func (m ldapMethod) provision(ctx context.Context, existing *iamv1.User, providerName string, identity ExternalIdentity) (iamv1.User, error) {
	if existing == nil {
		created := ProvisionUser(nil, providerName, identity)
		created.Spec.Methods = appendMethod(created.Spec.Methods, iamv1.MethodLDAP)
		result, existed, err := CreateOrExistingUser(ctx, m.client, created)
		if err != nil {
			return iamv1.User{}, err
		}
		if !existed {
			return result, nil
		}
		existing = &result
	}
	if sourceMismatch(*existing, providerName) {
		return iamv1.User{}, errUserConflict
	}
	return m.updateUser(ctx, existing.Name, providerName, identity)
}

func (m ldapMethod) updateUser(ctx context.Context, name, providerName string, identity ExternalIdentity) (iamv1.User, error) {
	var updated iamv1.User
	err := retry.RetryOnConflict(conflictRetryBackoff, func() error {
		var fresh iamv1.User
		if err := m.client.Get(ctx, client.ObjectKey{Namespace: release.SystemNamespace, Name: name}, &fresh); err != nil {
			return err
		}
		next := ProvisionUser(&fresh, providerName, identity)
		next.Spec.Methods = appendMethod(next.Spec.Methods, iamv1.MethodLDAP)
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

func (m ldapMethod) Enroll(ctx context.Context, user iamv1.User, input Answer) (Enrollment, error) {
	return Enrollment{}, errors.New("methods: ldap has no enrollment step")
}

func (m ldapMethod) authenticate(ctx context.Context, provider iamv1.IdentityProvider, username, password string) (ExternalIdentity, bool, error) {
	caBundle, bindPassword, err := providerSecrets(ctx, m.client, provider)
	if err != nil {
		return ExternalIdentity{}, false, err
	}
	conn, err := m.dial(ctx, provider, caBundle)
	if err != nil {
		return ExternalIdentity{}, false, err
	}
	defer conn.Close()
	if err := conn.Bind(provider.Spec.LDAP.BindDN, bindPassword); err != nil {
		return ExternalIdentity{}, false, err
	}
	result, err := conn.Search(ldap.NewSearchRequest(
		provider.Spec.LDAP.UserSearch.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false,
		UserFilter(provider.Spec.LDAP.UserSearch, username), nil, nil,
	))
	if err != nil {
		return ExternalIdentity{}, false, err
	}
	if len(result.Entries) != 1 {
		return ExternalIdentity{}, false, nil
	}
	entry := result.Entries[0]
	if err := conn.Bind(entry.DN, password); err != nil {
		return ExternalIdentity{}, false, nil
	}
	if err := conn.Bind(provider.Spec.LDAP.BindDN, bindPassword); err != nil {
		return ExternalIdentity{}, false, err
	}
	groups, err := ldapGroupsFor(conn, provider, entry)
	if err != nil {
		return ExternalIdentity{}, false, err
	}
	normalized, err := iamv1.NormalizeUsername(entry.GetAttributeValue(provider.Spec.LDAP.UserSearch.UsernameAttribute))
	if err != nil {
		return ExternalIdentity{}, false, err
	}
	return ExternalIdentity{
		Username:    normalized,
		DisplayName: entry.GetAttributeValue(provider.Spec.LDAP.UserSearch.DisplayNameAttribute),
		Email:       entry.GetAttributeValue(provider.Spec.LDAP.UserSearch.EmailAttribute),
		Groups:      policy.MapGroups(provider.Spec.GroupMapping, groups),
	}, true, nil
}

func LDAPProviderFor(ctx context.Context, c client.Client, dial LDAPDialer, username string) (string, bool, error) {
	var providers iamv1.IdentityProviderList
	if err := c.List(ctx, &providers, client.InNamespace(release.SystemNamespace)); err != nil {
		return "", false, err
	}
	sort.Slice(providers.Items, func(i, j int) bool { return providers.Items[i].Name < providers.Items[j].Name })
	for _, provider := range providers.Items {
		if provider.Spec.Type != iamv1.MethodLDAP || provider.Spec.Disabled {
			continue
		}
		if matched, err := ldapHasOneEntry(ctx, c, dial, provider, username); err == nil && matched {
			return provider.Name, true, nil
		}
	}
	return "", false, nil
}

func ldapHasOneEntry(ctx context.Context, c client.Client, dial LDAPDialer, provider iamv1.IdentityProvider, username string) (bool, error) {
	conn, err := ConnectLDAP(ctx, c, dial, provider)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	entries, err := searchUser(conn, provider, username)
	return len(entries) == 1, err
}

// ConnectLDAP dials the directory and binds as the account that searches it.
func ConnectLDAP(ctx context.Context, c client.Client, dial LDAPDialer, provider iamv1.IdentityProvider) (LDAPConn, error) {
	caBundle, bindPassword, err := providerSecrets(ctx, c, provider)
	if err != nil {
		return nil, err
	}
	conn, err := dial(ctx, provider, caBundle)
	if err != nil {
		return nil, err
	}
	if err := conn.Bind(provider.Spec.LDAP.BindDN, bindPassword); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func searchUser(conn LDAPConn, provider iamv1.IdentityProvider, username string) ([]*ldap.Entry, error) {
	result, err := conn.Search(ldap.NewSearchRequest(
		provider.Spec.LDAP.UserSearch.BaseDN, ldap.ScopeWholeSubtree, ldap.NeverDerefAliases, 0, 0, false,
		UserFilter(provider.Spec.LDAP.UserSearch, username), nil, nil,
	))
	if err != nil {
		return nil, err
	}
	return result.Entries, nil
}

var ErrAmbiguousLDAPUser = errors.New("methods: the user filter matches more than one entry")

// FindLDAPUser gives the Bedrock groups of the user. found is false when the
// directory answers that no entry matches the user filter.
func FindLDAPUser(conn LDAPConn, provider iamv1.IdentityProvider, username string) ([]string, bool, error) {
	entries, err := searchUser(conn, provider, username)
	if err != nil || len(entries) == 0 {
		return nil, false, err
	}
	if len(entries) > 1 {
		return nil, false, ErrAmbiguousLDAPUser
	}
	groups, err := ldapGroupsFor(conn, provider, entries[0])
	if err != nil {
		return nil, false, err
	}
	return policy.MapGroups(provider.Spec.GroupMapping, groups), true, nil
}
