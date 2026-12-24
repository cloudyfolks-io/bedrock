package registry

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/registry/token"
	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func webhookPlatform() []client.Object {
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{
		API: platformv1.APISpec{VIP: "1.2.3.4"}, PodCIDR: "11.0.0.0/16", ServiceCIDR: "12.0.0.0/16", JoinCIDR: "13.0.0.0/16", ManagementCIDR: "14.0.0.0/24",
	}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "15.0.0.1"}, {Type: corev1.NodeExternalIP, Address: "15.0.0.2"}, {Type: corev1.NodeHostName, Address: "a"},
	}}}
	networks := `[{"name":"public","interface":"eth1","cidr":"192.168.10.0/24","gateway":"192.168.10.1","excludeIPs":["192.168.10.2..192.168.10.9"]},
		{"name":"office","interface":"eth2","cidr":"16.0.0.0/24","gateway":"16.0.0.1","role":"platform"},
		{"name":"services","interface":"eth3","cidr":"17.0.0.0/24","gateway":"17.0.0.1","role":"services"},
		{"name":"transit","interface":"eth4","cidr":"18.0.0.0/24","gateway":"18.0.0.1","role":"transit"}]`
	return []client.Object{cluster, node, setting("network.provider-networks", networks),
		setting("network.reserved-cidrs", "19.0.0.0/24"), setting("registry.webhook-blocked-cidrs", "20.0.0.0/24,192.168.10.200/32")}
}

func TestWebhooksReachOnlyPublicAndTenantAddresses(t *testing.T) {
	reach, err := webhookReach(t.Context(), fakeCluster(t, nil, webhookPlatform()...))
	if err != nil {
		t.Fatal(err)
	}
	for _, address := range []string{"93.184.216.34", "1.1.1.1", "15.0.0.3", "192.168.10.10", "192.168.10.201"} {
		if !reach(netip.MustParseAddr(address)) {
			t.Errorf("%s is refused", address)
		}
	}
	for name, address := range map[string]string{
		"loopback": "127.0.0.1", "another loopback": "127.1.2.3", "this host": "0.0.0.0", "link-local": "169.254.169.254",
		"multicast": "224.0.0.1", "broadcast": "255.255.255.255", "reserved": "240.0.0.1", "private 10": "10.96.0.1",
		"private 172": "172.20.0.1", "private 192": "192.168.11.1", "carrier": "100.64.0.1", "benchmark": "198.18.0.1",
		"documentation": "203.0.113.5", "ietf": "192.0.0.8",
		"the API": "1.2.3.4", "a pod": "11.0.5.5", "a service": "12.0.0.1", "the join network": "13.0.0.9", "management": "14.0.0.7",
		"a node": "15.0.0.1", "the outside of a node": "15.0.0.2", "a platform network": "16.0.0.5", "a services network": "17.0.0.5",
		"a transit network": "18.0.0.5", "a reserved range": "19.0.0.5", "a blocked range": "20.0.0.5",
		"the tenant gateway": "192.168.10.1", "an excluded tenant address": "192.168.10.5", "a blocked tenant address": "192.168.10.200",
		"mapped": "::ffff:93.184.216.34", "mapped loopback": "::ffff:127.0.0.1", "NAT64": "64:ff9b::a00:1", "6to4": "2002:a00:1::1",
		"IPv6 loopback": "::1", "global IPv6": "2606:4700:4700::1111",
	} {
		if reach(netip.MustParseAddr(address)) {
			t.Errorf("%s: %s is reached", name, address)
		}
	}
	// Without the Cluster the platform is unknown, so nothing is sent.
	if _, err := webhookReach(t.Context(), fakeCluster(t, nil)); err == nil {
		t.Error("the rule holds without a Cluster")
	}
}

type hook struct {
	mu       sync.Mutex
	received []Notification
	headers  []string
	calls    atomic.Int64
	server   *httptest.Server
}

func newHook(t *testing.T, answer func(call int64, w http.ResponseWriter, r *http.Request)) *hook {
	t.Helper()
	h := &hook{}
	h.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var event Notification
		if err := json.Unmarshal(body, &event); err == nil {
			h.mu.Lock()
			h.received = append(h.received, event)
			h.headers = append(h.headers, r.Method+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("Authorization"))
			h.mu.Unlock()
		}
		call := h.calls.Add(1)
		if answer != nil {
			answer(call, w, r)
		}
	}))
	t.Cleanup(h.server.Close)
	return h
}

func (h *hook) events() ([]Notification, []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.received), slices.Clone(h.headers)
}

func (h *hook) roots() *x509.CertPool {
	return h.server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
}

func hooked(address string, ref *registryv1.RegistrySecretKeyRef) *registryv1.Registry {
	made := registry("acme", "images", "reg-a")
	made.Spec.Webhook = &registryv1.RegistryWebhook{URL: address, AuthHeaderSecretRef: ref}
	return made
}

// sender reaches the loopback receiver of a test.
func sender(t *testing.T, h *hook, objects ...client.Object) (*Webhooks, *record.FakeRecorder) {
	t.Helper()
	recorder := record.NewFakeRecorder(100)
	return &Webhooks{
		Cluster: fakeCluster(t, nil, objects...), Events: recorder, Roots: h.roots(),
		Reach:  func(netip.Addr) bool { return true },
		Pauses: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond},
	}, recorder
}

func pushed(tag string) Notification {
	return Notification{ID: tag, Action: actionPush, Repository: "acme/images/app", Tag: tag}
}

func waited(t *testing.T, recorder *record.FakeRecorder) string {
	t.Helper()
	select {
	case event := <-recorder.Events:
		return event
	case <-time.After(10 * time.Second):
		t.Fatal("no Event")
		return ""
	}
}

func arrived(t *testing.T, h *hook, count int) ([]Notification, []string) {
	t.Helper()
	until(t, "the events", func() bool { events, _ := h.events(); return len(events) >= count })
	return h.events()
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no " + what)
		}
	}
}

func TestWebhookSendsTheEventWithItsHeader(t *testing.T) {
	h := newHook(t, nil)
	ref := &registryv1.RegistrySecretKeyRef{Name: "hook", Key: "header"}
	copied := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: webhookSecretName("reg-a"),
		Annotations: map[string]string{annotationHeaderSource: "hook/header"}}, Data: map[string][]byte{webhookHeaderKey: []byte("Bearer s3cret")}}
	webhooks, _ := sender(t, h, hooked(h.server.URL+"/events", ref), copied)
	webhooks.Notify("reg-a", pushed("v1"))
	events, headers := arrived(t, h, 1)
	if events[0] != pushed("v1") || headers[0] != "POST application/json Bearer s3cret" {
		t.Fatalf("received %+v with %q", events, headers)
	}
}

func TestWebhookNeverSendsWithoutTheHeaderThatItNeeds(t *testing.T) {
	h := newHook(t, nil)
	ref := &registryv1.RegistrySecretKeyRef{Name: "other", Key: "header"}
	stale := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: webhookSecretName("reg-a"),
		Annotations: map[string]string{annotationHeaderSource: "hook/header"}}, Data: map[string][]byte{webhookHeaderKey: []byte("Bearer s3cret")}}
	webhooks, recorder := sender(t, h, hooked(h.server.URL, ref), stale)
	webhooks.Notify("reg-a", pushed("v1"))
	if event := waited(t, recorder); !strings.Contains(event, "Authorization header") || h.calls.Load() != 0 {
		t.Fatalf("event %q after %d calls", event, h.calls.Load())
	}
}

func TestWebhookTriesAgainAndThenWarns(t *testing.T) {
	h := newHook(t, func(call int64, w http.ResponseWriter, _ *http.Request) {
		if call != 3 {
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	webhooks, recorder := sender(t, h, hooked(h.server.URL, nil))
	webhooks.Notify("reg-a", pushed("v1"))
	until(t, "the third try", func() bool { return h.calls.Load() == 3 })
	webhooks.Notify("reg-a", pushed("v2"))
	event := waited(t, recorder)
	if !strings.HasPrefix(event, "Warning WebhookFailed the push event of acme/images/app:v2 was not delivered") ||
		!strings.Contains(event, "500") || h.calls.Load() != 7 {
		t.Fatalf("event %q after %d calls", event, h.calls.Load())
	}
}

func TestWebhookFollowsNoRedirect(t *testing.T) {
	target := newHook(t, nil)
	h := newHook(t, func(_ int64, w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.server.URL, http.StatusTemporaryRedirect)
	})
	webhooks, recorder := sender(t, h, hooked(h.server.URL, nil))
	webhooks.Notify("reg-a", pushed("v1"))
	if event := waited(t, recorder); !strings.Contains(event, "307") || target.calls.Load() != 0 {
		t.Fatalf("event %q, %d calls of the target of the redirect", event, target.calls.Load())
	}
}

// The check runs on the address of the connection, so a name that resolves to
// a refused address, at once or after a change of the DNS, gets nothing.
func TestWebhookConnectsOnlyToAnAddressThatItMayReach(t *testing.T) {
	h := newHook(t, nil)
	address, err := url.Parse(h.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{h.server.URL, "https://localhost:" + address.Port(), "https://[::ffff:127.0.0.1]:" + address.Port()} {
		webhooks, recorder := sender(t, h, append(webhookPlatform(), hooked(target, nil))...)
		webhooks.Reach = nil
		webhooks.Notify("reg-a", pushed("v1"))
		if event := waited(t, recorder); !strings.Contains(event, "an address that a webhook may reach") || strings.Contains(event, "127.0.0.1") {
			t.Errorf("%s: event %q", target, event)
		}
	}
	if h.calls.Load() != 0 {
		t.Fatalf("%d calls", h.calls.Load())
	}
}

func TestWebhookUsesNoProxy(t *testing.T) {
	var proxied atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxied.Add(1) }))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	webhooks := &Webhooks{}
	transport := webhooks.transport(func(netip.Addr) bool { return true })
	if transport.Proxy != nil || !transport.DisableKeepAlives {
		t.Fatal("a proxy or a kept connection goes around the check of the address")
	}
}

func TestWebhookVerifiesTheCertificate(t *testing.T) {
	h := newHook(t, nil)
	webhooks, recorder := sender(t, h, hooked(h.server.URL, nil))
	webhooks.Roots = x509.NewCertPool()
	webhooks.Notify("reg-a", pushed("v1"))
	if event := waited(t, recorder); !strings.Contains(event, "certificate") || h.calls.Load() != 0 {
		t.Fatalf("event %q", event)
	}
	if config := webhooks.transport(nil).TLSClientConfig; config.MinVersion != tls.VersionTLS12 || config.InsecureSkipVerify {
		t.Fatalf("tls %+v", config)
	}
}

// A dial outlives the request that started it, so the handshake has its own
// limit.
func TestWebhookClosesAConnectionWhoseHandshakeNeverAnswers(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	closed := make(chan struct{})
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
		close(closed)
	}()
	webhooks := &Webhooks{Reach: func(netip.Addr) bool { return true }}
	limited, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := webhooks.post(limited, hooked("https://"+listener.Addr().String(), nil), pushed("v1")); err == nil {
		t.Fatal("the call succeeded")
	}
	select {
	case <-closed:
	case <-time.After(webhookTimeout + 5*time.Second):
		t.Fatal("the connection stays open")
	}
}

// The projects whose receivers hang do not take the events of the others.
func TestWebhookQueueKeepsRoomForAProjectWithoutBacklog(t *testing.T) {
	webhooks := &Webhooks{queues: map[types.UID][]Notification{}, pending: map[string]int{}}
	// With a sender on record none starts, so the events stay.
	notify := func(project string, count int) int {
		owner := types.UID(project)
		webhooks.queues[owner] = webhooks.queues[owner]
		for range count {
			webhooks.Notify(owner, Notification{Repository: project + "/images/app"})
		}
		return len(webhooks.queues[owner])
	}
	for i := range maxQueued / maxQueuedPerProject {
		notify(fmt.Sprintf("hung-%d", i), maxQueuedPerProject)
	}
	if webhooks.total != maxQueued {
		t.Fatalf("%d events are queued", webhooks.total)
	}
	if queued := notify("victim", maxQueuedPerProject); queued != reservedPerProject {
		t.Fatalf("%d events of the other project are queued", queued)
	}
}

// Nobody waits for a receiver, and what does not fit its queue is dropped.
func TestWebhookQueueIsBoundedAndNeverBlocks(t *testing.T) {
	held := make(chan struct{})
	h := newHook(t, func(int64, http.ResponseWriter, *http.Request) { <-held })
	webhooks, _ := sender(t, h, hooked(h.server.URL, nil))
	start := time.Now()
	for range maxQueuedPerProject + 50 {
		webhooks.Notify("reg-a", pushed("v1"))
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("queuing took %s", took)
	}
	webhooks.mu.Lock()
	total := webhooks.total
	webhooks.mu.Unlock()
	if total != maxQueuedPerProject {
		t.Fatalf("%d events are queued", total)
	}
	close(held)
	arrived(t, h, maxQueuedPerProject)
	until(t, "an empty queue", func() bool {
		webhooks.mu.Lock()
		defer webhooks.mu.Unlock()
		return webhooks.total == 0 && len(webhooks.queues) == 0 && len(webhooks.pending) == 0
	})
}

func TestWebhookSendsNothingForARegistryThatIsGoneOrHasNone(t *testing.T) {
	h := newHook(t, nil)
	plain := registry("acme", "plain", "reg-p")
	webhooks, _ := sender(t, h, hooked(h.server.URL, nil), plain)
	webhooks.Notify("reg-p", Notification{Repository: "acme/plain/app"})
	// A new Registry of the same name is another one.
	webhooks.Notify("reg-old", pushed("old"))
	webhooks.Notify("reg-a", pushed("v1"))
	events, _ := arrived(t, h, 1)
	until(t, "an empty queue", func() bool {
		webhooks.mu.Lock()
		defer webhooks.mu.Unlock()
		return webhooks.total == 0
	})
	if events, _ = h.events(); len(events) != 1 || events[0].Tag != "v1" {
		t.Fatalf("received %+v", events)
	}
}

func TestGateTellsOfStoredAndDeletedManifests(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks, err := token.JWKS(public)
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("a", 64)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/refused"):
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusCreated)
		}
	}))
	t.Cleanup(upstream.Close)
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var told []Notification
	server := httptest.NewServer(NewGate(GateConfig{
		Upstream: target, JWKSFile: writeFileIn(t, t.TempDir(), JWKSFile, string(jwks)), Realm: "https://registry.example.com/token",
		Tokens:  http.NotFoundHandler(),
		Owner:   func(context.Context, string) (types.UID, error) { return "reg-a", nil },
		Written: func(context.Context, types.UID) error { return nil },
		Notify: func(owner types.UID, event Notification) {
			mu.Lock()
			defer mu.Unlock()
			if owner != "reg-a" || event.ID == "" || time.Since(event.Time) > time.Minute {
				t.Errorf("owner %q, event %+v", owner, event)
			}
			told = append(told, event)
		},
	}))
	t.Cleanup(server.Close)
	bearer := "Bearer " + signedToken(t, private, "acme/images/team/app", "seed/app")
	for _, write := range [][2]string{
		{http.MethodPut, "/v2/acme/images/team/app/manifests/v1"},
		{http.MethodPut, "/v2/acme/images/team/app/manifests/" + digest},
		{http.MethodPut, "/v2/acme/images/team/app/manifests/refused"},
		{http.MethodPut, "/v2/acme/images/team/app/blobs/uploads/0b6c9d0e?digest=" + digest},
		{http.MethodDelete, "/v2/acme/images/team/app/blobs/uploads/0b6c9d0e"},
		{http.MethodPut, "/v2/seed/app/manifests/v1"},
		{http.MethodDelete, "/v2/acme/images/team/app/manifests/v1"},
		{http.MethodDelete, "/v2/acme/images/team/app/manifests/" + digest},
	} {
		req, err := http.NewRequestWithContext(t.Context(), write[0], server.URL+write[1], strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", bearer)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	var got []string
	for _, event := range told {
		got = append(got, strings.Join([]string{event.Action, event.Host, event.Repository, event.Tag, event.Digest}, " "))
	}
	app := "registry.example.com acme/images/team/app"
	want := []string{
		"push " + app + " v1 " + digest,
		"push " + app + "  " + digest,
		"delete " + app + " v1 ",
		"delete " + app + "  " + digest,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("told %q", got)
	}
}

func TestRegistryCopiesTheHeaderOfItsWebhook(t *testing.T) {
	object := &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "images", UID: "reg-a", Generation: 1},
		Spec: registryv1.RegistryProjectSpec{Webhook: &registryv1.RegistryWebhook{URL: "https://hooks.example.com/r",
			AuthHeaderSecretRef: &registryv1.RegistrySecretKeyRef{Name: "hook", Key: "header"}}}}
	cluster := fakeCluster(t, nil, namespace("acme", "ns-a"), object, storeSecret(), addon(true), setting(hostSetting, "registry.example.com"))
	check := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		live := reconcileRegistry(t, cluster, "acme", "images")
		condition := meta.FindStatusCondition(live.Status.Conditions, ConditionWebhookReady)
		if condition == nil || condition.Status != status || condition.Reason != reason {
			t.Fatalf("condition %+v", condition)
		}
	}
	copyKey := client.ObjectKey{Namespace: Namespace, Name: webhookSecretName("reg-a")}
	copied := func() (string, bool) {
		t.Helper()
		var secret corev1.Secret
		err := cluster.Get(t.Context(), copyKey, &secret)
		if apierrors.IsNotFound(err) {
			return "", false
		}
		if err != nil || secret.Annotations[annotationHeaderSource] != "hook/header" {
			t.Fatalf("copy %+v: %v", secret, err)
		}
		return string(secret.Data[webhookHeaderKey]), true
	}

	check(metav1.ConditionFalse, reasonSecretMissing)
	// A role with rights to Registries alone must not read the Secrets of the
	// project through a webhook, so only one that is made for it is sent.
	for _, other := range []corev1.SecretType{corev1.SecretTypeOpaque, corev1.SecretTypeBasicAuth} {
		password := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "hook"}, Type: other, Data: map[string][]byte{"header": []byte("database password")}}
		if err := cluster.Create(t.Context(), password); err != nil {
			t.Fatal(err)
		}
		check(metav1.ConditionFalse, reasonSecretMissing)
		if value, ok := copied(); ok {
			t.Fatalf("the Secret of type %s was copied: %q", other, value)
		}
		if err := cluster.Delete(t.Context(), password); err != nil {
			t.Fatal(err)
		}
	}
	own := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "hook"}, Type: "registry.cloudyfolks.io/webhook", Data: map[string][]byte{"header": []byte("Bearer one\n")}}
	if err := cluster.Create(t.Context(), own); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionTrue, reasonReady)
	if value, ok := copied(); !ok || value != "Bearer one" {
		t.Fatalf("copy %q", value)
	}
	own.Data["header"] = []byte("Bearer two\r\nX-Injected: 1")
	if err := cluster.Update(t.Context(), own); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionFalse, reasonSecretMissing)
	if _, ok := copied(); ok {
		t.Fatal("the copy of an earlier header stays")
	}

	own.Data["header"] = []byte("Bearer three")
	if err := cluster.Update(t.Context(), own); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionTrue, reasonReady)
	for _, address := range []string{"https://user:pass@hooks.example.com", "https://"} {
		var live registryv1.Registry
		if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(object), &live); err != nil {
			t.Fatal(err)
		}
		live.Spec.Webhook.URL = address
		if err := cluster.Update(t.Context(), &live); err != nil {
			t.Fatal(err)
		}
		check(metav1.ConditionFalse, reasonURLInvalid)
	}
	if _, ok := copied(); ok {
		t.Fatal("an invalid URL keeps the copy")
	}

	var live registryv1.Registry
	if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(object), &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Webhook.URL = "https://hooks.example.com/r"
	if err := cluster.Update(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionTrue, reasonReady)
	// What the tenant withdraws goes while the registry is not ready too.
	ready := addon(true)
	if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(ready), ready); err != nil {
		t.Fatal(err)
	}
	ready.Spec.Enabled = false
	if err := cluster.Update(t.Context(), ready); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionFalse, reasonNotAvailable)
	if _, ok := copied(); ok {
		t.Fatal("a registry that is not ready keeps the copy")
	}
	ready.Spec.Enabled = true
	if err := cluster.Update(t.Context(), ready); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionTrue, reasonReady)

	// The Registry goes: the copy goes with it.
	if err := cluster.Get(t.Context(), client.ObjectKeyFromObject(object), &live); err != nil {
		t.Fatal(err)
	}
	if err := cluster.Delete(t.Context(), &live); err != nil {
		t.Fatal(err)
	}
	reconciler := newRegistryReconciler(t, cluster)
	reconciler.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(object)}); err != nil {
		t.Fatal(err)
	}
	if _, ok := copied(); ok {
		t.Fatal("the copy stays without its Registry")
	}
}

// The sender reads through the cache of the gate, with the rights of its
// manifest.
func TestAPIServerLetsTheGateSendWebhooks(t *testing.T) {
	ctx := t.Context()
	config := testenv.Start(t, testenv.Options{CRDPaths: testenv.CRDPaths()})
	api, err := client.New(config, client.Options{Scheme: testScheme(t)})
	if err != nil {
		t.Fatal(err)
	}
	create(t, api, namespace(Namespace, ""), namespace("hooks-acme", ""))
	createGateRights(t, api, "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding")
	made := &registryv1.Registry{ObjectMeta: metav1.ObjectMeta{Namespace: "hooks-acme", Name: "images"}}
	create(t, api, made,
		&platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.10"}}})

	asGate := rest.CopyConfig(config)
	asGate.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + Namespace + ":registry-gate"}
	objects, err := cluster.New(asGate, func(options *cluster.Options) {
		options.Scheme = testScheme(t)
		options.Cache.ByObject = GateCache()
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = objects.Start(ctx) }()
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if !objects.GetCache().WaitForCacheSync(limited) {
		t.Fatal("the cache does not start")
	}
	reach, err := webhookReach(limited, objects.GetClient())
	if err != nil {
		t.Fatal(err)
	}
	if reach(netip.MustParseAddr("10.0.0.10")) || !reach(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("the rule of the cluster does not hold")
	}
	var live registryv1.Registry
	if err := objects.GetClient().Get(limited, client.ObjectKeyFromObject(made), &live); err != nil {
		t.Fatal(err)
	}
	objects.GetEventRecorderFor("bedrock-registry-gate").Event(&live, corev1.EventTypeWarning, reasonWebhookFailed, "not delivered")
	until(t, "Event", func() bool {
		var events corev1.EventList
		if err := api.List(ctx, &events, client.InNamespace("hooks-acme")); err != nil {
			t.Fatal(err)
		}
		return len(events.Items) == 1
	})
}
