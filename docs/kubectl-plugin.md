# The kubectl plugin

Users work with `kubectl`. The plugin `kubectl bedrock` adds what
`kubectl` cannot do: sign-in, the consoles of a VM and the host
operations.

## Install

The plugin runs on Linux, macOS and Windows, on amd64 and arm64. The
release workflow builds `kubectl-bedrock-<version>-<os>-<arch>` for
each of them, with a file of SHA-256 sums. `make plugin-binaries` builds
the same files into `dist/`.

Name the file `kubectl-bedrock` (`kubectl-bedrock.exe` on Windows), make
it executable and put it on your `PATH`. `kubectl bedrock version` then
prints its version.

## Sign in

```sh
kubectl bedrock login --server https://sso.<platform.host> --write-kubeconfig
```

`docs/authn.md` describes the sign-in and the kubeconfig that it writes.
The kubeconfig calls the plugin for each token, so the plugin must stay
on your `PATH`.

## Flags

`-n`, `--namespace`, `--context` and `--kubeconfig` work as in
`kubectl`. Put them after `kubectl bedrock`, not before it. `login` takes
no `-n` and no `--context`. The commands that the plugin suggests carry
your `--context` and `--kubeconfig`.

## VM consoles

```sh
kubectl bedrock console <vm> -n <namespace>
kubectl bedrock vnc <vm> -n <namespace> [--open]
```

`console` connects your terminal to the serial console. Press Enter for
a prompt. Press Ctrl-] to leave. Every other key goes to the VM, Ctrl-C
too.

`vnc` listens on a free port of `127.0.0.1` and prints the address.
Connect a VNC viewer to it. `--open` starts the viewer of your desktop.
The port takes one viewer. The command ends when that viewer
disconnects, or on Ctrl-C. The port asks for no password: until your
viewer connects, other users of your machine can connect instead.

Both commands work with the roles `editor` and `owner` of the project,
not with `viewer`. The VM must be running.

The consoles go through the Bedrock proxy at `https://api.<platform.host>`
on port 443. `kubectl` itself uses port 6443. Your kubeconfig must name
`api.<platform.host>` and sign in with a token: a client certificate does
not pass the proxy. The plugin trusts the system CAs and the CA of
`login --ca-file`.

The plugin has no `ssh` command. For SSH, give the VM an ElasticIP and
use `ssh` with its address.

## Host operations

These are the commands of `bedrock node` on a host. They need the rights
of a cluster admin.

```sh
kubectl bedrock node maintenance on <host> [--wait] [--timeout 30m]
kubectl bedrock node maintenance status <host>
kubectl bedrock node maintenance off <host> [--wait] [--timeout 30m]
kubectl bedrock node fence <host> [--confirm-powered-off]
kubectl bedrock node unfence <host>
kubectl bedrock node remove <host> [--dead --confirm-powered-off]
```

Ctrl-C ends the wait. The operator goes on with what you asked.
See `docs/maintenance.md` and `docs/runbooks/remove-host.md`.
