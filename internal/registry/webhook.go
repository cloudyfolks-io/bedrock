package registry

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	ConditionWebhookReady = "WebhookReady"

	reasonURLInvalid    = "URLInvalid"
	reasonSecretMissing = "SecretMissing"
	reasonWebhookFailed = "WebhookFailed"

	actionPush   = "push"
	actionDelete = "delete"

	webhookBlockedSetting = "registry.webhook-blocked-cidrs"
	webhookHeaderKey      = "value"
	// The only Secrets that a webhook sends. The type of a Secret cannot change,
	// so who may write Registries but not read Secrets gets no other one.
	webhookSecretType corev1.SecretType = "registry.cloudyfolks.io/webhook"
	// Which key of which Secret of the project the copy holds.
	annotationHeaderSource = "registry.cloudyfolks.io/header-source"
	maxHeaderValue         = 4096

	// What one replica of the gate holds for receivers that do not answer.
	maxQueued           = 1000
	maxQueuedPerProject = 100
	// A project with fewer waiting is heard also when the others have filled
	// the queue.
	reservedPerProject = 5
	webhookTimeout     = 10 * time.Second
)

var webhookPauses = []time.Duration{time.Second, 5 * time.Second, 25 * time.Second}

// Notification is the body of a webhook call.
type Notification struct {
	ID     string    `json:"id"`
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	// Host and Repository name the image as a client does.
	Host       string `json:"host"`
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
	Digest     string `json:"digest,omitempty"`
}

func (n Notification) image() string {
	if n.Tag != "" {
		return n.Repository + ":" + n.Tag
	}
	return n.Repository + "@" + n.Digest
}

// notificationOf is what a write that the registry has answered tells: a stored
// manifest gives 201 and a deleted one 202.
func notificationOf(response *http.Response, host string) (Notification, bool) {
	method, path := response.Request.Method, response.Request.URL.Path
	action := ""
	switch {
	case method == http.MethodPut && response.StatusCode == http.StatusCreated:
		action = actionPush
	case method == http.MethodDelete && response.StatusCode == http.StatusAccepted:
		action = actionDelete
	}
	match := manifestPath.FindStringSubmatch(path)
	if action == "" || match == nil {
		return Notification{}, false
	}
	event := Notification{ID: string(uuid.NewUUID()), Time: time.Now().UTC().Truncate(time.Second), Action: action, Host: host, Repository: match[1]}
	// A tag holds no colon, a digest does.
	if reference := path[strings.LastIndexByte(path, '/')+1:]; strings.Contains(reference, ":") {
		event.Digest = reference
	} else {
		event.Tag = reference
	}
	if action == actionPush {
		event.Digest = response.Header.Get("Docker-Content-Digest")
	}
	return event, true
}

// The addresses that are not those of a host on the internet.
var notPublic = func() []netip.Prefix {
	var prefixes []netip.Prefix
	for _, cidr := range []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
		"224.0.0.0/4", "240.0.0.0/4"} {
		prefixes = append(prefixes, netip.MustParsePrefix(cidr))
	}
	return prefixes
}()

// webhookReach says which addresses a webhook may be sent to: public ones and
// those of the tenant provider networks, but never one of the platform. It
// takes IPv4 only, which is all that a pod has: a mapped or translated IPv6
// address is refused with the rest.
func webhookReach(ctx context.Context, c client.Reader) (func(netip.Addr) bool, error) {
	var cluster platformv1.Cluster
	if err := c.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		return nil, err
	}
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes); err != nil {
		return nil, err
	}
	values, err := settings.Effective(ctx, c)
	if err != nil {
		return nil, err
	}
	config, err := network.LoadConfig(ctx, c)
	if err != nil {
		return nil, err
	}
	ranges := network.ClusterRangesOf(cluster)
	// What tenants do not reach from their own pods, and the service network.
	closed := append(network.PlatformRanges(config, ranges), ranges.Service)
	closed = append(closed, config.ReservedCIDRs...)
	if blocked := values[webhookBlockedSetting]; blocked != "" {
		closed = append(closed, strings.Split(blocked, ",")...)
	}
	var refused, opened []netip.Prefix
	// The API address also serves the ingress of the platform.
	single := []string{cluster.Spec.API.VIP}
	for _, node := range nodes.Items {
		for _, address := range node.Status.Addresses {
			if address.Type == corev1.NodeInternalIP || address.Type == corev1.NodeExternalIP {
				single = append(single, address.Address)
			}
		}
	}
	var excluded [][2]netip.Addr
	for _, provider := range config.ProviderNetworks {
		switch provider.Role {
		case "", platformv1.ProviderRoleTenant:
			prefix, err := netip.ParsePrefix(provider.CIDR)
			if err != nil {
				return nil, fmt.Errorf("provider network %s: %w", provider.Name, err)
			}
			opened = append(opened, prefix)
		default:
			closed = append(closed, provider.CIDR)
		}
		// The router, and what is kept from tenants on the network.
		for _, entry := range append([]string{provider.Gateway}, provider.ExcludeIPs...) {
			first, last, err := settings.ParseAddressRange(entry)
			if err != nil {
				return nil, fmt.Errorf("provider network %s: %w", provider.Name, err)
			}
			excluded = append(excluded, [2]netip.Addr{first, last})
		}
	}
	for _, cidr := range closed {
		prefix, err := netip.ParsePrefix(cidr)
		if err != nil {
			return nil, fmt.Errorf("platform range %q: %w", cidr, err)
		}
		refused = append(refused, prefix)
	}
	for _, value := range single {
		addr, err := netip.ParseAddr(value)
		if err != nil {
			return nil, fmt.Errorf("platform address %q: %w", value, err)
		}
		excluded = append(excluded, [2]netip.Addr{addr.Unmap(), addr.Unmap()})
	}
	return func(addr netip.Addr) bool {
		holds := func(prefix netip.Prefix) bool { return prefix.Contains(addr) }
		if !addr.Is4() || slices.ContainsFunc(refused, holds) ||
			slices.ContainsFunc(excluded, func(r [2]netip.Addr) bool { return addr.Compare(r[0]) >= 0 && addr.Compare(r[1]) <= 0 }) {
			return false
		}
		return slices.ContainsFunc(opened, holds) || !slices.ContainsFunc(notPublic, holds)
	}, nil
}

// webhookURL is what a webhook may be sent to. A login belongs in the Secret,
// not in the URL, which everybody who reads the Registry sees.
func webhookURL(raw string) error {
	parsed, err := url.Parse(raw)
	switch {
	case err != nil || parsed.Scheme != "https" || parsed.Hostname() == "":
		return errors.New("the URL must be an https URL with a host")
	case parsed.User != nil:
		return errors.New("the URL must hold no user and no password; use authHeaderSecretRef")
	}
	return nil
}

func webhookSecretName(uid types.UID) string { return "webhook-" + string(uid) }

func headerSource(ref registryv1.RegistrySecretKeyRef) string { return ref.Name + "/" + ref.Key }

// webhook checks the webhook of a Registry and copies its Authorization header
// into the registry namespace, the only one in which the gate reads Secrets.
func (r *RegistryReconciler) webhook(ctx context.Context, registry *registryv1.Registry) (*metav1.Condition, error) {
	spec := registry.Spec.Webhook
	if spec == nil {
		return nil, r.dropWebhookSecret(ctx, registry.UID)
	}
	condition := &metav1.Condition{Type: ConditionWebhookReady, Status: metav1.ConditionTrue, Reason: reasonReady,
		Message: "events are sent to the URL; a delivery that fails is a Warning Event of the Registry", ObservedGeneration: registry.Generation}
	refused := func(reason, message string) (*metav1.Condition, error) {
		condition.Status, condition.Reason, condition.Message = metav1.ConditionFalse, reason, message
		return condition, r.dropWebhookSecret(ctx, registry.UID)
	}
	if err := webhookURL(spec.URL); err != nil {
		return refused(reasonURLInvalid, err.Error())
	}
	ref := spec.AuthHeaderSecretRef
	if ref == nil {
		return condition, r.dropWebhookSecret(ctx, registry.UID)
	}
	var own corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: registry.Namespace, Name: ref.Name}, &own); err != nil {
		if apierrors.IsNotFound(err) {
			return refused(reasonSecretMissing, "the Secret "+ref.Name+" does not exist")
		}
		return nil, err
	}
	if own.Type != webhookSecretType {
		return refused(reasonSecretMissing, fmt.Sprintf("the Secret %s must have the type %s", ref.Name, webhookSecretType))
	}
	value := strings.TrimSpace(string(own.Data[ref.Key]))
	if value == "" || len(value) > maxHeaderValue || strings.ContainsFunc(value, unicode.IsControl) {
		return refused(reasonSecretMissing, fmt.Sprintf("the key %s of the Secret %s holds no header value of one line with at most %d characters", ref.Key, ref.Name, maxHeaderValue))
	}
	copied := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		ObjectMeta: metav1.ObjectMeta{Namespace: Namespace, Name: webhookSecretName(registry.UID),
			Annotations: map[string]string{annotationHeaderSource: headerSource(*ref)}},
		Data: map[string][]byte{webhookHeaderKey: []byte(value)},
	}
	return condition, ssa.Apply(ctx, r.Client, copied, fieldManager)
}

func (r *RegistryReconciler) dropWebhookSecret(ctx context.Context, uid types.UID) error {
	var copied corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: webhookSecretName(uid)}, &copied); err != nil {
		return client.IgnoreNotFound(err)
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, &copied))
}

// Webhooks sends the events of a gate. It is best effort: what waits is lost
// with the process. Each Registry has a sender of its own, so a receiver that
// is slow holds up only its own events.
type Webhooks struct {
	Cluster client.Reader
	Events  record.EventRecorder
	// Reach replaces the rule of webhookReach, and Roots the system roots; nil
	// outside of tests.
	Reach func(netip.Addr) bool
	Roots *x509.CertPool
	// Pauses are the waits before the next tries; nil means three of them.
	Pauses []time.Duration

	mu sync.Mutex
	// queues holds the events of each Registry that has a sender.
	queues  map[types.UID][]Notification
	pending map[string]int
	total   int
}

func projectOf(repository string) string {
	project, _, _ := strings.Cut(repository, "/")
	return project
}

// Notify queues an event of the Registry owner. It never waits.
func (w *Webhooks) Notify(owner types.UID, event Notification) {
	w.mu.Lock()
	defer w.mu.Unlock()
	project := projectOf(event.Repository)
	if w.pending[project] >= maxQueuedPerProject || w.total >= maxQueued && w.pending[project] >= reservedPerProject {
		logf.Log.WithName("registry-webhook").Info("the queue is full; an event is dropped", "action", event.Action, "image", event.image())
		return
	}
	if w.queues == nil {
		w.queues, w.pending = map[types.UID][]Notification{}, map[string]int{}
	}
	w.total++
	w.pending[project]++
	queue, running := w.queues[owner]
	w.queues[owner] = append(queue, event)
	if !running {
		go w.send(owner)
	}
}

// send delivers the events of one Registry in their order until none waits.
func (w *Webhooks) send(owner types.UID) {
	for {
		w.mu.Lock()
		queue := w.queues[owner]
		if len(queue) == 0 {
			delete(w.queues, owner)
			w.mu.Unlock()
			return
		}
		event := queue[0]
		w.queues[owner] = queue[1:]
		w.mu.Unlock()

		w.deliver(context.Background(), owner, event)

		w.mu.Lock()
		w.total--
		project := projectOf(event.Repository)
		if w.pending[project]--; w.pending[project] == 0 {
			delete(w.pending, project)
		}
		w.mu.Unlock()
	}
}

func (w *Webhooks) deliver(ctx context.Context, owner types.UID, event Notification) {
	log := logf.Log.WithName("registry-webhook").WithValues("action", event.Action, "image", event.image())
	pauses := w.Pauses
	if pauses == nil {
		pauses = webhookPauses
	}
	for try := 0; ; try++ {
		// The limit holds the reads of the cluster too.
		limited, cancel := context.WithTimeout(ctx, webhookTimeout)
		registry, err := w.registryOf(limited, owner, event.Repository)
		if err == nil && registry != nil {
			err = w.post(limited, registry, event)
		}
		cancel()
		if err == nil {
			return
		}
		log.Info("a webhook call failed", "try", try+1, "error", err.Error())
		if try == len(pauses) {
			if registry != nil {
				w.Events.Eventf(registry, corev1.EventTypeWarning, reasonWebhookFailed, "the %s event of %s was not delivered after %d tries: %s",
					event.Action, event.image(), try+1, failureOf(err))
			}
			return
		}
		time.Sleep(pauses[try])
	}
}

// registryOf is the Registry that owned the write, when it has a webhook.
func (w *Webhooks) registryOf(ctx context.Context, owner types.UID, repository string) (*registryv1.Registry, error) {
	project, rest, _ := strings.Cut(repository, "/")
	name, _, _ := strings.Cut(rest, "/")
	var registry registryv1.Registry
	if err := w.Cluster.Get(ctx, client.ObjectKey{Namespace: project, Name: name}, &registry); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if registry.UID != owner || registry.Spec.Webhook == nil {
		return nil, nil
	}
	return &registry, nil
}

var (
	errHeaderPending = errors.New("the Authorization header is not ready; see the condition " + ConditionWebhookReady)
	errUnreachable   = errors.New("the address is not one that a webhook may reach")
)

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("the receiver answered %d", int(s)) }

// failureOf says why a call failed. It does not tell a refused address from a
// name that does not resolve: the reader of the Event must not learn what the
// names of the cluster resolve to.
func failureOf(err error) string {
	var status statusError
	var certificate *tls.CertificateVerificationError
	var timeout net.Error
	switch {
	case errors.As(err, &status):
		return status.Error()
	case errors.Is(err, errHeaderPending):
		return errHeaderPending.Error()
	case errors.As(err, &certificate):
		return "the certificate of the receiver is not valid"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "the receiver did not answer in time"
	}
	return "no connection: the host must resolve to an address that a webhook may reach, and accept the connection there"
}

// transport connects only to an address that reach allows. It checks the
// address of each connection, after the name is resolved, and it has no proxy,
// which would connect for it.
func (w *Webhooks) transport(reach func(netip.Addr) bool) *http.Transport {
	dialer := &net.Dialer{Timeout: webhookTimeout, Control: func(_, address string, _ syscall.RawConn) error {
		target, err := netip.ParseAddrPort(address)
		if err != nil || !reach(target.Addr()) {
			return errUnreachable
		}
		return nil
	}}
	return &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", address)
		},
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: w.Roots},
		// The end of a request does not end its dial, so the handshake needs a
		// limit of its own.
		TLSHandshakeTimeout:    webhookTimeout,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 32 << 10,
	}
}

func (w *Webhooks) post(ctx context.Context, registry *registryv1.Registry, event Notification) error {
	spec := registry.Spec.Webhook
	if err := webhookURL(spec.URL); err != nil {
		return err
	}
	reach := w.Reach
	if reach == nil {
		var err error
		if reach, err = webhookReach(ctx, w.Cluster); err != nil {
			return err
		}
	}
	body, err := json.Marshal(event)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, spec.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("User-Agent", "bedrock-registry")
	if ref := spec.AuthHeaderSecretRef; ref != nil {
		var copied corev1.Secret
		err := w.Cluster.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: webhookSecretName(registry.UID)}, &copied)
		if apierrors.IsNotFound(err) || err == nil && copied.Annotations[annotationHeaderSource] != headerSource(*ref) {
			return errHeaderPending
		}
		if err != nil {
			return err
		}
		request.Header.Set("Authorization", string(copied.Data[webhookHeaderKey]))
	}
	sender := &http.Client{Transport: w.transport(reach), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := sender.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return statusError(response.StatusCode)
	}
	return nil
}
