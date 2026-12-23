# The kubectl plugin

Users work with `kubectl`. The plugin `kubectl bedrock` adds what
`kubectl` cannot do: sign-in, the consoles of a VM, SSH and TCP ports of
a VM, and the host operations.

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

An open console, SSH connection or port forward ends within about a minute
when you lose the role, your user is disabled or your API token is revoked.
The command then prints `access ended`.

The consoles go through the Bedrock proxy at `https://api.<platform.host>`
on port 443, as `kubectl` itself does. Your kubeconfig must name
`api.<platform.host>` and sign in with a token: a client certificate does
not pass the proxy. The plugin trusts the system CAs, the CA of your
kubeconfig and the CA of `login --ca-file`.

## SSH

```sh
kubectl bedrock ssh [user@]<vm> -n <namespace> [-p port] [-i key] [-- ssh args]
```

The VM needs no public address and you need no VPN. The connection goes
through the Bedrock proxy with your sign-in and your rights in the
project.

The command runs the `ssh` of your system, so your keys, your agent and
your `~/.ssh/config` work as always. Put other options of `ssh` and the
remote command after `--`:

```sh
kubectl bedrock ssh ubuntu@web-1 -n web -i ~/.ssh/id_ed25519 -- -L 8080:localhost:80
kubectl bedrock ssh ubuntu@web-1 -n web -- uptime
```

For `ssh`, the host is named `<vm>.<namespace>.bedrock`. No DNS knows the
name, and none has to. Put the options of one VM in your `~/.ssh/config`
under this name, such as `Host web-1.web.bedrock`. A `Host web-1` block
does not apply.

`ssh` keeps the host key of the VM in `known_hosts` under this name. The
name stays when the address of the VM changes. After you delete a VM and
make one with the same name, remove the old key with
`ssh-keygen -R web-1.web.bedrock`. Two installations that have a VM of the
same namespace and name share this entry, so `ssh` reports a changed key.

The command never shares a connection with another `ssh`
(`ControlPath=none`), so it cannot run on the VM of another installation.

`scp`, `sftp`, `rsync` and editors use the same connection through your
`~/.ssh/config`:

```
Host web-1.web.bedrock
  User ubuntu
  ProxyCommand kubectl bedrock port-forward --stdio -n web web-1 %p
```

Then `scp file web-1.web.bedrock:` works. Add `--context` or
`--kubeconfig` to the `ProxyCommand` when you do not use the default.

## TCP ports

```sh
kubectl bedrock port-forward <vm> [local:]remote -n <namespace>
```

The command listens on the `local` port of `127.0.0.1`. Without `local`,
it takes the number of the remote port. `0` takes a free port. A local
port below 1024 needs rights on your machine, so write `2222:22` rather
than `22`. Each connection to the port opens one to the VM. The port asks
for no password: other users of your machine can connect while the
command runs. Ctrl-C ends it. Only TCP works.

### What SSH and port forwards need

- The role `editor` or `owner` of the project, not `viewer`.
- A running VM.
- A security group of the VM that allows the TCP port from the Subnet of
  the VM. The default security group allows no inbound traffic.

```yaml
apiVersion: network.cloudyfolks.io/v1alpha1
kind: SecurityGroup
metadata:
  name: ssh
  namespace: web
spec:
  ingress:
    - protocol: tcp
      port: 22
      cidr: 10.0.0.0/24 # the CIDR of the Subnet of the VM
```

Add the name of the group to `spec.networks[0].securityGroups` of the VM.

The connection reaches the VM on its first network. Each replica of the
proxy allows a user 8 open connections. A connection ends after 12 hours,
or when your machine is silent for 60 seconds. It also ends when you lose
your access, as above. An idle connection stays open,
and so does one whose output you pause. A program that closes only its
sending side, such as `nc -N`, still gets the answer. `docs/compute.md`
describes how the platform carries the connection and what it records.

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
