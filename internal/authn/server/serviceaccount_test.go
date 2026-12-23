package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/secret"
)

const (
	accountSecret = "brs_0123456789012345678901234567890123456789"
	otherSecret   = "brs_abcdefghijabcdefghijabcdefghijabcdefghij"
	shortSecret   = "brs_012345678901234567890123456789012345678"
)

func hashed(plain string) iamv1.ServiceAccountSecret {
	return iamv1.ServiceAccountSecret{SHA256: secret.SHA256Hex(plain)}
}

func machineAccount(namespace, name string, spec iamv1.ServiceAccountSpec) *iamv1.ServiceAccount {
	return &iamv1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}, Spec: spec}
}

func clientCredentials(t *testing.T, server *httptest.Server, clientID, clientSecret string) *http.Response {
	t.Helper()
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {clientID}, "client_secret": {clientSecret}}
	header := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
	return request(t, server.Client(), server, http.MethodPost, "sso."+testHost, pathToken, strings.NewReader(form.Encode()), header)
}

func seedServiceAccounts(t *testing.T, c client.Client) {
	t.Helper()
	past := metav1.NewTime(time.Now().Add(-time.Minute))
	future := metav1.NewTime(time.Now().Add(time.Hour))
	role := func(name, tenant string) *iamv1.Role {
		rules := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get"}}}
		return &iamv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: iamv1.RoleSpec{TenantRef: tenant, Rules: rules}}
	}
	account := func(namespace, name, roleName string, secrets ...iamv1.ServiceAccountSecret) *iamv1.ServiceAccount {
		return machineAccount(namespace, name, iamv1.ServiceAccountSpec{Role: roleName, Secrets: secrets})
	}
	expired, lasting := hashed(accountSecret), hashed(otherSecret)
	expired.ExpiresAt, lasting.ExpiresAt = &past, &future
	disabled := account("acme-web", "disabled", "viewer", hashed(accountSecret))
	disabled.Spec.Disabled = true
	objects := []client.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme-web"}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other-web"}},
		&iamv1.Project{ObjectMeta: metav1.ObjectMeta{Name: "web"}, Spec: iamv1.ProjectSpec{TenantRef: "acme"}},
		role("acme-operator", "acme"),
		role("auditor", ""),
		role("other-operator", "other"),
		account("acme-web", "ci", "viewer", hashed(accountSecret), lasting),
		account("acme-web", "custom", "acme-operator", hashed(accountSecret)),
		account("acme-web", "global", "auditor", hashed(accountSecret)),
		account("acme-web", "rotating", "editor", expired, lasting),
		account("acme-web", "nosecret", "viewer"),
		account("acme-web", "short", "viewer", hashed(shortSecret)),
		account("acme-web", "missingrole", "acme-missing", hashed(accountSecret)),
		account("acme-web", "foreignrole", "other-operator", hashed(accountSecret)),
		account("acme-web", "norole", "", hashed(accountSecret)),
		account("other-web", "elsewhere", "viewer", hashed(accountSecret)),
		disabled,
		machineAccount("bedrock-system", "cloud", iamv1.ServiceAccountSpec{Secrets: []iamv1.ServiceAccountSecret{hashed(accountSecret)}, Groups: []string{iamv1.GroupAdmins, "ops"}}),
	}
	for _, obj := range objects {
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatalf("create %s: %v", obj.GetName(), err)
		}
	}
}

func TestClientCredentialsGrant(t *testing.T) {
	c, cfg := startTestEnv(t)
	seedCluster(t, c)
	saveSigningKey(t, c, time.Now().Add(-time.Minute))
	seedServiceAccounts(t, c)
	server := newTestServer(t, cfg, time.Now)

	if grants := stringsOf(discoveryOf(t, server, "sso."+testHost)["grant_types_supported"]); !slices.Contains(grants, "client_credentials") {
		t.Fatalf("grant client_credentials missing from %v", grants)
	}

	t.Run("token", func(t *testing.T) {
		body := readJSON[map[string]any](t, clientCredentials(t, server, "acme-web/ci", accountSecret), http.StatusOK)
		if body["refresh_token"] != nil || body["id_token"] != nil {
			t.Fatalf("more than an access token: %v", body)
		}
		claims := jwtClaims(t, body["access_token"].(string))
		if claims["sub"] != "sa:acme-web:ci" || claims["iss"] != testIssuer {
			t.Fatalf("claims %v", claims)
		}
		if got := audienceOf(claims); !reflect.DeepEqual(got, []string{"bedrock"}) {
			t.Fatalf("audience %v", got)
		}
		if got := stringsOf(claims["groups"]); !reflect.DeepEqual(got, []string{"scope:acme-web:viewer"}) {
			t.Fatalf("groups %v", got)
		}
		if lifetime := claims["exp"].(float64) - claims["iat"].(float64); lifetime < 590 || lifetime > 601 {
			t.Fatalf("lifetime %v", lifetime)
		}
		if claims["bedrock_secret"] != secret.SHA256Hex(accountSecret)[:16] {
			t.Fatalf("secret claim %v", claims["bedrock_secret"])
		}
		var stored iamv1.ServiceAccount
		if err := c.Get(context.Background(), client.ObjectKey{Namespace: "acme-web", Name: "ci"}, &stored); err != nil {
			t.Fatal(err)
		}
		if stored.Status.LastUsed == nil {
			t.Fatal("lastUsed is not set")
		}
		// A second token within the minute writes nothing.
		readJSON[map[string]any](t, clientCredentials(t, server, "acme-web/ci", accountSecret), http.StatusOK)
		var after iamv1.ServiceAccount
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(&stored), &after); err != nil {
			t.Fatal(err)
		}
		if after.ResourceVersion != stored.ResourceVersion {
			t.Fatalf("written again: %v then %v", stored.Status.LastUsed, after.Status.LastUsed)
		}
	})

	t.Run("basic auth", func(t *testing.T) {
		header := http.Header{"Content-Type": {"application/x-www-form-urlencoded"}}
		req, err := http.NewRequest(http.MethodPost, "https://unused", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(url.QueryEscape("acme-web/ci"), otherSecret)
		header.Set("Authorization", req.Header.Get("Authorization"))
		resp := request(t, server.Client(), server, http.MethodPost, "sso."+testHost, pathToken, strings.NewReader("grant_type=client_credentials"), header)
		body := readJSON[map[string]any](t, resp, http.StatusOK)
		if claims := jwtClaims(t, body["access_token"].(string)); claims["bedrock_secret"] != secret.SHA256Hex(otherSecret)[:16] {
			t.Fatalf("secret claim %v", claims["bedrock_secret"])
		}
	})

	for _, tc := range []struct {
		account, secret string
		groups          []string
	}{
		{"acme-web/custom", accountSecret, []string{"scope:acme-web:acme-operator"}},
		{"acme-web/global", accountSecret, []string{"scope:acme-web:auditor"}},
		{"acme-web/rotating", otherSecret, []string{"scope:acme-web:editor"}},
		{"bedrock-system/cloud", accountSecret, []string{iamv1.GroupAdmins, "ops"}},
	} {
		t.Run(tc.account, func(t *testing.T) {
			body := readJSON[map[string]any](t, clientCredentials(t, server, tc.account, tc.secret), http.StatusOK)
			if got := stringsOf(jwtClaims(t, body["access_token"].(string))["groups"]); !reflect.DeepEqual(got, tc.groups) {
				t.Fatalf("groups %v, want %v", got, tc.groups)
			}
		})
	}

	for name, tc := range map[string]struct{ account, secret, code string }{
		"wrong secret":    {"acme-web/ci", accountSecret + "x", "invalid_client"},
		"expired secret":  {"acme-web/rotating", accountSecret, "invalid_client"},
		"no secret":       {"acme-web/nosecret", accountSecret, "invalid_client"},
		"short secret":    {"acme-web/short", shortSecret, "invalid_client"},
		"disabled":        {"acme-web/disabled", accountSecret, "invalid_client"},
		"missing account": {"acme-web/nobody", accountSecret, "invalid_client"},
		"no namespace":    {"ci", accountSecret, "invalid_client"},
		"odd name":        {"acme-web/ci/x", accountSecret, "invalid_client"},
		"odd namespace":   {"%/ci", accountSecret, "invalid_client"},
		"missing role":    {"acme-web/missingrole", accountSecret, "invalid_grant"},
		"foreign role":    {"acme-web/foreignrole", accountSecret, "invalid_grant"},
		"no role":         {"acme-web/norole", accountSecret, "invalid_grant"},
		"not a project":   {"other-web/elsewhere", accountSecret, "invalid_grant"},
	} {
		t.Run(name, func(t *testing.T) {
			body := readJSON[map[string]any](t, clientCredentials(t, server, tc.account, tc.secret), http.StatusBadRequest)
			if body["error"] != tc.code || body["access_token"] != nil {
				t.Fatalf("answer %v, want %s", body, tc.code)
			}
		})
	}

	t.Run("the token of an account is no sign-in of a user", func(t *testing.T) {
		body := readJSON[map[string]any](t, clientCredentials(t, server, "acme-web/ci", accountSecret), http.StatusOK)
		header := http.Header{"Authorization": {"Bearer " + body["access_token"].(string)}}
		resp := request(t, server.Client(), server, http.MethodGet, "sso."+testHost, pathUserinfo, nil, header)
		if resp.StatusCode == http.StatusOK {
			t.Fatalf("userinfo answered %d", resp.StatusCode)
		}
	})
}
