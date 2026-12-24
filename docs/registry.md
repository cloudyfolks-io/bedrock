# Registry

## What you get

The addon `registry` runs an OCI image registry.
It is off by default. Every release ships it, with its images in the offline bundle.
It has no versions.

The registry is CNCF Distribution 3.1.5.
The image blobs are in one bucket of the Bedrock object store.
Bedrock issues the tokens that the registry accepts. No anonymous request passes.

The addon serves the kinds `Registry`, `RegistryCredential` and `RegistryMirror`.

The addon runs in the namespace `bedrock-registry`.
A project member cannot read this namespace.

| Part | What it does |
|---|---|
| `registry` | The hosted registry. It holds the images of projects and the seeded images. Images go only when someone deletes them, or by the [retention rules](#retention-rules) of a Registry. |
| `registry-gate` | The gate. It checks a login and signs a token for the repositories that the login may use. Every write to the hosted registry passes it. |
| `mirror-<name>` | The pull-through cache of one upstream registry, one for each [RegistryMirror](#registry-mirrors). |

## Who runs what

The manifests of the addon hold its ServiceAccount and its rights.
The Bedrock operator renders everything that runs: the configuration, the Deployments, the Services, the PodDisruptionBudgets, the certificates, the routes and a NetworkPolicy.
It applies them again every few minutes and after a change of a Deployment.
A field that Bedrock sets and that someone changes by hand goes back to the value of Bedrock.
A field that someone adds by hand stays.
During a platform upgrade they stay as they are until the cluster runs the new release.
Turning the addon off deletes them. The bucket, the keys and the namespace stay. While a [garbage collection](#garbage-collection) runs, they go after it.
A stopped operator leaves the registry running.

The routes of `registry.host` send `GET` and `HEAD` on `/v2/` to the hosted registry, so a pull does not pass the gate.
Every other request goes to the gate: `/token`, each write and each pull through a [mirror](#registry-mirrors).

The gate forwards a write that carries a valid token, and the registry then checks what the token grants.
It forwards a write without a token too, and the registry answers with its challenge.
It refuses:

- a token that it cannot verify,
- a token that does not grant the write to a path under a project namespace. So only a writer learns whether a path has a `Registry`,
- a write with a token to a path that no `Registry` owns. A deleted Registry owns none. The path `seed` needs none,
- a path that it does not know,
- the delete of a blob. Delete the manifest instead,
- an upload or a manifest over a [storage limit](#storage-limits),
- every write while a [garbage collection](#garbage-collection) runs.

A manifest push waits while the [retention rules](#retention-rules) of its Registry remove images. After a minute it gets `429` and the code `TOOMANYREQUESTS`.

The NetworkPolicy admits only the gate, Traefik and the hosts to port 5000 of the hosted registry, so no pod writes around the gate.
A mirror has its own NetworkPolicy: only the gate reaches it.

After a write that stored or deleted something, the gate notes the time for the Registry in the ConfigMap `registry-state`. The operator then reads that Registry again. It also sends the [webhook](#webhooks) of the Registry. The only object that the gate writes in a project is the Event of a webhook call that failed.

The gate has no time limit for an upload. It ends a running upload when the Registry of its path is deleted, within seconds. When a gate Pod stops, an upload that runs has ten minutes to end.
While no gate Pod runs, nobody can log in, push or start a new pull.

## Turn it on

```sh
kubectl patch setting registry.host --type merge -p '{"spec":{"value":"registry.example.com"}}'
kubectl patch addon registry --type merge -p '{"spec":{"enabled":true}}'
```

The preflight of the addon waits for these:

| Reason | Meaning |
|---|---|
| `HostNotSet` | The Setting `registry.host` is empty. |
| `CertManagerNotReady` | cert-manager is not ready. |

| Setting | Default | Meaning |
|---|---|---|
| `registry.enabled` | `false` | First state of the addon. Change the Addon object after install. |
| `registry.host` | empty | DNS name of the registry. |
| `registry.replicas` | `2` | Replicas of the registry and the gate. From 1 to 5. |
| `registry.bucket` | `bedrock-registry` | Bucket of the image blobs. |
| `registry.max-size` | empty | [Cap of the bucket](#cap-of-the-bucket), a quantity such as `500Gi`. Empty means no cap. |
| `registry.mirror-bucket` | `bedrock-registry-mirrors` | Bucket of the images that the [mirrors](#registry-mirrors) cache. Not the bucket of `registry.bucket`. |
| `registry.mirror-max-size` | `100Gi` | Most that the bucket of the mirrors may hold. Empty means no cap. |
| `registry.gc-schedule` | `0 3 * * *` | Cron schedule, five fields, UTC, of the [garbage collection](#garbage-collection). `never` turns the schedule off. An empty value means the default. |
| `registry.webhook-blocked-cidrs` | empty | Comma list of IPv4 networks that a [webhook](#webhooks) does not reach, besides the ones that it never reaches. |

Bedrock makes the namespace, the object store user `bedrock-registry`, the bucket, the token keys and the HTTP secret of the registry.
The addon is `Ready` only when the Deployments of the registry are.
The condition `RuntimeReady` of the Addon shows this work:

| Reason | Meaning |
|---|---|
| `Ready` | The workloads run. The keys, the bucket and its user exist. |
| `RolloutPending` | A Deployment of the registry is not ready yet. |
| `ApplyFailed` | The API server refused an object of the registry. The message says why. |
| `Disabled` | The addon is off. |
| `StorePending` | The object store user or the bucket is not ready yet. |
| `BucketNotOwned` | The bucket exists and another identity owns it. Bedrock never changes the owner. |
| `MissingCRD` | Rook, cert-manager or Traefik is not installed. |
| `InvalidSettings` | A Setting of the addon has a wrong value. |
| `CapFailed` | The object store refused the [cap of the bucket](#cap-of-the-bucket). The message says why. |
| `RotationPending` | A key rotation waits for the registries to load the new keys, or for a garbage collection to end. |

The registry reaches the object store at its address inside the cluster, over plain HTTP.
The S3 key is in a Secret of the namespace `bedrock-registry` and reaches the registry as environment variables.

## Hosts, builds and images trust the registry

The certificate of the registry comes from the ClusterIssuer `bedrock-ca`, or from Let's Encrypt with the Setting `platform.tls-mode` set to `LetsEncrypt`.
With `bedrock-ca`, Bedrock hands its CA to everything in the cluster that reaches `registry.host`:

| Who | How |
|---|---|
| containerd on each Host | The agent writes `/etc/k0s/containerd.d/certs.d/<registry.host>` with `hosts.toml` and `ca.crt`. containerd reads them at the next pull. Nothing restarts, and running containers and VMs do not notice. It does this with and without [host management](maintenance.md#host-management). |
| [Builds](builds.md) | The CA is in the ConfigMap of the Build. BuildKit and the buildpacks phases read it. |
| [Images](images.md) with a registry source on `registry.host` | The ConfigMap `bedrock-registry-ca` in the namespace of the Image, for the import pods of CDI. |

The operator writes the list, with the [mirrors of the Hosts](#hosts-pull-through-the-mirrors), to the Secret `bedrock-host-registries` in `bedrock-system`. A node can read this one Secret.
With Let's Encrypt the list holds no CA: the certificate is public.
The operator reads the certificate again every few minutes, so a new or renewed CA arrives with that delay.
A directory `certs.d/<registry.host>` that you wrote yourself stays. The Host reports it in the message of the step `containerdMirrors`, or of the condition `ManagementApplied` when management is off. See [registry configuration on the hosts](install-datacenter.md#registry-configuration-on-the-hosts).

Every host and every build must resolve `registry.host` and reach it. Bedrock does not add a DNS record.

## Create a registry and a login

```yaml
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: Registry
metadata:
  name: images
  namespace: acme-prod
spec: {}
---
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: RegistryCredential
metadata:
  name: ci
  namespace: acme-prod
spec:
  registryRef:
    name: images
  permission: pushPull
```

Each `Registry` owns one path: `<project namespace>/<registry name>`.
A repository has this form:

```
<host>/<project namespace>/<registry name>/<repository>
```

`<repository>` is one path component or more, for example `app` or `team/app`.
`status.host` and `status.path` show the first two parts of the address:

```sh
kubectl -n acme-prod get registry images -o jsonpath='{.status.host}/{.status.path}{"\n"}'
# registry.example.com/acme-prod/images
```

A Registry gets its path only when the bucket holds nothing under it.
Until then `status.path` is empty, and no login can pull from the path or push to it.

| Reason of `Ready` | Meaning |
|---|---|
| `Ready` | The path is set. |
| `RegistryNotAvailable` | The addon is off or `registry.host` is empty. |
| `StorePending` | The bucket or its user is not ready yet. |
| `PathNotEmpty` | The bucket holds images of an earlier Registry under this path. |
| `NamespaceReserved` | The namespace is `seed` or `mirrors`. These paths are reserved. |
| `PathTooLong` | The namespace and the name together hold more than 199 characters. Make a Registry with a shorter name. |

## What a Registry holds

The status shows what the bucket holds under the path of the Registry.

| Field | Meaning |
|---|---|
| `usedBytes` | The real size of the blobs and manifests that [count](#what-counts). |
| `hardBytes` | `spec.quotaGB` in bytes. `-1` when the Registry has none. The limit of the project is not part of it. |
| `repositoryCount` | Repositories with at least one image. |
| `tagCount` | Tags. |
| `untaggedCount` | Manifests that no tag names, directly or through an image index. |
| `repositories` | The first 50 repositories by name. Each has its `tagCount` and its 10 newest tags, with `name`, `digest`, `pushedAt` and `sizeBytes`. |
| `truncated` | There are more than 50 repositories. |
| `lastScanTime` | When the numbers were read. |
| `nextRetention` | What the [retention rules](#retention-rules) would remove, and when. |
| `lastRetention` | What the retention rules removed last. |

```sh
kubectl -n acme-prod get registry images -o jsonpath='{range .status.repositories[*]}{.name}{"\t"}{.tagCount}{"\n"}{end}'
```

The operator reads a Registry a few seconds after a write, and every five minutes.
When it cannot read, the numbers stay and `Ready` is `False` with the reason `ScanFailed`. Logins keep working.
One reading takes at most 30 seconds. A first reading of very many tags takes several attempts, with `ScanFailed` in between.

## Storage limits

Two limits hold what a Registry may store. Both are optional.

| Limit | Holds | Set by |
|---|---|---|
| `spec.quotaGB` of a Registry, in GiB | that Registry | who may update the Registry |
| `spec.quota.registryStorage` of a Project, a quantity such as `50Gi` | all Registries of the project together | who may set the quota of the project |

A tenant can set a ceiling `spec.quota.registryStorage`.
It limits the sum of the project limits, like the [other ceilings](tenancy.md#quota): every project of the tenant must set `registryStorage`.
A project that the ceiling does not allow takes no push at all.
With no limit, a project can fill the bucket.
The limit `0` refuses every push.
The path `seed` and the mirrors have no such limit.

```sh
kubectl patch project web --type merge -p '{"spec":{"quota":{"registryStorage":"50Gi"}}}'
```

### What counts

The status, the limits and the gate use one rule.

- A blob or a manifest counts with its real size when a manifest of the Registry names it. The manifest needs no tag.
- A blob without a manifest counts when it was uploaded after the last successful [garbage collection](#garbage-collection). This covers a refused or broken push and the layers of a deleted image.
- A blob that several repositories of one Registry hold counts once.
- A blob that two Registries hold counts in both. So the use of a project is the sum of its Registries.
- An upload that still runs does not count in the status. The gate counts it when it ends.
- A blob that is older than the last collection and has no manifest counts again when a new manifest names it.

So a deleted manifest frees the layers that are older than the last collection at once, and the newer ones at the next collection.
Deleting a Registry frees everything of it at once.

### What the gate checks

The gate refuses with `403` and the code `DENIED`.

| Request | Refused when | Data |
|---|---|---|
| Start of an upload, also a mount | the use has reached a limit | `status.usedBytes` of the Registries |
| | the Registry has 100 unfinished uploads | the bucket |
| Upload of data | it does not fit into the room that is left | `status.usedBytes` of the Registries |
| End of an upload | the Registry would go over a limit | the bucket for this Registry, the status for the other Registries of the project |
| Manifest | the same | the same |

A pull and a delete are never refused. A Registry without a limit is not checked at all.

At the end of an upload and at a manifest, the gate also counts what the other writes of the Registry add, which run at the same time.
It records each of these writes in the bucket, under `bedrock/reservations/`, so all replicas of the gate see it.
So uploads that end together and do not fit together can all be refused, also when some of them alone fit. Push again.

An unfinished upload counts against no limit. It holds at most what was left when its data arrived.
So the bucket can hold up to 100 times that for a Registry, for about a day.
The registry removes the upload after 24 hours. The operator removes its data, which the registry leaves behind.

The gate holds a manifest in memory while it counts. One replica counts two manifests of a Registry and eight in total at once.
A manifest that waits longer than a minute gets `429` and the code `TOOMANYREQUESTS`.
A manifest must arrive within 30 seconds.

`status.usedBytes` of the other Registries follows a push or a delete after a few seconds.
Pushes to two Registries of one project within these seconds can end over the limit of the project.
The blobs of a refused push stay. They count until the next garbage collection, so the Registry can stay full until then.

A project over a lowered limit keeps its images. It can pull and delete them, and takes no push.

The condition `QuotaExceeded` of a Registry is `True` while no upload can start.

| Reason | Meaning |
|---|---|
| `RegistryLimit` | `spec.quotaGB` is reached. |
| `ProjectLimit` | The limit of the project is reached, or the ceiling of the tenant allows the project no push. The message says which. |
| `WithinQuota` | The status is `False`. |

### What the client shows

The message names the limit, the use and the limit value. One of these:

```
the storage limit of the project (registryStorage) is reached: 1.2 MiB of 1.0 MiB are used; delete images and let the garbage collection run, or raise the limit
the upload does not fit the storage limit of the project (registryStorage): 0 B of 1.0 MiB are used; delete images and let the garbage collection run, or raise the limit
the image does not fit the storage limit of the project (registryStorage): 2.0 MiB of 1.5 MiB would be used; delete images and let the garbage collection run, or raise the limit
```

For `quotaGB` the message says `the Registry (quotaGB)`.
A Registry with too many unfinished uploads says `the Registry has 100 unfinished uploads; finish or cancel them, or wait a day until the registry removes them`.
A project that its tenant does not allow to push gets `the project takes no push:` and the reason.

| Client | What it shows |
|---|---|
| `docker push` | `error from registry: <message>`. The layers show `Unavailable` or `Pushed` above it. |
| `crane push` | `Error: PUT https://<host>/v2/<path>/manifests/<reference>: DENIED: <message>`. For an upload the request is `POST` or `PATCH` on `blobs/uploads/`. |
| `docker buildx imagetools create` | `ERROR: ... 403 Forbidden`, then `denied: <message>`. |

### Cap of the bucket

The Setting `registry.max-size` holds the whole bucket to a size, with a quota of the object store.
It counts everything in the bucket: hosted and seeded images, blobs that wait for garbage collection and unfinished uploads.
The registry removes an unfinished upload after 24 hours, and the operator removes its data.

A full bucket takes no push and no seed. Pulls of stored images and deletes go on, so seeded images stay usable.
The gate does not know the cap. A push over it fails with an error of the registry: the clients retry, and then show `500 Internal Server Error` or `unknown error`.
For a Registry with a limit, the gate cannot write its record then, and answers `503` with `the registry cannot check the storage limit now`.
Free space by deleting images and running the garbage collection, or raise the cap. Seed the platform images before you set a small cap.

## Retention rules

`spec.retention` removes images that a Registry no longer needs. A removed image cannot be brought back.

```yaml
spec:
  retention:
    keepLastN: 10
    retainDays: 30
    tagPattern: "dev-*"
    retainUntagged: false
    schedule: daily
```

| Field | Meaning |
|---|---|
| `keepLastN` | Keep this many of the newest tags of each repository. |
| `retainDays` | Keep a tag that was pushed within this many days. |
| `tagPattern` | The tags that the two rules apply to, as a shell pattern. Empty means all. Other tags stay. |
| `retainUntagged` | Keep images without a tag. |
| `schedule` | `daily` (also when empty), `hourly`, or `off`, which runs a cleanup only on request. |

A tag stays when one of the set rules keeps it. Tags of the same time stay together.

**Nothing is removed while neither `keepLastN` nor `retainDays` is set.** Without `spec.retention` nothing is removed at all.

A cleanup first removes tags. Then, unless `retainUntagged` is `true`, it removes the manifests that no tag names. This also covers images that were pushed or [seeded](#seed-images-without-upstream-access) by digest only. A manifest stays when:

- another tag names it,
- it was pushed less than 24 hours ago,
- an image index that stays names it,
- it refers to a manifest that stays (`subject`, for example a signature or a list of parts),
- a tag such as `sha256-<digest>.sig` attaches it to a manifest that stays, or to one that the repository does not hold,
- a tag such as `sha256-<digest>.sig` attaches a manifest to it that was pushed less than 24 hours ago,
- a workload of the project [names it by digest](#images-in-use).

A tag of the form `sha256-<digest>`, with or without a suffix, attaches its manifest to the manifest of that digest. Signatures and attestations use it. The rules for tags never match it, and it does not keep the manifest of that digest. So a signed image goes like any other image, and its signature goes with it: a cleanup removes the image, then the `sha256-*` tags of it and their manifests. A cleanup that stops in between leaves at most a signature without its image, never an image without its signature. Such a signature stays. With `retainUntagged: true` all of them stay. A signature that is kept in another repository than its image stays.

In a repository with a manifest that cannot be read, only the rules for tags apply.

### Images in use

A cleanup removes no manifest whose digest a workload of the namespace of the Registry names as `@sha256:`. These are the workloads:

- a Pod,
- a Deployment,
- a [Container](containers.md),
- a KubeVirt `VirtualMachine` with a `containerDisk`,
- an [Image](images.md) with a registry source.

While the operator cannot list them, the cleanup removes nothing, neither tags nor manifests. The condition has the reason `Failed`. With `retainUntagged: true` the operator does not list them.

A build result, a workload of another namespace and a workload of a [Kubernetes cluster](clusters.md) keep nothing. A removed image that they name by digest cannot be pulled again.

The blobs stay in the bucket until [garbage collection](#garbage-collection).

### See what goes first

`status.nextRetention` shows what a cleanup would remove now: the numbers `tags` and `manifests`, the first 50 in `remove`, and in `time` when the next cleanup runs.

```sh
kubectl -n acme-prod get registry images -o jsonpath='{.status.nextRetention}{"\n"}'
```

The numbers and names are a preview only when `previewed` is `true`. A preview that fails leaves the last one in place.

New and changed rules wait one interval of their schedule before the first cleanup. A scheduled cleanup runs only after a preview was written. If its time comes and none was, the operator writes the preview and waits one more interval. To run a cleanup at once, give the Registry a new value of the annotation:

```sh
kubectl -n acme-prod annotate registry images bedrock.cloudyfolks.io/run-retention="$(date +%s)" --overwrite
```

A value that is there when the rules are first set starts nothing. Each value starts one cleanup.

`status.lastRetention` shows the last cleanup that removed something: `time`, `removedTags`, `removedManifests` and the first 50 names in `removed`. The log of the operator names each one with its digest.

The condition `RetentionReady` shows the state:

| Reason | Meaning |
|---|---|
| `Ready` | The rules apply. The message says when the next cleanup runs. |
| `NoRule` | Neither `keepLastN` nor `retainDays` is set. |
| `InvalidTagPattern` | `tagPattern` is no valid pattern. |
| `ProjectSuspended` | The project is suspended. After it is resumed, the next cleanup is one interval away. |
| `PushRunning` | A manifest is pushed. The cleanup tries again. |
| `Running` | A long cleanup goes on, or the Registry changed and the cleanup starts over. |
| `GarbageCollection` | The cleanup waits for the [garbage collection](#garbage-collection). |
| `Failed` | The cleanup stopped. The message says why. It is tried again. |

Another reason is the one of `Ready`: the Registry is not ready.

### How a cleanup removes

The operator removes through the gate, like every write. It signs a token for this: it lives for one minute, covers one repository and can only delete.

The registry removes every tag of a manifest that is deleted by digest. So the gate holds a manifest push while a cleanup removes, and a cleanup waits while a manifest is pushed. Both note this in the bucket, under `bedrock/reservations/`, so all replicas of the gate see it. The operator also reads the tags again before each deletion.

A push that does not pass the gate is not held: a host can reach the port of the registry. A tag that such a push writes between the last reading and the deletion is removed with its manifest.

A bucket that is over its [cap](#cap-of-the-bucket) takes no note, so no cleanup runs there.

## Webhooks

A Registry calls a URL when an image is pushed to it or deleted from it.

```yaml
spec:
  webhook:
    url: https://hooks.example.com/registry
    authHeaderSecretRef:
      name: hook
      key: authorization
```

`authHeaderSecretRef` is optional. It names a key of a Secret in the same namespace. Its value goes into the `Authorization` header of each call, for example `Bearer 0123456789`.
The Secret must have the type `registry.cloudyfolks.io/webhook`:

```sh
kubectl -n acme-prod create secret generic hook --type=registry.cloudyfolks.io/webhook --from-file=authorization=header.txt
```

Bedrock copies the value into the namespace `bedrock-registry`. A changed Secret takes effect within five minutes.
The copy is removed while the Registry is not ready.
Who may update the Registry can send every Secret of this type in the namespace to a URL. No other Secret is sent.

### The call

Each event is one `POST` with a JSON body:

```json
{
  "id": "0f6f0c2e-6c0a-4f0e-9a53-1f0f5b7a2a11",
  "time": "2026-10-01T09:00:00Z",
  "action": "push",
  "host": "registry.example.com",
  "repository": "acme-prod/images/app",
  "tag": "v2",
  "digest": "sha256:9b2c5f0e2a6d4c1f8e7a3b5d9c0e1f2a3b4c5d6e7f8091a2b3c4d5e6f708192a"
}
```

| Field | Meaning |
|---|---|
| `action` | `push`: a manifest was stored. `delete`: a tag or a manifest was deleted. |
| `tag` | The tag of the push or of the deletion. Not there when the request named a digest. |
| `digest` | The manifest. Not there for the deletion of a tag. |

A push of a multi-platform image gives one event for each platform and one for the index.
A deletion by digest removes every tag of the manifest and gives one event.

Deletions by a user and by the [retention rules](#retention-rules) send `delete`.
The deletion of a whole Registry and the [garbage collection](#garbage-collection) send nothing.
A write to the path `seed` sends nothing.

### Delivery

A push and a deletion never wait for a call. Delivery is best effort:

- The receiver answers with a `2xx` status within 10 seconds. Redirects are not followed.
- A call that fails is tried three more times, after 1, 5 and 25 seconds. Then the Registry gets a `Warning` Event with the reason `WebhookFailed`.
- The calls of one Registry go out one after the other from each gate replica. Two replicas send independently, so sort by `time`, not by arrival.
- One replica holds at most 100 events of a project. When it holds 1000 in all, it takes an event only from a project with fewer than 5 waiting. It drops what does not fit and writes that to its log only.
- Events that wait are lost when a gate Pod stops.

### Where a call can go

The URL is `https`, without a user or a password, and the certificate is one of a public certificate authority.
The gate checks the address of each connection, after it resolves the name. It uses IPv4 only and no proxy.
It connects to:

- a public address,
- an address of a [provider network](network.md#provider-network-roles) with the role `tenant`, also a private one. Not its gateway and not its `excludeIPs`.

It never connects to the pod, service, join and management networks, the API address (which also serves the platform), the addresses of the Hosts, a provider network with another role, `network.reserved-cidrs` or `registry.webhook-blocked-cidrs`.
Bedrock knows the addresses of a Host that its Node object holds. Add other public addresses of the platform to `registry.webhook-blocked-cidrs`.

The condition `WebhookReady` of a Registry with a webhook shows the state. It does not say whether the receiver answers.

| Reason | Meaning |
|---|---|
| `Ready` | Events are sent. |
| `URLInvalid` | The URL has no host, or holds a user or a password. |
| `SecretMissing` | The Secret or its key does not exist, the Secret has another type, or the key holds no header value of one line. No event is sent. |

Another reason is the one of `Ready`: the Registry is not ready.

```sh
kubectl -n acme-prod get events --field-selector reason=WebhookFailed
```

## Delete a Registry

Deleting a Registry deletes its repositories.
A Registry without an image goes at once after the wait below.
A Registry with images stays until `spec.forceDestroy` is `true`, or until its namespace is deleted.

```sh
kubectl -n acme-prod delete registry images --wait=false
kubectl -n acme-prod patch registry images --type merge -p '{"spec":{"forceDestroy":true}}'
```

From the moment of the delete, no login can pull from the path or push to it.
Bedrock waits two and a half minutes, so every token of the Registry has expired, and then removes the repositories.
The name stays taken until then, so a new Registry of this name never sees the old images or an old token.
This works while the addon is off.
The blobs stay in the bucket until garbage collection, because other repositories can share them.

A [suspended project](#suspended-projects) keeps its images. [Retention rules](#retention-rules) remove nothing there. Only a deletion removes them.

| Reason of `Ready` | Meaning |
|---|---|
| `NotEmpty` | The Registry holds images. Set `forceDestroy`. |
| `Deleting` | Bedrock waits until the tokens have expired. |
| `GarbageCollection` | Bedrock waits until the [garbage collection](#garbage-collection) has ended. |
| `StorePending` | The object store does not answer. Bedrock tries again, and the Registry stays. |

A `RegistryCredential` is a robot login for one Registry.

| Permission | Actions |
|---|---|
| `pull` | Pull. |
| `pushPull` | Pull and push. |
| `manage` | Pull, push and delete. |

Bedrock writes the Secret `<name>-docker` in the namespace of the credential.
Its type is `kubernetes.io/dockerconfigjson`, so a Pod can use it as an `imagePullSecret`.
It also has the keys `host`, `username` and `password`.
The user name is `robot+<namespace>+<credential>`.
Bedrock keeps only a SHA-256 digest of the password. The password itself is only in this Secret.

```sh
kubectl -n acme-prod get secret ci-docker -o jsonpath='{.data.password}' | base64 -d |
  docker login registry.example.com -u 'robot+acme-prod+ci' --password-stdin
```

To get a new password, change the annotation `bedrock.cloudyfolks.io/reset-secret` of the credential to a new value.
Deleting the credential ends the login. A token that was issued before lives for at most one minute.

| Reason of `Ready` | Meaning |
|---|---|
| `RegistryNotAvailable` | The addon is off or `registry.host` is empty. |
| `RegistryNotFound` | The Registry of `registryRef` does not exist. |
| `RegistryNotReady` | The Registry of `registryRef` has no path yet. Its `Ready` condition says why. Bedrock writes the Secret when the path is set. |
| `SecretNameTaken` | A Secret `<name>-docker` exists and the credential does not own it. |

A user or a ServiceAccount can also log in. The user name is free. The password is a token that the Kubernetes API accepts.
An access token from sign-in expires after 10 minutes. Use an [API token](authn.md#api-tokens) for `docker login`, a large push or a seed.
The project role decides the access to each Registry of a project:

| The identity may | Access |
|---|---|
| `get` the Registry | Pull. |
| `update` the Registry | Pull and push. |
| `delete` the Registry | Pull, push and delete. |

One token covers at most 4 registry paths and 16 scopes. The path `seed` counts as one.

## Suspended projects

In a [suspended project](tenancy.md#suspend-a-tenant-or-a-project), the token service gives a robot no login. A user gets pull at most, unless the user may suspend projects. A request on behalf of a customer gets pull at most too. A token that was issued before lives for at most one minute. The images stay.

So a Pod whose `imagePullSecret` is a robot secret of the project cannot pull. A [Container](containers.md) pulls at each start of a pod, so its new pods do not start until the project is resumed. Running pods keep running.

## Seed images without upstream access

A cluster without upstream access gets its images from an OCI layout that an operator carries in.
`bedrock registry seed` copies one image from the layout into the registry.
The target names the image by digest. A tag is refused.

```sh
export BEDROCK_REGISTRY_PASSWORD=...
bedrock registry seed \
  --layout ./images \
  --target registry.example.com/seed/library/nginx@sha256:<digest> \
  --username admin
```

The command reads the whole graph in the layout first: an image index, each image, its config and its layers.
It checks the size and the digest of each object before the first request.
It refuses an object with a foreign URL, a `subject` or inline data.
It uploads only what the registry does not have, and then reads each object back.
A second run uploads nothing. Run the command again after an interruption.

| Flag | Meaning |
|---|---|
| `--password-file` | File with the password. The default is the variable `BEDROCK_REGISTRY_PASSWORD`. There is no password argument. |
| `--ca-file` | CA certificate of the registry. |
| `--token-realm` | Address of the token service, when it is not on the registry host. By default the command sends the password only to the registry host. |
| `--plain-http` | Allow a registry without TLS. For tests only. |
| `--max-bytes` | Largest total size of the image. The default is 16 GiB. |

The path `seed` is shared. A repository there is `<host>/seed/<repository>`.
Every login can pull from it.
Only an identity that may `update` the Addon `registry` can push to it or delete from it.
A project seeds its own images into its own Registry with a `pushPull` credential.

The command does not move tags. Pull a seeded image by digest.

[Retention rules](#retention-rules) of a `Registry` remove an image that no tag names. To keep images that you seed by digest, set `retainUntagged: true` or give each a tag. The path `seed` has no `Registry`, so no rule applies there.

## Free a path by hand

A new Registry gets `PathNotEmpty` when the bucket still holds images under its path.
This happens when somebody removed the finalizer of the old Registry by hand, or when `registry.bucket` changed between the old Registry and its deletion.
An administrator then frees the path by hand. Delete the Registry first.
This example frees `acme-prod/images`. It needs the AWS CLI.

```sh
kubectl -n rook-ceph port-forward service/rook-ceph-rgw-bedrock-rgw 8080:80 &
key() { kubectl -n bedrock-registry get secret bedrock-registry -o jsonpath="{.data.$1}" | base64 -d; }
AWS_ACCESS_KEY_ID=$(key REGISTRY_STORAGE_S3_ACCESSKEY) \
AWS_SECRET_ACCESS_KEY=$(key REGISTRY_STORAGE_S3_SECRETKEY) \
AWS_DEFAULT_REGION=us-east-1 \
  aws --endpoint-url http://127.0.0.1:8080 s3 rm --recursive \
  s3://bedrock-registry/hosted/docker/registry/v2/repositories/acme-prod/images/
```

Keep the slash at the end. Without it the command also deletes paths such as `acme-prod/images-old`.
Use the bucket of the Setting `registry.bucket`.
A new Registry with this name gets the path on its next check, within a minute. The registry needs no restart.
This removes the repositories. Their blobs stay in the bucket until garbage collection.

## Garbage collection

Deleting a manifest, a Registry or an upload leaves blobs in the bucket.
The garbage collection removes the blobs that no manifest names.
It never removes a manifest. So an image without a tag stays, and a [seeded image](#seed-images-without-upstream-access) pulls as before.

It starts at the time of the Setting `registry.gc-schedule`. To start it at once, give the Addon a new value of the annotation:

```sh
kubectl annotate addon registry bedrock.cloudyfolks.io/run-garbage-collection="$(date +%s)" --overwrite
```

A changed schedule starts its first collection at its next time. The Setting refuses a schedule that never fires, such as the 30th of February.

Each value starts one collection. Without a blob to remove, nothing happens and pushes go on.
A new collection does not start during a platform upgrade or while the hosted registry is not ready. It starts after that.

Distribution removes blobs safely only while it takes no write. So a collection runs in these steps:

1. The gate refuses every write. `docker push` shows: `the registry removes unused blobs and takes no push now; try again in a few minutes`.
2. The hosted registry rolls its Pods to read-only.
3. A Job `registry-gc` runs `registry garbage-collect`.
4. When no Pod of the Job is left, the hosted registry rolls back, and the gate takes writes again.

Pulls go on the whole time. The mirrors are not part of it.
A push that runs when a collection starts fails. Push again after it.

The condition `GarbageCollection` of the Addon shows where it is:

| Reason | Meaning |
|---|---|
| `Idle` | No collection runs. The message says what the last one did, for example `run 17 freed 12 blobs of 48000000 bytes`. |
| `Draining` | Writes are refused. The registry turns read-only. |
| `Collecting` | The Job runs. |
| `Restoring` | The registry takes writes again soon. |
| `Failed` | The last collection failed. The message says why. Writes work. |

While the addon is off, the condition does not show `Failed`. The message of `Idle` says how the last collection ended.

Every step has an end:

- A registry that is not read-only after ten minutes ends the collection with `Failed`.
- The Job has one hour. It runs the collector at most twice.
- A registry that has not rolled back after ten minutes takes writes all the same.

One case needs an administrator. A Pod of the Job on a dead host can still run.
Writes stay refused until the host is [fenced](maintenance.md#host-fencing) or [removed](runbooks/remove-host.md), because a collector beside new pushes removes their blobs.
The alert [BedrockRegistryGarbageCollectionStuck](alerts.md#bedrockregistrygarbagecollectionstuck) fires after two hours.

While a collection runs, these wait for its end: the removal of the images of a deleted Registry, a cleanup by [retention rules](#retention-rules), a [rotation of the token key](#rotate-the-token-key) and turning the addon off.
A restart of the operator loses nothing. It goes on with the step that the ConfigMap `registry-state` names. While no operator runs, a collection does not move on, and writes stay refused.

## Registry mirrors

A `RegistryMirror` is a pull-through cache of one upstream registry.
It is cluster-scoped, so it is an object of the administrator.

```yaml
apiVersion: registry.cloudyfolks.io/v1alpha1
kind: RegistryMirror
metadata:
  name: dockerhub
spec:
  upstream: docker.io
```

The mirror serves `registry.example.com/mirrors/dockerhub/<upstream repository>`, for example `registry.example.com/mirrors/dockerhub/library/alpine:3.22`.
`status.endpoint` holds this path.
It fetches an image from the upstream on the first pull and drops it after `spec.ttl`.

| Field | Meaning |
|---|---|
| `spec.upstream` | The registry as image references name it, such as `docker.io` or `ghcr.io`. A new upstream is a new mirror. |
| `spec.url` | `https` URL of the upstream. Default: `https://` and `spec.upstream`. For `docker.io` it is `https://registry-1.docker.io`. |
| `spec.trustedRealms` | `https` origins of the token service of the upstream, when it is not at the origin of `spec.url`. |
| `spec.caBundle` | PEM certificates of the CA of the upstream, when a public CA did not sign its certificate. |
| `spec.credentialsSecretRef` | The login of the upstream, see below. It cannot be added or removed later. |
| `spec.shared` | Opens a mirror with a login to every user and every host. |
| `spec.ttl` | Time after which the mirror drops a cached image. Default `168h`, at least `1h`. |

The condition `Ready` of a mirror shows its state.

| Reason | Meaning |
|---|---|
| `Ready` | The mirror runs. |
| `RolloutPending` | The mirror is not running yet. |
| `RegistryNotAvailable` | The addon is off, or `registry.host` is empty. |
| `UpstreamNotAllowed` | The upstream is this registry. |
| `UpstreamTaken` | An older mirror has this upstream. |
| `SecretMissing` | The Secret of the login is missing or wrong. The message says why. |
| `InvalidSettings` | A Setting of the mirrors has a wrong value. |
| `StorePending` | The object store user or the bucket is not ready yet. |
| `BucketNotOwned` | The bucket exists and another identity owns it. |
| `CapFailed` | The object store refused the cap of the bucket. |
| `MissingCRD` | Rook is not installed. |
| `ApplyFailed` | The API server refused an object of the mirror. |

### Hosts pull through the mirrors

containerd on every Host pulls an image of `spec.upstream` through the mirror. No image reference changes.
This holds for a mirror that is `Ready` and open to all, see [who may pull](#who-may-pull).

The agent writes `/etc/k0s/containerd.d/certs.d/<upstream>/hosts.toml`. containerd asks, in this order:

1. the mirror,
2. `spec.registry.mirror` of the `Cluster`, when it is set,
3. the upstream itself.

It goes on to the next one when a request fails, so a pull does not depend on the mirror.
A mirror that does not take a connection is left after 3 seconds.
A mirror that holds a request, for example while it fetches a large layer, is left after 30 seconds. The mirror goes on with the download.
The pull secret of a Pod does not reach the mirror, only the registry that asks for it.

The file holds the password with which the Hosts pull, and only root reads it.
containerd reads it at the next pull. Nothing restarts.
A mirror that is deleted or not `Ready` leaves the Hosts.

A Host with a hand-written `certs.d/_default` gets no mirror, because a directory of one registry goes before `_default`.
A hand-written `certs.d/<upstream>` stays. The Host reports both, see [registry configuration on the hosts](install-datacenter.md#registry-configuration-on-the-hosts).

Builds and image imports do not use the mirrors.

### Who may pull

| Mirror | Who may pull |
|---|---|
| Without a login, or with `spec.shared: true` | Every login of the registry, and every Host. So every Container can run its images, without a pull secret. |
| With a login and without `spec.shared` | A user who may update the RegistryMirror. No robot and no Host. |

Nobody can push to a mirror. A pull passes the gate, which checks the login.

### The login of an upstream

Create the Secret in `bedrock-registry`, and name it in `spec.credentialsSecretRef`.

```sh
kubectl -n bedrock-registry create secret generic ghcr-login --type=registry.cloudyfolks.io/upstream \
  --from-literal=url=https://ghcr.io --from-literal=username=<user> --from-literal=password=<token>
```

The Secret must have the type `registry.cloudyfolks.io/upstream`, and its key `url` must be the URL of the mirror.
So a mirror cannot send another Secret of the namespace to an address.

What the login can read at the upstream, everyone who may pull through the mirror can read.
Use a login that reads only what you want to share, and set `spec.shared` only then.

### Upstreams

The upstream must meet these rules of Distribution:

- It answers when the mirror starts. A mirror that restarts during an outage of its upstream does not start, and serves nothing, also not what it cached.
- Its token service has the origin of `spec.url`, or is in `spec.trustedRealms`. Docker Hub needs neither.
- When it redirects a download to another host, port or scheme, the DNS of the cluster gives the target host a public address. A DNS service that answers with a private or `100.64.0.0/10` address makes the pull fail. The log of the mirror then says `refusing non-public upstream redirect destination`.

A tag is read from the upstream first.
On any error of the upstream, a running mirror answers with the digest that it last saw for the tag.
This includes a rate limit, a refused login and a tag that is deleted upstream. containerd then does not ask the upstream itself.
`spec.ttl` does not limit this. It drops cached images, not what the mirror knows about tags.
To drop it, delete the mirror.

With the Setting `egress.http-proxy`, a mirror reaches its upstream through the proxy. `egress.no-proxy` names the hosts that it reaches directly.

In a cluster without upstream access, create no RegistryMirror.

### Downloads

The mirror checks the digest of a whole blob before it sends the first byte of it.
So the first pull of a large layer starts late.
The mirror has one hour to fetch and store a blob (`cachewritetimeout: 1h`). It goes on when the client gives up, so a later pull finds a slow blob.

An upstream download that stalls and keeps its connection open holds every later pull of that blob.
The hold stays when the upstream works again. It can last the whole hour. Then the held pulls fail, and the next pull fetches the blob again.
To end the hold at once, restart the mirror:

```sh
kubectl -n bedrock-registry rollout restart deployment mirror-dockerhub
```

### Storage

All mirrors share the bucket of `registry.mirror-bucket`, and each mirror has its own root in it.
The bucket belongs to the object store user `bedrock-registry-mirrors`.
`registry.mirror-max-size` holds the bucket to a size. A full bucket caches nothing new.
A download that stopped can leave parts in the bucket. The operator removes them after a day.
Deleting a mirror stops it and removes what it cached.

## Why seeded images are never evicted

The hosted registry and the mirrors are separate Distribution processes.
They use separate buckets, and separate object store users.

Distribution evicts only in proxy mode, and only what its own scheduler recorded.
The hosted registry does not run in proxy mode. It has no scheduler and no TTL.
So nothing in a mirror or in a TTL evicts a hosted image.
A hosted image goes when someone with the `manage` permission deletes it, or by the [retention rules](#retention-rules) of its `Registry`.

Bedrock does not use one registry with a list of pinned images.
Distribution has no such list. An eviction that depends on a list fails open when the list is wrong.
Two buckets fail closed: the key of a mirror cannot write a hosted image.

## Rotate the token key

The Secret `registry-token-keys` holds the keys `current`, `next` and `previous`.
The registries trust all three, so a rotation rejects no valid token.

```sh
kubectl annotate addon registry bedrock.cloudyfolks.io/rotate-registry-token-key="$(date +%s)" --overwrite
```

Each new value of the annotation rotates once: `next` becomes `current`, and Bedrock makes a new `next`.
Bedrock waits until every registry Pod runs with the published keys, and until no [garbage collection](#garbage-collection) runs. Until then the reason is `RotationPending`.
The gate reads the new key without a restart.

## Limits

- A [webhook](#webhooks) call can be lost, and a receiver with a certificate of a private authority is not called.
- Pushes to two Registries of one project that run at the same time can pass the [limit of the project](#storage-limits).
- Unfinished uploads count against no storage limit.
- A project with very many tags or blobs makes each read of its Registry slow: the operator lists the whole path each time.
- A garbage collection refuses every push while it runs. Choose a quiet time for `registry.gc-schedule`.
- A manifest without a tag stays, with its layers. Delete it to free them.
- No limit on failed logins in the gate. Limit them at the edge.
- The NetworkPolicies guard the hosted registry and the mirrors. The gate accepts connections from every pod.
- A mirror runs one Pod. While it moves to another host, pulls through it fail.
- A client outside the cluster needs the CA of the platform with the `bedrock-ca` issuer.

## Test against a real registry

The integration test starts Distribution containers and an S3 server. It uses the rendered configuration and the registry image of the addon. It sends every write through the gate. It compares the status of a Registry with what was pushed, so it guards the storage layout that the operator reads. It runs a garbage collection as the addon does, pushes with `docker` while writes are refused, pushes over a storage limit, and receives the webhook calls of the gate. It needs Docker.
CI runs it on every change to the code.

```sh
REGTEST_S3_IMAGE=chrislusf/seaweedfs:4.48 \
  go test -tags registryintegration -run Integration ./internal/registry -count=1
```

`REGTEST_DOCKER` sets the Docker command, for example `sudo -n docker`. The test removes its containers and its network.
