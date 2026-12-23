package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kubeletNode = "kubectl-node"
	logLater    = "the second line"
)

// fakeKubelet serves what the API server asks a kubelet for. A "container"
// is this machine: exec runs the command here, and a port is a port here.
type fakeKubelet struct {
	port    int32
	release chan struct{}
}

func newFakeKubelet(t *testing.T) *fakeKubelet {
	t.Helper()
	kubelet := &fakeKubelet{release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("/containerLogs/{namespace}/{pod}/{container}", kubelet.logs)
	mux.HandleFunc("/exec/{namespace}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
		kubelet.command(w, r, r.URL.Query()["command"])
	})
	mux.HandleFunc("/attach/{namespace}/{pod}/{container}", func(w http.ResponseWriter, r *http.Request) {
		kubelet.command(w, r, []string{"cat"})
	})
	mux.HandleFunc("/portForward/{namespace}/{pod}", kubelet.portForward)
	server := httptest.NewTLSServer(mux)
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	number, err := strconv.ParseInt(port, 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	kubelet.port = int32(number)
	return kubelet
}

// runPod makes a pod that runs on the fake kubelet.
func (k *fakeKubelet) runPod(t *testing.T, namespace, name string) {
	t.Helper()
	ctx := context.Background()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: kubeletNode}}
	createIfMissing(t, node)
	if err := testClient.Get(ctx, client.ObjectKey{Name: kubeletNode}, node); err != nil {
		t.Fatal(err)
	}
	node.Status.Addresses = []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: "127.0.0.1"}}
	node.Status.DaemonEndpoints.KubeletEndpoint.Port = k.port
	if err := testClient.Status().Update(ctx, node); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec:       corev1.PodSpec{NodeName: kubeletNode, Containers: []corev1.Container{{Name: "main", Image: "main", Stdin: true}}},
	}
	if err := testClient.Create(ctx, pod); err != nil {
		t.Fatal(err)
	}
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "main", Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.Now()}}}}
	if err := testClient.Status().Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
}

func (k *fakeKubelet) logs(w http.ResponseWriter, r *http.Request) {
	_, _ = io.WriteString(w, "the first line\n")
	if r.URL.Query().Get("follow") != "true" {
		return
	}
	_ = http.NewResponseController(w).Flush()
	select {
	case <-k.release:
		_, _ = io.WriteString(w, logLater+"\n")
	case <-r.Context().Done():
	}
}

func (k *fakeKubelet) command(w http.ResponseWriter, r *http.Request, command []string) {
	query := r.URL.Query()
	want := 1
	for _, name := range []string{"input", "output", "error"} {
		if query.Get(name) == "1" {
			want++
		}
	}
	if _, err := httpstream.Handshake(r, w, []string{"v4.channel.k8s.io"}); err != nil {
		return
	}
	streams := make(chan httpstream.Stream, 8)
	connection := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, _ <-chan struct{}) error {
		streams <- stream
		return nil
	})
	if connection == nil {
		return
	}
	defer connection.Close()
	byType := map[string]httpstream.Stream{}
	for len(byType) < want {
		select {
		case stream := <-streams:
			if kind := stream.Headers().Get("streamType"); kind != "resize" {
				byType[kind] = stream
			}
		case <-time.After(10 * time.Second):
			return
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-connection.CloseChan()
		cancel()
	}()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.WaitDelay = time.Second
	if stdin := byType["stdin"]; stdin != nil {
		cmd.Stdin = stdin
	}
	if stdout := byType["stdout"]; stdout != nil {
		cmd.Stdout = stdout
	}
	if stderr := byType["stderr"]; stderr != nil {
		cmd.Stderr = stderr
	}
	status := metav1.Status{Status: metav1.StatusSuccess}
	if err := cmd.Run(); err != nil {
		status = metav1.Status{Status: metav1.StatusFailure, Message: err.Error()}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			status.Reason = "NonZeroExitCode"
			status.Details = &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: "ExitCode", Message: strconv.Itoa(exit.ExitCode())}}}
		}
	}
	for _, name := range []string{"stdout", "stderr"} {
		if stream := byType[name]; stream != nil {
			_ = stream.Close()
		}
	}
	_ = json.NewEncoder(byType["error"]).Encode(status)
	_ = byType["error"].Close()
	select {
	case <-connection.CloseChan():
	case <-time.After(10 * time.Second):
	}
}

func (k *fakeKubelet) portForward(w http.ResponseWriter, r *http.Request) {
	if _, err := httpstream.Handshake(r, w, []string{"portforward.k8s.io"}); err != nil {
		return
	}
	streams := make(chan httpstream.Stream, 8)
	connection := spdy.NewResponseUpgrader().UpgradeResponse(w, r, func(stream httpstream.Stream, _ <-chan struct{}) error {
		streams <- stream
		return nil
	})
	if connection == nil {
		return
	}
	defer connection.Close()
	// Each forwarded connection opens an error stream and then a data stream.
	failures := map[string]httpstream.Stream{}
	for {
		select {
		case <-connection.CloseChan():
			return
		case stream := <-streams:
			id := stream.Headers().Get("requestID")
			if stream.Headers().Get("streamType") == "error" {
				failures[id] = stream
				continue
			}
			go forwardPort(stream, failures[id])
		}
	}
}

func forwardPort(data, failure httpstream.Stream) {
	defer data.Close()
	defer failure.Close()
	target, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", data.Headers().Get("port")))
	if err != nil {
		_, _ = io.WriteString(failure, err.Error())
		return
	}
	defer target.Close()
	go func() { _, _ = io.Copy(target, data) }()
	_, _ = io.Copy(data, target)
}

func mustContain(t *testing.T, what, got, want string) {
	t.Helper()
	if !strings.Contains(got, want) {
		t.Fatalf("%s: %.600q does not contain %q", what, got, want)
	}
}
