package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor"
	"github.com/cloudyfolks-io/bedrock/internal/authn/factor/factortest"
	"github.com/cloudyfolks-io/bedrock/internal/authn/login"
	"github.com/cloudyfolks-io/bedrock/internal/authn/methods"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

func TestOutsideSignInThroughTheTokenExchange(t *testing.T) {
	ctx := context.Background()
	c, cfg := startTestEnv(t)
	seedCluster(t, c)
	saveSigningKey(t, c, time.Now().Add(-time.Minute))
	redirect := "https://console." + testHost + "/oauth/callback"
	user := &iamv1.User{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "alice"},
		Spec:       iamv1.UserSpec{Username: "alice", Groups: []string{iamv1.GroupAdmins}},
	}
	for _, object := range []client.Object{
		user,
		&iamv1.OAuthClient{
			ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "bedrock-console"},
			Spec: iamv1.OAuthClientSpec{
				ClientID: "bedrock-console", Public: true, RedirectURIs: []string{redirect},
				GrantTypes: []string{iamv1.GrantAuthorizationCode},
			},
		},
		factortest.Provider("sax", iamv1.GroupAdmins),
	} {
		if err := c.Create(ctx, object); err != nil {
			t.Fatal(err)
		}
	}
	enrol := func() *iamv1.Credential {
		t.Helper()
		credential := &iamv1.Credential{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: release.SystemNamespace, Name: "alice-sax",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: iamv1.GroupVersion.String(), Kind: "User", Name: "alice", UID: user.UID}},
			},
			Spec: iamv1.CredentialSpec{UserRef: "alice", Method: "sax"},
		}
		if err := c.Create(ctx, credential); err != nil {
			t.Fatal(err)
		}
		now := metav1.Now()
		credential.Status.EnrolledAt = &now
		if err := c.Status().Update(ctx, credential); err != nil {
			t.Fatal(err)
		}
		return credential
	}
	addon := factortest.Start(t)
	handler, err := New(ctx, Config{RestConfig: cfg, Random: rand.Reader, Clock: time.Now, FactorCertDir: addon.CertDir, FactorDial: addon.Dial})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	host := "sso." + testHost
	verifier := strings.Repeat("v", 48)
	sum := sha256.Sum256([]byte(verifier))

	// signIn returns the browser and the callback of an approved sign-in.
	signIn := func() (*http.Client, *url.URL) {
		t.Helper()
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		browser := noRedirects(server, jar)
		query := url.Values{
			"client_id": {"bedrock-console"}, "redirect_uri": {redirect}, "response_type": {"code"},
			"scope": {"openid"}, "state": {"console-state"}, "code_challenge_method": {"S256"},
			"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		}
		auth := request(t, browser, server, http.MethodGet, host, pathAuthorize+"?"+query.Encode(), nil, nil)
		loginURL, err := url.Parse(auth.Header.Get("Location"))
		if err != nil || loginURL.Query().Get("authRequest") == "" {
			t.Fatalf("authorization status %d, location %q", auth.StatusCode, auth.Header.Get("Location"))
		}
		step, _ := postJSON(t, browser, server, pathLogin+"start", "", map[string]string{"authRequest": loginURL.Query().Get("authRequest")})
		step, _ = postJSON(t, browser, server, pathLoginFactor, step.CSRF, methods.Answer{Type: login.AnswerFactorStart, Method: "sax", Username: "alice"})
		if step.Type != methods.ChallengeFactor {
			t.Fatalf("waiting %+v", step)
		}
		addon.Decide(factor.StateApproved)
		step, _ = postJSON(t, browser, server, pathLoginFactor, step.CSRF, methods.Answer{Type: methods.ChallengeFactor})
		callback, err := url.Parse(step.Redirect)
		if err != nil || step.Type != methods.ChallengeDone || callback.Query().Get("id") == "" {
			t.Fatalf("done %+v", step)
		}
		return browser, callback
	}
	code := func(browser *http.Client, callback *url.URL) string {
		t.Helper()
		resp := request(t, browser, server, http.MethodGet, host, callback.RequestURI(), nil, nil)
		location, err := url.Parse(resp.Header.Get("Location"))
		if err != nil || resp.StatusCode != http.StatusFound || location.Query().Get("code") == "" {
			t.Fatalf("callback status %d, location %q", resp.StatusCode, resp.Header.Get("Location"))
		}
		return location.Query().Get("code")
	}
	exchange := func(browser *http.Client, code string) *http.Response {
		t.Helper()
		form := url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
			"client_id": {"bedrock-console"}, "code_verifier": {verifier},
		}
		return request(t, browser, server, http.MethodPost, host, pathToken,
			strings.NewReader(form.Encode()), http.Header{"Content-Type": {"application/x-www-form-urlencoded"}})
	}

	credential := enrol()
	browser, callback := signIn()
	tokens := readJSON[struct {
		IDToken string `json:"id_token"`
	}](t, exchange(browser, code(browser, callback)), http.StatusOK)
	claims := jwtClaims(t, tokens.IDToken)
	if amr := stringsOf(claims["amr"]); claims["sub"] != "alice" || len(amr) != 1 || amr[0] != "sax" {
		t.Fatalf("claims %+v", claims)
	}

	browser, callback = signIn()
	if err := c.Delete(ctx, credential); err != nil {
		t.Fatal(err)
	}
	if resp := request(t, browser, server, http.MethodGet, host, callback.RequestURI(), nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("callback without the Credential: %d", resp.StatusCode)
	}

	credential = enrol()
	browser, callback = signIn()
	issued := code(browser, callback)
	if err := c.Delete(ctx, credential); err != nil {
		t.Fatal(err)
	}
	// A new Credential under the same name is not the one that signed in.
	enrol()
	if resp := exchange(browser, issued); resp.StatusCode == http.StatusOK {
		t.Fatal("tokens for a replaced Credential")
	}

	sameSiteStart := request(t, browser, server, http.MethodPost, host, pathLoginFactor, strings.NewReader("{}"),
		http.Header{"Content-Type": {"application/json"}, "Sec-Fetch-Site": {"same-site"}})
	if sameSiteStart.StatusCode != http.StatusForbidden {
		t.Fatalf("same-site factor request: %d", sameSiteStart.StatusCode)
	}
}

func TestTheFactorEndpointHoldsNoCredentialSlot(t *testing.T) {
	if isLoginCredentialCheck(httptest.NewRequest(http.MethodPost, pathLoginFactor, nil)) {
		t.Fatal("a call to an add-on would hold an argon2 slot")
	}
}
