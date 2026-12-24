//go:build registryintegration

package registry

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"golang.org/x/crypto/bcrypt"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ktypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/addons"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/registry/inventory"
	"github.com/cloudyfolks-io/bedrock/internal/registry/seed"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/registry/tokenserver"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// The test runs the shipped registry configuration on real Distribution
// containers with an S3 store. Run it with:
//
//	REGTEST_S3_IMAGE=<seaweedfs image> REGTEST_DOCKER="sudo -n docker" \
//	go test -tags registryintegration -run Integration ./internal/registry
//
// The registry image is the one that the addon ships.
// It starts only containers and one network named regtest-<id>-* and removes them.

const (
	integrationHost         = "registry.example.com"
	integrationBucket       = "bedrock-registry"
	integrationMirrorBucket = "bedrock-registry-mirrors"
	integrationMirrorTTL    = 20 * time.Second
	integrationHostsSecret  = "hosts-password"
)

type docker struct {
	t      *testing.T
	prefix string
	argv   []string
}

func (d docker) run(args ...string) string {
	d.t.Helper()
	out, err := d.try(args...)
	if err != nil {
		d.t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(out)
}

func (d docker) try(args ...string) (string, error) {
	command := exec.Command(d.argv[0], append(append([]string{}, d.argv[1:]...), args...)...)
	out, err := command.CombinedOutput()
	return string(out), err
}

// pull gets an image before a container needs it. A registry on the internet
// drops a connection now and then.
func (d docker) pull(image string) {
	d.t.Helper()
	if _, err := d.try("image", "inspect", image); err == nil {
		return
	}
	eventually(d.t, "pull "+image, 3*time.Minute, func() error {
		out, err := d.try("pull", "--quiet", image)
		if err != nil {
			return fmt.Errorf("%w: %s", err, out)
		}
		return nil
	})
}

// start runs a detached container on the test network and returns the
// loopback address of its published port.
func (d docker) start(name string, port int, args ...string) string {
	d.t.Helper()
	full := d.prefix + "-" + name
	d.t.Cleanup(func() {
		if d.t.Failed() {
			logs, _ := d.try("logs", "--tail", "60", full)
			d.t.Logf("logs of %s:\n%s", full, logs)
		}
		_, _ = d.try("rm", "-f", "-v", full)
	})
	base := []string{"run", "-d", "--name", full, "--network", d.prefix, "--network-alias", name, "-p", fmt.Sprintf("127.0.0.1::%d", port)}
	d.run(append(base, args...)...)
	published := d.run("port", full, fmt.Sprintf("%d/tcp", port))
	return strings.TrimSpace(strings.Split(published, "\n")[0])
}

func eventually(t *testing.T, what string, within time.Duration, check func() error) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		err := check()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: %v", what, err)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

type integration struct {
	t       *testing.T
	cluster client.Client
	realm   string
	signer  ed25519.PrivateKey
	hosted  string
	store   func(prefix string) []string
	purge   func(prefix string)
	claim   func(namespace, name string) string
	// controller is the one that claimed the paths.
	controller *RegistryReconciler
	images     layout.Path
	index      v1.Hash
	blob       v1.Hash

	// readOnly starts the hosted registry as the collection runs it, and
	// collect runs the collector of its Job.
	readOnly func() string
	collect  func() (string, error)
	bucket   inventory.Bucket

	// hook receives the webhook calls of the gate. A call of /held stays
	// open until answer is closed.
	hook   *hook
	answer chan struct{}

	docker            docker
	upstream          string
	upstreamContainer string
	// mirrorStore lists the bucket of the mirrors, mirrors maps a name to
	// its object.
	mirrorStore func(prefix string) []string
	mirrors     map[string]*registryv1.RegistryMirror
	private     struct{ address, username, password string }
}

func (i *integration) password(namespace, credential string) string {
	i.t.Helper()
	var secret corev1.Secret
	if err := i.cluster.Get(i.t.Context(), client.ObjectKey{Namespace: namespace, Name: credential + "-docker"}, &secret); err != nil {
		i.t.Fatal(err)
	}
	return string(secret.Data["password"])
}

// bearer asks the token service like a client would.
func (i *integration) bearer(service, username, password string, scopes ...string) (string, int) {
	i.t.Helper()
	query := url.Values{"service": {service}, "scope": scopes}
	req, err := http.NewRequestWithContext(i.t.Context(), http.MethodGet, i.realm+"?"+query.Encode(), nil)
	if err != nil {
		i.t.Fatal(err)
	}
	if username != "" {
		req.SetBasicAuth(username, password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		i.t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&body)
	return body.Token, resp.StatusCode
}

func (i *integration) call(method, address, path, bearer string, headers map[string]string, body []byte) (int, http.Header, []byte) {
	i.t.Helper()
	req, err := http.NewRequestWithContext(i.t.Context(), method, "http://"+address+path, bytes.NewReader(body))
	if err != nil {
		i.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
	if err != nil {
		i.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func (i *integration) seedTo(address, repository, username, password string, digest v1.Hash) (release.SeedReport, error) {
	i.t.Helper()
	target, err := name.NewDigest(address+"/"+repository+"@"+digest.String(), name.StrictValidation, name.Insecure)
	if err != nil {
		i.t.Fatal(err)
	}
	if username == "" {
		return release.SeedVerifiedOCI(i.t.Context(), string(i.images), target, http.DefaultTransport, release.SeedOptions{})
	}
	wire := &seed.Transport{
		Base: http.DefaultTransport, Registry: url.URL{Scheme: "http", Host: address}, Repository: repository,
		Username: username, Password: password, Realm: i.realm,
	}
	report, err := release.SeedVerifiedOCI(i.t.Context(), string(i.images), target, wire, release.SeedOptions{})
	if cause := wire.Err(); err != nil && cause != nil {
		err = cause
	}
	return report, err
}

func integrationImages(t *testing.T) (layout.Path, v1.Hash, v1.Hash) {
	t.Helper()
	dir, err := layout.Write(t.TempDir(), empty.Index)
	if err != nil {
		t.Fatal(err)
	}
	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	var blob v1.Hash
	for _, arch := range []string{"amd64", "arm64"} {
		layer, err := random.Layer(1<<20, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		if blob, err = layer.Digest(); err != nil {
			t.Fatal(err)
		}
		image, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: arch})
		if err != nil {
			t.Fatal(err)
		}
		if image, err = mutate.AppendLayers(image, layer); err != nil {
			t.Fatal(err)
		}
		image = mutate.MediaType(image, types.OCIManifestSchema1)
		index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: image, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
	}
	if err := dir.AppendIndex(index); err != nil {
		t.Fatal(err)
	}
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return dir, digest, blob
}

func newIntegration(t *testing.T) *integration {
	t.Helper()
	storeImage := os.Getenv("REGTEST_S3_IMAGE")
	if storeImage == "" {
		t.Fatal("set REGTEST_S3_IMAGE to the image of the S3 store")
	}
	argv := strings.Fields(os.Getenv("REGTEST_DOCKER"))
	if len(argv) == 0 {
		argv = []string{"docker"}
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	d := docker{t: t, prefix: fmt.Sprintf("regtest-%x", suffix), argv: argv}
	d.run("network", "create", d.prefix)
	t.Cleanup(func() { _, _ = d.try("network", "rm", d.prefix) })
	work := t.TempDir()
	if err := os.Chmod(work, 0o755); err != nil {
		t.Fatal(err)
	}
	i := &integration{t: t}
	i.images, i.index, i.blob = integrationImages(t)

	// The cluster side: real reconcilers and the real directory on a fake API.
	access := &reviews{
		tokens: map[string]authenticationv1.UserInfo{"token-admin": {Username: "root"}, "token-viewer": {Username: "vic"}},
		allowed: map[string][]string{
			"root": {"update addons /" + addons.Registry, "update registrymirrors /private"},
			"vic":  {"get registries acme/images"},
		},
	}
	credential := func(ns, credentialName, permission string) *registryv1.RegistryCredential {
		return &registryv1.RegistryCredential{
			ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: credentialName, UID: ktypes.UID("cred-" + ns + "-" + credentialName), Generation: 1},
			Spec:       registryv1.RegistryCredentialSpec{RegistryRef: registryv1.RegistryReference{Name: "images"}, Permission: permission},
		}
	}
	unclaimed := func(ns, uid string) *registryv1.Registry {
		object := registry(ns, "images", uid)
		object.Status = registryv1.RegistryStatus{}
		return object
	}
	credentials := s3.Credentials{AccessKey: "regtestaccess", SecretKey: "regtest-secret-key-not-in-any-config"}
	identity := storeSecret()
	identity.Data = map[string][]byte{StoreAccessKey: []byte(credentials.AccessKey), StoreSecretKey: []byte(credentials.SecretKey)}
	i.cluster = fakeCluster(t, access, identity, namespace("acme", "ns-a"), namespace("globex", "ns-g"), namespace("initech", "ns-i"),
		unclaimed("acme", "reg-a"), unclaimed("globex", "reg-g"), unclaimed("initech", "reg-initech"),
		credential("acme", "ci", "pushPull"), credential("acme", "reader", "pull"), credential("acme", "owner", "manage"), credential("globex", "ci", "pushPull"),
		credential("initech", "owner", "manage"),
		namespace("hooli", "ns-h"), unclaimed("hooli", "reg-h"), credential("hooli", "owner", "manage"),
		namespace("umbrella-web", "ns-u"), unclaimed("umbrella-web", "reg-u"), credential("umbrella-web", "owner", "manage"), project("umbrella", "web", ""), addon(true), setting(hostSetting, integrationHost),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: StateConfigMap}})
	i.mirrors = map[string]*registryv1.RegistryMirror{}
	for _, mirrorName := range []string{"public", "private"} {
		mirror := &registryv1.RegistryMirror{
			ObjectMeta: metav1.ObjectMeta{Name: mirrorName, UID: ktypes.UID("uid-" + mirrorName)},
			Spec: registryv1.RegistryMirrorSpec{
				Upstream: mirrorName + ".example.com", URL: "https://" + mirrorName + ".example.com",
				TTL: &metav1.Duration{Duration: integrationMirrorTTL},
			},
			Status: registryv1.RegistryMirrorStatus{Endpoint: integrationHost + "/mirrors/" + mirrorName},
		}
		if mirrorName == "private" {
			mirror.Spec.CredentialsSecretRef = &registryv1.RegistryMirrorSecretRef{Name: "private-login"}
		}
		i.mirrors[mirrorName] = mirror
		if err := i.cluster.Create(t.Context(), mirror.DeepCopy()); err != nil {
			t.Fatal(err)
		}
	}

	// Keys as the platform reconciler makes them. The token service signs
	// with "current"; the registries also trust "next".
	keys, _, err := rotateKeys(nil, "", "", rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := trustOf(keys)
	if err != nil {
		t.Fatal(err)
	}
	i.signer = ed25519.NewKeyFromSeed(keys[KeyNext])
	// Retention signs its own tokens with the key of the token service.
	if err := i.cluster.Create(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: KeysSecret}, Data: keys}); err != nil {
		t.Fatal(err)
	}
	keyFile := writeFileIn(t, work, "current", string(keys[KeyCurrent]))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// The public address of the registry, which routes as its IngressRoute
	// does: reads to the registry, everything else to the gate.
	var route http.Handler
	server := httptest.NewUnstartedServer(nil)
	server.Listener = listener
	server.Config = NewGateServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { route.ServeHTTP(w, r) }))
	server.Start()
	t.Cleanup(server.Close)
	i.realm = server.URL + tokenserver.Path

	// The store, with real signature checks and path-style addressing.
	// The mirrors have a key of their own, which opens their bucket only.
	mirrorKeys := s3.Credentials{AccessKey: "regtestmirrors", SecretKey: "regtest-mirror-key-not-in-any-config"}
	identities := fmt.Sprintf(`{"identities":[{"name":"registry","credentials":[{"accessKey":%q,"secretKey":%q}],"actions":["Admin","Read","Write","List","Tagging"]},`+
		`{"name":"mirrors","credentials":[{"accessKey":%q,"secretKey":%q}],"actions":["Read:%[5]s","Write:%[5]s","List:%[5]s","Tagging:%[5]s"]}]}`,
		credentials.AccessKey, credentials.SecretKey, mirrorKeys.AccessKey, mirrorKeys.SecretKey, integrationMirrorBucket)
	d.pull(storeImage)
	storeAddress := d.start("s3", 8333, "-v", writeFileIn(t, work, "s3.json", identities)+":/etc/seaweedfs/s3.json:ro", storeImage,
		"server", "-dir=/data", "-s3", "-s3.port=8333", "-s3.config=/etc/seaweedfs/s3.json", "-master.volumeSizeLimitMB=64", "-volume.max=40")
	store := &s3.Client{}
	eventually(t, "create the bucket", 90*time.Second, func() error {
		for _, bucket := range []string{integrationBucket, integrationMirrorBucket} {
			err := store.CreateBucket(context.Background(), "http://"+storeAddress, objectstorage.Region, credentials, bucket)
			if err != nil && !s3.IsCode(err, s3.BucketAlreadyOwnedByYou) && !s3.IsCode(err, s3.BucketAlreadyExists) {
				return err
			}
		}
		return nil
	})
	listing := func(bucket string) func(string) []string {
		return func(prefix string) []string {
			t.Helper()
			var keys []string
			next := ""
			for {
				page, err := store.ListObjectsV2(context.Background(), "http://"+storeAddress, objectstorage.Region, credentials, bucket, prefix, next)
				if err != nil {
					t.Fatal(err)
				}
				for _, object := range page.Objects {
					keys = append(keys, object.Key)
				}
				if !page.Truncated {
					return keys
				}
				next = page.NextToken
			}
		}
	}
	i.store, i.mirrorStore = listing(integrationBucket), listing(integrationMirrorBucket)

	i.purge = func(prefix string) {
		t.Helper()
		if err := store.DeletePrefix(context.Background(), "http://"+storeAddress, objectstorage.Region, credentials, integrationBucket, prefix); err != nil {
			t.Fatal(err)
		}
	}
	// The controller gives the paths, from the listing of the real store.
	reconciler := &RegistryReconciler{Client: i.cluster, S3: store, Endpoint: "http://" + storeAddress}
	i.controller = reconciler
	i.claim = func(ns, name string) string {
		t.Helper()
		key := ktypes.NamespacedName{Namespace: ns, Name: name}
		if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		var live registryv1.Registry
		if err := i.cluster.Get(t.Context(), key, &live); err != nil {
			t.Fatal(err)
		}
		return live.Status.Path
	}
	for _, ns := range []string{"acme", "globex", "initech", "umbrella-web", "hooli"} {
		if path := i.claim(ns, "images"); path != ns+"/images" {
			t.Fatalf("path of %s/images: %q", ns, path)
		}
	}
	for _, key := range [][2]string{{"acme", "ci"}, {"acme", "reader"}, {"acme", "owner"}, {"globex", "ci"}, {"initech", "owner"}, {"umbrella-web", "owner"}, {"hooli", "owner"}} {
		reconcileCredential(t, i.cluster, nil, key[0], key[1])
	}

	// The shipped configuration, with only the addresses of this test changed.
	objects := rendered(t, builtAddon(t), map[string]string{hostSetting: integrationHost})
	containers, _, _ := unstructured.NestedSlice(named(t, objects, "Deployment", "registry").Object, "spec", "template", "spec", "containers")
	registryImage := containers[0].(map[string]any)["image"].(string)

	// An upstream without credentials stands in for a public registry.
	d.pull(registryImage)
	upstream := d.start("upstream", 5000, registryImage)
	i.upstream, i.upstreamContainer, i.docker = upstream, d.prefix+"-upstream", d
	eventually(t, "upstream registry", 60*time.Second, func() error {
		resp, err := http.Get("http://" + upstream + "/v2/")
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	})
	if _, err := i.seedTo(upstream, "library/app", "", "", i.index); err != nil {
		t.Fatalf("fill the upstream: %v", err)
	}

	// The second upstream wants a login.
	i.private.username, i.private.password = "puller", "upstream-password"
	hash, err := bcrypt.GenerateFromPassword([]byte(i.private.password), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	htpasswd := writeFileIn(t, work, "htpasswd", i.private.username+":"+string(hash)+"\n")
	i.private.address = d.start("upstream-private", 5000, "-v", htpasswd+":/auth/htpasswd:ro", "-e", "REGISTRY_AUTH=htpasswd",
		"-e", "REGISTRY_AUTH_HTPASSWD_REALM=upstream", "-e", "REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd", registryImage)
	eventually(t, "private upstream registry", 60*time.Second, func() error {
		resp, err := http.Get("http://" + i.private.address + "/v2/")
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	})
	if _, err := release.SeedVerifiedOCI(t.Context(), string(i.images), mustDigest(t, i.private.address+"/team/secret@"+i.index.String()), http.DefaultTransport,
		release.SeedOptions{}); err == nil {
		t.Fatal("the private upstream takes a push without a login")
	}
	layered, err := i.images.ImageIndex()
	if err != nil {
		t.Fatal(err)
	}
	private, err := layered.ImageIndex(i.index)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(mustDigest(t, i.private.address+"/team/secret@"+i.index.String()), private,
		remote.WithAuth(&authn.Basic{Username: i.private.username, Password: i.private.password}), remote.WithContext(t.Context())); err != nil {
		t.Fatalf("fill the private upstream: %v", err)
	}

	trust := writeFileIn(t, work, JWKSFile, string(jwks))
	configured := func(configMap string) string {
		raw, _, _ := unstructured.NestedString(named(t, objects, "ConfigMap", configMap).Object, "data", "config.yml")
		for from, to := range map[string]string{
			"https://" + integrationHost + "/token": i.realm,
			objectstorage.Endpoint:                  "http://s3:8333",
		} {
			raw = strings.ReplaceAll(raw, from, to)
		}
		if strings.Contains(raw, credentials.SecretKey) || strings.Contains(raw, credentials.AccessKey) {
			t.Fatal("the registry configuration holds store credentials")
		}
		return writeFileIn(t, work, configMap+".yml", raw)
	}
	// The same identity and root file system as the Deployment.
	hardened := []string{"--user", "10000:10000", "--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges"}
	start := func(name, configMap string, extra ...string) string {
		args := append(slices.Clone(hardened), extra...)
		args = append(args, "-v", configured(configMap)+":/etc/registry/config/config.yml:ro", "-v", trust+":/etc/registry/trust/"+JWKSFile+":ro",
			"-e", "OTEL_TRACES_EXPORTER=none", "-e", HTTPSecretKey+"=regtest-http-secret",
			"-e", StoreAccessKey+"="+credentials.AccessKey, "-e", StoreSecretKey+"="+credentials.SecretKey,
			"--entrypoint", "registry", registryImage, "serve", "/etc/registry/config/config.yml")
		address := d.start(name, 5000, args...)
		eventually(t, name+" registry", 60*time.Second, func() error {
			resp, err := http.Get("http://" + address + "/v2/")
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				return fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			return nil
		})
		return address
	}
	direct := &url.URL{Scheme: "http", Host: start("registry", "registry")}
	i.answer = make(chan struct{})
	i.hook = newHook(t, func(_ int64, _ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/held" {
			<-i.answer
		}
	})
	// The receiver is on the loopback address, which the rule of a cluster
	// refuses.
	mirrors := map[string]*url.URL{}
	webhooks := &Webhooks{Cluster: i.cluster, Events: record.NewFakeRecorder(100), Roots: i.hook.roots(), Reach: func(netip.Addr) bool { return true }}
	gate := NewGate(CountIn(GateConfig{
		Upstream: direct, JWKSFile: trust, Realm: i.realm,
		Owner: (&Directory{Reader: i.cluster}).Owner, Written: MarkWritten(i.cluster), Blocked: WritesBlocked(i.cluster), Notify: webhooks.Notify,
		Tokens: &tokenserver.Handler{
			Auth:     &Directory{Reader: i.cluster, Reviews: i.cluster},
			Services: &tokenserver.KeyFile{Path: keyFile, Issuer: TokenIssuer, Name: Service},
		},
		Mirror:        (&Directory{Reader: i.cluster}).Mirror,
		MirrorURL:     func(name string) *url.URL { return mirrors[name] },
		HostsPassword: func(context.Context) (string, error) { return integrationHostsSecret, nil },
	}, i.cluster, &s3.Client{}, "http://"+storeAddress, integrationBucket))
	reads := httputil.NewSingleHostReverseProxy(direct)
	route = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != tokenserver.Path && !strings.HasPrefix(r.URL.Path, mirrorPaths) && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			reads.ServeHTTP(w, r)
			return
		}
		gate.ServeHTTP(w, r)
	})
	i.hosted = listener.Addr().String()
	// Each mirror runs as its Deployment does, with its own configuration.
	login := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: "private-login"}, Data: map[string][]byte{
		"username": []byte(i.private.username), "password": []byte(i.private.password),
	}}
	secrets := map[string]map[string][]byte{
		MirrorStoreIdentity: {StoreAccessKey: []byte(mirrorKeys.AccessKey), StoreSecretKey: []byte(mirrorKeys.SecretKey)},
		login.Name:          login.Data,
	}
	for mirrorName, upstreamName := range map[string]string{"public": "upstream", "private": "upstream-private"} {
		in := mirrorInput{Mirror: i.mirrors[mirrorName], Image: registryImage, Bucket: integrationMirrorBucket}
		if mirrorName == "private" {
			in.Login = login
		}
		shipped, err := mirrorObjects(in)
		if err != nil {
			t.Fatal(err)
		}
		config := shipped[1].(*corev1.ConfigMap).Data["config.yml"]
		config = strings.ReplaceAll(config, objectstorage.Endpoint, "http://s3:8333")
		config = strings.ReplaceAll(config, in.Mirror.Spec.URL, "http://"+upstreamName+":5000")
		args := append(slices.Clone(hardened), "-v", writeFileIn(t, work, mirrorName+".yml", config)+":/etc/registry/config/config.yml:ro")
		container := shipped[3].(*appsv1.Deployment).Spec.Template.Spec.Containers[0]
		for _, variable := range container.Env {
			value := variable.Value
			if ref := variable.ValueFrom; ref != nil {
				value = string(secrets[ref.SecretKeyRef.Name][ref.SecretKeyRef.Key])
			}
			args = append(args, "-e", variable.Name+"="+value)
		}
		args = append(args, "--entrypoint", container.Command[0], container.Image)
		address := d.start("mirror-"+mirrorName, 5000, append(args, container.Args...)...)
		eventually(t, "mirror "+mirrorName, 60*time.Second, func() error {
			resp, err := http.Get("http://" + address + "/v2/")
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			return nil
		})
		mirrors[mirrorName] = &url.URL{Scheme: "http", Host: address}
	}
	i.bucket = inventory.Bucket{S3: store, Endpoint: "http://" + storeAddress, Region: objectstorage.Region, Name: integrationBucket, Credentials: credentials}
	i.readOnly = func() string {
		// The variable is the one of the patch of the Deployment.
		containers, _, _ := unstructured.NestedSlice(readOnlyPatch("run").Object, "spec", "template", "spec", "containers")
		variable := containers[0].(map[string]any)["env"].([]any)[0].(map[string]any)
		return start("registry-readonly", "registry", "-e", variable["name"].(string)+"="+variable["value"].(string))
	}
	i.collect = func() (string, error) {
		container := collectorJob(registryImage).Spec.Template.Spec.Containers[0]
		args := append([]string{"run", "--rm", "--network", d.prefix}, hardened...)
		// The Job mounts the configuration of the registry and nothing else.
		args = append(args, "-v", configured("registry")+":"+container.VolumeMounts[0].MountPath+"/config.yml:ro")
		for _, variable := range container.Env {
			value := variable.Value
			if variable.ValueFrom != nil {
				value = string(identity.Data[variable.ValueFrom.SecretKeyRef.Key])
			}
			args = append(args, "-e", variable.Name+"="+value)
		}
		args = append(args, "--entrypoint", container.Command[0], container.Image)
		return d.try(append(args, container.Args...)...)
	}
	return i
}

func TestIntegrationDistributionWithTokensSeedsAndMirrors(t *testing.T) {
	i := newIntegration(t)
	acme, globex := "acme/images", "globex/images"
	manifest := "/manifests/" + i.index.String()
	accept := map[string]string{"Accept": string(types.OCIImageIndex)}
	robot := func(ns, credential string) (string, string) {
		return RobotUsername(ns, credential), i.password(ns, credential)
	}
	ciUser, ciPassword := robot("acme", "ci")
	readerUser, readerPassword := robot("acme", "reader")
	ownerUser, ownerPassword := robot("acme", "owner")
	foreignUser, foreignPassword := robot("globex", "ci")
	scope := func(repository, actions string) string { return "repository:" + repository + ":" + actions }

	t.Run("anonymous access is refused", func(t *testing.T) {
		status, header, _ := i.call(http.MethodGet, i.hosted, "/v2/", "", nil, nil)
		challenge := header.Get("WWW-Authenticate")
		if status != http.StatusUnauthorized || !strings.Contains(challenge, `realm="`+i.realm+`"`) || !strings.Contains(challenge, `service="`+Service+`"`) {
			t.Fatalf("HTTP %d, challenge %q", status, challenge)
		}
		if _, status := i.bearer(Service, "", "", scope(acme+"/app", "pull")); status != http.StatusUnauthorized {
			t.Fatalf("anonymous token: HTTP %d", status)
		}
		if _, status := i.bearer(Service, ciUser, "wrong", scope(acme+"/app", "pull")); status != http.StatusUnauthorized {
			t.Fatalf("wrong password: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, "", accept, nil); status != http.StatusUnauthorized {
			t.Fatalf("anonymous pull: HTTP %d", status)
		}
	})

	t.Run("a project seeds by digest and a repeat uploads nothing", func(t *testing.T) {
		report, err := i.seedTo(i.hosted, acme+"/app", ciUser, ciPassword, i.index)
		if err != nil || report.Uploaded != report.Blobs+report.Manifests || report.Manifests != 3 || report.Blobs != 4 {
			t.Fatalf("first seed %+v: %v", report, err)
		}
		report, err = i.seedTo(i.hosted, acme+"/app", ciUser, ciPassword, i.index)
		if err != nil || report.Uploaded != 0 {
			t.Fatalf("second seed %+v: %v", report, err)
		}
		// The blob is in the bucket under the hosted root, by path-style address.
		folder := "hosted/docker/registry/v2/blobs/sha256/" + i.blob.Hex[:2] + "/" + i.blob.Hex + "/"
		if keys := i.store(folder); len(keys) != 1 || keys[0] != folder+"data" {
			t.Fatalf("store keys %v, want %sdata", keys, folder)
		}
	})

	t.Run("pull and push follow the permission of the credential", func(t *testing.T) {
		pull, _ := i.bearer(Service, readerUser, readerPassword, scope(acme+"/app", "pull,push,delete"))
		status, _, raw := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, pull, accept, nil)
		if digest, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || digest != i.index {
			t.Fatalf("pull with a pull credential: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodPost, i.hosted, "/v2/"+acme+"/app/blobs/uploads/", pull, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("push with a pull credential: HTTP %d", status)
		}
		if _, err := i.seedTo(i.hosted, acme+"/app2", readerUser, readerPassword, i.index); err == nil || !strings.Contains(err.Error(), "may not push") {
			t.Fatalf("seed with a pull credential: %v", err)
		}
		push, _ := i.bearer(Service, ciUser, ciPassword, scope(acme+"/app", "pull,push,delete"))
		if status, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/"+acme+"/app"+manifest, push, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("delete with a pushPull credential: HTTP %d", status)
		}
		for _, catalog := range []string{pull, push} {
			if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/_catalog", catalog, nil, nil); status != http.StatusUnauthorized {
				t.Fatalf("catalog: HTTP %d", status)
			}
		}
		// A Bedrock user who may only read the Registry object may only pull.
		viewer, status := i.bearer(Service, "vic", "token-viewer", scope(acme+"/app", "pull,push"))
		if status != http.StatusOK {
			t.Fatalf("viewer token: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, viewer, accept, nil); status != http.StatusOK {
			t.Fatalf("viewer pull: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodPost, i.hosted, "/v2/"+acme+"/app/blobs/uploads/", viewer, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("viewer push: HTTP %d", status)
		}
	})

	t.Run("another project cannot read, write or mount", func(t *testing.T) {
		foreign, status := i.bearer(Service, foreignUser, foreignPassword, scope(globex+"/app", "pull,push"), scope(acme+"/app", "pull,push"))
		if status != http.StatusOK {
			t.Fatalf("token: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, foreign, accept, nil); status != http.StatusUnauthorized {
			t.Fatalf("cross-project pull: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodPost, i.hosted, "/v2/"+acme+"/app/blobs/uploads/", foreign, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("cross-project push: HTTP %d", status)
		}
		// Distribution wants pull on the source of a mount. Without it the
		// request is refused; the client then uploads the blob itself.
		mount := "/v2/" + globex + "/app/blobs/uploads/?mount=" + i.blob.String() + "&from=" + acme + "/app"
		if status, _, _ := i.call(http.MethodPost, i.hosted, mount, foreign, nil, nil); status == http.StatusCreated {
			t.Fatal("a blob was mounted from another project")
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+globex+"/app/blobs/"+i.blob.String(), foreign, nil, nil); status != http.StatusNotFound {
			t.Fatalf("the foreign blob is readable after the refused mount: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodPost, i.hosted, "/v2/"+globex+"/app/blobs/uploads/", foreign, nil, nil); status != http.StatusAccepted {
			t.Fatalf("the destination push must still work: HTTP %d", status)
		}
		// Inside one Registry the mount works.
		own, _ := i.bearer(Service, ciUser, ciPassword, scope(acme+"/copy", "pull,push"), scope(acme+"/app", "pull"))
		ownMount := "/v2/" + acme + "/copy/blobs/uploads/?mount=" + i.blob.String() + "&from=" + acme + "/app"
		if status, _, _ := i.call(http.MethodPost, i.hosted, ownMount, own, nil, nil); status != http.StatusCreated {
			t.Fatalf("mount inside the Registry: HTTP %d", status)
		}
	})

	t.Run("the registry trusts only its own service and keys", func(t *testing.T) {
		other, err := token.NewIssuer(TokenIssuer, "another-service", i.signer)
		if err != nil {
			t.Fatal(err)
		}
		audience, err := other.Issue("subject", "another-service", []string{scope(acme+"/app", "pull")}, func(string) (string, error) { return token.PermissionPull, nil })
		if err != nil {
			t.Fatal(err)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, audience.Token, accept, nil); status != http.StatusUnauthorized {
			t.Fatalf("a token of another service: HTTP %d", status)
		}
		sign := func(issuerName string, key ed25519.PrivateKey) string {
			issuer, err := token.NewIssuer(issuerName, Service, key)
			if err != nil {
				t.Fatal(err)
			}
			response, err := issuer.Issue("forger", Service, []string{scope(acme+"/app", "pull")}, func(string) (string, error) { return token.PermissionManage, nil })
			if err != nil {
				t.Fatal(err)
			}
			return response.Token
		}
		_, unknown, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		for name, forged := range map[string]string{"unknown key": sign(TokenIssuer, unknown), "wrong issuer": sign("someone-else", i.signer)} {
			if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, forged, accept, nil); status != http.StatusUnauthorized {
				t.Fatalf("%s: HTTP %d", name, status)
			}
		}
		// The next key is already trusted, so a rotation rejects no token.
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, sign(TokenIssuer, i.signer), accept, nil); status != http.StatusOK {
			t.Fatalf("a token of the next key: HTTP %d", status)
		}
	})

	t.Run("the gate refuses a forged and an expired token and a blob delete", func(t *testing.T) {
		uploads := "/v2/" + acme + "/app/blobs/uploads/"
		_, unknown, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		for name, refused := range map[string]string{
			"forged":  signedFor(t, unknown, time.Now()),
			"expired": signedFor(t, i.signer, time.Now().Add(-3*time.Minute)),
		} {
			status, header, _ := i.call(http.MethodPost, i.hosted, uploads, refused, nil, nil)
			if challenge := header.Get("WWW-Authenticate"); status != http.StatusUnauthorized || !strings.Contains(challenge, `scope="repository:`+acme+`/app:pull,push"`) {
				t.Fatalf("%s token: HTTP %d, challenge %q", name, status, challenge)
			}
		}
		// The same hand-made token passes while it lives.
		if status, _, _ := i.call(http.MethodPost, i.hosted, uploads, signedFor(t, i.signer, time.Now()), nil, nil); status != http.StatusAccepted {
			t.Fatalf("a live token: HTTP %d", status)
		}
		manage, _ := i.bearer(Service, ownerUser, ownerPassword, scope(acme+"/app", "pull,push,delete"))
		if status, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/"+acme+"/app/blobs/"+i.blob.String(), manage, nil, nil); status != http.StatusMethodNotAllowed {
			t.Fatalf("a blob delete: HTTP %d", status)
		}
		// Without a token the challenge is the one of the registry.
		status, header, _ := i.call(http.MethodPost, i.hosted, uploads, "", nil, nil)
		if status != http.StatusUnauthorized || !strings.Contains(header.Get("WWW-Authenticate"), `realm="`+i.realm+`"`) {
			t.Fatalf("no token: HTTP %d, %v", status, header)
		}
	})

	t.Run("a push through the gate lasts longer than 90 seconds", func(t *testing.T) {
		chunk := bytes.Repeat([]byte("bedrock "), 8<<10)
		const chunks = 19
		reader, writer := io.Pipe()
		go func() {
			for range chunks {
				time.Sleep(5 * time.Second)
				if _, err := writer.Write(chunk); err != nil {
					return
				}
			}
			_ = writer.Close()
		}()
		token := func() string {
			bearer, status := i.bearer(Service, ciUser, ciPassword, scope(acme+"/slow", "pull,push"))
			if status != http.StatusOK {
				t.Fatalf("token: HTTP %d", status)
			}
			return bearer
		}
		status, header, _ := i.call(http.MethodPost, i.hosted, "/v2/"+acme+"/slow/blobs/uploads/", token(), nil, nil)
		if status != http.StatusAccepted {
			t.Fatalf("start: HTTP %d", status)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://"+i.hosted+header.Get("Location"), reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token())
		req.Header.Set("Content-Type", "application/octet-stream")
		started := time.Now()
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if took := time.Since(started); resp.StatusCode != http.StatusAccepted || took < 90*time.Second {
			t.Fatalf("patch: HTTP %d after %s", resp.StatusCode, took)
		}
		digest, _, err := v1.SHA256(bytes.NewReader(bytes.Repeat(chunk, chunks)))
		if err != nil {
			t.Fatal(err)
		}
		finish, err := url.Parse(resp.Header.Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		query := finish.Query()
		query.Set("digest", digest.String())
		finish.RawQuery = query.Encode()
		if status, _, raw := i.call(http.MethodPut, i.hosted, finish.RequestURI(), token(), nil, nil); status != http.StatusCreated {
			t.Fatalf("finish: HTTP %d: %s", status, raw)
		}
		status, _, raw := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/slow/blobs/"+digest.String(), token(), nil, nil)
		if got, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || got != digest {
			t.Fatalf("pull of the slow push: HTTP %d", status)
		}
	})

	t.Run("an administrator seeds shared images that everyone pulls", func(t *testing.T) {
		if _, err := i.seedTo(i.hosted, SeedNamespace+"/library/app", ciUser, ciPassword, i.index); err == nil || !strings.Contains(err.Error(), "may not push") {
			t.Fatalf("a project seeded the shared namespace: %v", err)
		}
		if _, err := i.seedTo(i.hosted, SeedNamespace+"/library/app", "vic", "token-viewer", i.index); err == nil || !strings.Contains(err.Error(), "may not push") {
			t.Fatalf("a viewer seeded the shared namespace: %v", err)
		}
		report, err := i.seedTo(i.hosted, SeedNamespace+"/library/app", "root", "token-admin", i.index)
		if err != nil || report.Manifests != 3 {
			t.Fatalf("admin seed %+v: %v", report, err)
		}
		shared, _ := i.bearer(Service, foreignUser, foreignPassword, scope(SeedNamespace+"/library/app", "pull,push"))
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+SeedNamespace+"/library/app"+manifest, shared, accept, nil); status != http.StatusOK {
			t.Fatalf("pull of a shared image: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodPost, i.hosted, "/v2/"+SeedNamespace+"/library/app/blobs/uploads/", shared, nil, nil); status != http.StatusUnauthorized {
			t.Fatalf("a project pushed to the shared namespace: HTTP %d", status)
		}
	})

	hosts := map[string]string{"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(MirrorHostsUser+":"+integrationHostsSecret)), "Accept": string(types.OCIImageIndex)}
	blobKey := func(prefix string, digest v1.Hash) string {
		return prefix + "docker/registry/v2/blobs/sha256/" + digest.Hex[:2] + "/" + digest.Hex + "/data"
	}

	t.Run("a mirror pulls through for who may read and takes no write", func(t *testing.T) {
		public, private := "/v2/mirrors/public/library/app", "/v2/mirrors/private/team/secret"
		if status, _, _ := i.call(http.MethodGet, i.hosted, public+manifest, "", accept, nil); status != http.StatusUnauthorized {
			t.Fatalf("anonymous pull through a mirror: HTTP %d", status)
		}
		reader, status := i.bearer(Service, readerUser, readerPassword, scope("mirrors/public/library/app", "pull,push"))
		if status != http.StatusOK {
			t.Fatalf("token: HTTP %d", status)
		}
		for name, login := range map[string]struct {
			bearer  string
			headers map[string]string
		}{"a robot": {reader, accept}, "a Host": {"", hosts}} {
			status, _, raw := i.call(http.MethodGet, i.hosted, public+manifest, login.bearer, login.headers, nil)
			if digest, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || digest != i.index {
				t.Fatalf("%s pulls the manifest: HTTP %d", name, status)
			}
			status, _, raw = i.call(http.MethodGet, i.hosted, public+"/blobs/"+i.blob.String(), login.bearer, login.headers, nil)
			if digest, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || digest != i.blob {
				t.Fatalf("%s pulls the blob: HTTP %d", name, status)
			}
		}
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			if status, _, _ := i.call(method, i.hosted, public+"/blobs/uploads/", "", hosts, nil); status != http.StatusMethodNotAllowed {
				t.Fatalf("%s to a mirror: HTTP %d", method, status)
			}
		}

		// The login of the upstream opens it for the administrator only.
		for name, refused := range map[string]func() (int, http.Header, []byte){
			"a Host": func() (int, http.Header, []byte) {
				return i.call(http.MethodGet, i.hosted, private+manifest, "", hosts, nil)
			},
			"a robot": func() (int, http.Header, []byte) {
				robot, _ := i.bearer(Service, ciUser, ciPassword, scope("mirrors/private/team/secret", "pull"))
				return i.call(http.MethodGet, i.hosted, private+manifest, robot, accept, nil)
			},
		} {
			if status, _, _ := refused(); status != http.StatusForbidden && status != http.StatusUnauthorized {
				t.Fatalf("%s pulls through the mirror with a login: HTTP %d", name, status)
			}
		}
		admin, status := i.bearer(Service, "root", "token-admin", scope("mirrors/private/team/secret", "pull"))
		if status != http.StatusOK {
			t.Fatalf("admin token: HTTP %d", status)
		}
		code, _, raw := i.call(http.MethodGet, i.hosted, private+manifest, admin, accept, nil)
		if digest, _, _ := v1.SHA256(bytes.NewReader(raw)); code != http.StatusOK || digest != i.index {
			t.Fatalf("pull through the mirror with a login: HTTP %d", code)
		}
	})

	t.Run("a mirror evicts and leaves seeded images alone", func(t *testing.T) {
		cacheKey := blobKey("public/uid-public/", i.blob)
		hostedKey := blobKey("hosted/", i.blob)
		eventually(t, "the cached blob in the store", 30*time.Second, func() error {
			if keys := i.mirrorStore(cacheKey); len(keys) != 1 {
				return fmt.Errorf("keys %v", keys)
			}
			return nil
		})
		for _, key := range i.store("") {
			if !strings.HasPrefix(key, "hosted/") {
				t.Fatalf("an object outside the hosted root: %s", key)
			}
		}
		for _, key := range i.mirrorStore("") {
			if !strings.HasPrefix(key, "public/uid-public/") && !strings.HasPrefix(key, "private/uid-private/") {
				t.Fatalf("an object outside the roots of the mirrors: %s", key)
			}
		}
		// A mirror drops its copy after the TTL. The hosted copy stays.
		eventually(t, "eviction of the cached blob", 90*time.Second, func() error {
			if keys := i.mirrorStore(cacheKey); len(keys) != 0 {
				return fmt.Errorf("still cached: %v", keys)
			}
			return nil
		})
		if keys := i.store(hostedKey); len(keys) != 1 {
			t.Fatalf("the eviction removed the seeded blob: %v", keys)
		}
		pull, _ := i.bearer(Service, readerUser, readerPassword, scope(acme+"/app", "pull"))
		status, _, raw := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app/blobs/"+i.blob.String(), pull, nil, nil)
		if digest, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || digest != i.blob {
			t.Fatalf("the seeded blob after the eviction: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/app"+manifest, pull, accept, nil); status != http.StatusOK {
			t.Fatalf("the seeded image after the eviction: HTTP %d", status)
		}
	})

	// Base images share layers. An eviction drops the bytes for every
	// repository, while the other one still has its own entry.
	t.Run("a mirror fetches again a layer that the eviction of another repository took", func(t *testing.T) {
		layer, err := random.Layer(1<<20, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := layer.Digest()
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/library/shared-a", "/library/shared-b"} {
			repository, err := name.NewRepository(i.upstream+path, name.StrictValidation, name.Insecure)
			if err != nil {
				t.Fatal(err)
			}
			if err := remote.WriteLayer(repository, layer, remote.WithContext(t.Context())); err != nil {
				t.Fatal(err)
			}
		}
		pull := func(repository string) {
			t.Helper()
			status, _, raw := i.call(http.MethodGet, i.hosted, "/v2/mirrors/public/library/"+repository+"/blobs/"+digest.String(), "", hosts, nil)
			if got, _, _ := v1.SHA256(bytes.NewReader(raw)); status != http.StatusOK || got != digest {
				t.Fatalf("pull from %s: HTTP %d, %d bytes", repository, status, len(raw))
			}
		}
		pull("shared-a")
		// The entry of the second repository outlives the one of the first.
		time.Sleep(integrationMirrorTTL / 2)
		pull("shared-b")
		eventually(t, "eviction of the shared blob", integrationMirrorTTL, func() error {
			if keys := i.mirrorStore(blobKey("public/uid-public/", digest)); len(keys) != 0 {
				return fmt.Errorf("still cached: %v", keys)
			}
			return nil
		})
		pull("shared-b")
	})

	t.Run("a mirror serves no blob that does not match its digest", func(t *testing.T) {
		layer, err := random.Layer(1<<20, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := layer.Digest()
		if err != nil {
			t.Fatal(err)
		}
		repository, err := name.NewRepository(i.upstream+"/library/tampered", name.StrictValidation, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.WriteLayer(repository, layer, remote.WithContext(t.Context())); err != nil {
			t.Fatal(err)
		}
		// Same size, other content.
		data := "/var/lib/registry/docker/registry/v2/blobs/sha256/" + digest.Hex[:2] + "/" + digest.Hex + "/data"
		i.docker.run("exec", i.upstreamContainer, "sh", "-c", "printf tampered | dd of="+data+" conv=notrunc")
		status, _, raw := i.call(http.MethodGet, i.hosted, "/v2/mirrors/public/library/tampered/blobs/"+digest.String(), "", hosts, nil)
		if status == http.StatusOK || bytes.Contains(raw, []byte("tampered\x00")) || len(raw) > 4096 {
			t.Fatalf("the mirror served a tampered blob: HTTP %d, %d bytes", status, len(raw))
		}
		if keys := i.mirrorStore(blobKey("public/uid-public/", digest)); len(keys) != 0 {
			t.Fatalf("the mirror kept a tampered blob: %v", keys)
		}
	})

	t.Run("a manage credential deletes and a deleted credential stops", func(t *testing.T) {
		manage, _ := i.bearer(Service, ownerUser, ownerPassword, scope(acme+"/copy", "pull,push,delete"))
		if _, err := i.seedTo(i.hosted, acme+"/copy", ownerUser, ownerPassword, i.index); err != nil {
			t.Fatal(err)
		}
		if status, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/"+acme+"/copy"+manifest, manage, nil, nil); status != http.StatusAccepted {
			t.Fatalf("delete with a manage credential: HTTP %d", status)
		}
		if status, _, _ := i.call(http.MethodGet, i.hosted, "/v2/"+acme+"/copy"+manifest, manage, accept, nil); status != http.StatusNotFound {
			t.Fatalf("the deleted manifest: HTTP %d", status)
		}
		var credential registryv1.RegistryCredential
		if err := i.cluster.Get(t.Context(), client.ObjectKey{Namespace: "acme", Name: "ci"}, &credential); err != nil {
			t.Fatal(err)
		}
		if err := i.cluster.Delete(t.Context(), &credential); err != nil {
			t.Fatal(err)
		}
		reconcileCredential(t, i.cluster, nil, "acme", "ci")
		if _, status := i.bearer(Service, ciUser, ciPassword, scope(acme+"/app", "pull")); status != http.StatusUnauthorized {
			t.Fatalf("a deleted credential got a token: HTTP %d", status)
		}
	})

	t.Run("the status shows what Distribution holds", func(t *testing.T) {
		user, password := robot("initech", "owner")
		reference := func(tag string) name.Reference {
			t.Helper()
			parsed, err := name.ParseReference(i.hosted+"/initech/images/team/app"+tag, name.Insecure)
			if err != nil {
				t.Fatal(err)
			}
			return parsed
		}
		login := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(&authn.Basic{Username: user, Password: password})}
		// What the push puts into the repository, counted from the client side.
		linked := map[v1.Hash]int64{}
		sizeOf := func(images ...v1.Image) int64 {
			t.Helper()
			blobs := map[v1.Hash]int64{}
			for _, image := range images {
				manifest, err := image.Manifest()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := image.RawManifest()
				if err != nil {
					t.Fatal(err)
				}
				digest, err := image.Digest()
				if err != nil {
					t.Fatal(err)
				}
				blobs[digest] = int64(len(raw))
				for _, descriptor := range append(manifest.Layers, manifest.Config) {
					blobs[descriptor.Digest] = descriptor.Size
				}
			}
			var total int64
			for digest, size := range blobs {
				linked[digest] = size
				total += size
			}
			return total
		}
		made := func() v1.Image {
			t.Helper()
			image, err := random.Image(1024, 2)
			if err != nil {
				t.Fatal(err)
			}
			return image
		}
		tagged, untagged, first, second := made(), made(), made(), made()
		index := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: first}, mutate.IndexAddendum{Add: second})
		untaggedDigest, err := untagged.Digest()
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(reference(":v1"), tagged, login...); err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(reference(":stable"), tagged, login...); err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(reference("@"+untaggedDigest.String()), untagged, login...); err != nil {
			t.Fatal(err)
		}
		if err := remote.WriteIndex(reference(":multi"), index, login...); err != nil {
			t.Fatal(err)
		}
		rawIndex, err := index.RawManifest()
		if err != nil {
			t.Fatal(err)
		}
		indexDigest, err := index.Digest()
		if err != nil {
			t.Fatal(err)
		}
		taggedBytes, _ := sizeOf(tagged), sizeOf(untagged)
		multiBytes := sizeOf(first, second) + int64(len(rawIndex))
		linked[indexDigest] = int64(len(rawIndex))

		var marked corev1.ConfigMap
		if err := i.cluster.Get(t.Context(), client.ObjectKey{Namespace: Namespace, Name: StateConfigMap}, &marked); err != nil || marked.Data["reg-initech"] == "" {
			t.Fatalf("the pushes left no mark: %v %v", marked.Data, err)
		}
		status := func() registryv1.RegistryStatus {
			t.Helper()
			i.claim("initech", "images")
			var live registryv1.Registry
			if err := i.cluster.Get(t.Context(), client.ObjectKey{Namespace: "initech", Name: "images"}, &live); err != nil {
				t.Fatal(err)
			}
			if readyReason(live.Status) != reasonReady {
				t.Fatalf("status %+v", live.Status)
			}
			return live.Status
		}
		used := func() int64 {
			var total int64
			for _, size := range linked {
				total += size
			}
			return total
		}
		live := status()
		if value(live.UsedBytes) != used() || value(live.RepositoryCount) != 1 || value(live.TagCount) != 3 || value(live.UntaggedCount) != 1 {
			t.Fatalf("status %+v, want %d bytes", live, used())
		}
		sizes := map[string]int64{}
		for _, tag := range live.Repositories[0].Tags {
			sizes[tag.Name] = tag.SizeBytes
			if tag.PushedAt.IsZero() || time.Since(tag.PushedAt.Time) > time.Hour {
				t.Errorf("tag %s pushed at %s", tag.Name, tag.PushedAt)
			}
		}
		if live.Repositories[0].Name != "team/app" || !maps.Equal(sizes, map[string]int64{"v1": taggedBytes, "stable": taggedBytes, "multi": multiBytes}) {
			t.Fatalf("repositories %+v, want %d and %d bytes", live.Repositories, taggedBytes, multiBytes)
		}

		// A deleted manifest loses its tags. Its layers stay until garbage
		// collection, and they still take space.
		digest, err := tagged.Digest()
		if err != nil {
			t.Fatal(err)
		}
		manage, _ := i.bearer(Service, user, password, scope("initech/images/team/app", "delete"))
		if status, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/initech/images/team/app/manifests/"+digest.String(), manage, nil, nil); status != http.StatusAccepted {
			t.Fatalf("delete: HTTP %d", status)
		}
		delete(linked, digest)
		live = status()
		if value(live.UsedBytes) != used() || value(live.TagCount) != 1 || value(live.UntaggedCount) != 1 {
			t.Fatalf("status after a delete %+v, want %d bytes", live, used())
		}
	})

	t.Run("a deleted Registry takes its images and its name stays taken until then", func(t *testing.T) {
		blob := "/v2/" + acme + "/app/blobs/" + i.blob.String()
		pull := func(want int) {
			t.Helper()
			bearer, status := i.bearer(Service, ownerUser, ownerPassword, scope(acme+"/app", "pull"))
			if status != http.StatusOK {
				t.Fatalf("token: HTTP %d", status)
			}
			if status, _, _ = i.call(http.MethodHead, i.hosted, blob, bearer, nil, nil); status != want {
				t.Fatalf("the blob: HTTP %d, want %d", status, want)
			}
		}
		pull(http.StatusOK)
		others := i.store(repositoriesPrefix + "initech/")
		key := client.ObjectKey{Namespace: "acme", Name: "images"}
		var old registryv1.Registry
		if err := i.cluster.Get(t.Context(), key, &old); err != nil {
			t.Fatal(err)
		}
		if err := i.cluster.Delete(t.Context(), &old); err != nil {
			t.Fatal(err)
		}
		successor := func() error {
			return i.cluster.Create(t.Context(), &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "images", UID: "reg-new"}})
		}
		if err := successor(); !apierrors.IsAlreadyExists(err) {
			t.Fatalf("a new Registry while the old one is deleted: %v", err)
		}
		i.claim("acme", "images")
		var live registryv1.Registry
		if err := i.cluster.Get(t.Context(), key, &live); err != nil || readyReason(live.Status) != reasonNotEmpty {
			t.Fatalf("status %+v: %v", live.Status, err)
		}
		live.Spec.ForceDestroy = true
		if err := i.cluster.Update(t.Context(), &live); err != nil {
			t.Fatal(err)
		}
		i.controller.Now = func() time.Time { return time.Now().Add(tokenDrain) }
		if _, err := i.controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
		if left := i.store(repositoriesPrefix + acme + "/"); len(left) != 0 {
			t.Fatalf("left %q", left)
		}
		if kept := i.store(repositoriesPrefix + "initech/"); !slices.Equal(kept, others) {
			t.Fatalf("another Registry lost %d of %d keys", len(others)-len(kept), len(others))
		}
		if err := successor(); err != nil {
			t.Fatal(err)
		}
		if path := i.claim("acme", "images"); path != acme {
			t.Fatalf("path of the new Registry: %q", path)
		}
		// Without a restart of the registry.
		pull(http.StatusNotFound)
	})

	t.Run("a garbage collection frees only blobs that no manifest names", i.collectsGarbage)
	t.Run("a push over the storage limit of the project is refused", i.holdsTheStorageLimit)
	t.Run("retention removes what the rules say and nothing that is needed", i.appliesRetention)
	t.Run("a push and a deletion reach the webhook, which holds neither up", i.sendsWebhooks)
}

// Retention runs through the gate against the real registry, on what docker
// and signing tools leave there: an image index, two tags on one image, a
// signature tag, and referrers with and without their list in a tag.
func (i *integration) appliesRetention(t *testing.T) {
	const path = "hooli/images"
	user, password := RobotUsername("hooli", "owner"), i.password("hooli", "owner")
	login := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(&authn.Basic{Username: user, Password: password})}
	repository := i.hosted + "/" + path + "/app"
	at := func(reference string) name.Reference {
		t.Helper()
		parsed, err := name.ParseReference(repository+reference, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	image := func() v1.Image {
		t.Helper()
		layer, err := random.Layer(4<<10, types.OCILayer)
		must(err)
		made, err := mutate.AppendLayers(mutate.MediaType(empty.Image, types.OCIManifestSchema1), layer)
		must(err)
		return made
	}
	describe := func(object partial.Describable) v1.Descriptor {
		t.Helper()
		described, err := partial.Descriptor(object)
		must(err)
		return *described
	}
	digestOf := func(object partial.Describable) string { return describe(object).Digest.String() }

	multi := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)
	var children []v1.Image
	for _, arch := range []string{"amd64", "arm64"} {
		child := image()
		children = append(children, child)
		multi = mutate.AppendManifests(multi, mutate.IndexAddendum{Add: child, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
	}
	must(remote.WriteIndex(at(":v1"), multi, login...))
	shared, signed, listed, newest := image(), image(), image(), image()
	for tag, pushed := range map[string]v1.Image{":v2": shared, ":stable": shared, ":v3": signed, ":v4": listed} {
		must(remote.Write(at(tag), pushed, login...))
	}
	signature := image()
	signatureTag := "sha256-" + describe(signed).Digest.Hex + ".sig"
	must(remote.Write(at(":"+signatureTag), signature, login...))
	// The signature of an image that stays.
	sharedSignature := image()
	sharedSignatureTag := "sha256-" + describe(shared).Digest.Hex + ".sig"
	must(remote.Write(at(":"+sharedSignatureTag), sharedSignature, login...))
	// The client keeps the list of referrers in a tag, as this registry has
	// no referrers API.
	attached := mutate.Subject(image(), describe(listed)).(v1.Image)
	must(remote.Write(at("@"+digestOf(attached)), attached, login...))
	// A referrer that no tag lists.
	referrer := func(subject partial.Describable) v1.Image {
		t.Helper()
		made := mutate.Subject(image(), describe(subject)).(v1.Image)
		layers, err := made.Layers()
		must(err)
		config, err := partial.ConfigLayer(made)
		must(err)
		for _, blob := range append(layers, config) {
			must(remote.WriteLayer(at("").Context(), blob, login...))
		}
		raw, err := made.RawManifest()
		must(err)
		bearer, _ := i.bearer(Service, user, password, "repository:"+path+"/app:pull,push")
		status, _, answer := i.call(http.MethodPut, i.hosted, "/v2/"+path+"/app/manifests/"+digestOf(made), bearer,
			map[string]string{"Content-Type": string(types.OCIManifestSchema1)}, raw)
		if status != http.StatusCreated {
			t.Fatalf("push a referrer: HTTP %d %s", status, answer)
		}
		return made
	}
	ofIndex, ofShared := referrer(multi), referrer(shared)
	// The store gives whole seconds: this one is the newest.
	time.Sleep(1100 * time.Millisecond)
	must(remote.Write(at(":v9"), newest, login...))

	key := ktypes.NamespacedName{Namespace: "hooli", Name: "images"}
	change := func(edit func(*registryv1.Registry)) {
		t.Helper()
		var live registryv1.Registry
		must(i.cluster.Get(t.Context(), key, &live))
		edit(&live)
		must(i.cluster.Update(t.Context(), &live))
	}
	reconcile := func() registryv1.RegistryStatus {
		t.Helper()
		_, err := i.controller.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
		must(err)
		var live registryv1.Registry
		must(i.cluster.Get(t.Context(), key, &live))
		return live.Status
	}
	i.controller.Gate = "http://" + i.hosted
	// Everything was pushed more than a day ago.
	i.controller.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	keep := int32(1)
	change(func(r *registryv1.Registry) {
		r.Spec.Retention = &registryv1.RegistryRetention{KeepLastN: &keep, TagPattern: "v*", Schedule: "off"}
	})
	planned := reconcile().NextRetention
	listTag := "sha256-" + describe(listed).Digest.Hex
	list, err := remote.Head(at(":"+listTag), login...)
	must(err)
	gone := []string{"app:v1", "app:v2", "app:v3", "app:v4", "app:" + signatureTag, "app:" + listTag,
		"app@" + digestOf(multi), "app@" + digestOf(children[0]), "app@" + digestOf(children[1]), "app@" + digestOf(ofIndex),
		"app@" + digestOf(signed), "app@" + digestOf(signature), "app@" + digestOf(listed), "app@" + digestOf(attached), "app@" + list.Digest.String()}
	slices.Sort(gone)
	sorted := func(names []string) []string {
		names = slices.Clone(names)
		slices.Sort(names)
		return names
	}
	if planned == nil || !slices.Equal(sorted(planned.Remove), gone) {
		t.Fatalf("plan %+v, want %q", planned, gone)
	}
	change(func(r *registryv1.Registry) {
		r.Annotations = map[string]string{AnnotationRetention: "1"}
		r.Spec.Webhook = &registryv1.RegistryWebhook{URL: i.hook.server.URL}
	})
	status := reconcile()
	if status.LastRetention == nil || !slices.Equal(sorted(status.LastRetention.Removed), gone) || status.LastRetention.Incomplete {
		t.Fatalf("status %+v, conditions %+v", status.LastRetention, status.Conditions)
	}
	// What the rules remove is a deletion like any other.
	events, _ := arrived(t, i.hook, len(gone))
	var told []string
	for _, event := range events {
		if event.Action != actionDelete || event.Host != i.hosted {
			t.Fatalf("event %+v", event)
		}
		told = append(told, strings.TrimPrefix(event.image(), path+"/"))
	}
	if !slices.Equal(sorted(told), gone) {
		t.Fatalf("told of %q, want %q", told, gone)
	}

	for _, tag := range []string{":v1", ":v2", ":v3", ":v4", ":" + signatureTag, ":" + listTag} {
		if _, err := remote.Head(at(tag), login...); err == nil {
			t.Fatalf("the tag %s is left", tag)
		}
	}
	for _, removed := range []partial.Describable{multi, children[0], children[1], ofIndex, signed, signature, listed, attached} {
		if _, err := remote.Head(at("@"+digestOf(removed)), login...); err == nil {
			t.Fatalf("the manifest %s is left", digestOf(removed))
		}
	}
	readWhole := func(reference string, want v1.Image) {
		t.Helper()
		pulled, err := remote.Image(at(reference), login...)
		must(err)
		layers, err := pulled.Layers()
		must(err)
		for _, layer := range layers {
			content, err := layer.Compressed()
			must(err)
			_, err = io.Copy(io.Discard, content)
			must(err)
			content.Close()
		}
		if digest, err := pulled.Digest(); err != nil || digest.String() != digestOf(want) {
			t.Fatalf("%s is %s: %v", reference, digest, err)
		}
	}
	readWhole(":stable", shared)
	readWhole(":v9", newest)
	readWhole(":"+sharedSignatureTag, sharedSignature)
	readWhole("@"+digestOf(ofShared), ofShared)

	// What this registry does with a deletion by digest is why pushes wait.
	for _, tag := range []string{":one", ":two"} {
		must(remote.Write(at(tag), children[0], login...))
	}
	manage, _ := i.bearer(Service, user, password, "repository:"+path+"/app:delete")
	if code, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/"+path+"/app/manifests/"+digestOf(children[0]), manage, nil, nil); code != http.StatusAccepted {
		t.Fatalf("delete: HTTP %d", code)
	}
	for _, tag := range []string{":one", ":two"} {
		if _, err := remote.Head(at(tag), login...); err == nil {
			t.Fatalf("the tag %s is left after the deletion of its manifest", tag)
		}
	}
}

func (i *integration) sendsWebhooks(t *testing.T) {
	const path = "hooli/images"
	user, password := RobotUsername("hooli", "owner"), i.password("hooli", "owner")
	login := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(&authn.Basic{Username: user, Password: password})}
	var live registryv1.Registry
	if err := i.cluster.Get(t.Context(), ktypes.NamespacedName{Namespace: "hooli", Name: "images"}, &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Retention = nil
	live.Spec.Webhook = &registryv1.RegistryWebhook{URL: i.hook.server.URL + "/held"}
	if err := i.cluster.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	before, _ := i.hook.events()
	image, err := random.Image(4<<10, 2)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := image.Digest()
	if err != nil {
		t.Fatal(err)
	}
	tagged, err := name.ParseReference(i.hosted+"/"+path+"/hooked:v1", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	answer := func() { once.Do(func() { close(i.answer) }) }
	t.Cleanup(answer)
	// The receiver answers no call until both writes are done.
	if err := remote.Write(tagged, image, login...); err != nil {
		t.Fatal(err)
	}
	if err := remote.Delete(tagged.Context().Digest(digest.String()), login...); err != nil {
		t.Fatal(err)
	}
	arrived(t, i.hook, len(before)+1)
	answer()
	events, _ := arrived(t, i.hook, len(before)+2)
	var told []string
	for _, event := range events[len(before):] {
		told = append(told, strings.Join([]string{event.Action, event.Repository, event.Tag, event.Digest}, " "))
	}
	want := []string{"push " + path + "/hooked v1 " + digest.String(), "delete " + path + "/hooked  " + digest.String()}
	if !slices.Equal(told, want) {
		t.Fatalf("told %q, want %q", told, want)
	}
}

// A seeded image has no tag, so a collection must not remove any manifest.
func (i *integration) collectsGarbage(t *testing.T) {
	user, password := RobotUsername("initech", "owner"), i.password("initech", "owner")
	login := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(&authn.Basic{Username: user, Password: password})}
	repository := i.hosted + "/initech/images/gc"
	reference := func(at string) name.Reference {
		t.Helper()
		parsed, err := name.ParseReference(repository+at, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	layer := func() v1.Layer {
		t.Helper()
		made, err := random.Layer(64<<10, types.OCILayer)
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	image := func(layers ...v1.Layer) v1.Image {
		t.Helper()
		made, err := mutate.AppendLayers(mutate.MediaType(empty.Image, types.OCIManifestSchema1), layers...)
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	digestOf := func(object interface{ Digest() (v1.Hash, error) }) v1.Hash {
		t.Helper()
		digest, err := object.Digest()
		if err != nil {
			t.Fatal(err)
		}
		return digest
	}
	shared, alone := layer(), layer()
	kept, dropped := image(shared), image(shared, alone)
	for tag, pushed := range map[string]v1.Image{":kept": kept, ":dropped": dropped} {
		if err := remote.Write(reference(tag), pushed, login...); err != nil {
			t.Fatal(err)
		}
	}
	manage, _ := i.bearer(Service, user, password, "repository:initech/images/gc:delete")
	if status, _, _ := i.call(http.MethodDelete, i.hosted, "/v2/initech/images/gc/manifests/"+digestOf(dropped).String(), manage, nil, nil); status != http.StatusAccepted {
		t.Fatalf("delete: HTTP %d", status)
	}
	if keys := i.store(repositoriesPrefix + SeedNamespace + "/"); slices.ContainsFunc(keys, func(key string) bool { return strings.Contains(key, "/_manifests/tags/") }) {
		t.Fatalf("the seeded image has a tag: %v", keys)
	}
	blobKey := func(digest v1.Hash) string {
		return inventory.Root + "blobs/sha256/" + digest.Hex[:2] + "/" + digest.Hex + "/data"
	}
	unreferenced := func() int {
		t.Helper()
		count, _, err := (&inventory.Scanner{}).Unreferenced(t.Context(), i.bucket)
		if err != nil {
			t.Fatal(err)
		}
		return count
	}
	// The layer, the config and the manifest of the dropped image, at least.
	if count := unreferenced(); count < 3 || len(i.store(blobKey(digestOf(alone)))) != 1 {
		t.Fatalf("%d blobs without a manifest", count)
	}

	// docker reads the registry image from its own store and pushes it here.
	configDir := t.TempDir()
	writeFileIn(t, configDir, "config.json", fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, i.hosted, base64.StdEncoding.EncodeToString([]byte(user+":"+password))))
	containers, _, _ := unstructured.NestedSlice(named(t, rendered(t, builtAddon(t), map[string]string{hostSetting: integrationHost}), "Deployment", "registry").Object, "spec", "template", "spec", "containers")
	dockerTag := repository + "-docker:v1"
	i.docker.run("tag", containers[0].(map[string]any)["image"].(string), dockerTag)
	t.Cleanup(func() { _, _ = i.docker.try("rmi", dockerTag) })

	block := func(value any) {
		t.Helper()
		if err := mergeState(t.Context(), i.cluster, map[string]any{writesKey: value}); err != nil {
			t.Fatal(err)
		}
	}
	block(writesBlocked)
	if err := remote.Write(reference(":late"), image(layer()), login...); err == nil || !strings.Contains(err.Error(), writesBlockedMessage) {
		t.Fatalf("a push during the collection: %v", err)
	}
	out, err := i.docker.try("--config", configDir, "push", dockerTag)
	if err == nil || !strings.Contains(out, writesBlockedMessage) {
		t.Fatalf("docker push during the collection: %v\n%s", err, out)
	}
	t.Logf("docker push during the collection:\n%s", out)
	// The client checks the digest of everything that it reads to the end.
	readWhole := func(image v1.Image) {
		t.Helper()
		if _, err := image.RawConfigFile(); err != nil {
			t.Fatal(err)
		}
		layers, err := image.Layers()
		if err != nil {
			t.Fatal(err)
		}
		for _, held := range layers {
			content, err := held.Compressed()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, content); err != nil {
				t.Fatal(err)
			}
			content.Close()
		}
	}
	pulls := func() {
		t.Helper()
		seeded, err := remote.Index(reference("").Context().Registry.Repo(SeedNamespace, "library", "app").Digest(i.index.String()), login...)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := seeded.IndexManifest()
		if err != nil || len(listed.Manifests) != 2 {
			t.Fatalf("the untagged seeded image: %v", err)
		}
		for _, descriptor := range listed.Manifests {
			child, err := seeded.Image(descriptor.Digest)
			if err != nil {
				t.Fatalf("the untagged seeded image: %v", err)
			}
			readWhole(child)
		}
		pulled, err := remote.Image(reference(":kept"), login...)
		if err != nil {
			t.Fatal(err)
		}
		readWhole(pulled)
	}
	pulls()

	direct := i.readOnly()
	push, _ := i.bearer(Service, user, password, "repository:initech/images/gc:pull,push")
	if status, _, _ := i.call(http.MethodPost, direct, "/v2/initech/images/gc/blobs/uploads/", push, nil, nil); status != http.StatusMethodNotAllowed {
		t.Fatalf("an upload to the read-only registry: HTTP %d", status)
	}
	collect := func() {
		t.Helper()
		if out, err := i.collect(); err != nil {
			t.Fatalf("garbage-collect: %v\n%s", err, out)
		}
	}
	collect()
	if count := unreferenced(); count != 0 {
		t.Fatalf("%d blobs without a manifest are left", count)
	}
	for _, gone := range []v1.Hash{digestOf(alone), digestOf(dropped)} {
		if keys := i.store(blobKey(gone)); len(keys) != 0 {
			t.Fatalf("left %v", keys)
		}
	}
	pulls()

	block(nil)
	if err := remote.Write(reference(":again"), dropped, login...); err != nil {
		t.Fatalf("a push after the collection: %v", err)
	}
	again, err := remote.Image(reference(":again"), login...)
	if err != nil {
		t.Fatal(err)
	}
	readWhole(again)
	if out, err := i.docker.try("--config", configDir, "push", dockerTag); err != nil {
		t.Fatalf("docker push after the collection: %v\n%s", err, out)
	}

	// Deleted registries leave blobs and no repository at all, and a registry
	// that never got a push has neither.
	i.purge(repositoriesPrefix)
	collect()
	if left := i.store(inventory.Root + "blobs/"); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	i.purge(inventory.Root)
	collect()
}

// The limit of a project stands for both limits: the Registry has its own in
// GiB, which no test pushes.
func (i *integration) holdsTheStorageLimit(t *testing.T) {
	const repository = "umbrella-web/images/app"
	user, password := RobotUsername("umbrella-web", "owner"), i.password("umbrella-web", "owner")
	login := []remote.Option{remote.WithContext(t.Context()), remote.WithAuth(&authn.Basic{Username: user, Password: password})}
	limit := func(size string) {
		t.Helper()
		var live iamv1.Project
		if err := i.cluster.Get(t.Context(), client.ObjectKey{Name: "web"}, &live); err != nil {
			t.Fatal(err)
		}
		live.Spec.Quota.RegistryStorage = project("umbrella", "web", size).Spec.Quota.RegistryStorage
		if err := i.cluster.Update(t.Context(), &live); err != nil {
			t.Fatal(err)
		}
	}
	// read is what the operator does after the marks of the gate.
	read := func() registryv1.RegistryStatus {
		t.Helper()
		i.claim("umbrella-web", "images")
		var live registryv1.Registry
		if err := i.cluster.Get(t.Context(), client.ObjectKey{Namespace: "umbrella-web", Name: "images"}, &live); err != nil {
			t.Fatal(err)
		}
		return live.Status
	}
	reference := func(at string) name.Reference {
		t.Helper()
		parsed, err := name.ParseReference(i.hosted+"/"+repository+at, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	image := func(layers int, size int64) v1.Image {
		t.Helper()
		made, err := random.Image(size, int64(layers))
		if err != nil {
			t.Fatal(err)
		}
		return made
	}
	refused := func(err error, message string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "DENIED") || !strings.Contains(err.Error(), message) {
			t.Fatalf("want %q, got %v", message, err)
		}
		t.Logf("go-containerregistry, the library of crane: %v", err)
	}
	noTag := func(tag string) {
		t.Helper()
		if _, err := remote.Head(reference(tag), login...); err == nil {
			t.Fatalf("the tag %s appeared", tag)
		}
	}
	bearer, _ := i.bearer(Service, user, password, "repository:"+repository+":pull,push,delete")
	collect := func() {
		t.Helper()
		// The store gives whole seconds. The addon blocks pushes for longer than
		// that before and after a collection.
		nextSecond := func() { time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(time.Second))) }
		nextSecond()
		started := time.Now().Truncate(time.Second)
		if out, err := i.collect(); err != nil {
			t.Fatalf("garbage-collect: %v\n%s", err, out)
		}
		nextSecond()
		// What the operator writes when the Job has succeeded.
		ended, err := json.Marshal(struct {
			Collected time.Time `json:"collected"`
		}{started})
		if err != nil {
			t.Fatal(err)
		}
		if err := mergeState(t.Context(), i.cluster, map[string]any{collectionKey: string(ended)}); err != nil {
			t.Fatal(err)
		}
	}

	limit("1Mi")
	// One layer that is larger than what is left.
	refused(remote.Write(reference(":big"), image(1, 2<<20), login...), "the upload does not fit the storage limit of the project (registryStorage)")
	noTag(":big")

	// Chunks of one upload add up: the offset is in the state that
	// Distribution signs.
	status, header, _ := i.call(http.MethodPost, i.hosted, "/v2/"+repository+"/blobs/uploads/", bearer, nil, nil)
	if status != http.StatusAccepted {
		t.Fatalf("start: HTTP %d", status)
	}
	chunk := bytes.Repeat([]byte("c"), 600<<10)
	octets := map[string]string{"Content-Type": "application/octet-stream"}
	status, header, _ = i.call(http.MethodPatch, i.hosted, header.Get("Location"), bearer, octets, chunk)
	if status != http.StatusAccepted {
		t.Fatalf("first chunk: HTTP %d", status)
	}
	status, _, raw := i.call(http.MethodPatch, i.hosted, header.Get("Location"), bearer, octets, chunk)
	if status != http.StatusForbidden || !strings.Contains(string(raw), "the upload does not fit") {
		t.Fatalf("second chunk: HTTP %d %s", status, raw)
	}

	// Layers that each fit and do not fit together: the status is behind, so
	// the gate counts again when an upload ends. One after the other, two of
	// them stay; at once, how many stay depends on which ends first.
	refused(remote.Write(reference(":many"), image(3, 400<<10), append(slices.Clone(login), remote.WithJobs(1))...), "the upload does not fit the storage limit of the project (registryStorage)")
	noTag(":many")
	collect()
	if used := value(read().UsedBytes); used != 0 {
		t.Fatalf("the refused push left %d after a collection", used)
	}

	// A layer that no manifest names counts all the same.
	loose, err := random.Layer(800<<10, types.OCILayer)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteLayer(reference(":many").Context(), loose, login...); err != nil {
		t.Fatalf("a layer under the limit: %v", err)
	}
	if used := value(read().UsedBytes); used < 800<<10 {
		t.Fatalf("used %d", used)
	}
	limit("700Ki")
	refused(remote.Write(reference(":small"), image(1, 1024), login...), "the storage limit of the project (registryStorage) is reached")
	configDir := t.TempDir()
	writeFileIn(t, configDir, "config.json", fmt.Sprintf(`{"auths":{%q:{"auth":%q}}}`, i.hosted, base64.StdEncoding.EncodeToString([]byte(user+":"+password))))
	containers, _, _ := unstructured.NestedSlice(named(t, rendered(t, builtAddon(t), map[string]string{hostSetting: integrationHost}), "Deployment", "registry").Object, "spec", "template", "spec", "containers")
	dockerTag := i.hosted + "/umbrella-web/images/docker:v1"
	i.docker.run("tag", containers[0].(map[string]any)["image"].(string), dockerTag)
	t.Cleanup(func() { _, _ = i.docker.try("rmi", dockerTag) })
	dockerRefused := func(message string) {
		t.Helper()
		out, err := i.docker.try("--config", configDir, "push", dockerTag)
		if err == nil || !strings.Contains(out, message) {
			t.Fatalf("docker push, want %q: %v\n%s", message, err, out)
		}
		t.Logf("docker push:\n%s", out)
	}
	dockerRefused("the storage limit of the project (registryStorage) is reached")

	// Garbage collection frees what the refused pushes left, although their
	// links stay.
	collect()
	if used := value(read().UsedBytes); used != 0 {
		t.Fatalf("used after the collection %d", used)
	}
	// The registry image does not fit 1 MiB: docker meets the limit while it
	// uploads.
	limit("1Mi")
	dockerRefused("the upload does not fit the storage limit of the project (registryStorage)")
	collect()
	read()
	kept := image(1, 100<<10)
	if err := remote.Write(reference(":kept"), kept, login...); err != nil {
		t.Fatalf("a push under the limit: %v", err)
	}
	read()

	// A project over a lowered limit keeps its images, pulls and deletes.
	limit("1Ki")
	pulled, err := remote.Image(reference(":kept"), login...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pulled.RawConfigFile(); err != nil {
		t.Fatal(err)
	}
	refused(remote.Write(reference(":again"), kept, login...), "of 1.0 KiB would be used")
	noTag(":again")
	digest, err := kept.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if status, _, raw := i.call(http.MethodDelete, i.hosted, "/v2/"+repository+"/manifests/"+digest.String(), bearer, nil, nil); status != http.StatusAccepted {
		t.Fatalf("delete over the limit: HTTP %d %s", status, raw)
	}
	limit("")
	read()
	if err := remote.Write(reference(":free"), image(1, 2<<20), login...); err != nil {
		t.Fatalf("a push without a limit: %v", err)
	}

	// A layer that was older than a collection, which no manifest names, counts
	// again when a manifest names it again.
	remove := func(made v1.Image) {
		t.Helper()
		digest, err := made.Digest()
		if err != nil {
			t.Fatal(err)
		}
		if status, _, raw := i.call(http.MethodDelete, i.hosted, "/v2/"+repository+"/manifests/"+digest.String(), bearer, nil, nil); status != http.StatusAccepted {
			t.Fatalf("delete: HTTP %d %s", status, raw)
		}
	}
	push := func(tag string, made v1.Image) {
		t.Helper()
		if err := remote.Write(reference(tag), made, login...); err != nil {
			t.Fatalf("push %s: %v", tag, err)
		}
	}
	// empty leaves nothing that counts.
	empty := func() {
		t.Helper()
		for _, object := range i.store(repositoriesPrefix + "umbrella-web/images/") {
			if at := strings.Index(object, "/_manifests/revisions/sha256/"); at >= 0 {
				digest := "sha256:" + strings.Split(object[at+len("/_manifests/revisions/sha256/"):], "/")[0]
				i.call(http.MethodDelete, i.hosted, "/v2/"+repository+"/manifests/"+digest, bearer, nil, nil)
			}
		}
		collect()
		if used := value(read().UsedBytes); used != 0 {
			t.Fatalf("used %d", used)
		}
	}
	empty()
	limit("3Mi")
	old := image(1, 2<<20)
	push(":old", old)
	collect()
	remove(old)
	if used := value(read().UsedBytes); used != 0 {
		t.Fatalf("used after the delete %d", used)
	}
	push(":new", image(1, 2<<20))
	refused(remote.Write(reference(":old"), old, login...), "the image does not fit the storage limit of the project (registryStorage)")
	noTag(":old")

	// Uploads that were each filled while there was room do not all end.
	empty()
	limit("1Mi")
	type session struct{ location, digest string }
	var sessions []session
	for index := range 6 {
		status, header, _ := i.call(http.MethodPost, i.hosted, "/v2/"+repository+"/blobs/uploads/", bearer, nil, nil)
		if status != http.StatusAccepted {
			t.Fatalf("start: HTTP %d", status)
		}
		content := bytes.Repeat([]byte{byte('a' + index)}, 1000<<10)
		status, header, _ = i.call(http.MethodPatch, i.hosted, header.Get("Location"), bearer, octets, content)
		if status != http.StatusAccepted {
			t.Fatalf("fill: HTTP %d", status)
		}
		sessions = append(sessions, session{header.Get("Location"), fmt.Sprintf("sha256:%x", sha256.Sum256(content))})
	}
	uploads := func() int {
		t.Helper()
		found, err := i.bucket.S3.ListUploads(t.Context(), i.bucket.Endpoint, i.bucket.Region, i.bucket.Credentials, i.bucket.Name, inventory.Root)
		if err != nil {
			t.Fatal(err)
		}
		for _, upload := range found {
			if upload.Initiated.IsZero() {
				t.Fatalf("an upload without its time: %+v", upload)
			}
		}
		return len(found)
	}
	filled := uploads()
	if filled < len(sessions) {
		t.Fatalf("%d unfinished uploads in the store", filled)
	}
	finalize := func(one session) int {
		status, _, _ := i.call(http.MethodPut, i.hosted, one.location+"&digest="+one.digest, bearer, nil, nil)
		return status
	}
	var done atomic.Int64
	var all sync.WaitGroup
	for _, one := range sessions[:4] {
		all.Go(func() {
			if finalize(one) == http.StatusCreated {
				done.Add(1)
			}
		})
	}
	all.Wait()
	for _, one := range sessions[4:] {
		if finalize(one) == http.StatusCreated {
			done.Add(1)
		}
	}
	if used := value(read().UsedBytes); done.Load() != 1 || used != 1000<<10 {
		t.Fatalf("%d uploads ended, used %d", done.Load(), used)
	}

	// The data of the others stays in the store until the operator aborts it.
	reconciler := &PlatformReconciler{Client: i.cluster, S3: i.bucket.S3, Endpoint: i.bucket.Endpoint}
	if err := reconciler.abortUploads(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := uploads(); left < len(sessions)-1 {
		t.Fatalf("young uploads were aborted: %d left", left)
	}
	reconciler.Now = func() time.Time { return time.Now().Add(uploadLifetime + time.Hour) }
	if err := reconciler.abortUploads(t.Context()); err != nil {
		t.Fatal(err)
	}
	if left := uploads(); left != 0 {
		t.Fatalf("%d unfinished uploads are left", left)
	}
	// The gate removes a reservation after the client has its answer.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		reservations := i.store("bedrock/reservations/")
		if len(reservations) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reservations %q", reservations)
		}
	}
	limit("")
}

// signedFor is a push token of acme/images/app, signed at a time of the test's
// choice.
func signedFor(t *testing.T, key ed25519.PrivateKey, issued time.Time) string {
	t.Helper()
	id, err := (&jose.JSONWebKey{Key: key.Public()}).Thumbprint(crypto.SHA256)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", base64.RawURLEncoding.EncodeToString(id)))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jwt.Signed(signer).Claims(jwt.Claims{
		Issuer: TokenIssuer, Subject: "test", Audience: jwt.Audience{Service},
		IssuedAt: jwt.NewNumericDate(issued), NotBefore: jwt.NewNumericDate(issued), Expiry: jwt.NewNumericDate(issued.Add(time.Minute)),
	}).Claims(map[string]any{"access": []map[string]any{{"type": "repository", "name": "acme/images/app", "actions": []string{"pull", "push"}}}}).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func mustDigest(t *testing.T, reference string) name.Digest {
	t.Helper()
	digest, err := name.NewDigest(reference, name.StrictValidation, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}
