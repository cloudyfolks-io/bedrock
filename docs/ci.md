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
