package plugin

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudyfolks-io/bedrock/internal/cliauth"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func fakeIDToken(sub string) string {
	payload, _ := json.Marshal(map[string]string{"sub": sub})
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

func successTokens(sub string) func(*http.Request) map[string]any {
	return func(*http.Request) map[string]any {
		return map[string]any{
			"access_token":  "access-" + sub,
			"refresh_token": "refresh-" + sub,
			"id_token":      fakeIDToken(sub),
			"token_type":    "Bearer",
			"expires_in":    3600,
		}
	}
}

func newFakeOP(t *testing.T, tokenResponse func(*http.Request) map[string]any) *httptest.Server {
	mux := http.NewServeMux()
	var issuer string
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"authorization_endpoint":        issuer + "/authorize",
			"token_endpoint":                issuer + "/token",
			"device_authorization_endpoint": issuer + "/device_authorization",
		})
	})
	mux.HandleFunc("/device_authorization", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"device_code":               "devicecode",
			"user_code":                 "ABCD-EFGH",
			"verification_uri":          issuer + "/device",
			"verification_uri_complete": issuer + "/device?user_code=ABCD-EFGH",
			"expires_in":                600,
			"interval":                  1, // 0 means the default of five seconds
		})
	})
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		redirect := r.URL.Query().Get("redirect_uri")
		state := r.URL.Query().Get("state")
		http.Redirect(w, r, redirect+"?code=authcode&state="+state, http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenResponse(r))
	})
	mux.HandleFunc("/api/v1/cluster", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"server": "https://api.test", "certificateAuthority": "-----BEGIN CERTIFICATE-----\nMA==\n-----END CERTIFICATE-----\n"})
	})
	ts := httptest.NewServer(mux)
	issuer = ts.URL
	t.Cleanup(ts.Close)
	return ts
}

type failingTransport struct{}

func (failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("network must not be used for a fresh cache")
}

func TestLoginUsesFreshCache(t *testing.T) {
	home := t.TempDir()
	path := cliauth.CachePath(home, "https://sso.test")
	fresh := cliauth.Tokens{AccessToken: "still-good", RefreshToken: "r", IDToken: fakeIDToken("alice"), Expiry: time.Now().Add(time.Hour)}
	if err := cliauth.WriteCache(path, fresh); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{
		Home: home,
		HTTP: func(string, []byte) (*http.Client, error) { return &http.Client{Transport: failingTransport{}}, nil },
		Open: func(string) error { t.Fatal("must not open a browser"); return nil },
		Now:  time.Now,
	}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", "https://sso.test"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if stdout.String() != "logged in as alice\n" {
		t.Fatalf("stdout %q", stdout.String())
	}
}

func TestLoginRefreshes(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	path := cliauth.CachePath(home, op.URL)
	stale := cliauth.Tokens{AccessToken: "old", RefreshToken: "r", IDToken: fakeIDToken("alice"), Expiry: time.Now().Add(-time.Hour)}
	if err := cliauth.WriteCache(path, stale); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	cached, err := cliauth.ReadCache(path)
	if err != nil || cached.AccessToken != "access-alice" {
		t.Fatalf("cache %+v err %v", cached, err)
	}
}

// kubectl hands the CA of the kubeconfig to the plugin, so a kubeconfig that
// names no --ca-file signs in to sso.<host> with a private certificate.
func TestExecCredentialTrustsTheCAOfTheKubeconfig(t *testing.T) {
	op := httptest.NewTLSServer(newFakeOP(t, successTokens("alice")).Config.Handler)
	defer op.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: op.Certificate().Raw})
	info := `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":true,"cluster":{"server":"https://api.test","certificate-authority-data":"` + base64.StdEncoding.EncodeToString(ca) + `"}}}`
	deps := LoginDeps{Home: t.TempDir(), HTTP: httpClientWithCA, Open: func(string) error { return nil }, Now: time.Now, ExecInfo: info}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--exec-credential"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}

// A plain login gets no CA from kubectl, so the hint of a kubectl without a
// terminal has to name one.
func TestLoginOfTheHintTrustsTheCAOfTheKubeconfig(t *testing.T) {
	op := httptest.NewTLSServer(newFakeOP(t, successTokens("alice")).Config.Handler)
	defer op.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: op.Certificate().Raw})
	info := `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":false,"cluster":{"server":"https://api.test","certificate-authority-data":"` + base64.StdEncoding.EncodeToString(ca) + `"}}}`
	deps := LoginDeps{Home: t.TempDir(), HTTP: httpClientWithCA, Open: func(string) error { return nil }, Now: time.Now, ExecInfo: info}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--exec-credential"}, deps, &stdout, &stderr); code != 1 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	_, caFile, found := strings.Cut(strings.TrimSpace(stderr.String()), " --ca-file ")
	if !found {
		t.Fatalf("the hint names no CA: %q", stderr.String())
	}
	deps.ExecInfo = ""
	stderr.Reset()
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--ca-file", strings.Trim(caFile, "'")}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}

func TestLoginDeviceFlowPrintsCode(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("device flow must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "open "+op.URL+"/device?user_code=ABCD-EFGH") || !strings.Contains(stderr.String(), "code ABCD-EFGH") {
		t.Fatalf("stderr %q", stderr.String())
	}
	if stdout.String() != "logged in as alice\n" {
		t.Fatalf("stdout %q", stdout.String())
	}
}

func TestLoginBrowserFlow(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	client := op.Client()
	deps := LoginDeps{
		Home: home,
		HTTP: func(string, []byte) (*http.Client, error) { return client, nil },
		Open: func(url string) error {
			resp, err := client.Get(url)
			if err != nil {
				return err
			}
			return resp.Body.Close()
		},
		Now: time.Now,
	}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--browser"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if stdout.String() != "logged in as alice\n" {
		t.Fatalf("stdout %q", stdout.String())
	}
}

func TestLoginNeedsServer(t *testing.T) {
	var stdout, stderr bytes.Buffer
	deps := LoginDeps{Home: t.TempDir(), HTTP: func(string, []byte) (*http.Client, error) { return http.DefaultClient, nil }, Open: func(string) error { return nil }, Now: time.Now}
	if code := RunLogin(context.Background(), nil, deps, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(stderr.String(), "--server is required") {
		t.Fatalf("stderr %q", stderr.String())
	}
}

func TestLoginWritesTheKubeconfigThatKubectlWouldUse(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	dir := t.TempDir()
	flagPath, envPath := filepath.Join(dir, "flag"), filepath.Join(dir, "env")
	deps := LoginDeps{Home: t.TempDir(), HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Now: time.Now, KubeconfigEnv: envPath + string(os.PathListSeparator) + filepath.Join(dir, "second")}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("$KUBECONFIG must be written: %v", err)
	}
	deps.Kubeconfig = flagPath
	if code := RunLogin(context.Background(), []string{"--server", op.URL}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	written, err := clientcmd.LoadFromFile(flagPath)
	if err != nil {
		t.Fatalf("--kubeconfig must be written: %v", err)
	}
	exec := written.AuthInfos["bedrock"].Exec
	if exec.Command != "kubectl-bedrock" || strings.Join(exec.Args, " ") != "login --server "+op.URL+" --exec-credential" {
		t.Fatalf("exec %+v", exec)
	}
}

func TestKubeconfigMergeKeepsOtherContexts(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	kubeconfigPath := filepath.Join(home, ".kube", "config")
	if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o755); err != nil {
		t.Fatal(err)
	}
	existing := clientcmdapi.NewConfig()
	existing.Clusters["other"] = &clientcmdapi.Cluster{Server: "https://other.example.com"}
	existing.Contexts["other"] = &clientcmdapi.Context{Cluster: "other"}
	existing.CurrentContext = "other"
	if err := clientcmd.WriteToFile(*existing, kubeconfigPath); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	merged, err := clientcmd.LoadFromFile(kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := merged.Contexts["other"]; !ok {
		t.Fatal("the merge must keep the other context")
	}
	if _, ok := merged.Contexts["bedrock"]; !ok {
		t.Fatal("the merge must add the bedrock context")
	}
	if merged.CurrentContext != "bedrock" {
		t.Fatalf("current context %q", merged.CurrentContext)
	}
}

func TestWriteKubeconfigExplicitTrueUsesDefaultPath(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig=true"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	defaultPath := filepath.Join(home, ".kube", "config")
	if _, err := os.Stat(defaultPath); err != nil {
		t.Fatalf("expected kubeconfig at default path: %v", err)
	}
}

func TestWriteKubeconfigFalseDisablesWrite(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	deps.Kubeconfig = filepath.Join(home, "named")
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig=false"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if stdout.String() != "logged in as alice\n" {
		t.Fatalf("stdout %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".kube", "config")); !os.IsNotExist(err) {
		t.Fatalf("expected no kubeconfig written, stat err %v", err)
	}
	if _, err := os.Stat(deps.Kubeconfig); !os.IsNotExist(err) {
		t.Fatalf("=false must win over --kubeconfig, stat err %v", err)
	}
	if _, err := os.Stat("false"); !os.IsNotExist(err) {
		t.Fatal("must not write a file literally named false")
	}
}

func TestWriteKubeconfigPathAfterASpaceIsRefused(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "custom", "kubeconfig")
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { t.Fatal("must not reach the server"); return nil, nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", "https://sso.test", "--write-kubeconfig", path}, deps, &stdout, &stderr); code != 2 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), path) || !strings.Contains(stderr.String(), "--write-kubeconfig=<path>") {
		t.Fatalf("stderr %q", stderr.String())
	}
	for _, written := range []string{path, filepath.Join(home, ".kube", "config")} {
		if _, err := os.Stat(written); !os.IsNotExist(err) {
			t.Fatalf("nothing may be written to %s: %v", written, err)
		}
	}
}

func TestWriteKubeconfigExplicitPath(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "custom", "kubeconfig")
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig=" + path}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("expected kubeconfig at %s: %v", path, err)
	}
}

func TestWriteKubeconfigModeIsPrivate(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	info, err := os.Stat(filepath.Join(home, ".kube", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
}

func TestWriteKubeconfigFollowsSymlink(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	realPath := filepath.Join(t.TempDir(), "config")
	existing := clientcmdapi.NewConfig()
	existing.Clusters["other"] = &clientcmdapi.Cluster{Server: "https://other.example.com"}
	existing.Contexts["other"] = &clientcmdapi.Context{Cluster: "other"}
	existing.CurrentContext = "other"
	if err := clientcmd.WriteToFile(*existing, realPath); err != nil {
		t.Fatal(err)
	}
	kubeconfigPath := filepath.Join(home, ".kube", "config")
	if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPath, kubeconfigPath); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--write-kubeconfig"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	linkInfo, err := os.Lstat(kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the kubeconfig path must remain a symlink")
	}
	target, err := os.Readlink(kubeconfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if target != realPath {
		t.Fatalf("symlink target changed to %q", target)
	}
	merged, err := clientcmd.LoadFromFile(realPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := merged.Contexts["other"]; !ok {
		t.Fatal("the merge must keep the other context")
	}
	if _, ok := merged.Contexts["bedrock"]; !ok {
		t.Fatal("the merge must add the bedrock context")
	}
}

func TestExecCredentialRefreshes(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	path := cliauth.CachePath(home, op.URL)
	stale := cliauth.Tokens{AccessToken: "old", RefreshToken: "r", IDToken: fakeIDToken("alice"), Expiry: time.Now().Add(-time.Hour)}
	if err := cliauth.WriteCache(path, stale); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Open: func(string) error { t.Fatal("must not open a browser"); return nil }, Now: time.Now}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--exec-credential"}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
	var credential struct {
		Kind   string `json:"kind"`
		Status struct {
			Token string `json:"token"`
		} `json:"status"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &credential); err != nil {
		t.Fatalf("stdout %q: %v", stdout.String(), err)
	}
	if credential.Kind != "ExecCredential" || credential.Status.Token != "access-alice" {
		t.Fatalf("credential %+v", credential)
	}
}

func TestExecCredentialRefreshesOnceForParallelCalls(t *testing.T) {
	var mu sync.Mutex
	used := map[string]int{}
	ts := newFakeOP(t, func(r *http.Request) map[string]any {
		mu.Lock()
		used[r.FormValue("refresh_token")]++
		mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		return map[string]any{"access_token": "next-access", "refresh_token": "next-refresh", "id_token": fakeIDToken("alice"), "token_type": "Bearer", "expires_in": 600}
	})
	home := t.TempDir()
	stale := cliauth.Tokens{AccessToken: "old-access", RefreshToken: "old-refresh", Expiry: time.Now().Add(-time.Minute)}
	if err := cliauth.WriteCache(cliauth.CachePath(home, ts.URL), stale); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return ts.Client(), nil }, Now: time.Now}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var stdout, stderr bytes.Buffer
			if code := RunLogin(context.Background(), []string{"--server", ts.URL, "--exec-credential"}, deps, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), "next-access") {
				t.Errorf("code %d, stdout %q, stderr %q", code, stdout.String(), stderr.String())
			}
		}()
	}
	wg.Wait()
	if len(used) != 1 || used["old-refresh"] != 1 {
		t.Fatalf("a refresh token must be spent once, got %v", used)
	}
}

// Without a terminal nobody approves a device code, and kubectl would wait
// for it.
func TestExecCredentialFailsAtOnceWithoutATerminal(t *testing.T) {
	op := newFakeOP(t, func(*http.Request) map[string]any { return map[string]any{"error": "invalid_grant"} })
	home := t.TempDir()
	stale := cliauth.Tokens{AccessToken: "old", RefreshToken: "r", Expiry: time.Now().Add(-time.Hour)}
	if err := cliauth.WriteCache(cliauth.CachePath(home, op.URL), stale); err != nil {
		t.Fatal(err)
	}
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Now: time.Now,
		ExecInfo: `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","spec":{"interactive":false}}`}
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if code := RunLogin(ctx, []string{"--server", op.URL, "--ca-file", "/my files/ca.pem", "--exec-credential"}, deps, &stdout, &stderr); code != 1 || stdout.Len() != 0 {
		t.Fatalf("exit %d stdout %q", code, stdout.String())
	}
	if text := stderr.String(); !strings.Contains(text, "Run kubectl bedrock login --server "+op.URL+" --ca-file '/my files/ca.pem'\n") || strings.Contains(text, "ABCD-EFGH") {
		t.Fatalf("stderr %q", text)
	}
}

// With a terminal kubectl shows the code and the sign-in goes on.
func TestExecCredentialSignsInOnATerminal(t *testing.T) {
	op := newFakeOP(t, successTokens("alice"))
	deps := LoginDeps{Home: t.TempDir(), HTTP: func(string, []byte) (*http.Client, error) { return op.Client(), nil }, Now: time.Now,
		ExecInfo: `{"spec":{"interactive":true}}`}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", op.URL, "--exec-credential"}, deps, &stdout, &stderr); code != 0 || !strings.Contains(stderr.String(), "ABCD-EFGH") {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}

// refreshAnswers answers every refresh with one response and leaves the other
// requests to the provider.
type refreshAnswers struct {
	next   http.RoundTripper
	status int
	body   string
}

func (r refreshAnswers) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Path != "/token" {
		return r.next.RoundTrip(req)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	if !strings.Contains(string(raw), "grant_type=refresh_token") {
		return r.next.RoundTrip(req)
	}
	return &http.Response{StatusCode: r.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

func staleLogin(t *testing.T, status int, body string) (LoginDeps, string) {
	t.Helper()
	op := newFakeOP(t, successTokens("alice"))
	home := t.TempDir()
	stale := cliauth.Tokens{AccessToken: "old", RefreshToken: "r", Expiry: time.Now().Add(-time.Minute)}
	if err := cliauth.WriteCache(cliauth.CachePath(home, op.URL), stale); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: refreshAnswers{next: op.Client().Transport, status: status, body: body}}
	return LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return client, nil }, Now: time.Now}, op.URL
}

func TestExecCredentialDoesNotSignInWhenARenewalFails(t *testing.T) {
	deps, issuer := staleLogin(t, http.StatusServiceUnavailable, "")
	var stdout, stderr bytes.Buffer
	code := RunLogin(context.Background(), []string{"--server", issuer, "--exec-credential"}, deps, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "renew the token") || strings.Contains(stderr.String(), "ABCD-EFGH") || stdout.Len() != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
	cached, err := cliauth.ReadCache(cliauth.CachePath(deps.Home, issuer))
	if err != nil || cached.RefreshToken != "r" {
		t.Fatalf("the refresh token must stay: %+v %v", cached, err)
	}
}

func TestExecCredentialSignsInWhenTheRefreshTokenIsRefused(t *testing.T) {
	deps, issuer := staleLogin(t, http.StatusBadRequest, `{"error":"invalid_grant"}`)
	var stdout, stderr bytes.Buffer
	code := RunLogin(context.Background(), []string{"--server", issuer, "--exec-credential"}, deps, &stdout, &stderr)
	if code != 0 || !strings.Contains(stderr.String(), "ABCD-EFGH") || !strings.Contains(stdout.String(), "access-alice") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

func TestSignInDoesNotHoldTheCacheLock(t *testing.T) {
	deps, issuer := staleLogin(t, http.StatusServiceUnavailable, "")
	deps.Open = func(string) error {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		unlock, err := cliauth.LockCache(ctx, cliauth.CachePath(deps.Home, issuer), func() {})
		if err != nil {
			t.Error(err)
		} else {
			unlock()
		}
		return errors.New("no browser")
	}
	var stdout, stderr bytes.Buffer
	if code := RunLogin(context.Background(), []string{"--server", issuer, "--browser"}, deps, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "no browser") {
		t.Fatalf("exit %d stderr %q", code, stderr.String())
	}
}

func TestFreshTokenDoesNotWaitForTheCacheLock(t *testing.T) {
	home := t.TempDir()
	path := cliauth.CachePath(home, "https://sso.test")
	if err := cliauth.WriteCache(path, cliauth.Tokens{AccessToken: "still-good", Expiry: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	unlock, err := cliauth.LockCache(context.Background(), path, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	deps := LoginDeps{Home: home, HTTP: func(string, []byte) (*http.Client, error) { return &http.Client{Transport: failingTransport{}}, nil }, Now: time.Now}
	done := make(chan string, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		RunLogin(context.Background(), []string{"--server", "https://sso.test", "--exec-credential"}, deps, &stdout, &stderr)
		done <- stdout.String()
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "still-good") {
			t.Fatalf("stdout %q", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a fresh token waited for the lock")
	}
}
