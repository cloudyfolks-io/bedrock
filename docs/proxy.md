# Proxy

## What the proxy does

The proxy is the one door to the Kubernetes API for the panel, for `kubectl` and for scripts.
It runs as the Deployment `bedrock-proxy` in the namespace `bedrock-system`.
It uses the same image as the operator.
Start it with `bedrock proxy serve`.

The proxy does these jobs:

- It signs browsers in through `bedrock-authn`.
- It serves the panel files.
- It sends each Kubernetes request to the API server with the identity of the user.
- It mounts the subresource handlers of other areas.
- It answers batches of access checks.
- It streams watches over one WebSocket.
- It sends named range queries to Prometheus.

The proxy never uses its own identity for a user request.
The API server decides what a user may do.

## Names

The proxy answers on three host names.
Replace `<host>` with the Setting `platform.host`.

| Host | Use |
|---|---|
| `console.<host>` | The panel and the browser API. |
| `api.<host>` | The Kubernetes API for `kubectl` and scripts. Bearer tokens only. |
| `<host>` | Answers `307` and sends the client to `console.<host>`. |

Any other host name gets `421`.
When `platform.host` is empty, the proxy answers `503` with the code `platform_host_not_set`.
The proxy answers the paths `/healthz` and `/readyz` for every host name.
Traefik does not route them.

Public DNS must point the three names to the cluster address.
In a lab, add the names to `/etc/hosts`.

## Sign in and sign out

A browser starts at `/oauth/login`.
The proxy sends the browser to `bedrock-authn` with the code flow and PKCE.
After the sign-in, authn sends the browser to `/oauth/callback`.
The proxy checks the state, takes the tokens, and sets the session cookie.
Then it sends the browser to the page that the user asked for.

The query value `returnTo` must be a local path.
The proxy replaces any other value with `/`.

The sign-out is `POST /oauth/logout`.
It needs the header `X-CSRF-Token`.
It revokes the refresh token, deletes the session record, and clears the cookie.
It does not end the single sign-on session of authn.
The user can sign in again at the next visit without a password while that session lives.

## Cookies and session records

The session cookie is `__Host-bedrock_console`.
It is `HttpOnly`, `Secure` and `SameSite=Lax`.
It has no `Domain`.
The cookie value is an id, a dot, and an HMAC-SHA256 of the id.
The proxy checks the HMAC before it reads any record.
A cookie with a bad or missing HMAC is anonymous and costs no API call.
The key is in the Secret `cookie-key` in the namespace `bedrock-proxy`.
The proxy creates the key once.
If you delete the Secret or change the key, every user signs out.
The login cookie is `__Host-bedrock_oauth`.
It lives for 10 minutes.

The proxy keeps one record for each session in a Secret of the namespace `bedrock-proxy`.
The Secret name is `ps-` and the SHA-256 hash of the cookie value.
A login record has the name `pl-` and the hash of the state.
Run this command to see the records:

```
kubectl -n bedrock-proxy get secrets -l bedrock.cloudyfolks.io/kind=ProxySession
```

Delete a Secret to end that session.

The proxy checks the authn `Session` and the `User` of each record every 15 seconds.
A deleted session or a disabled user ends the proxy session at once.
An open console, terminal or log stream of the panel closes when its session ends.
The proxy checks that every 30 seconds.
[Open connections](#open-connections) end with the right of the user too.
The proxy keeps the access token in the record.
It runs the refresh grant only when less than 60 seconds remain.
One replica holds a claim on the record while it refreshes.
The other replicas wait and read the new record.
A sweeper deletes expired records every minute.

## kubectl and scripts

Send a bearer token to `https://api.<host>` on port 443.
The token is an access token or an API token that starts with `brk_`.
A service account token works too.
Run `kubectl bedrock login` to get a kubeconfig that gets its own tokens.
A tool outside the cluster, such as Argo CD or a CI job, uses an API token.
Users do not need port 6443.

`GET /kubeconfig` returns a kubeconfig file for the cluster.
`GET /ca.crt` returns the public CA of the platform.
Both paths need no sign-in.
The CA path answers `404` when the platform uses a public certificate.

The API host sets no CORS headers.
A browser page on another origin cannot read the answers.

### The certificate of api.<host>

The Setting `platform.tls-mode` picks the certificate of Traefik.
The kubeconfig carries the CA that `kubectl` needs for it.

| Mode | Certificate | CA in the kubeconfig |
|---|---|---|
| `SelfSigned` | Signed by the CA `bedrock-ca` of the platform. | `bedrock-ca`. |
| `LetsEncrypt` | Public. | None. `kubectl` trusts the CAs of the system. |
| `Custom` | The Secret that `platform.custom-tls` names, in `bedrock-system`. It must cover `api.<host>`. | The `ca.crt` of the Secret. None without that key. |

Put a private CA into `ca.crt`.
Without it, `kubectl` trusts only the CAs of the system.

A kubeconfig keeps the CA that it got.
After a change of the mode or of a custom CA, `kubectl` fails with `x509: certificate signed by unknown authority`.
Then download the kubeconfig again, or write it again:

```sh
kubectl bedrock login --server https://sso.<host> --write-kubeconfig
```

With a private CA, add `--ca-file <file>` with the new CA.
A change of `platform.host` changes the server and the sign-in address.
It needs a new kubeconfig too.

`kubectl` gives this CA to `kubectl bedrock`, which trusts it for `sso.<host>` too.
The first sign-in of `kubectl bedrock login` has no kubeconfig.
With a private CA, it needs `--ca-file`.

### What kubectl does through the proxy

`get`, `apply`, `patch`, `delete --wait`, `wait`, `rollout status`, `logs`, `exec`, `attach`, `cp`, `port-forward`, `explain`, `auth can-i` and `top` work.
`--as` works for a user who may impersonate.
Exec, attach, cp and port forward work over WebSocket and over SPDY.
Helm and clients with many watches work too.

These things differ from a connection to the API server:

- Only the paths below `/api`, `/apis`, `/openapi` and `/version` reach the API server. `kubectl get --raw` of another path, such as `/livez`, `/readyz`, `/metrics` or `/openid/v1/jwks`, fails. Those paths need a direct connection.
- A watch ends after 5 minutes at most. `kubectl get -w` then ends with the exit code 0. Run it again. `kubectl wait`, `delete --wait`, `rollout status`, Helm and informers start the next watch themselves.
- `exec`, `attach`, `logs -f` and `port-forward` end when the user loses the right (see [Open connections](#open-connections)).
- A restart of the proxy or of Traefik, as in an upgrade of the platform, ends open streams.
- A client certificate does not identify a user, because TLS ends at Traefik. A request with only a certificate gets `401`, and `kubectl` says that you must be logged in.
- A token of more than 64 KiB gets `401`.

The proxy sets no limit of its own on the size or the rate of a Kubernetes request.
The limits of the API server apply.

### When the proxy is down

An administrator goes to the API server directly.
On a controller host, run `sudo k0s kubectl`, or use `/var/lib/k0s/pki/admin.conf`.
This access does not pass the proxy and needs no sign-in.
Keep it to administrators.

### Names in kubectl

Other components have kinds with the same names as Bedrock, for example
`subnets` (Fabric), `clusters` (k0smotron) and `volumesnapshots` (CSI).
`kubectl` takes the first API group in the list of the API server that has
the name. The proxy puts the groups of Bedrock first in that list, so
`subnets` means the Subnets of Bedrock. The names of the built-in kinds of
Kubernetes do not change.

Bedrock and Kubernetes RBAC both have a kind `Role`. In `kubectl`, the name
`roles` means the Roles of RBAC, through the proxy and at the API server. A
member of a project has no right to list them. The custom roles of the projects are
`prole`, or `roles.iam.cloudyfolks.io`. Only a cluster administrator lists
them:

```sh
kubectl get prole
```

A tenant owner reads one custom role by its name:

```sh
kubectl get prole <name>
```

A manifest with `apiVersion: iam.cloudyfolks.io/v1alpha1` needs no group in
the command.

Bedrock and Kubernetes also both have a kind `ServiceAccount`. In `kubectl`,
the names `serviceaccounts` and `sa` mean the ServiceAccounts of Kubernetes,
through the proxy and at the API server. The
[service accounts of Bedrock](authn.md#service-accounts) are `bsa`, or
`serviceaccounts.iam.cloudyfolks.io`:

```sh
kubectl -n acme-web get bsa
```

A kubeconfig that goes to the API server directly, such as `admin.conf` or
`k0s kubectl`, gets the list as it is, sorted by name. Write the group
there:

```sh
kubectl get subnets.network.cloudyfolks.io -A
kubectl get cluster.platform.cloudyfolks.io cluster
```

Do this in scripts too. For a kind of another component that shares its
name with a kind of Bedrock, always write the group:
`kubectl get subnets.fabric.cloudyfolks.io`.

## Subresources

Other areas register handlers for paths like these:

```
/apis/<group>/v1alpha1/namespaces/<ns>/<plural>/<name>/<sub>
```

`<group>` is the API group of `<plural>`, for example `compute.cloudyfolks.io` for `virtualmachines`.
The proxy takes `<plural>` from the path.
It looks up the handler with `<plural>` and `<sub>`.
`<sub>` can hold one slash, for example `console/vnc`.
A path with no handler, or below another group, goes to the API server.

Before a handler runs, the proxy asks the API server if the caller may do the action.
The verb comes from the method:

| Request | Verb |
|---|---|
| `GET` | `get` |
| `POST`, `PUT`, `PATCH` | `update` |
| `DELETE` | `delete` |

These pairs are different:

- `start`, `stop`, `restart`, `migrate` and `snapshot` with `POST` on `virtualmachines` use `update`.
- `snapshot` with `GET`, `console/vnc`, `console/serial` and `portforward` on `virtualmachines` use `get`.
- `upload` on `images` uses `create`.
- `logs` and `exec` with `GET` on `containers` use `get`.
- `restart` with `POST` on `containers` uses `update`.

The roles of the projects must grant these verbs.

In a [suspended project](tenancy.md#suspend-a-tenant-or-a-project), the proxy takes only `logs` and `snapshot` with `GET`. It answers `403` with `project_suspended` to every other subresource, unless the user may suspend projects.
An open subresource ends with the right of the user (see [Open connections](#open-connections)).
The handler gets the client of the proxy service account.
The handler does no access check of its own.
The audit events of that client name the proxy, so its requests name the user in their `User-Agent` (see [Read the audit log](authn.md#read-the-audit-log)).
A handler that needs more rights ships a ClusterRole with the label `bedrock.cloudyfolks.io/aggregate-to-proxy: "true"`.
The proxy role collects every ClusterRole with this label.

## Impersonation

On `api.<host>`, a request can impersonate, with `--as` in `kubectl` or with the `Impersonate-*` headers.
The API server decides if the caller may do that.
The console drops these headers.

For a subresource, the proxy sends the headers with its reviews, and checks the access, the suspension and the open connection of the impersonated user.
It also asks for the verb `impersonate` on the user, on each group, on each extra and on the uid.
A constrained impersonation of Kubernetes, with verbs such as `impersonate:user-info`, is not enough there.
The `User-Agent` names the caller, not the impersonated user.

The extra `iam.cloudyfolks.io/on-behalf-of` names a customer (see [Act on behalf of a customer](authn.md#act-on-behalf-of-a-customer)).
A request takes one value of at most 128 bytes.

## Open connections

The API server checks a caller only when a request starts.
So the proxy checks an open connection again, every 30 seconds.
This holds for the panel and for scripts.

The proxy checks these connections:

- Each subresource of a Bedrock kind, such as the consoles and port forwards of a VM, `exec` and `logs` of a container and `logs` of a build.
- `exec`, `attach`, `port-forward`, `log` and `proxy` requests that go to the API server.
- Each other request to the API server that upgrades the connection, such as a console of KubeVirt.

A connection ends when the user loses the right, is disabled or is cut off by its identity provider, or when the API token is revoked.
It also ends when its project is [suspended](tenancy.md#suspend-a-tenant-or-a-project), except a log and the connection of a user who may suspend projects.
The proxy sends a `SubjectAccessReview` for the user and the current groups.
It does not use the token, because a sign-in token expires while the right stays.
For an API token, it also reads the `APIToken`, so a revoked or expired token ends the connection.
For a token [with grants](authn.md#tokens-with-grants), the current groups are those of the grants that the user still holds.
For a [service account](authn.md#service-accounts), it reads the `ServiceAccount`. The connection ends when the account is deleted or disabled, when the secret of the token is removed or expires, and when a new role or new groups take the right away.
An outage of authn ends no connection.
For a request with `Impersonate-User`, it checks that the caller may still impersonate and that the other user still has the right.
A review that fails ends nothing.
Connections that ask the same question share the answer for 15 seconds.
So a connection ends within 45 seconds.
These checks have their own client, with a limit of 200 requests for each second and resource.

A WebSocket closes with the code `4403` and the reason `access ended`.
Other connections end without a reason: the protocol has no place for one.
The log of the proxy names the user and the path.

The proxy does not review a watch, because thousands of watches can be open.
Instead it sets `timeoutSeconds` of each watch to 300 at most.
The watch then ends in the normal way, and the API server authorizes the next one.
A client that lost the right gets `401` or `403` there.
So `kubectl get -w` ends after 5 minutes.

A connection to the API server on port 6443 does not pass the proxy.
The API server does not check it again.
Only hosts, workloads in the cluster and administrators use that port.

## Access checks and visible projects

`POST /proxy/v1/authz` takes a list of checks.
Each check has a verb, a resource, and optional group, subresource, namespace and name.
The list holds at most 100 checks.
The answer lists one result for each check in the same order.

`GET /proxy/v1/projects` returns the projects that the user can see.
A user sees a project when the user can list projects in the cluster.
A user also sees a project when the user can list resource quotas in the namespace of the project.
Every member of a project has this right, also a member with a [custom role](tenancy.md#custom-roles).
The proxy reads the projects in pages of 500 and checks every project.
It keeps each access answer for 30 seconds.

`GET /proxy/v1/projects/<project>/networks` on the console returns Networks from that project's tenant. The user must be able to see the project and read its Networks. The proxy uses the signed-in user's Kubernetes credentials for the Network reads. The answer has at most 500 Networks. A request that exceeds the limit returns an error.

`GET /proxy/v1/session` returns the user, the groups, the CSRF token, the end time and the platform host.
It never returns a token.

## Live updates

`GET /proxy/v1/stream` opens a WebSocket with the subprotocol `bedrock.stream.v1`.
The browser must send the header `Origin` with the value `https://console.<host>`.
Each text frame holds one JSON object.

The client sends these frames:

- `subscribe` with an `id`, `group`, `version`, `resource`, optional `namespace` and selectors, and a `resourceVersion`.
- `unsubscribe` with the `id`.
- `ping`.

The server sends these frames:

- `hello` with the limits and the end time of the session.
- `subscribed`.
- `event` with `ADDED`, `MODIFIED` or `DELETED` and the full object.
- `bookmark` with a `resourceVersion`.
- `relist` when the API server says the version is too old.
- `error` with a code.
- `pong`.

The proxy streams only the API groups of Bedrock:
`platform.cloudyfolks.io`, `iam.cloudyfolks.io`, `compute.cloudyfolks.io`, `network.cloudyfolks.io`, `storage.cloudyfolks.io`, `database.cloudyfolks.io` and `registry.cloudyfolks.io`.
Secrets never travel over the stream.
The proxy opens each watch with the token of the user.
It never shares a watch between users.
When the API server ends a watch, the proxy opens it again from the last version.
It asks for watches of 5 minutes, so a change of groups or roles reaches an open stream.

The server closes the socket of the stream with these codes:

| Code | Meaning |
|---|---|
| `4401` | The session ended. Sign in again. |
| `4400` | The client broke the protocol. |
| `1013` | The client reads too slowly. Connect again and resume. |
| `1001` | The proxy shuts down. |

## Metrics

`GET /proxy/v1/metrics/range` sends a named query to Prometheus.
The query parameters are `query`, `namespace`, `name`, `start`, `end` and `step`.
The proxy never sends a free query string.
It checks the access of the caller on the object that the query names.

| Query | Needs |
|---|---|
| `vm.cpu` | `namespace`, `name` |
| `vm.memory` | `namespace`, `name` |
| `vm.network.rx` | `namespace`, `name` |
| `vm.network.tx` | `namespace`, `name` |
| `vm.disk.read` | `namespace`, `name` |
| `vm.disk.write` | `namespace`, `name` |
| `volume.used` | `namespace`, `name` |
| `volume.capacity` | `namespace`, `name` |
| `host.cpu` | `name` |
| `host.memory` | `name` |
| `host.network.rx` | `name` |
| `host.network.tx` | `name` |
| `ceph.used` | nothing |
| `ceph.capacity` | nothing |

Set the Prometheus address with the flag `--prometheus-url`.
The default is `http://prometheus-operated.monitoring.svc:9090`.
When Prometheus does not answer, the proxy returns `503` with the code `metrics_unavailable`.
Check the series names against the real exporters when Prometheus runs.
The table is in `internal/proxy/metrics.go`.

## Limits

| Item | Limit |
|---|---|
| Connections for each user | 8 |
| Subscriptions for each connection | 64 |
| Client frame | 16 KiB |
| Frames in the send queue | 1024 |
| Checks in one batch | 100 |
| Reviews in parallel | 8 |
| Cached access answers | 20000, 30 seconds each |
| Stream connections in total | 1024 |
| Queued stream bytes for each connection | 4 MiB |
| Queued stream bytes in total | 128 MiB |
| Query range | 31 days |
| Points in one query | 1500 |
| Login starts and callbacks for each client address | 30 for each minute |

## Security rules

- A request with the cookie that changes state needs the header `X-CSRF-Token`.
- The proxy refuses a `Sec-Fetch-Site: cross-site` request that changes state.
- A WebSocket upgrade and a state change need `Origin` equal to `https://console.<host>`.
- A cookie request ignores any `Authorization` header.
- A console request loses all `Impersonate-*` headers.
- The proxy never sends its own service account token to the API server for a user request.
- The client address in the audit log is the last hop of `X-Forwarded-For`.
- No token is in a URL or in a log line.
- The cookie uses the `__Host-` prefix.
- The panel answers with a content security policy and no framing.

## Troubleshooting

Check the condition `ProxyReady` on the Cluster:

```
kubectl get cluster.platform.cloudyfolks.io cluster -o jsonpath='{.status.conditions[?(@.type=="ProxyReady")]}'
```

| Reason | Action |
|---|---|
| `ProxyNotInstalled` | Wait for the Deployment `bedrock-proxy`. |
| `PlatformHostNotSet` | Set the Setting `platform.host`. |
| `WaitingForPlatformCA` | Wait for the platform CA Secret. |
| `Progressing` | Wait for the pods to become ready. |
| `Ready` | No action. |

A `421` answer means the host name is wrong.
Use one of the three names.

Read the logs of the proxy:

```
kubectl -n bedrock-system logs deploy/bedrock-proxy
```
