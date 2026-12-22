package compute

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/proxy"
	"github.com/cloudyfolks-io/bedrock/internal/relay"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// A port forward cannot use the portforward of KubeVirt: virt-api dials the
// address of the VM from its own Pod, which has no route into a Network. So
// the proxy starts a relay Pod on the Subnet of the VM and reaches it with
// exec, which needs no route.

const (
	relayContainer = "relay"
	// relayLife ends a relay that nothing else ended, and with it the longest
	// port forward.
	relayLife      = 12 * time.Hour
	relayStartWait = 40 * time.Second
	relayPoll      = 200 * time.Millisecond
	// relayAnswerWait is longer than the relay waits for the VM.
	relayAnswerWait = 30 * time.Second
	relayDeleteWait = 10 * time.Second

	forwardsPerUser  = 8
	forwardsTotal    = 256
	forwardPing      = 25 * time.Second
	forwardSilence   = 60 * time.Second
	forwardChunk     = 32 << 10
	forwardReadLimit = 1 << 20

	labelComponent        = "bedrock.cloudyfolks.io/component"
	componentPortForward  = "port-forward"
	annotationForwardUser = "bedrock.cloudyfolks.io/user"
	annotationForwardVM   = "bedrock.cloudyfolks.io/virtual-machine"
	annotationForwardPort = "bedrock.cloudyfolks.io/port"
)

// PodExec runs a command in the relay container of a Pod.
type PodExec func(ctx context.Context, pod client.ObjectKey, command []string, stdin io.Reader, stdout io.Writer) error

// Forwarder serves the portforward subresource of VirtualMachines.
type Forwarder struct {
	Exec PodExec
	// Proxy is the Pod of this proxy. The relay runs its image.
	Proxy     client.ObjectKey
	StartWait time.Duration
	Ping      time.Duration
	// Silence ends the stream of a client that answers nothing that long.
	Silence time.Duration
	PerUser int
	Total   int

	mu    sync.Mutex
	users map[string]int
	open  int
}

func NewForwarder(cfg *rest.Config, proxyPod client.ObjectKey) *Forwarder {
	return &Forwarder{
		Exec: podExec(cfg), Proxy: proxyPod, StartWait: relayStartWait, Ping: forwardPing, Silence: forwardSilence,
		PerUser: forwardsPerUser, Total: forwardsTotal, users: map[string]int{},
	}
}

func ownPod() client.ObjectKey {
	name := os.Getenv("POD_NAME")
	return client.ObjectKey{Namespace: release.SystemNamespace, Name: name}
}

// podExec uses SPDY. The WebSocket client of client-go ends a stream whose
// output it could not write for a minute, which a paused client of a port
// forward causes.
func podExec(cfg *rest.Config) PodExec {
	return func(ctx context.Context, pod client.ObjectKey, command []string, stdin io.Reader, stdout io.Writer) error {
		clientset, err := kubernetes.NewForConfig(cfg)
		if err != nil {
			return err
		}
		target := clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{Container: relayContainer, Command: command, Stdin: true, Stdout: true}, scheme.ParameterCodec).URL()
		executor, err := remotecommand.NewSPDYExecutor(cfg, http.MethodPost, target)
		if err != nil {
			return err
		}
		return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: stdin, Stdout: stdout})
	}
}

type forward struct {
	user string
	key  client.ObjectKey
	port int
}

func (f forward) attributes() []any {
	return []any{"user", f.user, "namespace", f.key.Namespace, "vm", f.key.Name, "port", f.port}
}

// Handle carries one TCP connection to a port of the VM over a WebSocket:
// each binary message is a piece of the stream. An empty text message says
// that the client sends no more.
func (f *Forwarder) Handle(ctx context.Context, c client.Client, key client.ObjectKey, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, http.MethodGet)
		return
	}
	user, found := proxy.UserFromContext(r.Context())
	if !found || user.Name == "" {
		writeError(w, ActionError{Code: http.StatusUnauthorized, Reason: metav1.StatusReasonUnauthorized, Message: "the caller has no name"})
		return
	}
	if err := checkUpgrade(r, "a port forward"); err != nil {
		writeError(w, err)
		return
	}
	port, err := strconv.Atoi(r.URL.Query().Get("port"))
	if err != nil || port < 1 || port > 65535 {
		writeError(w, badRequest("port must be a TCP port from 1 to 65535"))
		return
	}
	done, err := f.acquire(user.Name)
	if err != nil {
		writeError(w, err)
		return
	}
	defer done()
	target := forward{user: user.Name, key: key, port: port}
	if err := f.serve(ctx, c, target, w, r); err != nil {
		slog.WarnContext(ctx, "port forward failed", append(target.attributes(), "error", err)...)
		writeError(w, err)
	}
}

func (f *Forwarder) acquire(user string) (func(), error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.users[user] >= f.PerUser {
		return nil, ActionError{Code: http.StatusTooManyRequests, Reason: metav1.StatusReasonTooManyRequests, Message: fmt.Sprintf("you have %d port forwards open, the most for one user", f.PerUser)}
	}
	if f.open >= f.Total {
		return nil, unavailable("too many port forwards are open; try again later")
	}
	f.users[user]++
	f.open++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.open--
		if f.users[user]--; f.users[user] == 0 {
			delete(f.users, user)
		}
	}, nil
}

func unavailable(format string, args ...any) error {
	return ActionError{Code: http.StatusServiceUnavailable, Reason: metav1.StatusReasonServiceUnavailable, Message: fmt.Sprintf(format, args...)}
}

// forwardAddress is the address of the VM on its first network, which has its
// default route.
func forwardAddress(vm computev1.VirtualMachine) (subnet, address string, found bool) {
	subnet = EffectiveNetworks(vm)[0].SubnetRef
	index := slices.IndexFunc(vm.Status.Addresses, func(a computev1.VMAddress) bool {
		parsed, err := netip.ParseAddr(a.IP)
		return a.Subnet == subnet && err == nil && parsed.Is4()
	})
	if index < 0 {
		return subnet, "", false
	}
	return subnet, vm.Status.Addresses[index].IP, true
}

// serve returns an error only before the WebSocket opens.
func (f *Forwarder) serve(ctx context.Context, c client.Client, target forward, w http.ResponseWriter, r *http.Request) error {
	vm, err := loadVM(ctx, c, target.key)
	if err != nil {
		return err
	}
	if vm.Status.Phase != computev1.VMPhaseRunning && vm.Status.Phase != computev1.VMPhaseMigrating {
		return conflict("the virtual machine is %s and must be Running", orUnknown(vm.Status.Phase))
	}
	subnet, address, found := forwardAddress(vm)
	if !found {
		return conflict("the virtual machine has no address on its first network yet")
	}
	pod, err := f.startRelay(ctx, c, target, subnet)
	if err != nil {
		return err
	}
	defer removeRelay(ctx, c, pod)
	if err := f.waitForRelay(ctx, c, pod); err != nil {
		return err
	}

	execCtx, cancel := context.WithCancel(ctx)
	stdin, input := io.Pipe()
	output, stdout := io.Pipe()
	ended := make(chan struct{})
	var execErr error
	go func() {
		defer close(ended)
		execErr = f.Exec(execCtx, client.ObjectKeyFromObject(pod), []string{"/bedrock", "relay", "dial", net.JoinHostPort(address, strconv.Itoa(target.port))}, stdin, stdout)
		_ = stdout.Close()
		_ = stdin.Close()
	}()
	defer func() {
		_ = input.Close()
		_ = output.Close()
		cancel()
		<-ended
	}()

	answer := bufio.NewReader(output)
	late := time.AfterFunc(relayAnswerWait, cancel)
	status, err := answer.ReadString('\n')
	late.Stop()
	if status != relay.StatusOK {
		cancel()
		_ = output.Close()
		<-ended
		if err != nil {
			status = ""
		}
		return relayFailure(status, execErr, subnet, target.port)
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		// Upgrade wrote the answer.
		slog.WarnContext(ctx, "port forward failed", append(target.attributes(), "error", err)...)
		return nil
	}
	started := time.Now()
	slog.InfoContext(ctx, "port forward opened", append(target.attributes(), "pod", pod.Name)...)
	fromVM, toVM := f.pipe(ctx, ws, answer, input)
	slog.InfoContext(ctx, "port forward closed", append(target.attributes(), "duration", time.Since(started), "bytesFromVM", fromVM, "bytesToVM", toVM)...)
	return nil
}

// relayFailure says why the relay did not connect. An error of exec stays in
// the log: it names addresses of the platform.
func relayFailure(status string, execErr error, subnet string, port int) error {
	bad := func(format string, args ...any) error {
		return ActionError{Code: http.StatusBadGateway, Reason: metav1.StatusReasonInternalError, Message: fmt.Sprintf(format, args...)}
	}
	if detail, found := strings.CutPrefix(status, relay.StatusTimeout); found {
		return bad("no answer from the virtual machine: %s. A security group of the virtual machine must allow TCP %d from the subnet %s", strings.TrimSpace(detail), port, subnet)
	}
	if detail, found := strings.CutPrefix(status, relay.StatusFailed); found {
		return bad("cannot connect to the virtual machine: %s. Check that the guest listens on TCP %d", strings.TrimSpace(detail), port)
	}
	slog.Warn("run the relay", "error", execErr)
	return bad("the relay of the port forward did not run")
}

func relayLabels() map[string]string {
	return map[string]string{labelComponent: componentPortForward}
}

func (f *Forwarder) relayImage(ctx context.Context, c client.Client) (string, error) {
	var own corev1.Pod
	if err := c.Get(ctx, f.Proxy, &own); err != nil {
		return "", fmt.Errorf("read the pod of the proxy: %w", err)
	}
	if len(own.Spec.Containers) == 0 {
		return "", errors.New("the pod of the proxy has no container")
	}
	return own.Spec.Containers[0].Image, nil
}

// relayPod is the pod that the policy bedrock-port-forward-relay admits from
// the proxy.
func relayPod(target forward, subnet, image string) *corev1.Pod {
	attachment := network.PodAttachment(network.NIC{Namespace: target.key.Namespace, Subnet: subnet})
	labels := attachment.Labels
	for key, value := range relayLabels() {
		labels[key] = value
	}
	annotations := attachment.Annotations
	annotations[annotationForwardUser] = target.user
	annotations[annotationForwardVM] = target.key.Name
	annotations[annotationForwardPort] = strconv.Itoa(target.port)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: target.key.Namespace, GenerateName: "bedrock-relay-", Labels: labels, Annotations: annotations},
		Spec: corev1.PodSpec{
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr.To(int64(relayLife / time.Second)),
			TerminationGracePeriodSeconds: ptr.To(int64(1)),
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: ptr.To(true), RunAsUser: ptr.To(int64(65532)), RunAsGroup: ptr.To(int64(65532)),
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			},
			Containers: []corev1.Container{{
				Name:    relayContainer,
				Image:   image,
				Command: []string{"/bedrock", "relay", "wait"},
				Env:     []corev1.EnvVar{{Name: relay.PodEnv, Value: "true"}},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: ptr.To(false), ReadOnlyRootFilesystem: ptr.To(true),
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
				},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
					Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("128Mi")},
				},
			}},
		},
	}
}

func (f *Forwarder) startRelay(ctx context.Context, c client.Client, target forward, subnet string) (*corev1.Pod, error) {
	image, err := f.relayImage(ctx, c)
	if err != nil {
		return nil, err
	}
	removeEndedRelays(ctx, c, target.key.Namespace)
	pod := relayPod(target, subnet, image)
	err = c.Create(ctx, pod)
	if apierrors.IsForbidden(err) {
		return nil, ActionError{Code: http.StatusForbidden, Reason: metav1.StatusReasonForbidden, Message: fmt.Sprintf("the relay pod of the port forward was refused: %v", err)}
	}
	if err != nil {
		return nil, fmt.Errorf("create the relay pod: %w", err)
	}
	return pod, nil
}

// removeEndedRelays removes what a proxy that stopped left behind.
func removeEndedRelays(ctx context.Context, c client.Client, namespace string) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace), client.MatchingLabels(relayLabels())); err != nil {
		slog.WarnContext(ctx, "list the relay pods", "namespace", namespace, "error", err)
		return
	}
	for _, pod := range pods.Items {
		if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
			removeRelay(ctx, c, &pod)
		}
	}
}

func removeRelay(ctx context.Context, c client.Client, pod *corev1.Pod) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), relayDeleteWait)
	defer cancel()
	if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
		slog.WarnContext(ctx, "delete the relay pod", "namespace", pod.Namespace, "pod", pod.Name, "error", err)
	}
}

func (f *Forwarder) waitForRelay(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	deadline := time.After(f.StartWait)
	for {
		if err := c.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
			return fmt.Errorf("read the relay pod: %w", err)
		}
		switch pod.Status.Phase {
		case corev1.PodRunning:
			if slices.ContainsFunc(pod.Status.Conditions, func(condition corev1.PodCondition) bool {
				return condition.Type == corev1.PodReady && condition.Status == corev1.ConditionTrue
			}) {
				return nil
			}
		case corev1.PodSucceeded, corev1.PodFailed:
			return unavailable("the relay pod of the port forward ended: %s", pod.Status.Message)
		}
		select {
		case <-ctx.Done():
			return unavailable("the request ended before the relay pod started")
		case <-deadline:
			return relayNotStarted(*pod)
		case <-time.After(relayPoll):
		}
	}
}

func relayNotStarted(pod corev1.Pod) error {
	if container.QuotaHolds(pod, time.Now()) {
		return unavailable("the quota of the project has no room for the relay pod of the port forward")
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return unavailable("no host can take the relay pod of the port forward: %s", condition.Message)
		}
	}
	return unavailable("the relay pod of the port forward did not start in time; try again")
}

// pipe copies between the client and the relay until one of them ends or the
// request does. It returns the number of bytes of each direction.
//
// No write to the client has a deadline: a client that takes nothing for a
// while is alive as long as it sends pongs. The read deadline drops a client
// that is silent, and the close of the connection ends a write to it.
func (f *Forwarder) pipe(ctx context.Context, ws *websocket.Conn, fromVM io.Reader, toVM io.WriteCloser) (int64, int64) {
	var received atomic.Int64
	var sent int64
	closeMessage := func(code int, deadline time.Time) {
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), deadline)
	}
	end := func(code int) {
		closeMessage(code, time.Now().Add(time.Second))
		_ = ws.Close()
	}
	alive := func() { _ = ws.SetReadDeadline(time.Now().Add(f.Silence)) }
	ws.SetReadLimit(forwardReadLimit)
	ws.SetPongHandler(func(string) error { alive(); return nil })
	alive()
	stop := context.AfterFunc(ctx, func() { end(websocket.CloseGoingAway) })
	defer stop()

	done := make(chan struct{})
	go func() {
		buffer := make([]byte, forwardChunk)
		for {
			n, err := fromVM.Read(buffer)
			if n > 0 {
				if werr := ws.WriteMessage(websocket.BinaryMessage, buffer[:n]); werr != nil {
					_ = ws.Close()
					return
				}
				received.Add(int64(n))
			}
			if err != nil {
				// The client closes after it has read all: a close here would
				// reset the connection and lose what is still on its way.
				closeMessage(websocket.CloseNormalClosure, time.Time{})
				return
			}
		}
	}()
	go func() {
		ticker := time.NewTicker(f.Ping)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				err := ws.WriteControl(websocket.PingMessage, nil, time.Time{})
				if err != nil && !errors.Is(err, websocket.ErrCloseSent) {
					// A write to a VM that reads nothing keeps the loop below
					// from seeing that the client is gone.
					_ = ws.Close()
					_ = toVM.Close()
				}
			}
		}
	}()
	for {
		kind, data, err := ws.ReadMessage()
		if err != nil {
			break
		}
		if kind == websocket.TextMessage && len(data) == 0 {
			_ = toVM.Close()
			continue
		}
		if kind != websocket.BinaryMessage {
			end(websocket.CloseUnsupportedData)
			break
		}
		if _, err := toVM.Write(data); err != nil {
			break
		}
		sent += int64(len(data))
		// A write that waited on the VM is not a silent client.
		alive()
	}
	close(done)
	_ = ws.Close()
	return received.Load(), sent
}
