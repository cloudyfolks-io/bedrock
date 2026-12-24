package saxesstest

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"
)

const consoleClient = "bedrock-console"

type challenge struct {
	Type          string   `json:"type"`
	CSRF          string   `json:"csrf"`
	Methods       []string `json:"methods"`
	SignInMethods []choice `json:"signInMethods"`
	Factors       []choice `json:"factors"`
	Factor        *struct {
		Name      string    `json:"name"`
		Code      string    `json:"code"`
		ExpiresAt time.Time `json:"expiresAt"`
	} `json:"factor"`
	Redirect string `json:"redirect"`
	Error    *struct {
		Code string `json:"code"`
	} `json:"error"`
}

type choice struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
}

func (c challenge) failure() string {
	if c.Error == nil {
		return ""
	}
	return c.Error.Code
}

func (c challenge) require(t *testing.T, step string) challenge {
	t.Helper()
	if c.Type != step || c.Error != nil {
		t.Fatalf("challenge %q with error %q, want %s", c.Type, c.failure(), step)
	}
	return c
}

// browser is one browser at the sign-in host, with its cookies.
type browser struct {
	in       *Installation
	http     *http.Client
	verifier string
}

func newBrowser(t *testing.T, in *Installation) *browser {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &browser{in: in, http: &http.Client{
		Jar: jar, Transport: in.Transport, Timeout: time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (b *browser) issuer() string { return "https://sso." + b.in.Host }

func (b *browser) do(t *testing.T, request *http.Request) (int, http.Header, []byte) {
	t.Helper()
	response, err := b.http.Do(request)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("%s %s: %v", request.Method, request.URL.Path, err)
	}
	return response.StatusCode, response.Header, data
}

func (b *browser) json(t *testing.T, method, path, csrf string, body any) (int, []byte) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	request, err := http.NewRequest(method, b.issuer()+path, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if csrf != "" {
		request.Header.Set("X-CSRF-Token", csrf)
	}
	status, _, data := b.do(t, request)
	return status, data
}

func (b *browser) login(t *testing.T, path, csrf string, body any) challenge {
	t.Helper()
	status, data := b.json(t, http.MethodPost, path, csrf, body)
	var out challenge
	if status != http.StatusOK || json.Unmarshal(data, &out) != nil {
		t.Fatalf("POST %s: %d %s", path, status, data)
	}
	return out
}

func (b *browser) answer(t *testing.T, ch challenge, answer map[string]any) challenge {
	t.Helper()
	return b.login(t, "/api/v1/login/answer", ch.CSRF, answer)
}

func (b *browser) factor(t *testing.T, ch challenge, answer map[string]any) challenge {
	t.Helper()
	return b.login(t, "/api/v1/login/factor", ch.CSRF, answer)
}

// check is the button Check approval of a wait.
func (b *browser) check(t *testing.T, ch challenge) challenge {
	t.Helper()
	return b.factor(t, ch, map[string]any{"type": "factor"})
}

func (b *browser) consoleRedirect() string { return "https://console." + b.in.Host + "/oauth/callback" }

// open starts a sign-in of the console, which alone offers the outside methods.
func (b *browser) open(t *testing.T) challenge {
	t.Helper()
	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	b.verifier = base64.RawURLEncoding.EncodeToString(random)
	sum := sha256.Sum256([]byte(b.verifier))
	query := url.Values{
		"client_id": {consoleClient}, "redirect_uri": {b.consoleRedirect()}, "response_type": {"code"},
		"scope": {"openid"}, "state": {"saxess"}, "code_challenge_method": {"S256"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
	}
	request, err := http.NewRequest(http.MethodGet, b.issuer()+"/oauth/v2/authorize?"+query.Encode(), nil)
	if err != nil {
		t.Fatal(err)
	}
	status, header, data := b.do(t, request)
	location, err := url.Parse(header.Get("Location"))
	if err != nil || location.Query().Get("authRequest") == "" {
		t.Fatalf("authorize: %d %s %s", status, header.Get("Location"), data)
	}
	return b.login(t, "/api/v1/login/start", "", map[string]any{"authRequest": location.Query().Get("authRequest")}).require(t, "username")
}

func (b *browser) password(t *testing.T, username, password string) challenge {
	t.Helper()
	ch := b.answer(t, b.open(t), map[string]any{"type": "username", "username": username})
	ch.require(t, "password")
	b.in.attempt(t, username)
	return b.answer(t, ch, map[string]any{"type": "password", "password": password})
}

// amr finishes a sign-in as the console does and returns how it was made.
func (b *browser) amr(t *testing.T, ch challenge) []string {
	t.Helper()
	ch.require(t, "done")
	request, err := http.NewRequest(http.MethodGet, ch.Redirect, nil)
	if err != nil {
		t.Fatal(err)
	}
	status, header, data := b.do(t, request)
	location, err := url.Parse(header.Get("Location"))
	if err != nil || location.Query().Get("code") == "" {
		t.Fatalf("callback: %d %s %s", status, header.Get("Location"), data)
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "client_id": {consoleClient}, "code": {location.Query().Get("code")},
		"redirect_uri": {b.consoleRedirect()}, "code_verifier": {b.verifier},
	}
	request, err = http.NewRequest(http.MethodPost, b.issuer()+"/oauth/v2/token", strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.SetBasicAuth(consoleClient, b.in.ConsoleSecret)
	status, _, data = b.do(t, request)
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	var claims struct {
		AMR []string `json:"amr"`
	}
	parts := []string{}
	if status == http.StatusOK && json.Unmarshal(data, &tokens) == nil {
		parts = strings.Split(tokens.IDToken, ".")
	}
	if len(parts) != 3 {
		t.Fatalf("token: %d %s", status, data)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(payload, &claims) != nil {
		t.Fatalf("token: cannot read the claims: %v", err)
	}
	return claims.AMR
}

type account struct {
	CSRF    string `json:"csrf"`
	Factors []struct {
		Name     string `json:"name"`
		Enrolled bool   `json:"enrolled"`
	} `json:"factors"`
}

func (b *browser) account(t *testing.T) account {
	t.Helper()
	status, data := b.json(t, http.MethodGet, "/api/v1/account", "", nil)
	var out account
	if status != http.StatusOK || json.Unmarshal(data, &out) != nil {
		t.Fatalf("account: %d %s", status, data)
	}
	return out
}

// change sends a change of the account page and decodes a 200 answer into out.
func (b *browser) change(t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	status, data := b.json(t, method, path, b.account(t).CSRF, body)
	if status != want || (out != nil && json.Unmarshal(data, out) != nil) {
		t.Fatalf("%s %s: %d %s, want %d", method, path, status, data, want)
	}
}
