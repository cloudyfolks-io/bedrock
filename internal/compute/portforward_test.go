package compute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/proxy"
	"github.com/cloudyfolks-io/bedrock/internal/relay"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const testProxyImage = "registry.example.test/bedrock:v1.2.3"

// forwardRig is the handler behind a server, with a kubelet that starts the
// relay pods and an exec that runs the relay in this process.
type forwardRig struct {
	c         client.Client
	key       client.ObjectKey
	forwarder *Forwarder
	server    *httptest.Server
	port      int

	mu       sync.Mutex
	commands [][]string
	pods     []corev1.Pod
}

func echoServer(t *testing.T) int {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	return listener.Addr().(*net.TCPAddr).Port
}

func proxyPod(t *testing.T, c client.Client) client.ObjectKey {
	t.Helper()
	err := c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: release.SystemNamespace}})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: release.SystemNamespace, Name: "bedrock-proxy-" + uniqueNamespaceSuffix()},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "proxy", Image: testProxyImage}}},
	}
	createObject(t, c, pod)
	return client.ObjectKeyFromObject(pod)
}

func runningForwardVM(t *testing.T, c client.Client) client.ObjectKey {
	t.Helper()
	key := actionVM(t, c, "Running")
	vm := getVM(t, c, key.Namespace, key.Name)
	updateStatus(t, c, &vm, func(vm *computev1.VirtualMachine) {
		vm.Status.Addresses = []computev1.VMAddress{{Subnet: "other", IP: "192.0.2.9"}, {Subnet: "default", IP: "127.0.0.1"}}
	})
	return key
}

func relayPods(t *testing.T, c client.Client, namespace string) []corev1.Pod {
	t.Helper()
	var pods corev1.PodList
	must(t, c.List(context.Background(), &pods, client.InNamespace(namespace), client.MatchingLabels(relayLabels())))
	return pods.Items
}

// fakeKubelet reports every new relay pod as ready. envtest has no
// controllers, so a deleted pod goes at once.
func fakeKubelet(t *testing.T, c client.Client, namespace string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	t.Cleanup(func() { cancel(); <-done })
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			var pods corev1.PodList
			if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(relayLabels())); err == nil {
				for _, pod := range pods.Items {
					if pod.Status.Phase == corev1.PodPending {
						pod.Status.Phase = corev1.PodRunning
						pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
						_ = c.Status().Update(ctx, &pod)
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
}

func newForwardRig(t *testing.T, kubelet bool, mutate func(*Forwarder)) *forwardRig {
	t.Helper()
	c, cfg := startEnv(t)
	rig := &forwardRig{c: c, key: runningForwardVM(t, c), port: echoServer(t)}
	rig.forwarder = NewForwarder(cfg, proxyPod(t, c))
	rig.forwarder.Exec = func(ctx context.Context, pod client.ObjectKey, command []string, stdin io.Reader, stdout io.Writer) error {
		var seen corev1.Pod
		if err := c.Get(ctx, pod, &seen); err != nil {
			return err
		}
		rig.mu.Lock()
		rig.commands = append(rig.commands, command)
		rig.pods = append(rig.pods, seen)
		rig.mu.Unlock()
		closed := make(chan struct{})
		defer close(closed)
		if closer, ok := stdin.(io.Closer); ok {
			go func() {
				select {
				case <-ctx.Done():
					_ = closer.Close()
				case <-closed:
				}
			}()
		}
		return relay.Dial(command[len(command)-1], stdin, stdout, 2*time.Second)
	}
	mutate(rig.forwarder)
	if kubelet {
		fakeKubelet(t, c, rig.key.Namespace)
	}
	rig.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user := r.Header.Get("Test-User")
		if user == "" {
			user = "bedrock:alice"
		}
		r = r.WithContext(proxy.WithUser(r.Context(), proxy.User{Name: user}))
		rig.forwarder.Handle(r.Context(), c, rig.key, w, r)
	}))
	t.Cleanup(rig.server.Close)
	return rig
}

func (rig *forwardRig) url(port string) string {
	return "ws" + strings.TrimPrefix(rig.server.URL, "http") + "/portforward?port=" + port
}

func (rig *forwardRig) dial(t *testing.T, user string) *websocket.Conn {
	t.Helper()
	header := http.Header{}
	header.Set("Test-User", user)
	conn, response, err := websocket.DefaultDialer.Dial(rig.url(strconv.Itoa(rig.port)), header)
	if err != nil {
		body := ""
		if response != nil {
			raw, _ := io.ReadAll(response.Body)
			body = response.Status + " " + string(raw)
		}
		t.Fatalf("dial: %v %s", err, body)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// refused dials and returns the answer of a port forward that did not open.
func (rig *forwardRig) refused(t *testing.T, user, port string, header http.Header) (int, string) {
	t.Helper()
	if header == nil {
		header = http.Header{}
	}
	header.Set("Test-User", user)
	conn, response, err := websocket.DefaultDialer.Dial(rig.url(port), header)
	if err == nil {
		_ = conn.Close()
		t.Fatal("the port forward opened")
	}
	if response == nil {
		t.Fatal(err)
	}
	var status metav1.Status
	_ = json.NewDecoder(response.Body).Decode(&status)
	return response.StatusCode, status.Message
}

func requireForwardEcho(t *testing.T, conn *websocket.Conn, text string) {
	t.Helper()
	must(t, conn.WriteMessage(websocket.BinaryMessage, []byte(text)))
	var got []byte
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	for len(got) < len(text) {
		kind, data, err := conn.ReadMessage()
		must(t, err)
		if kind != websocket.BinaryMessage {
			t.Fatalf("message kind %d", kind)
		}
		got = append(got, data...)
	}
	if string(got) != text {
		t.Fatalf("echo %q", got)
	}
}

func (rig *forwardRig) requireNoRelay(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		pods := relayPods(t, rig.c, rig.key.Namespace)
		if len(pods) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the relay pod %s stays", pods[0].Name)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func unchanged(*Forwarder) {}

func TestPortForwardCarriesBytesThroughARelayPod(t *testing.T) {
	rig := newForwardRig(t, true, unchanged)
	conn := rig.dial(t, "bedrock:alice")
	requireForwardEcho(t, conn, "SSH-2.0-test\r\n")
	requireForwardEcho(t, conn, strings.Repeat("x", 200000))

	rig.mu.Lock()
	command, pod := rig.commands[0], rig.pods[0]
	rig.mu.Unlock()
	port := strconv.Itoa(rig.port)
	if want := []string{"/bedrock", "relay", "dial", "127.0.0.1:" + port}; !slices.Equal(command, want) {
		t.Fatalf("command %q", command)
	}
	ns := rig.key.Namespace
	for key, want := range map[string]string{
		"v1.multus-cni.io/default-network":                         ns + "/default",
		"default." + ns + ".fabric.cloudyfolks.io/port_security":   "true",
		"default." + ns + ".fabric.cloudyfolks.io/security_groups": "default-" + ns,
		annotationForwardUser:                                      "bedrock:alice",
		annotationForwardVM:                                        "web-1",
		annotationForwardPort:                                      port,
	} {
		if pod.Annotations[key] != want {
			t.Errorf("annotation %s is %q, want %q", key, pod.Annotations[key], want)
		}
	}
	spec := pod.Spec
	if len(spec.Containers) != 1 || spec.Containers[0].Image != testProxyImage || !slices.Equal(spec.Containers[0].Command, []string{"/bedrock", "relay", "wait"}) {
		t.Fatalf("containers %+v", spec.Containers)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken || spec.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("the relay pod gets no token and does not restart: %+v", spec)
	}
	if spec.ActiveDeadlineSeconds == nil || *spec.ActiveDeadlineSeconds != int64(relayLife/time.Second) {
		t.Errorf("the relay pod must end by itself")
	}
	requests := spec.Containers[0].Resources.Requests
	if requests.Cpu().IsZero() || requests.Memory().IsZero() {
		t.Errorf("a project with a quota refuses a pod without requests")
	}

	must(t, conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)))
	rig.requireNoRelay(t)
}

func TestForwardAddressIsOnTheFirstEffectiveNetwork(t *testing.T) {
	vm := computev1.VirtualMachine{Status: computev1.VirtualMachineStatus{Addresses: []computev1.VMAddress{{Subnet: DefaultSubnetName, IP: "10.0.0.5"}}}}
	if subnet, address, found := forwardAddress(vm); !found || subnet != DefaultSubnetName || address != "10.0.0.5" {
		t.Fatalf("a VM without spec.networks is on the default subnet: %q %q %v", subnet, address, found)
	}
}

func TestPortForwardRefusesBeforeItMakesAPod(t *testing.T) {
	rig := newForwardRig(t, true, unchanged)
	for _, port := range []string{"", "0", "65536", "x", "-1"} {
		if code, _ := rig.refused(t, "bedrock:alice", port, nil); code != http.StatusBadRequest {
			t.Errorf("port %q gave %d", port, code)
		}
	}
	foreign := http.Header{"Origin": {"https://evil.test"}}
	if code, _ := rig.refused(t, "bedrock:alice", "22", foreign); code != http.StatusForbidden {
		t.Errorf("a foreign origin gave %d", code)
	}
	response, err := http.Get(rig.server.URL + "/portforward?port=22")
	must(t, err)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Errorf("plain HTTP gave %d", response.StatusCode)
	}

	vm := getVM(t, rig.c, rig.key.Namespace, rig.key.Name)
	updateStatus(t, rig.c, &vm, func(vm *computev1.VirtualMachine) { vm.Status.Addresses = vm.Status.Addresses[:1] })
	if code, message := rig.refused(t, "bedrock:alice", "22", nil); code != http.StatusConflict || !strings.Contains(message, "no address") {
		t.Errorf("no address on the first network gave %d %q", code, message)
	}
	updateStatus(t, rig.c, &vm, func(vm *computev1.VirtualMachine) { vm.Status.Phase = "Stopped" })
	if code, message := rig.refused(t, "bedrock:alice", "22", nil); code != http.StatusConflict || !strings.Contains(message, "Stopped") {
		t.Errorf("a stopped VM gave %d %q", code, message)
	}
	if pods := relayPods(t, rig.c, rig.key.Namespace); len(pods) != 0 || len(rig.commands) != 0 {
		t.Fatalf("a refused port forward made %d pods", len(pods))
	}
}

func TestPortForwardSaysWhyTheConnectionFails(t *testing.T) {
	rig := newForwardRig(t, true, unchanged)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	closed := strconv.Itoa(listener.Addr().(*net.TCPAddr).Port)
	must(t, listener.Close())
	code, message := rig.refused(t, "bedrock:alice", closed, nil)
	if code != http.StatusBadGateway || !strings.Contains(message, "refused") || !strings.Contains(message, "listens on TCP "+closed) {
		t.Fatalf("%d %q", code, message)
	}
	rig.requireNoRelay(t)

	rig.forwarder.Exec = func(_ context.Context, _ client.ObjectKey, _ []string, _ io.Reader, stdout io.Writer) error {
		_, _ = io.WriteString(stdout, relay.StatusTimeout+"dial tcp 127.0.0.1:22: i/o timeout\n")
		return errors.New("command terminated with exit code 1")
	}
	code, message = rig.refused(t, "bedrock:alice", "22", nil)
	if code != http.StatusBadGateway || !strings.Contains(message, "security group") || !strings.Contains(message, "TCP 22") || !strings.Contains(message, "subnet default") {
		t.Fatalf("%d %q", code, message)
	}
	rig.requireNoRelay(t)

	rig.forwarder.Exec = func(context.Context, client.ObjectKey, []string, io.Reader, io.Writer) error {
		return errors.New("pods/exec is forbidden at 10.0.0.1")
	}
	code, message = rig.refused(t, "bedrock:alice", "22", nil)
	if code != http.StatusBadGateway || strings.Contains(message, "10.0.0.1") {
		t.Fatalf("an error of the API server stays in the log: %d %q", code, message)
	}
	rig.requireNoRelay(t)
}

func TestPortForwardGivesUpOnARelayThatDoesNotStart(t *testing.T) {
	rig := newForwardRig(t, false, func(f *Forwarder) { f.StartWait = 300 * time.Millisecond })
	code, message := rig.refused(t, "bedrock:alice", "22", nil)
	if code != http.StatusServiceUnavailable || !strings.Contains(message, "relay pod") {
		t.Fatalf("%d %q", code, message)
	}
	rig.requireNoRelay(t)
}

func TestPortForwardLimitsTheOpenStreams(t *testing.T) {
	rig := newForwardRig(t, true, func(f *Forwarder) { f.PerUser, f.Total = 1, 2 })
	first := rig.dial(t, "bedrock:alice")
	requireForwardEcho(t, first, "a")
	port := strconv.Itoa(rig.port)
	if code, _ := rig.refused(t, "bedrock:alice", port, nil); code != http.StatusTooManyRequests {
		t.Fatalf("a second stream of one user gave %d", code)
	}
	requireForwardEcho(t, rig.dial(t, "bedrock:bob"), "b")
	if code, _ := rig.refused(t, "bedrock:carol", port, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("a third stream of all users gave %d", code)
	}
	must(t, first.Close())
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, _, err := websocket.DefaultDialer.Dial(rig.url(port), http.Header{"Test-User": {"bedrock:alice"}})
		if err == nil {
			_ = conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("a closed stream keeps its place")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestPortForwardEndsForAClientThatIsGone(t *testing.T) {
	rig := newForwardRig(t, true, func(f *Forwarder) { f.Ping, f.Silence = 50*time.Millisecond, 500*time.Millisecond })
	alive := rig.dial(t, "bedrock:alice")
	answered := make(chan error, 1)
	go func() {
		for {
			if _, _, err := alive.ReadMessage(); err != nil {
				answered <- err
				return
			}
		}
	}()
	// A client that reads nothing answers no ping.
	rig.dial(t, "bedrock:bob")
	deadline := time.Now().Add(10 * time.Second)
	for len(relayPods(t, rig.c, rig.key.Namespace)) != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("%d relay pods, want the one of the live client", len(relayPods(t, rig.c, rig.key.Namespace)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-answered:
		t.Fatalf("an idle client that answers pings stays: %v", err)
	case <-time.After(time.Second):
	}
}

// An empty text message ends what the client sends, and the answer still comes.
func TestPortForwardPassesOnTheEndOfWhatTheClientSends(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		request, err := io.ReadAll(conn)
		if err == nil {
			_, _ = conn.Write(append([]byte("got "), request...))
		}
	}()
	rig := newForwardRig(t, true, unchanged)
	rig.port = listener.Addr().(*net.TCPAddr).Port
	conn := rig.dial(t, "bedrock:alice")
	must(t, conn.WriteMessage(websocket.BinaryMessage, []byte("request")))
	must(t, conn.WriteMessage(websocket.TextMessage, nil))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, answer, err := conn.ReadMessage()
	must(t, err)
	if string(answer) != "got request" {
		t.Fatalf("answer %q", answer)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Fatalf("the end of the stream: %v", err)
	}
	rig.requireNoRelay(t)
}

// A client whose output takes nothing for a while, such as a paused pipe,
// reads nothing and still sends its pongs.
func TestPortForwardKeepsAClientThatPausesUntilItHasAll(t *testing.T) {
	const size = 64 << 20
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(make([]byte, size))
	}()
	rig := newForwardRig(t, true, func(f *Forwarder) { f.Ping, f.Silence = 50*time.Millisecond, 500*time.Millisecond })
	rig.port = listener.Addr().(*net.TCPAddr).Port
	conn := rig.dial(t, "bedrock:alice")
	for range 40 {
		must(t, conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)))
		time.Sleep(50 * time.Millisecond)
	}
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	received := 0
	for {
		_, data, err := conn.ReadMessage()
		received += len(data)
		if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
			break
		}
		if err != nil {
			t.Fatalf("after %d of %d bytes: %v", received, size, err)
		}
	}
	if received != size {
		t.Fatalf("%d of %d bytes", received, size)
	}
}

// A write to a VM that reads nothing keeps the handler from reading that the
// client closed.
func TestPortForwardEndsForAClientThatLeftWhileTheVMReadsNothing(t *testing.T) {
	rig := newForwardRig(t, true, func(f *Forwarder) { f.Ping = 50 * time.Millisecond })
	rig.forwarder.Exec = func(ctx context.Context, _ client.ObjectKey, _ []string, _ io.Reader, stdout io.Writer) error {
		_, _ = io.WriteString(stdout, relay.StatusOK)
		<-ctx.Done()
		return ctx.Err()
	}
	conn := rig.dial(t, "bedrock:alice")
	must(t, conn.WriteMessage(websocket.BinaryMessage, []byte("never read")))
	time.Sleep(200 * time.Millisecond)
	must(t, conn.Close())
	rig.requireNoRelay(t)
}

func TestPortForwardEndsWithItsRequest(t *testing.T) {
	rig := newForwardRig(t, true, unchanged)
	ctx, end := context.WithCancel(context.Background())
	handle := rig.server.Config.Handler
	rig.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, cancel := context.WithCancel(r.Context())
		context.AfterFunc(ctx, cancel)
		handle.ServeHTTP(w, r.WithContext(session))
	})
	conn := rig.dial(t, "bedrock:alice")
	requireForwardEcho(t, conn, "a")
	end()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		t.Fatalf("the stream of an ended session: %v", err)
	}
	rig.requireNoRelay(t)
}

func TestPortForwardRemovesRelaysThatEnded(t *testing.T) {
	rig := newForwardRig(t, true, unchanged)
	left := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: rig.key.Namespace, Name: "bedrock-relay-left", Labels: relayLabels()},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "relay", Image: testProxyImage}}},
	}
	createObject(t, rig.c, left)
	updateStatus(t, rig.c, left, func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded })
	requireForwardEcho(t, rig.dial(t, "bedrock:alice"), "a")
	err := rig.c.Get(context.Background(), client.ObjectKeyFromObject(left), &corev1.Pod{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("the ended relay pod stays: %v", err)
	}
}

// The relay is reached over SPDY: a WebSocket exec of client-go loses the
// stream of a client that pauses for a minute. The end of the input reaches the
// command, and its answer still comes.
func TestPodExecCarriesTheStreamsOverSPDY(t *testing.T) {
	var asked string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = r.Method + " " + r.URL.Path + " " + strings.Join(r.URL.Query()["command"], " ")
		if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
			return
		}
		opened := make(chan httpstream.Stream, 3)
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, _ <-chan struct{}) error {
			opened <- stream
			return nil
		})
		if conn == nil {
			return
		}
		defer conn.Close()
		streams := map[string]httpstream.Stream{}
		for len(streams) < 3 {
			stream := <-opened
			streams[stream.Headers().Get(corev1.StreamType)] = stream
		}
		request, _ := io.ReadAll(streams[corev1.StreamTypeStdin])
		_, _ = streams[corev1.StreamTypeStdout].Write(append([]byte("got "), request...))
		_ = streams[corev1.StreamTypeStdout].Close()
		_ = streams[corev1.StreamTypeError].Close()
		<-conn.CloseChan()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := podExec(&rest.Config{Host: server.URL})(ctx, client.ObjectKey{Namespace: "web", Name: "relay"}, []string{"/bedrock", "relay"}, strings.NewReader("request"), &out)
	if err != nil || out.String() != "got request" {
		t.Fatalf("out %q, error %v", out.String(), err)
	}
	if want := "POST /api/v1/namespaces/web/pods/relay/exec /bedrock relay"; asked != want {
		t.Fatalf("asked %q, want %q", asked, want)
	}
}
