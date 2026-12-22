package apiserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	sigyaml "sigs.k8s.io/yaml"
)

const testCA = "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n"

func parseYAML(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := sigyaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

func expectedAuthentication(issuer map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "apiserver.config.k8s.io/v1",
		"kind":       "AuthenticationConfiguration",
		"jwt": []any{map[string]any{
			"issuer": issuer,
			"claimMappings": map[string]any{
				"username": map[string]any{"claim": "sub", "prefix": "bedrock:"},
				"groups":   map[string]any{"claim": "groups", "prefix": "bedrock:"},
			},
		}},
	}
}

func TestAuthenticationConfigSelfSigned(t *testing.T) {
	raw, err := AuthenticationConfig(Inputs{Host: "lab.example", CA: []byte(testCA), Bearer: "secret-bearer"})
	if err != nil {
		t.Fatal(err)
	}
	want := expectedAuthentication(map[string]any{"url": "https://sso.lab.example", "audiences": []any{"bedrock"}, "certificateAuthority": testCA})
	if got := parseYAML(t, raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("authentication.yaml\n%s", raw)
	}
	if strings.Contains(string(raw), "secret-bearer") {
		t.Fatal("the bearer belongs only to the webhook kubeconfig")
	}
}

func TestAuthenticationConfigLetsEncryptHasNoCA(t *testing.T) {
	raw, err := AuthenticationConfig(Inputs{Host: "cloud.example.com", Bearer: "b"})
	if err != nil {
		t.Fatal(err)
	}
	want := expectedAuthentication(map[string]any{"url": "https://sso.cloud.example.com", "audiences": []any{"bedrock"}})
	if got := parseYAML(t, raw); !reflect.DeepEqual(got, want) {
		t.Fatalf("authentication.yaml\n%s", raw)
	}
}

func TestWebhookKubeconfig(t *testing.T) {
	raw, err := WebhookKubeconfig(Inputs{Host: "lab.example", CA: []byte(testCA), Bearer: "secret-bearer"})
	if err != nil {
		t.Fatal(err)
	}
	config, err := clientcmd.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	current := config.Contexts[config.CurrentContext]
	if config.CurrentContext != "bedrock-authn" || current == nil || current.Cluster != "bedrock-authn" || current.AuthInfo != "kube-apiserver" {
		t.Fatalf("context %q %+v", config.CurrentContext, current)
	}
	cluster := config.Clusters["bedrock-authn"]
	if cluster == nil || cluster.Server != "https://sso.lab.example/webhook/v1/tokenreview" || string(cluster.CertificateAuthorityData) != testCA {
		t.Fatalf("cluster %+v", cluster)
	}
	if user := config.AuthInfos["kube-apiserver"]; user == nil || user.Token != "" || user.TokenFile != "/etc/bedrock/authn/webhook-token" {
		t.Fatalf("user %+v", user)
	}
	raw, err = WebhookKubeconfig(Inputs{Host: "cloud.example.com", Bearer: "b"})
	if err != nil {
		t.Fatal(err)
	}
	config, err = clientcmd.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cluster := config.Clusters["bedrock-authn"]; len(cluster.CertificateAuthorityData) != 0 || cluster.Server != "https://sso.cloud.example.com/webhook/v1/tokenreview" {
		t.Fatalf("LetsEncrypt uses the system roots: %+v", cluster)
	}
}

func TestHashChangesWithEveryFile(t *testing.T) {
	hash := func(authentication, token, webhook string) string {
		return Hash(map[string][]byte{AuthenticationFile: []byte(authentication), TokenFile: []byte(token), WebhookFile: []byte(webhook)})
	}
	base := hash("a", "t", "b")
	if !strings.HasPrefix(base, "sha256:") || len(base) != len("sha256:")+64 {
		t.Fatalf("hash %q", base)
	}
	if base != hash("a", "t", "b") {
		t.Fatal("the hash must be stable")
	}
	for _, other := range []string{hash("x", "t", "b"), hash("a", "x", "b"), hash("a", "t", "x")} {
		if other == base {
			t.Fatalf("hash %q must differ", other)
		}
	}
	if hash("ab", "", "") == hash("a", "b", "") {
		t.Fatal("the separator must keep the files apart")
	}
}

func TestArgs(t *testing.T) {
	want := map[string]string{
		"authentication-config":                    "/etc/bedrock/authn/authentication.yaml",
		"authentication-token-webhook-config-file": "/etc/bedrock/authn/webhook.kubeconfig",
		"authentication-token-webhook-cache-ttl":   "30s",
		"authentication-token-webhook-version":     "v1",
	}
	if got := Args(); !reflect.DeepEqual(got, want) {
		t.Fatalf("args %v", got)
	}
}

// A real kube-apiserver must start with the files and send a changed bearer
// without a restart.
func TestKubeAPIServerAcceptsTheConfig(t *testing.T) {
	ca, _, err := NewCA(rand.Reader, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var bearer atomic.Value
	bearer.Store("")
	review := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"apiVersion":"authentication.k8s.io/v1","kind":"TokenReview","status":{"authenticated":false}}`)
	}))
	t.Cleanup(review.Close)
	in := Inputs{Host: "lab.example", CA: ca, Bearer: "first"}
	authentication, err := AuthenticationConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	rendered, err := WebhookKubeconfig(in)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	config, err := clientcmd.Load(bytes.ReplaceAll(rendered, []byte(Dir), []byte(dir)))
	if err != nil {
		t.Fatal(err)
	}
	config.Clusters[webhookCluster].Server = review.URL
	config.Clusters[webhookCluster].CertificateAuthorityData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: review.Certificate().Raw})
	webhook, err := clientcmd.Write(*config)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string][]byte{AuthenticationFile: authentication, TokenFile: []byte("first"), WebhookFile: webhook} {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := &envtest.Environment{}
	flags := env.ControlPlane.GetAPIServer().Configure()
	for name, value := range Args() {
		flags.Set(name, value)
	}
	flags.Set("authentication-config", filepath.Join(dir, AuthenticationFile))
	flags.Set("authentication-token-webhook-config-file", filepath.Join(dir, WebhookFile))
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("kube-apiserver refused the files: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{}); err != nil {
		t.Fatal(err)
	}
	// A new token each time passes the review cache of kube-apiserver.
	asked := 0
	sends := func(want string) bool {
		asked++
		anonymous := rest.AnonymousClientConfig(cfg)
		anonymous.BearerToken = fmt.Sprintf("brk_%d", asked)
		client, err := kubernetes.NewForConfig(anonymous)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = client.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{})
		return bearer.Load() == "Bearer "+want
	}
	if !sends("first") {
		t.Fatalf("authorization %q", bearer.Load())
	}
	if err := os.WriteFile(filepath.Join(dir, TokenFile), []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(2 * time.Minute); !sends("second"); time.Sleep(5 * time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("kube-apiserver did not read the bearer file again: %q", bearer.Load())
		}
	}
}
