package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/encryption"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
)

func TestTokenUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"token"}, &out, &errOut); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !bytes.Contains(errOut.Bytes(), []byte("token create")) {
		t.Fatalf("stderr %q", errOut.String())
	}
}

func TestTokenCreateRequiresRoles(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run([]string{"token", "create"}, &out, &errOut); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if !bytes.Contains(errOut.Bytes(), []byte("--roles")) {
		t.Fatalf("stderr %q", errOut.String())
	}
}

func publishedRelease() *platformv1.ClusterRelease {
	return &platformv1.ClusterRelease{Version: "v0.1.0-test", K0sVersion: "v1.36.3+k0s.0", K0sChecksums: map[string]string{"amd64": "sha256:aa"}, SupportedOS: []string{"ubuntu-24.04"}}
}

func TestBuildTokenCarriesThePublishedRelease(t *testing.T) {
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role worker --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), tokenClient(t), k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if token.Version != "v0.1.0-test" || token.K0sVersion != "v1.36.3+k0s.0" || token.K0sChecksums["amd64"] != "sha256:aa" || !slices.Equal(token.SupportedOS, []string{"ubuntu-24.04"}) || token.VIP != "10.0.10.10" {
		t.Fatalf("token %+v", token)
	}
}

func TestBuildTokenNeedsAPublishedRelease(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for name, status := range map[string]platformv1.ClusterStatus{"not installed": {}, "no release published": {Version: "v0.1.0-test"}} {
		t.Run(name, func(t *testing.T) {
			cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.10.10"}}, Status: status}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
			if _, err := buildToken(context.Background(), c, k0s.Client{Exec: &host.FakeExec{}, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", ""); err == nil || !strings.Contains(err.Error(), "no installed release") {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestBuildTokenCarriesMirror(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.10.10"}, Registry: platformv1.RegistrySpec{Mirror: "https://m.example"}},
		Status:     platformv1.ClusterStatus{Version: "v0.1.0-test", Release: publishedRelease()},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role worker --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), c, k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if token.Mirror != "https://m.example" {
		t.Fatalf("token %+v", token)
	}
}

func TestBuildTokenCarriesTheCephxCipher(t *testing.T) {
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "storage.cephx-cipher"}, Spec: platformv1.SettingSpec{Value: "aes256k"}}
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role worker --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), tokenClient(t, setting), k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if token.CephxCipher != "aes256k" {
		t.Fatalf("token %+v", token)
	}
}

func tokenClient(t *testing.T, extra ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.10.10"}},
		Status:     platformv1.ClusterStatus{Version: "v0.1.0-test", Release: publishedRelease()},
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{cluster}, extra...)...).WithStatusSubresource(cluster).Build()
}

func TestControllerTokenCarriesAuthnFiles(t *testing.T) {
	c := tokenClient(t)
	dir := t.TempDir()
	k0sConfig := filepath.Join(dir, "k0s.yaml")
	authnDir := filepath.Join(dir, "authn")
	if err := os.MkdirAll(authnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{k0sConfig: "apiVersion: k0s.k0sproject.io/v1beta1\n", filepath.Join(authnDir, "authentication.yaml"): "a", filepath.Join(authnDir, "webhook.kubeconfig"): "w", filepath.Join(authnDir, "webhook-token"): "t"} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/k0s token create --role controller --expiry 1h": "tok\n",
		"/usr/local/bin/k0s token create --role worker --expiry 1h":     "tok\n",
	}}
	k0sClient := k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}
	token, err := buildToken(context.Background(), c, k0sClient, []string{platformv1.RoleControlPlane}, "1h", k0sConfig, authnDir)
	if err != nil {
		t.Fatal(err)
	}
	if string(token.AuthnFiles["authentication.yaml"]) != "a" || string(token.AuthnFiles["webhook.kubeconfig"]) != "w" || string(token.AuthnFiles["webhook-token"]) != "t" || len(token.AuthnFiles) != 3 {
		t.Fatalf("authn files %v", token.AuthnFiles)
	}
	worker, err := buildToken(context.Background(), c, k0sClient, []string{platformv1.RoleWorkload}, "1h", "", authnDir)
	if err != nil {
		t.Fatal(err)
	}
	if worker.AuthnFiles != nil {
		t.Fatal("a worker token carries no authn files")
	}
	if _, err := buildToken(context.Background(), c, k0sClient, []string{platformv1.RoleControlPlane}, "1h", k0sConfig, t.TempDir()); err == nil || !strings.Contains(err.Error(), "authentication.yaml") {
		t.Fatalf("a controller without the files cannot make a controller token: %v", err)
	}
}

func TestControllerTokenHoldsNoEncryptionKey(t *testing.T) {
	content := testEncryptionContent(t)
	dir := t.TempDir()
	k0sConfig, err := k0s.RenderConfig(k0s.Config{VIP: "10.0.10.10", SANs: []string{"10.0.10.10"}, PodCIDR: "10.16.0.0/16", ServiceCIDR: "10.96.0.0/12", APIExtraArgs: encryption.Args()})
	if err != nil {
		t.Fatal(err)
	}
	k0sConfigPath := filepath.Join(dir, "k0s.yaml")
	authnDir := filepath.Join(dir, "authn")
	if err := os.MkdirAll(authnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, file := range map[string][]byte{
		k0sConfigPath: k0sConfig,
		filepath.Join(authnDir, "authentication.yaml"): []byte("authn-config"),
		filepath.Join(authnDir, "webhook.kubeconfig"):  []byte("webhook-config"),
		filepath.Join(authnDir, "webhook-token"):       []byte("webhook-bearer"),
	} {
		if err := os.WriteFile(path, file, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role controller --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), tokenClient(t, encryption.Secret(content)), k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleControlPlane}, "1h", k0sConfigPath, authnDir)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := k0s.EncodeToken(token)
	if err != nil {
		t.Fatal(err)
	}
	rawJSON, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := k0s.DecodeToken(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if named, err := k0s.APIExtraArg(decoded.K0sConfig, encryption.ArgName); err != nil || named != encryption.File {
		t.Fatalf("the token config must name the encryption file: %q %v", named, err)
	}
	haystacks := map[string][]byte{"encoded token": []byte(encoded), "token json": rawJSON, "k0s config": decoded.K0sConfig, "k0s token": []byte(decoded.K0sToken)}
	for name, file := range decoded.AuthnFiles {
		haystacks["authn file "+name] = file
	}
	needles := map[string][]byte{"encryption config": content, "base64 key": []byte(base64.StdEncoding.EncodeToString(testEncryptionKey)), "key bytes": testEncryptionKey}
	for haystackName, haystack := range haystacks {
		for needleName, needle := range needles {
			if bytes.Contains(haystack, needle) {
				t.Fatalf("%s holds the %s", haystackName, needleName)
			}
		}
	}
}

func TestControllerTokenCarriesTheKubeVIPInterface(t *testing.T) {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-vip"}, Data: kubeVIPData("10.0.10.10", "eno2")}
	c := tokenClient(t, cm)
	dir := t.TempDir()
	k0sConfig := filepath.Join(dir, "k0s.yaml")
	authnDir := filepath.Join(dir, "authn")
	if err := os.MkdirAll(authnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{k0sConfig: "apiVersion: k0s.k0sproject.io/v1beta1\n", filepath.Join(authnDir, "authentication.yaml"): "a", filepath.Join(authnDir, "webhook.kubeconfig"): "w", filepath.Join(authnDir, "webhook-token"): "t"} {
		if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := &host.FakeExec{Responses: map[string]string{
		"/usr/local/bin/k0s token create --role controller --expiry 1h": "tok\n",
		"/usr/local/bin/k0s token create --role worker --expiry 1h":     "tok\n",
	}}
	k0sClient := k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}
	token, err := buildToken(context.Background(), c, k0sClient, []string{platformv1.RoleControlPlane}, "1h", k0sConfig, authnDir)
	if err != nil {
		t.Fatal(err)
	}
	if token.ManagementInterface != "eno2" {
		t.Fatalf("controller token interface %q", token.ManagementInterface)
	}
	worker, err := buildToken(context.Background(), c, k0sClient, []string{platformv1.RoleWorkload}, "1h", "", authnDir)
	if err != nil {
		t.Fatal(err)
	}
	// A worker advertises its address on the management interface as its
	// node address; its VIP unit still follows its role (joinVIPInterface).
	if worker.ManagementInterface != "eno2" {
		t.Fatalf("worker token interface %q", worker.ManagementInterface)
	}
}

func TestBuildTokenCarriesTheClusterNetworks(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.10.10"}, PodCIDR: "172.20.0.0/16", ServiceCIDR: "172.21.0.0/16", JoinCIDR: "172.22.0.0/16"},
		Status:     platformv1.ClusterStatus{Version: "v0.1.0-test", Release: publishedRelease()},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role worker --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), c, k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if token.PodCIDR != "172.20.0.0/16" || token.ServiceCIDR != "172.21.0.0/16" || token.JoinCIDR != "172.22.0.0/16" {
		t.Fatalf("token %+v", token)
	}
}

func TestBuildTokenCarriesTenantLegs(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cluster := &platformv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName},
		Spec:       platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.10.10"}, TenantLegs: []platformv1.TenantLegSpec{{Interface: "br-public.30"}}},
		Status:     platformv1.ClusterStatus{Version: "v0.1.0-test", Release: publishedRelease()},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster).WithStatusSubresource(cluster).Build()
	e := &host.FakeExec{Responses: map[string]string{"/usr/local/bin/k0s token create --role worker --expiry 1h": "tok\n"}}
	token, err := buildToken(context.Background(), c, k0s.Client{Exec: e, Binary: "/usr/local/bin/k0s"}, []string{platformv1.RoleWorkload}, "1h", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(token.TenantLegs) != 1 || token.TenantLegs[0].Interface != "br-public.30" {
		t.Fatalf("token %+v", token)
	}
}
