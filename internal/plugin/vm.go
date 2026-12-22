package plugin

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/term"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

// escapeKey is Ctrl-]. In a raw terminal every other key goes to the guest,
// Ctrl-C too.
const escapeKey = 0x1d

// writeTimeout ends a console that takes no more input: the blocked write
// keeps the escape key unread, and a raw terminal makes no signal.
var writeTimeout = 30 * time.Second

// keepAlive is well below the silence that the proxy allows a port forward.
var keepAlive = 20 * time.Second

// VMDeps are the outside dependencies of the console commands.
type VMDeps struct {
	Load   func() (*rest.Config, string, error)
	Client func(cfg *rest.Config) (client.Client, error)
	Proxy  func(server string) (*url.URL, error)
	Stdin  io.Reader
	// Raw puts the terminal in raw mode. It returns nil when stdin is not a
	// terminal.
	Raw  func() (restore func(), err error)
	Open func(url string) error
	// Flags are Connection.hintFlags.
	Flags string
	// Conn and Self make the ProxyCommand that runs this plugin again.
	Conn Connection
	Self func() (string, error)
	Run  func(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

func defaultVMDeps(conn Connection, stdin *os.File) VMDeps {
	return VMDeps{Load: conn.load, Client: apiClient, Proxy: proxyOf, Stdin: stdin, Flags: conn.hintFlags(), Conn: conn, Self: os.Executable, Run: runProgram, Raw: func() (func(), error) { return rawTerminal(stdin) }, Open: openURL}
}

func rawTerminal(stdin *os.File) (func(), error) {
	fd := int(stdin.Fd())
	if !term.IsTerminal(fd) {
		return nil, nil
	}
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	restoreOutput := virtualTerminalOutput()
	return func() {
		restoreOutput()
		_ = term.Restore(fd, state)
	}, nil
}

// vmArgs parses the flags wherever they stand and returns the other words.
func vmArgs(flags *flag.FlagSet, args []string, stderr io.Writer) ([]string, bool) {
	flags.SetOutput(stderr)
	var names []string
	for {
		if err := flags.Parse(args); err != nil {
			return nil, false
		}
		args = flags.Args()
		if len(args) == 0 {
			break
		}
		names = append(names, args[0])
		args = args[1:]
	}
	return names, true
}

// vmName parses the flags of a command that takes one VM.
func vmName(flags *flag.FlagSet, args []string, stderr io.Writer) (string, bool) {
	names, ok := vmArgs(flags, args, stderr)
	if !ok {
		return "", false
	}
	if len(names) != 1 {
		fmt.Fprintf(stderr, "usage: %s %s <vm> [-n namespace]\n", program, flags.Name())
		return "", false
	}
	return names[0], true
}

func apiClient(cfg *rest.Config) (client.Client, error) {
	scheme := runtime.NewScheme()
	if err := errors.Join(clientgoscheme.AddToScheme(scheme), bedrockapi.AddToScheme(scheme)); err != nil {
		return nil, err
	}
	return client.New(cfg, client.Options{Scheme: scheme})
}

// runningVM checks with the rights of the user that the VM has a console.
func runningVM(ctx context.Context, c client.Client, namespace, name, flags string) error {
	var vm computev1.VirtualMachine
	err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &vm)
	switch {
	case apierrors.IsNotFound(err):
		return fmt.Errorf("no virtual machine %q in the namespace %s\nList them with kubectl get virtualmachines.compute.cloudyfolks.io -n %s%s, or pass -n", name, namespace, namespace, flags)
	case err != nil:
		return err
	}
	switch vm.Status.Phase {
	case computev1.VMPhaseRunning, computev1.VMPhaseMigrating:
		return nil
	}
	hint := fmt.Sprintf("Wait with kubectl get virtualmachines.compute.cloudyfolks.io %s -n %s -w%s", name, namespace, flags)
	if !vm.Spec.Running {
		hint = fmt.Sprintf(`Start it with kubectl patch virtualmachines.compute.cloudyfolks.io %s -n %s --type merge -p '{"spec":{"running":true}}'%s`, name, namespace, flags)
	}
	return fmt.Errorf("the virtual machine %s/%s is %q and must be Running\n%s", namespace, name, vm.Status.Phase, hint)
}

type vmTarget struct {
	cfg       *rest.Config
	proxy     *url.URL
	namespace string
	name      string
	client    client.Client
	flags     string
}

func (d VMDeps) target(ctx context.Context, name string) (vmTarget, error) {
	cfg, namespace, err := d.Load()
	if err != nil {
		return vmTarget{}, err
	}
	proxy, err := d.Proxy(cfg.Host)
	if err != nil {
		return vmTarget{}, err
	}
	c, err := d.Client(cfg)
	if err != nil {
		return vmTarget{}, err
	}
	if err := runningVM(ctx, c, namespace, name, d.Flags); err != nil {
		return vmTarget{}, err
	}
	return vmTarget{cfg: cfg, proxy: proxy, namespace: namespace, name: name, client: c, flags: d.Flags}, nil
}

func (t vmTarget) dial(ctx context.Context, console string) (*websocket.Conn, error) {
	return dialVM(ctx, t.cfg, t.proxy, t.namespace, t.name, "console/"+console, nil, t.flags)
}

func console(ctx context.Context, deps VMDeps, args []string, stdout, stderr io.Writer) int {
	name, ok := vmName(flag.NewFlagSet("console", flag.ContinueOnError), args, stderr)
	if !ok {
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := runConsole(ctx, deps, name, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func runConsole(ctx context.Context, deps VMDeps, name string, stdout, stderr io.Writer) error {
	target, err := deps.target(ctx, name)
	if err != nil {
		return err
	}
	conn, err := target.dial(ctx, "serial")
	if err != nil {
		return err
	}
	defer closeSocket(conn)
	restore, err := deps.Raw()
	if err != nil {
		return err
	}
	escape := restore != nil
	if escape {
		fmt.Fprintf(stderr, "serial console of %s/%s. Press Enter for a prompt, Ctrl-] to leave.\r\n", target.namespace, target.name)
		defer func() {
			restore()
			fmt.Fprintln(stderr)
		}()
	}
	return pipeSerial(ctx, conn, deps.Stdin, stdout, escape)
}

// pipeSerial copies between the terminal and the console until the user
// leaves (escape or a signal) or the console closes.
func pipeSerial(ctx context.Context, conn *websocket.Conn, in io.Reader, out io.Writer, escape bool) error {
	closed := make(chan error, 1)
	go func() {
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				closed <- err
				return
			}
			if _, err := out.Write(data); err != nil {
				closed <- err
				return
			}
		}
	}()
	left := make(chan struct{})
	stuck := make(chan error, 1)
	go func() {
		buffer := make([]byte, 1024)
		for {
			n, err := in.Read(buffer)
			data := buffer[:n]
			leave := false
			if i := bytes.IndexByte(data, escapeKey); escape && i >= 0 {
				data, leave = data[:i], true
			}
			if len(data) > 0 {
				_ = conn.SetWriteDeadline(time.Now().Add(writeTimeout))
				if werr := conn.WriteMessage(websocket.BinaryMessage, data); werr != nil {
					// ErrCloseSent is a console that closed: the reader
					// reports it.
					if !errors.Is(werr, websocket.ErrCloseSent) {
						stuck <- werr
					}
					return
				}
			}
			if leave {
				close(left)
				return
			}
			// The end of a piped input leaves the output open.
			if err != nil {
				return
			}
		}
	}()
	select {
	case <-ctx.Done():
		return nil
	case <-left:
		return nil
	case err := <-stuck:
		return fmt.Errorf("the console takes no input: %w\nCheck the connection and the virtual machine, then run the command again", err)
	case err := <-closed:
		if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
			return nil
		}
		return fmt.Errorf("the console closed: %w\nRun the command again; a second client on the same console ends the first", err)
	}
}

func closeSocket(conn *websocket.Conn) {
	_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
	_ = conn.Close()
}

func vnc(ctx context.Context, deps VMDeps, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("vnc", flag.ContinueOnError)
	open := flags.Bool("open", false, "open the VNC viewer of the desktop")
	name, ok := vmName(flags, args, stderr)
	if !ok {
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := runVNC(ctx, deps, name, *open, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

// mayUse asks now what the proxy asks at each connection, so a missing right
// shows here and not in the program that connects.
func mayUse(ctx context.Context, target vmTarget, subresource string) error {
	review := &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{
		Namespace: target.namespace, Name: target.name, Verb: "get", Group: computev1.GroupVersion.Group, Resource: "virtualmachines", Subresource: subresource,
	}}}
	if err := target.client.Create(ctx, review); err != nil {
		return err
	}
	if !review.Status.Allowed {
		return fmt.Errorf("you need get on virtualmachines/%s in the namespace %s: ask for the role editor or owner of the project", subresource, target.namespace)
	}
	return nil
}

func runVNC(ctx context.Context, deps VMDeps, name string, open bool, stdout, stderr io.Writer) error {
	target, err := deps.target(ctx, name)
	if err != nil {
		return err
	}
	if err := mayUse(ctx, target, "console/vnc"); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	address := listener.Addr().String()
	fmt.Fprintf(stdout, "VNC of %s/%s on %s\nConnect one VNC viewer to it. The port asks for no password: until your viewer connects, other users of this machine can connect instead.\nThe command ends when the viewer disconnects. Ctrl-C ends it too.\n", target.namespace, target.name, address)
	if open {
		if err := deps.Open("vnc://" + address); err != nil {
			fmt.Fprintf(stderr, "open the viewer: %v\nStart a viewer and connect it to %s\n", err, address)
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	viewer, err := listener.Accept()
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer viewer.Close()
	// The port has no password: it takes one viewer, as virtctl vnc does.
	_ = listener.Close()
	conn, err := target.dial(ctx, "vnc")
	if err != nil {
		return err
	}
	if err := pipeStream(ctx, conn, viewer, viewer, false); err != nil {
		return fmt.Errorf("the console closed: %w\nRun the command again to connect a viewer", err)
	}
	return nil
}

// pipeStream copies a byte stream over conn until either side ends. The end
// of in ends it too, except for a port forward: there it ends only what is
// sent, and the answer still comes. The error says why conn ended first.
func pipeStream(ctx context.Context, conn *websocket.Conn, in io.Reader, out io.Writer, forward bool) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		defer cancel(nil)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				cancel(consoleEnded{err})
				return
			}
			if _, err := out.Write(data); err != nil {
				return
			}
		}
	}()
	if forward {
		go sayAlive(ctx, conn)
	}
	go func() {
		buffer := make([]byte, 32<<10)
		for {
			n, err := in.Read(buffer)
			if n > 0 {
				if werr := conn.WriteMessage(websocket.BinaryMessage, buffer[:n]); werr != nil {
					cancel(nil)
					return
				}
			}
			if err != nil {
				// An empty text message tells the proxy that no more follows.
				if !forward || !errors.Is(err, io.EOF) || conn.WriteMessage(websocket.TextMessage, nil) != nil {
					cancel(nil)
				}
				return
			}
		}
	}()
	<-ctx.Done()
	closeSocket(conn)
	var ended consoleEnded
	if !errors.As(context.Cause(ctx), &ended) || websocket.IsCloseError(ended.error, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		return nil
	}
	return ended.error
}

// sayAlive sends the proxy a pong now and then. The proxy drops a client that
// it does not hear, and this one answers no ping while its output takes nothing.
func sayAlive(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// A deadline that passes in the middle of a write breaks conn.
			_ = conn.WriteControl(websocket.PongMessage, nil, time.Time{})
		}
	}
}

type consoleEnded struct{ error }
