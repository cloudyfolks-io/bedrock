// Package plugin is kubectl bedrock: sign-in and the interactive access
// that kubectl cannot give.
package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Version is set at build time.
var Version = "dev"

const program = "kubectl bedrock"

const usage = `usage: kubectl bedrock <command> [args]
  login --server https://sso.<host> --write-kubeconfig   sign in and set up kubectl
  console <vm> [-n namespace]                            serial console of a VM
  vnc <vm> [-n namespace] [--open]                       screen of a VM on a local port
  ssh [user@]<vm> [-n namespace] [-p port] [-i key]      SSH to a VM, with or without a public address
  port-forward <vm> [local:]remote [-n namespace]        TCP port of a VM on a local port
  node maintenance|fence|unfence|remove ...              host operations, for admins
  version
-n/--namespace, --context and --kubeconfig work as in kubectl.`

// Run runs kubectl bedrock <args>.
func Run(ctx context.Context, args []string, stdin *os.File, stdout, stderr io.Writer) int {
	conn, args, tail, err := commandLine(args)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	command := args[0]
	if command != "ssh" {
		args = append(args, tail...)
	}
	switch command {
	case "-h", "--help", "help":
		fmt.Fprintln(stdout, usage)
		return 0
	case "version":
		fmt.Fprintf(stdout, "kubectl-bedrock %s\n", Version)
		return 0
	case "login":
		return login(ctx, conn, args[1:], stdout, stderr)
	case "console":
		return console(ctx, defaultVMDeps(conn, stdin), args[1:], stdout, stderr)
	case "vnc":
		return vnc(ctx, defaultVMDeps(conn, stdin), args[1:], stdout, stderr)
	case "ssh":
		return sshCommand(ctx, defaultVMDeps(conn, stdin), args[1:], tail, stdout, stderr)
	case "port-forward":
		return portForward(ctx, defaultVMDeps(conn, stdin), args[1:], stdout, stderr)
	case "node":
		return nodeCommand(conn, stdin).Run(ctx, args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "unknown command: %s\n%s\n", args[0], usage)
	return 2
}

// Connection holds the flags that select the cluster, as in kubectl.
type Connection struct {
	Kubeconfig string
	Context    string
	Namespace  string
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:@,+-]+$`)

func shellWord(value string) string {
	if shellSafe.MatchString(value) {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// hintFlags are the flags that a suggested command needs to reach the same
// cluster. The namespace is not among them: each hint names it.
func (c Connection) hintFlags() string {
	var flags string
	if c.Context != "" {
		flags += " --context " + shellWord(c.Context)
	}
	if c.Kubeconfig != "" {
		flags += " --kubeconfig " + shellWord(c.Kubeconfig)
	}
	return flags
}

// commandLine splits args at the first "--": what follows stays as it is, and
// for ssh it is for ssh.
func commandLine(args []string) (Connection, []string, []string, error) {
	var tail []string
	if i := slices.Index(args, "--"); i >= 0 {
		args, tail = args[:i], args[i+1:]
	}
	conn, args, err := connectionFlags(args)
	return conn, args, tail, err
}

// connectionFlags takes the flags of Connection out of args, wherever they
// stand, so each command parses only its own flags. The long ones also come
// with one dash: the commands parse with package flag, which takes both.
func connectionFlags(args []string) (Connection, []string, error) {
	var conn Connection
	targets := map[string]*string{"-n": &conn.Namespace}
	for name, target := range map[string]*string{"kubeconfig": &conn.Kubeconfig, "context": &conn.Context, "namespace": &conn.Namespace} {
		targets["-"+name], targets["--"+name] = target, target
	}
	var rest []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		name, value, inline := strings.Cut(args[i], "=")
		if _, long := targets[name]; !long && len(name) > 2 && strings.HasPrefix(name, "-n") {
			name, value, inline = "-n", strings.TrimPrefix(args[i], "-n"), true
		}
		target, found := targets[name]
		if !found {
			rest = append(rest, args[i])
			continue
		}
		if !inline {
			if i+1 == len(args) {
				return conn, nil, errors.New(name + " needs a value")
			}
			i++
			value = args[i]
		}
		*target = value
	}
	return conn, rest, nil
}
