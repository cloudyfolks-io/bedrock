package plugin

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const forwardPath = "Bearer tok /apis/compute.cloudyfolks.io/v1alpha1/namespaces/web/virtualmachines/web-1/portforward?port="

func ended(t *testing.T, code <-chan int) int {
	t.Helper()
	select {
	case got := <-code:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("the command goes on")
		return 0
	}
}

// The end of a piped input leaves the output open: the answer can come later.
func TestPortForwardStdioCopiesToThePortOfTheVM(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, strings.NewReader("abc"), &terminal{})
	out := &screen{want: "hello abc", seen: make(chan struct{})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- portForward(ctx, deps, []string{"--stdio", "web-1", "22"}, out, &stderr)
	}()
	select {
	case <-out.seen:
	case got := <-code:
		t.Fatalf("code %d stderr %q", got, stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatal("no echo")
	}
	cancel()
	if got := ended(t, code); got != 0 || out.buffer.String() != "hello abc" {
		t.Fatalf("code %d out %q stderr %q", got, out.buffer.String(), stderr.String())
	}
	if !slices.Equal(paths, []string{forwardPath + "22"}) {
		t.Fatalf("paths %q", paths)
	}
}

func TestPortForwardListensOnALocalPortForManyConnections(t *testing.T) {
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, nil, &terminal{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- portForward(ctx, deps, []string{"web-1", "0:5432"}, writer, &stderr)
		_ = writer.Close()
	}()
	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatalf("%v %q", err, stderr.String())
	}
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	fields := strings.Fields(line)
	address := fields[1]
	if !strings.HasPrefix(address, "127.0.0.1:") || !strings.Contains(line, "port 5432 of web/web-1") {
		t.Fatalf("line %q", line)
	}
	var open []net.Conn
	for _, text := range []string{"one", "two"} {
		conn, err := net.Dial("tcp", address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		open = append(open, conn)
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := conn.Write([]byte(text)); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len("hello ")+len(text))
		if _, err := io.ReadFull(conn, got); err != nil || string(got) != "hello "+text {
			t.Fatalf("%q %v %s", got, err, stderr.String())
		}
	}
	cancel()
	if got := ended(t, code); got != 0 {
		t.Fatalf("code %d stderr %q", got, stderr.String())
	}
	if _, err := open[0].Read(make([]byte, 1)); err == nil {
		t.Fatal("the connections end with the command")
	}
	if !slices.Equal(paths, []string{forwardPath + "5432", forwardPath + "5432"}) {
		t.Fatalf("paths %q", paths)
	}
}

func TestPortForwardSaysWhatToDo(t *testing.T) {
	for _, c := range []struct {
		name    string
		status  int
		allowed bool
		args    []string
		code    int
		want    string
	}{
		{"no port", 0, true, []string{"web-1"}, 2, "usage: kubectl bedrock port-forward"},
		{"not a port", 0, true, []string{"web-1", "ssh"}, 2, "usage: kubectl bedrock port-forward"},
		{"port 0", 0, true, []string{"--stdio", "web-1", "0"}, 2, "usage: kubectl bedrock port-forward"},
		{"too high", 0, true, []string{"web-1", "8080:70000"}, 2, "usage: kubectl bedrock port-forward"},
		{"no right", 0, false, []string{"web-1", "0:22"}, 1, "you need get on virtualmachines/portforward in the namespace web"},
		{"refused", http.StatusForbidden, true, []string{"--stdio", "web-1", "22"}, 1, "port forward to web/web-1 refused: 403 forbidden\nYou need get on virtualmachines/portforward in the namespace web"},
		{"unknown VM", 0, true, []string{"web-2", "22"}, 1, "no virtual machine"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var paths []string
			proxy := consoleProxy(t, c.status, &paths)
			deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, c.allowed), proxy, strings.NewReader(""), &terminal{})
			var stdout, stderr bytes.Buffer
			if code := portForward(context.Background(), deps, c.args, &stdout, &stderr); code != c.code || !strings.Contains(stderr.String(), c.want) || stdout.Len() != 0 {
				t.Fatalf("code %d stdout %q stderr %q", code, stdout.String(), stderr.String())
			}
		})
	}
}

type launched struct {
	name string
	args []string
}

func sshDeps(t *testing.T, allowed bool, exit int, seen *[]launched) VMDeps {
	t.Helper()
	var paths []string
	proxy := consoleProxy(t, 0, &paths)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, allowed), proxy, strings.NewReader(""), &terminal{})
	deps.Conn = Connection{Context: "other", Kubeconfig: "/tmp/100%/my config", Namespace: "web"}
	deps.Self = func() (string, error) { return "/opt/my tools/kubectl-bedrock", nil }
	deps.Run = func(name string, args []string, _ io.Reader, _, _ io.Writer) (int, error) {
		*seen = append(*seen, launched{name, args})
		return exit, nil
	}
	return deps
}

func TestSSHRunsTheSystemSSHThroughThePlugin(t *testing.T) {
	var seen []launched
	deps := sshDeps(t, true, 7, &seen)
	var stderr bytes.Buffer
	code := sshCommand(context.Background(), deps, []string{"dana@web-1", "-p", "2222", "-i", "/home/dana/k"}, []string{"-v", "ls", "-l"}, io.Discard, &stderr)
	if code != 7 || len(seen) != 1 {
		t.Fatalf("code %d, ran %v, stderr %q", code, seen, stderr.String())
	}
	want := []string{
		"-o", `ProxyCommand='/opt/my tools/kubectl-bedrock' port-forward --stdio --context other --kubeconfig '/tmp/100%%/my config' -n web web-1 %p`,
		"-o", "HostKeyAlias=web-1.web.bedrock",
		"-o", "ControlPath=none",
		"-p", "2222", "-i", "/home/dana/k",
		"dana@web-1.web.bedrock", "-v", "ls", "-l",
	}
	if seen[0].name != "ssh" || !slices.Equal(seen[0].args, want) {
		t.Fatalf("%s %q", seen[0].name, seen[0].args)
	}
}

func TestSSHLeavesThePortAndKeyToTheSSHConfig(t *testing.T) {
	var seen []launched
	deps := sshDeps(t, true, 0, &seen)
	if code := sshCommand(context.Background(), deps, []string{"web-1"}, nil, io.Discard, io.Discard); code != 0 {
		t.Fatalf("code %d", code)
	}
	args := seen[0].args
	if slices.Contains(args, "-p") || slices.Contains(args, "-i") || args[len(args)-1] != "web-1.web.bedrock" {
		t.Fatalf("%q", args)
	}
}

func TestSSHChecksBeforeItStarts(t *testing.T) {
	for _, c := range []struct {
		args    []string
		allowed bool
		code    int
		want    string
	}{
		{nil, true, 2, "usage: kubectl bedrock ssh"},
		{[]string{"web-1", "ls"}, true, 2, "after --"},
		{[]string{"-p", "70000", "web-1"}, true, 2, "usage: kubectl bedrock ssh"},
		{[]string{"-oProxyCommand=x@web-1"}, true, 2, "flag provided but not defined"},
		{[]string{"dana@"}, true, 2, "usage: kubectl bedrock ssh"},
		{[]string{"web-1"}, false, 1, "virtualmachines/portforward"},
		{[]string{"web-2"}, true, 1, "no virtual machine"},
	} {
		var seen []launched
		deps := sshDeps(t, c.allowed, 0, &seen)
		var stderr bytes.Buffer
		if code := sshCommand(context.Background(), deps, c.args, nil, io.Discard, &stderr); code != c.code || !strings.Contains(stderr.String(), c.want) || len(seen) != 0 {
			t.Errorf("%q: code %d ran %v stderr %q", c.args, code, seen, stderr.String())
		}
	}
}

func TestSSHSaysThatItNeedsOpenSSH(t *testing.T) {
	var seen []launched
	deps := sshDeps(t, true, 0, &seen)
	deps.Run = func(string, []string, io.Reader, io.Writer, io.Writer) (int, error) {
		return 0, errors.New(`exec: "ssh": executable file not found in $PATH`)
	}
	var stderr bytes.Buffer
	if code := sshCommand(context.Background(), deps, []string{"web-1"}, nil, io.Discard, &stderr); code != 1 || !strings.Contains(stderr.String(), "OpenSSH") {
		t.Fatalf("code %d stderr %q", code, stderr.String())
	}
}

func TestRunProgramReturnsItsExitCode(t *testing.T) {
	var out bytes.Buffer
	code, err := runProgram("sh", []string{"-c", "cat; exit 3"}, strings.NewReader("in"), &out, io.Discard)
	if err != nil || code != 3 || out.String() != "in" {
		t.Fatalf("%d %v %q", code, err, out.String())
	}
}

func TestProxyCommandWordsOnWindowsUseDoubleQuotes(t *testing.T) {
	if got := proxyWord(`C:\Program Files\kubectl-bedrock.exe`, "windows"); got != `"C:\Program Files\kubectl-bedrock.exe"` {
		t.Fatalf("%s", got)
	}
}

// What follows "--" is for ssh: -n there is not a namespace.
func TestCommandLineKeepsWhatFollowsTheDashes(t *testing.T) {
	conn, args, tail, err := commandLine([]string{"ssh", "-n", "web", "web-1", "--", "-n", "--", "x"})
	if err != nil || conn.Namespace != "web" || !slices.Equal(args, []string{"ssh", "web-1"}) || !slices.Equal(tail, []string{"-n", "--", "x"}) {
		t.Fatalf("%+v %q %q %v", conn, args, tail, err)
	}
}

// halfProxy answers only after the client says that it sends no more.
func halfProxy(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		var request []byte
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind == websocket.TextMessage && len(data) == 0 {
				break
			}
			request = append(request, data...)
		}
		_ = conn.WriteMessage(websocket.BinaryMessage, append([]byte("got "), request...))
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		for err == nil {
			_, _, err = conn.ReadMessage()
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPortForwardStdioSaysThatItsInputEnded(t *testing.T) {
	proxy := halfProxy(t)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, strings.NewReader("request"), &terminal{})
	var stdout, stderr bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- portForward(context.Background(), deps, []string{"--stdio", "web-1", "22"}, &stdout, &stderr)
	}()
	if got := ended(t, code); got != 0 || stdout.String() != "got request" {
		t.Fatalf("code %d out %q stderr %q", got, stdout.String(), stderr.String())
	}
}

// nc -N and some backup protocols end their half to say that the request is whole.
func TestPortForwardKeepsTheAnswerForAClientThatEndedItsHalf(t *testing.T) {
	proxy := halfProxy(t)
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, nil, &terminal{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reader, writer := io.Pipe()
	defer reader.Close()
	var stderr bytes.Buffer
	code := make(chan int, 1)
	go func() {
		code <- portForward(ctx, deps, []string{"web-1", "0:5432"}, writer, &stderr)
		_ = writer.Close()
	}()
	line, err := bufio.NewReader(reader).ReadString('\n')
	if err != nil {
		t.Fatalf("%v %q", err, stderr.String())
	}
	go func() { _, _ = io.Copy(io.Discard, reader) }()
	conn, err := net.Dial("tcp", strings.Fields(line)[1])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	answer, err := io.ReadAll(conn)
	if err != nil || string(answer) != "got request" {
		t.Fatalf("answer %q %v %s", answer, err, stderr.String())
	}
	cancel()
	if got := ended(t, code); got != 0 {
		t.Fatalf("code %d stderr %q", got, stderr.String())
	}
}

// stuck is an output that takes nothing until it is let go.
type stuck struct{ released chan struct{} }

func (s stuck) Write(p []byte) (int, error) {
	<-s.released
	return len(p), nil
}

func TestPortForwardTellsTheProxyThatItIsThereWhileItsOutputTakesNothing(t *testing.T) {
	previous := keepAlive
	keepAlive = 20 * time.Millisecond
	t.Cleanup(func() { keepAlive = previous })
	pongs := make(chan struct{}, 16)
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetPongHandler(func(string) error {
			select {
			case pongs <- struct{}{}:
			default:
			}
			return nil
		})
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("hello"))
		for err == nil {
			_, _, err = conn.ReadMessage()
		}
	}))
	t.Cleanup(proxy.Close)
	input, open := io.Pipe()
	defer open.Close()
	out := stuck{released: make(chan struct{})}
	deps := vmDeps(signedIn(t, proxy), vmClient(t, "Running", true, true), proxy, input, &terminal{})
	ctx, cancel := context.WithCancel(context.Background())
	code := make(chan int, 1)
	go func() {
		code <- portForward(ctx, deps, []string{"--stdio", "web-1", "22"}, out, io.Discard)
	}()
	for range 3 {
		select {
		case <-pongs:
		case <-time.After(10 * time.Second):
			t.Fatal("the proxy hears nothing")
		}
	}
	close(out.released)
	cancel()
	if got := ended(t, code); got != 0 {
		t.Fatalf("code %d", got)
	}
}
