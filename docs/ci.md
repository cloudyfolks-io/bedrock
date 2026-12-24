# CI coverage

PRs cancel superseded runs. `ui`, `ui-tests`, `fast-checks`, `tooling-tests` and
`envtest` start at once. `release-check` and the E2E jobs wait only for `ui`, which builds
the login and panel pages that they embed.

`fast-checks` and the three `envtest` partitions together test every Go package
once (including unit tests in envtest packages).

The tests of an envtest package share a control plane. `testenv.Start` takes
back what the last test did, which costs a few hundredths of a second, where a
new etcd and API server cost five seconds. A package that calls it needs
`func TestMain(m *testing.M) { testenv.Main(m) }`. If a test changes something
that cannot be taken back, such as an existing custom resource definition, the
next test gets a new control plane.

`tooling-tests` runs the Python tests with `hack/ci_unittest.py`, one test per CPU.

Only `go-cache.yml` saves Go caches, on main. Pull requests restore them. Caches
that pull requests save are of no use to other pull requests, and they push the
useful ones out of the 10 GB that GitHub gives a repository.

Code pull requests run the kind smoke test. Documentation-only pull requests
run validation and envtest.

Scheduled, manual and tagged release runs also test offline installation and
sign-in, and tenant workloads. The sign-in job runs
the offline installation smoke test on the same host and bundle. The release
workflow waits for all qualification jobs before it publishes artifacts.

`release-check` builds the `Containerfile` as a release does. The kind smoke test
gives it the binary that it has built already in place of the build stage.

UI outputs are built once and shared only inside the same workflow run,
named for its exact SHA. Versioned binaries and release manifests are not reused
across incompatible release configs or versions.
`release-from-build` and
`bundle-from-release` are explicit CI steps, not incremental build caches:
callers must build the matching binaries first and render after publishing the
image so pinned digests remain correct.

Image preparation also renders `dist/release` before Docker builds, because
`Containerfile` embeds it. The configured Bedrock image is excluded from digest
resolution, so preparation does not require that image to exist in the registry.
Host-install E2E jobs use supported Ubuntu 24.04 explicitly; runner label
migrations must not silently bypass the installer's operating-system preflight.

## End-to-end shards

`e2e-tenant` runs the shard files in `hack/e2e/shards`. The `plan` job reads them
and takes each one that has steps, so a new shard needs no workflow edit. A run
without such a shard fails.

GitHub runs 20 jobs of the organisation at once. The shards therefore share at
most seven jobs, at most three shards in a job, and the longest job starts first.
A shard with `shard_setup` installs the platform itself and has a job of its own.
The minutes in `hack/ci_plan.py` order and group the shards. A shard that is not
listed there counts as long.

Each job builds its own release and installs the platform. It runs all its
shards, also after a failed one. Each shard uploads its result as the artifact
`e2e-result-<shard>`. Only the scheduled run sets `E2E_SPIKES=1`.

To run some shards on a pushed branch, name them:

```
gh workflow run ci.yml --ref <branch> -f shards=network,registry
```

Such a run has only `plan`, `ui`, these shards and `test`. It prints
`PARTIAL: not a qualification`. An empty list or `all` runs every job.
## Build servers

`hack/slot.sh <command>` copies the git repository of the current directory to a
build server and runs the command there, in the same directory. The output and
the exit code come back. A broken connection does not stop the command: the
script picks up the output again. A command that ends without an exit code, for
example after 3 hours or a restart of the server, fails. Files that the command writes stay on the
server.

The servers come from the environment. No address and no key is in the
repository.

```bash
export BUILD_HOSTS="builder-a builder-b"
hack/slot.sh go test -p 2 ./internal/tenancy -count=1
```

`BUILD_HOSTS` holds ssh destinations of the `root` user. Put ports and keys in
`~/.ssh/config`, or set the whole ssh command in `BUILD_SSH`.

A server has one slot for each 3 cores and 6 GB of memory, the smaller number
of the two. The script picks the server with the most free slots. A command
waits when all slots are busy. A server with less than 5 GB of free disk takes
no command. A copy of a repository that nobody uses for two days is removed.
A copy that a command runs in stays.

To make a fresh Ubuntu 24.04 amd64 machine a build server, copy the repository
to it and run `hack/buildserver/setup.sh` there as `root`. It takes the versions
of Go, envtest, Node, pnpm and Helm from the repository. It is safe to run
again, and it refuses while commands run. `/root/release-cache` starts empty.

A build server holds no secrets of ours and is never a GitHub runner: the
repository is public, and a runner would run the code of a fork.
## A branch that needs a commit of Fabric

Run the workflow `dev-image.yaml` of Fabric for the commit. It pushes
`ghcr.io/cloudyfolks-io/fabric:dev-<commit>`. Then run
`hack/use-fabric.sh <full commit sha>`. It copies the chart of that commit into
`charts/fabric`, applies `hack/fabric-chart.patch` and pins the image by digest.
Run `hack/regen.sh` on the build server and commit the result.

`hack/fabric-chart.patch` holds what Bedrock adds to the chart. When you change
`charts/fabric` by hand, change the patch too. The script refuses to replace a
chart that differs from the pinned Fabric commit plus the patch.

A release never carries such an image: `hack/check-release.sh` refuses it unless
the version of the release is `dev` or `ci`. Pin a release of Fabric before you
make a release of Bedrock.
## Release bundle

`bundle.yml` builds an offline bundle from a commit of `main` and can publish it
as a prerelease. Start it after a full `ci.yml` run of that commit has passed:

```sh
gh workflow run ci.yml --ref main
gh workflow run bundle.yml --ref main -f version=v1.0.0-rc.6 -f publish=true
```

The version is a prerelease name. The workflow refuses a tag that exists and a
commit without a successful full run.

Without `-f publish=true` the run stops after the build. Nothing is pushed,
signed or published. The files stay for 7 days as the artifact `bundle` of the
run, without a signature.

With it, the run pushes the image to `ghcr.io/cloudyfolks-io/bedrock`, signs it
and `SHA256SUMS` with cosign, and publishes a GitHub prerelease with the bundle
parts, the binaries and `SHA256SUMS`. The repository is public, so the
prerelease is public.

If publishing fails and there is no release, use "Re-run failed jobs" on the run
within 7 days. A new run builds the image again. Once the image is pushed, the
workflow refuses to move its tag, so a new run needs a new version.

`bedrock bundle pull` accepts only the signature of `release.yml`. Check a
bundle of this workflow by hand. Download all files of the release into one
directory, then run:

```sh
version=v1.0.0-rc.6
bundle=bedrock-$version-bundle-amd64.tar.zst
cosign verify-blob --bundle SHA256SUMS.sigstore.json \
  --certificate-identity https://github.com/cloudyfolks-io/bedrock/.github/workflows/bundle.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
cat "$bundle".part[0-9][0-9] > "$bundle"
sha256sum -c SHA256SUMS
```

Give the file to `bedrock init` and `bedrock join` with `--bundle`.
