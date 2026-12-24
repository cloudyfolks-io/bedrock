# Builds

## What the build area does

The build area builds container images for projects.
A user creates a Build in a project namespace.
The Build names a git revision, a build type and a registry image.
The operator makes one Job from the Build.
The Job clones the revision, builds the image and pushes it to the registry.
The operator writes the result to the `status` field of the Build.
The proxy gives the logs.

The project namespace must have the labels `bedrock.cloudyfolks.io/tenant` and `bedrock.cloudyfolks.io/project`.
Without these labels the operator creates nothing.
The condition `Ready` shows the reason `NotInProject`.

A Build is immutable.
You cannot change the `spec` after the create.
To build another revision, create a new Build.
To cancel a Build, delete it.

The area has no queue, no limit on the number of builds and no build minutes.
It does not poll an SCM and it does not deploy the image.
A product that sits on top of Bedrock does these jobs.

## An optional product

Build is an optional product. The core release does not need it.

- A release includes Build only when `release/components.yaml` lists the component `build`.
  The component installs no object. It carries the two build images of the offline bundle.
  The operator starts the Build controllers only for a release that lists the component.
  With a release that does not list it, the kinds exist and nothing reconciles them.
- The Setting `build.enabled` turns the product on. The default is `false`.
  While it is not `true`, the operator makes no Job and reads no Secret, and a Build waits with the reason `BuildDisabled`.
- A build also needs the Addon `kata`. See [The Kata rule](#the-kata-rule).

Turn the product on:

```
kubectl patch setting build.enabled --type merge -p '{"spec":{"value":"true"}}'
```

A Build that waited starts when the Setting changes.
The registry is not part of the product. A Build pushes to any OCI registry that the push Secret can write to.

## Kinds

### BuildConfig

A `BuildConfig` is an optional, editable recipe in a project namespace. Creating or editing one does not start a build.
It uses the `Build` spec below, with `type` limited to `dockerfile`, and two history limits.
The name of a BuildConfig is a DNS label of at most 63 characters.
For private repositories, Dadehat owns the SCM connection and supplies the existing scoped project source Secret.
Set `source.git.secretRef` to its name. For public repositories, omit the reference.
Only the Secret name is copied into the Build.
Bedrock does not connect to SCM providers or issue source credentials.

| Field | Meaning |
|---|---|
| `successfulBuildsHistoryLimit` | The number of `Succeeded` Builds of this BuildConfig to keep. The default is 5. From 0 to 100. |
| `failedBuildsHistoryLimit` | The number of `Failed` Builds of this BuildConfig to keep. The default is 5. From 0 to 100. |

The operator deletes the oldest finished Builds above a limit, with their Job, pod and logs.
It never deletes a Build that is not finished.
It deletes only a Build that has the label `bedrock.cloudyfolks.io/build-config` with the name of the BuildConfig and the annotation `bedrock.cloudyfolks.io/build-config-uid` with its UID.
A Build that you create by hand has neither, and the operator never deletes it.
The limits do not count the image in the registry. The operator never deletes an image.

```yaml
apiVersion: compute.cloudyfolks.io/v1alpha1
kind: BuildConfig
metadata:
  name: shop
  namespace: acme-web
spec:
  source:
    git:
      url: https://git.example.com/acme/shop.git
      revision: main
      secretRef: git-credentials
  output:
    image: registry.example.com/acme/shop:dev
    pushSecretRef: registry-credentials
  network:
    subnetRef: default
```

Apply the recipe with `kubectl apply`, then send the start request to the Bedrock API proxy:

```sh
curl -fsS -X POST \
  -H "Authorization: Bearer ${BEDROCK_TOKEN}" \
  -H 'Content-Type: application/json' \
  -d '{"name":"shop-1"}' \
  "${BEDROCK_API}/apis/compute.cloudyfolks.io/v1alpha1/namespaces/acme-web/buildconfigs/shop/instantiate"
```

Set `BEDROCK_API` to the Bedrock API proxy URL and `BEDROCK_TOKEN` to a caller bearer token.
The caller needs `get` on `buildconfigs`, `create` on `buildconfigs/instantiate`, and `create` on `builds` in that project.
Project editors and owners have those grants. Viewers can read recipes and runs.
The proxy uses the token of the caller for the read of the recipe and for the create of the Build, so a role of another project gives nothing here.

Start returns `201` with the newly created `Build`.
The run name is optional. With the body `{}` the API server picks a name that starts with the name of the BuildConfig, for example `shop-x7k2p`. Two starts at the same time then never collide.
A supplied run name must be a DNS label of at most 52 characters. Supply one when you need to retry safely.
If the response is lost, look up the Build by the requested name in the same project. If it exists, check its recipe UID, generation and spec before treating it as the intended run.
If the Build is absent, retry with the **same name**. A retry that wins creation uses the recipe as it exists at that time.
If the recipe exists and the name is already in use, the API returns `409` and leaves the existing Build untouched. A `409` does not confirm that your first request succeeded.
Each run snapshots the recipe spec and records its name, UID and generation in annotations. The label `bedrock.cloudyfolks.io/build-config` holds the name, so `kubectl get builds -l bedrock.cloudyfolks.io/build-config=shop` lists the runs.
Editing the recipe leaves existing runs intact. Deleting the recipe also leaves them: no owner reference ties a Build to its BuildConfig, and the history limits stop for these runs. Delete them yourself.
This snapshots the git revision string, not a resolved commit. The field `status.commit` of the Build shows the commit that the clone used. Pin a commit in the recipe when the source must be reproducible.

The start endpoint is Bedrock-proxy-only and uses a Bedrock request body with the run name. It does not implement `oc start-build` compatibility, automatic triggers, dry-run, or run overrides.
On `api.<host>`, the endpoint takes Kubernetes [impersonation](proxy.md#impersonation) and creates the Build as the impersonated user. The console drops the headers.
Buildpacks still work with direct `Build` creation.

### Build

| Field | Meaning |
|---|---|
| `type` | `dockerfile` (the default) builds with BuildKit. `buildpacks` builds with Cloud Native Buildpacks. |
| `source.git.url` | The `https` URL of the repository. It has at most 512 characters and holds no user name. |
| `source.git.revision` | A commit, tag or branch. It has no space, does not start with `-` and has at most 255 characters. The clone resolves it to a commit before it checks it out. |
| `source.git.secretRef` | The name of a Secret with the keys `username` and `token`, the key `ca.crt`, or all three. Optional. A public repository with a public certificate needs none. See [Credentials](#credentials). |
| `contextPath` | The directory of the build context in the repository. The default is `.`. It is relative and has no `..`. |
| `dockerfilePath` | The path of the Dockerfile in the repository. The default is `Dockerfile`. It is relative and has no `..`. Only the type `dockerfile` reads it. |
| `output.image` | The image to push, for example `registry.example.com/acme/shop:1`. |
| `output.pushSecretRef` | The name of a Secret of the type `kubernetes.io/dockerconfigjson` that can push the image. |
| `cache.enabled` | Keep a build cache in the registry, in the image `<repository>:cache`. |
| `size` | `s`, `m` (the default) or `l`. See the table of sizes. |
| `timeout` | The time limit. The default is the Setting `build.default-timeout`. It cannot be above `build.max-timeout`. |
| `network.subnetRef` | Optional. The project Subnet for the build pod. Omit it to use managed egress. |

The name of a Build has at most 52 characters and is a DNS label.

Each size sets the same values for each container of the build pod.
A request is half of the limit.
The ephemeral storage request is equal to its limit.

| Size | CPU limit | Memory limit | Scratch disk |
|---|---|---|---|
| `s` | 1 | 2Gi | 5Gi |
| `m` | 2 | 4Gi | 10Gi |
| `l` | 4 | 8Gi | 20Gi |

The scratch disk size limits the volumes `workspace`, `layers` and `buildkit-state`.

## Status

| Field | Meaning |
|---|---|
| `phase` | `Pending`, `Running`, `Succeeded` or `Failed`. |
| `reason` | The reason of the condition `Ready`. See the table of reasons. |
| `jobName` | The name of the Job. It is the name of the Build. |
| `startedAt` | The time of the first start of the build pod. |
| `finishedAt` | The time of the end of the build. |
| `image` | The pushed image. It is set when the phase is `Succeeded`. |
| `digest` | The digest of the pushed image, for example `sha256:0123...`. It is set when the phase is `Succeeded` and the build tool reported it. Use `<repository>@<digest>` to deploy exactly this image. |
| `commit` | The git commit that the clone resolved `source.git.revision` to. |

The build pod reports the digest and the commit in the termination messages of its containers.
The operator reads them only from the pod of the Job of the Build, and only after the Job is complete.
It records a value only when it is exactly a `sha256` digest or a commit hash.
The build pod runs the code of the project, so the digest is a statement of the build, not a proof by the registry. A system that needs proof reads the digest of the tag from the registry and compares.
A Build can be `Succeeded` with an empty `digest` when the build tool gave none.

A phase of `Succeeded` or `Failed` is final.
The operator never makes a second Job for a finished Build.
The `status` stays when the Job and the pod are gone.

## Credentials

The operator never makes a Secret.
Both Secrets are Secrets of the project, and the Build names them.

- The git Secret has the keys `username` and `token`, the key `ca.crt`, or all three. Only the `git-clone` container reads the user name and the token, through environment variables. The other containers of the build pod cannot read them. Dockerfile code cannot read the token. The token is not in the clone URL. The header with the token is only for the clone URL: a submodule or a redirect to another host does not get it.
- The push Secret has the type `kubernetes.io/dockerconfigjson`. It is mounted as `config.json` in the directory `/docker-config`. The variable `DOCKER_CONFIG` names the directory. The BuildKit container and the buildpacks phases that write or read the registry get it: `analyzer`, `exporter` and, with `cache.enabled`, `restorer`. The kubelet also uses it as the pull secret of the pod.

### The CA of the git server

The key `ca.crt` of the git Secret holds the PEM certificates that sign the certificate of the git server.
The operator accepts the key only when it holds PEM certificates and nothing else. If not, the Build waits with the reason `SecretTypeInvalid`.
The pod mounts only this key, as the file `/git-ca/ca.crt`, read only, in the `git-clone` container. The user name and the token are never in a volume.
The variable `GIT_SSL_CAINFO` names the file. With it, the clone trusts only these certificates, not the public ones.
The CA is for the clone only. It does not change how the build reaches a registry: a registry needs a certificate that the build image trusts. The [hosted registry](#the-hosted-registry) is the exception.

### A self-managed GitLab

Bedrock needs no GitLab application. Use a deploy token of the project.

1. In the GitLab project, open **Settings**, **Repository**, **Deploy tokens**. Create a token with the scope `read_repository` only.
2. Get the CA certificate of the GitLab instance as a PEM file.
3. Create the Secret in the project namespace:

```sh
kubectl -n acme-web create secret generic git-credentials \
  --from-literal=username='gitlab+deploy-token-7' \
  --from-literal=token="${DEPLOY_TOKEN}" \
  --from-file=ca.crt=gitlab-ca.pem
```

4. Set `source.git.url` to the `https` clone URL and `source.git.secretRef` to `git-credentials`.

The user name is the user name that GitLab shows for the deploy token. The clone sends both with HTTP Basic authentication, to the clone URL only.
The build pod must reach the GitLab host from the Subnet of the Build. See [Network](#network).

## Network

You can omit `spec.network` or just `spec.network.subnetRef`.
The build pod then uses the managed Fabric Subnet `bedrock-egress-managed` in the `bedrock-egress` VPC.
These builds share the outbound address set by `network.egress.managed-address`.
When that Setting is empty, they use the first shared address in `network.egress.addresses`.
The Subnet's ACLs block direct traffic between build pods, including pods from different projects.
Managed builds use port security without project security groups.

With `network.tenant-management.enabled` set to `true`, the build pod has class `workload`.
It uses `tenant-workload` on `eth0` for management routes and `kube-system/vpc` on `net1` for the default route through `bedrock-egress-managed`.
Both interfaces have port security enabled.
In Deny mode, the subnet policy allows this shared Subnet only for pods created by the Job controller with the label `bedrock.cloudyfolks.io/kind=Build` and no security groups on `net1`.
With tenant management disabled, the pod has a single interface through `kube-system/egress-managed`.
Enable tenant management before setting `tenancy.pod-network-admission` to `deny`, since that mode requires both interfaces.

The Build waits with `ManagedEgressNotConfigured` until BGP and shared egress are configured, the [egress router](network.md#shared-egress) is ready and the managed Subnet is Ready.
The router needs a standby Vpc, a ready services port with the configured address and ready SNAT rules.
The two-interface configuration also needs the `kube-system/vpc` NetworkAttachmentDefinition and a Ready `tenant-workload` Subnet.
The single-interface configuration needs the `kube-system/egress-managed` NetworkAttachmentDefinition.
The operator checks that the required objects carry the label `network.bedrock.cloudyfolks.io/component=underlay` and are not being deleted.

If you set `network.subnetRef`, the pod uses the named project Subnet and the default security group of the project.
The pod uses the Subnet's `dnsServers` when set.

Builds on managed egress and Builds on a project Subnet without `dnsServers` use `network.dns-servers`.
If that Setting is empty, they use `network.services.resolver`.
With no DNS servers, the Build waits with the reason `NoDNSServers`.
The pod never uses the DNS of the cluster.
On either network, the pod must be able to reach the git server, the registry and the registries of the base images.

## The Kata rule

A BuildKit container is root and privileged.
The only isolation is the Kata microVM.
The operator makes a build pod only when the RuntimeClass `kata` exists and the Addon `kata` is `Ready`.
If not, the condition `Ready` shows the reason `KataUnavailable` and the operator makes no Job.
The operator never runs a build without Kata.
The Setting `container.runtime-class` does not change this.
A cluster with no KVM cannot run builds.

## The hosted registry

A build trusts the certificate of the [hosted registry](registry.md#hosts-builds-and-images-trust-the-registry), so it can read `FROM` lines from it and push to it.
The operator puts its CA into the ConfigMap of the Build.
BuildKit reads it through `buildkitd.toml`. The buildpacks phases that reach the registry get it as `SSL_CERT_DIR`, next to the certificates of the builder image.
A build takes the CA when it starts.
The build pod resolves `registry.host` with the DNS servers of its network, so they must know the name.

## Registry mirrors

The Setting `build.registry-mirrors` lists mirrors for the `FROM` lines of a Dockerfile.
The operator writes the list to a ConfigMap, owned by the Build, and BuildKit reads it as `buildkitd.toml`.
An entry that is not valid is skipped and the build goes on.
The condition `RegistryMirrors` of the Build is `False` with the reason `InvalidEntries` and names the entries that were skipped.
A mirror is for the whole cluster. It is not a field of the Build.
Buildpacks builds do not use it.

## Logs

The proxy gives the logs of a build at `builds/logs`.
The role of the user must allow `get` on `builds/logs`.
All three project roles do.

| Query | Meaning |
|---|---|
| `follow` | Keep the connection open and move to the next container of the pod until the build ends. |
| `tail` | The number of lines of each container. The default is 2000. The range is 1 to 10000. |
| `container` | Return the raw log of one container of the pod. |

The stream shows the clone first.
Then it shows each phase of the build.
A line `==> <container> <==` starts the log of each container.

The logs are available while the pod exists.
The Setting `build.job-ttl` sets how long the pod stays after the build.
After that, a request returns the code 410 with the reason `LogsExpired`.
Save the log before this time if you need it later.
A Pending Build with no pod gives the code 404, or waits when `follow` is set.

## Settings

These Settings control the Build kind.
A change applies to the next Build.
A build that runs keeps the values it started with.

| Setting | Default | Meaning |
|---|---|---|
| `build.enabled` | `false` | Turns the Build product on. When it is not `true`, a Build waits with the reason `BuildDisabled`. |
| `build.git-image` | `alpine/git:v2.54.0` | The image of the git-clone step. It must hold `git` and `sh` and run as user 1001. It is in the offline bundle of a release with the component `build`. |
| `build.buildkit-image` | `moby/buildkit:v0.31.2` | The image that runs BuildKit for the type `dockerfile`. Use the image without the `-rootless` suffix. It must hold `sh`, `tr` and `sed`. It is in the offline bundle of a release with the component `build`. |
| `build.builder-image` | `paketobuildpacks/builder-jammy-base:0.4.640` | The builder image of the type `buildpacks`. It is not in the offline bundle. |
| `build.run-image` | `paketobuildpacks/run-jammy-base:0.1.275` | The run image of the type `buildpacks`. It is not in the offline bundle. |
| `build.default-timeout` | `30m` | The time limit of a Build that has no `spec.timeout`. From 1m to 24h. |
| `build.max-timeout` | `2h` | The largest `spec.timeout`. A Build above it gets the reason `InvalidSpec`. From 1m to 24h. |
| `build.job-ttl` | `1h` | The time that the Job and the pod of a finished Build stay on the cluster. From 1m to 24h. |
| `build.registry-mirrors` | empty | A comma list of `<upstream>=<host>/<path>` entries. BuildKit reads the `FROM` lines of the upstream from the mirror. |

The builder image and the run image are about 1 GB each.
On a cluster with no access to the internet, put them on a registry mirror and set the two Settings to the mirror names.

## Reasons

The condition `Ready` of a Build shows one of these reasons.
The reasons `CloneFailed`, `BuildFailed` and `PushFailed` come from the exit status and the end of the log of the build containers.
The operator marks a failure as `PushFailed` only when the message of the build tool names a push or export error.
Other registry errors show as `BuildFailed`.
The Job and the pod of the Build are found through the owner chain Build, Job, pod. A pod that the Job does not own is ignored, also when it has the same labels.
A reason that comes from a missing dependency is not final.
The operator tries again every 30 seconds.

| Reason | Cause | Action |
|---|---|---|
| `NotInProject` | The namespace has no tenant and project labels. | Create the Build in a project namespace. |
| `BuildDisabled` | The Setting `build.enabled` is not `true`. | Ask an administrator to set the Setting `build.enabled` to `true`. |
| `InvalidSpec` | The timeout is below 1 second or above `build.max-timeout`, or a build Setting is not valid. | Create a new Build with a valid timeout, or ask an administrator to change the Setting. |
| `SubnetNotFound` | The Subnet of `network.subnetRef` does not exist. | Create the Subnet or use the name of another one. |
| `SubnetNotReady` | The Subnet or its network is not ready. | Wait, or read the condition of the Subnet. |
| `ManagedEgressNotConfigured` | BGP or shared egress is incomplete or disabled, or the router, a required Subnet or the attachment is unavailable. | Check the `Ready` message for the missing Setting, object, label or condition. Ask an administrator to restore it, or create a new Build with a project Subnet. |
| `NoDNSServers` | No project Subnet supplies DNS servers and the Settings `network.dns-servers` and `network.services.resolver` are empty. | Set one of the two Settings or set `dnsServers` on the project Subnet if the Build names one. |
| `WaitingForDefaultSecurityGroup` | The default security group of the project does not exist yet. | Wait. The network area makes it. |
| `SecretNotFound` | The git Secret or the push Secret does not exist in the namespace. | Create the Secret. The operator starts the build when it exists. |
| `SecretTypeInvalid` | The push Secret is not of the type `kubernetes.io/dockerconfigjson`, or the git Secret has only one of `username` and `token`, or has neither and no `ca.crt`, or its `ca.crt` holds something that is not a PEM certificate. | Correct the Secret. |
| `KataUnavailable` | The RuntimeClass `kata` does not exist, or the Addon `kata` is not `Ready`. | Run builds on a cluster with KVM and an enabled `kata` Addon. |
| `ApplyFailed` | The cluster refused the Job or the ConfigMap. | Ask an administrator to read the operator log. |
| `NameConflict` | A Job or a ConfigMap of the same name exists and the Build does not own it. | Use another name for the Build. |
| `Starting` | The Job exists and the pod has not started. | Wait. |
| `Running` | The build pod runs. | Read the logs. |
| `Succeeded` | The image is pushed. | Use the image in `status.image`. |
| `Failed` | The Job failed and no container of the pod gave a reason. | Read the logs. |
| `CloneFailed` | The container `git-clone` exited with an error. The repository or the revision is wrong, or the git server is not reachable. | Read the message and the logs. Check the URL, the revision, the git Secret and the route to the git server. |
| `BuildFailed` | The build container, or a build phase of buildpacks, exited with an error. | Read the message and the logs. Correct the Dockerfile or the application. |
| `PushFailed` | The build ended with an error that says the image push failed. | Check the push Secret, the permission on the repository and the route to the registry. |
| `Timeout` | The build ran longer than its time limit. | Create a new Build with a longer `timeout`, or make the build faster. |
| `ImagePullFailed` | A pod image stayed unavailable for 2 minutes. The operator deletes the Job. | Read the message. Ask an administrator to check the build image Settings and the registry. |
| `ContainerConfigError` | The pod could not start a container for 2 minutes, for example a Secret key is missing. The operator deletes the Job. | Read the message and correct the Secret. |
| `JobMissing` | The Job was deleted for more than one minute before the build ended. | Create a new Build. |
| `ProjectSuspended` | The project is [suspended](tenancy.md#suspend-a-tenant-or-a-project). The operator deletes the Job of a running build and starts none. | Create a new Build after the project is resumed. |

## Delete a Build

Delete the Build to cancel it.
The Job, the pod and the ConfigMap belong to the Build, so Kubernetes deletes them with it.
No Secret is left, because the operator makes none.
