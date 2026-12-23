package plugin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

// consoleProxy is a proxy that echoes each frame of a console after a
// greeting, and refuses with status when it is not 0.
func consoleProxy(t *testing.T, status int, paths *[]string) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*paths = append(*paths, r.Header.Get("Authorization")+" "+strings.TrimSuffix(r.URL.Path+"?"+r.URL.RawQuery, "?"))
		if status != 0 {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"error":"forbidden"}`))
			return
		}
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("hello "))
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			_ = conn.WriteMessage(kind, data)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// signedIn is the rest.Config of a kubeconfig of "kubectl bedrock login":
// an exec plugin that prints the token, with the CA of the platform.
func signedIn(t *testing.T, proxy *httptest.Server) *rest.Config {
	t.Helper()
	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "kubectl-bedrock")
	credential := `{"apiVersion":"client.authentication.k8s.io/v1","kind":"ExecCredential","status":{"token":"tok"}}`
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '"+credential+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &rest.Config{Host: "https://api.cloud.test:6443", ExecProvider: &clientcmdapi.ExecConfig{
		APIVersion: "client.authentication.k8s.io/v1", Command: script, Args: []string{"login", "--ca-file", caFile}, InteractiveMode: clientcmdapi.NeverExecInteractiveMode,
	}}
}

func vmClient(t *testing.T, phase string, running, allowed bool) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := authorizationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	vm := &computev1.VirtualMachine{ObjectMeta: metav1.ObjectMeta{Namespace: "web", Name: "web-1"}, Spec: computev1.VirtualMachineSpec{Running: running}, Status: computev1.VirtualMachineStatus{Phase: phase}}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(vm).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if review, ok := obj.(*authorizationv1.SelfSubjectAccessReview); ok {
				review.Status.Allowed = allowed
				return nil
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
}

type terminal struct{ raw, restored atomic.Bool }

func vmDeps(cfg *rest.Config, c client.Client, proxy *httptest.Server, stdin io.Reader, tty *terminal) VMDeps {
	return VMDeps{
		Load:   func() (*rest.Config, string, error) { return cfg, "web", nil },
		Client: func(*rest.Config) (client.Client, error) { return c, nil },
		Proxy:  func(string) (*url.URL, error) { return url.Parse(proxy.URL) },
		Stdin:  stdin,
		Raw: func() (func(), error) {
			tty.raw.Store(true)
			return func() { tty.restored.Store(true) }, nil
		},
		Open: func(string) error { return nil },
	}
}

// screen collects what a console wrote and closes seen when it holds want.
type screen struct {
	buffer bytes.Buffer
	want   string
	seen   chan struct{}
	done   bool
}

func (s *screen) Write(p []byte) (int, error) {
	s.buffer.Write(p)
	if !s.done && strings.Contains(s.buffer.String(), s.want) {
		s.done = true
		close(s.seen)
	}
	return len(p), nil
}

func TestConsoleCopiesUntilTheEscapeKeyAndRestoresTheTerminal(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	stdin, keys := io.Pipe()
	defer keys.Close()
	out := &screen{want: "hello ls\x03", seen: make(chan struct{})}
	tty := &terminal{}
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, stdin, tty)
	go func() {
		_, _ = keys.Write([]byte("ls\x03"))
		<-out.seen
		_, _ = keys.Write([]byte{escapeKey})
	}()
	var stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if code := console(ctx, deps, []string{"web-1"}, out, &stderr); code != 0 || ctx.Err() != nil {
		t.Fatalf("code %d, %v, stderr %q", code, ctx.Err(), stderr.String())
	}
	if !tty.restored.Load() {
		t.Fatal("the terminal must be restored")
	}
	want := "Bearer tok /apis/compute.cloudyfolks.io/v1alpha1/namespaces/web/virtualmachines/web-1/console/serial"
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("requests %q", paths)
	}
}

func TestConsoleRestoresTheTerminalOnASignal(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	stdin, keys := io.Pipe()
	defer keys.Close()
	out := &screen{want: "hello", seen: make(chan struct{})}
	tty := &terminal{}
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, stdin, tty)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-out.seen
		cancel()
	}()
	if code := console(ctx, deps, []string{"web-1"}, out, io.Discard); code != 0 || !tty.restored.Load() {
		t.Fatalf("code %d restored %v", code, tty.restored.Load())
	}
}

func TestConsoleEndsOnAnInterruptDuringTheConnect(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(arrived)
		<-release
	}))
	t.Cleanup(proxy.Close)
	t.Cleanup(func() { close(release) })
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, strings.NewReader(""), &terminal{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-arrived
		cancel()
	}()
	var stderr bytes.Buffer
	start := time.Now()
	code := console(ctx, deps, []string{"web-1"}, io.Discard, &stderr)
	if took := time.Since(start); code != 1 || took > 10*time.Second || !strings.HasPrefix(stderr.String(), "interrupted") {
		t.Fatalf("code %d after %s, stderr %q", code, took, stderr.String())
	}
}

type endlessInput struct{}

func (endlessInput) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 'a'
	}
	return len(p), nil
}

// A console that reads nothing blocks the write, and with it the escape key.
func TestConsoleEndsWhenTheInputIsNotTaken(t *testing.T) {
	release := make(chan struct{})
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		<-release
	}))
	t.Cleanup(proxy.Close)
	t.Cleanup(func() { close(release) })
	defer func(before time.Duration) { writeTimeout = before }(writeTimeout)
	writeTimeout = time.Second
	tty := &terminal{}
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, endlessInput{}, tty)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var stderr bytes.Buffer
	code := console(ctx, deps, []string{"web-1"}, io.Discard, &stderr)
	if code != 1 || ctx.Err() != nil || !strings.Contains(stderr.String(), "takes no input") || !tty.restored.Load() {
		t.Fatalf("code %d, %v, restored %v, stderr %q", code, ctx.Err(), tty.restored.Load(), stderr.String())
	}
}

func TestConsoleSaysWhatToDo(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  int
		phase   string
		running bool
		args    []string
		want    string
	}{
		{"forbidden", http.StatusForbidden, "Running", true, []string{"web-1"}, "You need get on virtualmachines/console/serial in the namespace web"},
		{"unknown VM", 0, "Running", true, []string{"web-2"}, "List them with kubectl get virtualmachines.compute.cloudyfolks.io -n web"},
		{"stopped VM", 0, "Stopped", false, []string{"web-1"}, `-p '{"spec":{"running":true}}'`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var paths []string
			proxy := consoleProxy(t, c.status, &paths)
			tty := &terminal{}
			deps := vmDeps(signedIn(t, proxy), vmClient(t, c.phase, c.running, true), proxy, strings.NewReader(""), tty)
			var stderr bytes.Buffer
			if code := console(context.Background(), deps, c.args, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), c.want) {
				t.Fatalf("code %d stderr %q", code, stderr.String())
			}
			if tty.raw.Load() {
				t.Fatal("the terminal must stay as it is when nothing opens")
			}
		})
	}
}

// A suggested command must not reach another cluster than the one that the
// user named.
func TestHintsKeepTheClusterFlags(t *testing.T) {
	flags := Connection{Context: "other", Kubeconfig: "/tmp/my config", Namespace: "web"}.hintFlags()
	const want = " --context other --kubeconfig '/tmp/my config'"
	if flags != want {
		t.Fatalf("flags %q", flags)
	}
	for _, c := range []struct {
		status  int
		running bool
		phase   string
		vm      string
	}{{0, false, "Stopped", "web-1"}, {0, true, "Scheduling", "web-1"}, {0, true, "Running", "web-2"}, {http.StatusNotFound, true, "Running", "web-1"}} {
		var paths []string
		proxy := consoleProxy(t, c.status, &paths)
		deps := vmDeps(signedIn(t, proxy), vmClient(t, c.phase, c.running, true), proxy, strings.NewReader(""), &terminal{})
		deps.Flags = flags
		var stderr bytes.Buffer
		if code := console(context.Background(), deps, []string{c.vm}, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), want) {
			t.Errorf("%+v: code %d stderr %q", c, code, stderr.String())
		}
	}
	if got := nodeCommand(Connection{Context: "other"}, nil).command.Flags; got != " --context other" {
		t.Errorf("node command flags %q", got)
	}
}

func TestVNCServesALocalPortAndOpensAViewerOnlyWithTheFlag(t *testing.T) {
	for _, args := range [][]string{{"web-1"}, {"web-1", "--open"}} {
		var paths []string
		proxy := consoleProxy(t, 0, &paths)
		deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, nil, &terminal{})
		var opened atomic.Value
		opened.Store("")
		deps.Open = func(url string) error { opened.Store(url); return nil }
		reader, writer := io.Pipe()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		done := make(chan int, 1)
		var stderr bytes.Buffer
		go func() {
			done <- vnc(ctx, deps, args, writer, &stderr)
			writer.Close()
		}()
		lines := bufio.NewReader(reader)
		first, err := lines.ReadString('\n')
		if err != nil {
			t.Fatalf("%v: %q", err, stderr.String())
		}
		address := strings.TrimSpace(first[strings.LastIndex(first, " ")+1:])
		go func() { _, _ = io.Copy(io.Discard, lines) }()
		viewer, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(address, "127.0.0.1:") {
			t.Fatalf("the port must be local only: %s", address)
		}
		if _, err := viewer.Write([]byte("RFB")); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len("hello RFB"))
		if _, err := io.ReadFull(viewer, got); err != nil || string(got) != "hello RFB" {
			t.Fatalf("viewer read %q: %v", got, err)
		}
		cancel()
		if code := <-done; code != 0 {
			t.Fatalf("code %d stderr %q", code, stderr.String())
		}
		if _, err := viewer.Read(got); err == nil {
			t.Fatal("the viewer connection must end with the command")
		}
		_ = viewer.Close()
		want := ""
		if len(args) == 2 {
			want = "vnc://" + address
		}
		if opened.Load() != want {
			t.Fatalf("args %v opened %q", args, opened.Load())
		}
		if len(paths) != 1 || !strings.HasSuffix(paths[0], "/virtualmachines/web-1/console/vnc") {
			t.Fatalf("requests %q", paths)
		}
	}
}

// The port has no password, so it serves one viewer and then ends.
func TestVNCServesOneViewer(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, nil, &terminal{})
	reader, writer := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan int, 1)
	var stderr bytes.Buffer
	go func() {
		done <- vnc(ctx, deps, []string{"web-1"}, writer, &stderr)
		writer.Close()
	}()
	lines := bufio.NewReader(reader)
	first, err := lines.ReadString('\n')
	if err != nil {
		t.Fatalf("%v: %q", err, stderr.String())
	}
	address := strings.TrimSpace(first[strings.LastIndex(first, " ")+1:])
	warning := make(chan string, 1)
	go func() {
		rest, _ := io.ReadAll(lines)
		warning <- string(rest)
	}()
	viewer, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("hello "))
	if _, err := io.ReadFull(viewer, got); err != nil {
		t.Fatal(err)
	}
	if second, err := net.Dial("tcp", address); err == nil {
		_ = second.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, _ := second.Read(got); n > 0 {
			t.Fatalf("a second viewer got %q", got[:n])
		}
		_ = second.Close()
	}
	_ = viewer.Close()
	if code := <-done; code != 0 || ctx.Err() != nil {
		t.Fatalf("code %d, %v, stderr %q", code, ctx.Err(), stderr.String())
	}
	if text := <-warning; !strings.Contains(text, "no password") {
		t.Fatalf("output %q", text)
	}
	if len(paths) != 1 {
		t.Fatalf("requests %q", paths)
	}
}

func TestVNCSaysWhenTheConsoleIsCut(t *testing.T) {
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil); err == nil {
			_ = conn.Close()
		}
	}))
	t.Cleanup(proxy.Close)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, nil, &terminal{})
	reader, writer := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan int, 1)
	var stderr bytes.Buffer
	go func() {
		done <- vnc(ctx, deps, []string{"web-1"}, writer, &stderr)
		writer.Close()
	}()
	lines := bufio.NewReader(reader)
	first, err := lines.ReadString('\n')
	if err != nil {
		t.Fatalf("%v: %q", err, stderr.String())
	}
	go func() { _, _ = io.Copy(io.Discard, lines) }()
	viewer, err := net.Dial("tcp", strings.TrimSpace(first[strings.LastIndex(first, " ")+1:]))
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	if code := <-done; code != 1 || !strings.Contains(stderr.String(), "the console closed") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

func TestVNCNeedsTheRightBeforeItOpensAPort(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, false), proxy, nil, &terminal{})
	var stdout, stderr bytes.Buffer
	if code := vnc(context.Background(), deps, []string{"web-1"}, &stdout, &stderr); code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "virtualmachines/console/vnc") {
		t.Fatalf("code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
	}
}

// The downloaded kubeconfig names no CA file: the CA is in its cluster.
func TestConsoleTLSTrustsTheCAOfTheKubeconfig(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	file := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(file, ca, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]*rest.Config{
		"data": {TLSClientConfig: rest.TLSClientConfig{CAData: ca}},
		"file": {TLSClientConfig: rest.TLSClientConfig{CAFile: file}},
	} {
		config, err := proxyTLS(cfg)
		if err != nil {
			t.Fatal(err)
		}
		response, err := (&http.Client{Transport: &http.Transport{TLSClientConfig: config}}).Get(server.URL)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		response.Body.Close()
	}
}

func TestProxyOfTheKubeconfigServer(t *testing.T) {
	got, err := proxyOf("https://api.cloud.test:6443")
	if err != nil || got.String() != "https://api.cloud.test" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := proxyOf("https://10.0.0.10:6443"); err == nil || !strings.Contains(err.Error(), "kubectl bedrock login") {
		t.Fatalf("err %v", err)
	}
}

func TestAClientCertificateGetsNoConsole(t *testing.T) {
	if _, err := bearerOf(context.Background(), &rest.Config{Host: "https://api.cloud.test:6443"}); err == nil || !strings.Contains(err.Error(), "token sign-in") {
		t.Fatalf("err %v", err)
	}
}

func TestConnectionFlagsAsInKubectl(t *testing.T) {
	for _, args := range [][]string{
		{"-n", "web", "console", "web-1", "--context", "c", "--kubeconfig=/k"},
		{"console", "-nweb", "web-1", "--context=c", "--kubeconfig", "/k"},
		{"console", "web-1", "-n=web", "--context", "c", "--kubeconfig=/k"},
		{"--namespace", "web", "--context", "c", "console", "--kubeconfig=/k", "web-1"},
		{"console", "web-1", "-namespace", "web", "-context", "c", "-kubeconfig", "/k"},
		{"console", "web-1", "-namespace=web", "-context=c", "-kubeconfig=/k"},
	} {
		conn, rest, err := connectionFlags(args)
		if err != nil || conn != (Connection{Kubeconfig: "/k", Context: "c", Namespace: "web"}) || strings.Join(rest, " ") != "console web-1" {
			t.Errorf("%v: %+v %v %v", args, conn, rest, err)
		}
	}
	if _, _, err := connectionFlags([]string{"console", "-n"}); err == nil {
		t.Error("a flag without its value must fail")
	}
}

// The namespace and the context come from the kubeconfig, as in kubectl.
func TestLoadReadsTheNamespaceOfTheContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	config := "apiVersion: v1\nkind: Config\ncurrent-context: a\nclusters: [{name: c, cluster: {server: \"https://api.cloud.test:6443\"}}]\nusers: [{name: u, user: {token: t}}]\ncontexts:\n- {name: a, context: {cluster: c, user: u, namespace: one}}\n- {name: b, context: {cluster: c, user: u, namespace: two}}\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	for conn, want := range map[Connection]string{{Kubeconfig: path}: "one", {Kubeconfig: path, Context: "b"}: "two", {Kubeconfig: path, Namespace: "three"}: "three"} {
		if _, got, err := conn.load(); err != nil || got != want {
			t.Errorf("%+v: %q %v", conn, got, err)
		}
	}
}
