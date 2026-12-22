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
