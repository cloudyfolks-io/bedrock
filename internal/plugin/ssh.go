package plugin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/gorilla/websocket"
)

const (
	portForwardUsage = "usage: " + program + " port-forward <vm> [local:]remote [-n namespace]\n       " + program + " port-forward --stdio <vm> <port> [-n namespace]"
	sshUsage         = "usage: " + program + " ssh [user@]<vm> [-n namespace] [-p port] [-i key] [-- ssh args]"
)

func tcpPort(value string) (int, bool) {
	port, err := strconv.Atoi(value)
	return port, err == nil && port > 0 && port <= 65535
}

// localAndRemote reads [local:]remote. Local port 0 takes a free one.
func localAndRemote(value string) (int, int, bool) {
	first, second, both := strings.Cut(value, ":")
	if !both {
		remote, ok := tcpPort(first)
		return remote, remote, ok
	}
	remote, ok := tcpPort(second)
	if first == "0" {
		return 0, remote, ok
	}
	local, localOK := tcpPort(first)
	return local, remote, ok && localOK
}

func (t vmTarget) dialPort(ctx context.Context, port int) (*websocket.Conn, error) {
	return dialVM(ctx, t.cfg, t.proxy, t.namespace, t.name, portForwardSubresource, url.Values{"port": {strconv.Itoa(port)}}, t.flags)
}

func portForward(ctx context.Context, deps VMDeps, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("port-forward", flag.ContinueOnError)
	stdio := flags.Bool("stdio", false, "carry one connection over stdin and stdout, for the ProxyCommand of ssh")
	words, ok := vmArgs(flags, args, stderr)
	if !ok {
		return 2
	}
	if len(words) != 2 {
		fmt.Fprintln(stderr, portForwardUsage)
		return 2
	}
	var local, remote int
	if *stdio {
		remote, ok = tcpPort(words[1])
	} else {
		local, remote, ok = localAndRemote(words[1])
	}
	if !ok {
		fmt.Fprintln(stderr, portForwardUsage)
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	var err error
	if *stdio {
		err = forwardStdio(ctx, deps, words[0], remote, stdout)
	} else {
		err = forwardLocal(ctx, deps, words[0], local, remote, stdout, stderr)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func forwardStdio(ctx context.Context, deps VMDeps, name string, remote int, stdout io.Writer) error {
	target, err := deps.target(ctx, name)
	if err != nil {
		return err
	}
	conn, err := target.dialPort(ctx, remote)
	if err != nil {
		return err
	}
	// The end of a piped input leaves the output open.
	if err := pipeStream(ctx, conn, deps.Stdin, stdout, false); err != nil {
		return fmt.Errorf("the port forward closed: %w", err)
	}
	return nil
}

func forwardLocal(ctx context.Context, deps VMDeps, name string, local, remote int, stdout, stderr io.Writer) error {
	target, err := deps.target(ctx, name)
	if err != nil {
		return err
	}
	if err := mayUse(ctx, target, portForwardSubresource); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(local)))
	if err != nil {
		return fmt.Errorf("%w\nPick another local port: %s port-forward %s <local>:%d", err, program, name, remote)
	}
	defer listener.Close()
	fmt.Fprintf(stdout, "forwarding %s to port %d of %s/%s\nEach connection to it opens one to the virtual machine. Other users of this machine can connect too. Ctrl-C ends the command.\n", listener.Addr(), remote, target.namespace, target.name)
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	var connections sync.WaitGroup
	defer connections.Wait()
	var printing sync.Mutex
	report := func(err error) {
		printing.Lock()
		defer printing.Unlock()
		fmt.Fprintln(stderr, err)
	}
	for {
		accepted, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		connections.Add(1)
		go func() {
			defer connections.Done()
			defer accepted.Close()
			conn, err := target.dialPort(ctx, remote)
			if err != nil {
				if ctx.Err() == nil {
					report(err)
				}
				return
			}
			if err := pipeStream(ctx, conn, accepted, accepted, true); err != nil {
				report(fmt.Errorf("a connection closed: %w", err))
			}
		}()
	}
}

func runProgram(name string, args []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	command := exec.Command(name, args...)
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	err := command.Run()
	var exited *exec.ExitError
	if errors.As(err, &exited) && exited.ExitCode() >= 0 {
		return exited.ExitCode(), nil
	}
	return 0, err
}

// proxyWord quotes one word of a ProxyCommand for the shell that ssh starts.
func proxyWord(value, system string) string {
	if system != "windows" || shellSafe.MatchString(value) {
		return shellWord(value)
	}
	return `"` + value + `"`
}

// proxyCommand makes ssh reach the port %p of the VM through this plugin.
func proxyCommand(self string, conn Connection, namespace, name string) string {
	words := []string{self, "port-forward", "--stdio"}
	if conn.Context != "" {
		words = append(words, "--context", conn.Context)
	}
	if conn.Kubeconfig != "" {
		words = append(words, "--kubeconfig", conn.Kubeconfig)
	}
	words = append(words, "-n", namespace, name)
	for i, word := range words {
		// ssh expands % tokens before the shell reads the command.
		words[i] = strings.ReplaceAll(proxyWord(word, runtime.GOOS), "%", "%%")
	}
	return strings.Join(append(words, "%p"), " ")
}

// sshCommand runs the ssh of the system, so keys, agents, known_hosts and the
// configuration of the user work as always.
func sshCommand(ctx context.Context, deps VMDeps, args, tail []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("ssh", flag.ContinueOnError)
	port := flags.Int("p", 0, "port of the SSH server in the VM")
	identity := flags.String("i", "", "identity file")
	words, ok := vmArgs(flags, args, stderr)
	if !ok {
		return 2
	}
	if len(words) > 1 {
		fmt.Fprintf(stderr, "%s\nThe remote command and the options of ssh go after --\n", sshUsage)
		return 2
	}
	login, name := "", ""
	if len(words) == 1 {
		name = words[0]
		if i := strings.LastIndex(name, "@"); i >= 0 {
			login, name = name[:i+1], name[i+1:]
		}
	}
	if name == "" || strings.HasPrefix(login+name, "-") || *port < 0 || *port > 65535 {
		fmt.Fprintln(stderr, sshUsage)
		return 2
	}
	code, err := runSSH(ctx, deps, login, name, *port, *identity, tail, stdout, stderr)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return code
}

func runSSH(ctx context.Context, deps VMDeps, login, name string, port int, identity string, tail []string, stdout, stderr io.Writer) (int, error) {
	// These checks give a clearer answer than a ProxyCommand that fails.
	target, err := deps.target(ctx, name)
	if err != nil {
		return 0, err
	}
	if err := mayUse(ctx, target, portForwardSubresource); err != nil {
		return 0, err
	}
	self, err := deps.Self()
	if err != nil {
		return 0, fmt.Errorf("find the path of this plugin: %w", err)
	}
	// ssh knows the VM by this name, whatever its address: in the options of
	// the user, and in the name of a shared connection. The bare name of the VM
	// is that of VMs in other namespaces too.
	host := target.name + "." + target.namespace + ".bedrock"
	args := []string{
		"-o", "ProxyCommand=" + proxyCommand(self, deps.Conn, target.namespace, target.name),
		"-o", "HostKeyAlias=" + host,
		// Another installation has the same names, and a shared connection
		// would run on its VM without a look at any key.
		"-o", "ControlPath=none",
	}
	if port != 0 {
		args = append(args, "-p", strconv.Itoa(port))
	}
	if identity != "" {
		args = append(args, "-i", identity)
	}
	args = append(append(args, login+host), tail...)
	// Ctrl-C is for ssh, which shares the terminal: the plugin waits for it.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	code, err := deps.Run("ssh", args, deps.Stdin, stdout, stderr)
	if err != nil {
		return 0, fmt.Errorf("run ssh: %w\nInstall the OpenSSH client", err)
	}
	return code, nil
}
