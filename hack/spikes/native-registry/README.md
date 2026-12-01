# Native OCI Registry spike

This manual check exercises upstream CNCF Distribution v3.1.2 against S3.
Install and release tooling do not load these files.
The config uses Bedrock's internal Ceph RGW endpoint, path-style requests,
Signature V4, a dedicated bucket, and a registry-owned prefix.
Distribution serves blob reads itself, so clients never need to reach RGW.
The registry only listens on a Unix socket in the check's private temporary
directory and requires a disposable Basic Auth credential.

## Run on desktop

Get the `registry` executable from the
[Distribution v3.1.2 release](https://github.com/distribution/distribution/releases/tag/v3.1.2)
and verify the checksum for the selected archive. Run from the Bedrock checkout:

```sh
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
python3 -m venv "$scratch/venv"
"$scratch/venv/bin/pip" install --no-cache-dir 'moto[server]==5.2.6' 'bcrypt==5.0.0'
"$scratch/venv/bin/python" hack/spikes/native-registry/check.py /path/to/registry
```

The check overrides RGW with an ephemeral loopback Moto S3 endpoint and uses
only dummy S3 credentials. It verifies anonymous denial, authenticated OCI image
push and pull, and the persisted config blob in the expected S3 bucket and
prefix. It makes no calls to a Bedrock cluster. Moto does not qualify RGW
compatibility, IAM enforcement, or large multipart uploads. Repeat the round
trip against a dedicated test bucket and identity on real Bedrock RGW before
integration.

## Project authorization before integration

Distribution's `htpasswd` validates credentials but does not check repository
actions. The S3 bucket and prefix belong to the registry; they do not enforce
project isolation. Use Distribution's token authenticator with a Bedrock-owned
token issuer instead:

- Resolve a credential to an immutable project identity and an owned registry
  namespace. Check the exact repository name under that namespace, including
  the `/` boundary, rather than a loose prefix or a caller-provided project
  name. Prevent name reuse from restoring access to an old project's content.
- Intersect each requested repository scope with that credential's grant. Map
  `pull` to `pull` and `pushPull` to `pull,push`. Distribution requires both for
  writes. For a cross-repository blob mount, also authorize `pull` on the
  source. Keep delete disabled until the `manage` contract exists, and deny
  global `registry:catalog:*` to project credentials.
- Sign short-lived tokens for the registry's configured issuer and audience.
  Serve login and registry traffic over TLS. Keep S3 credentials in service-only
  secrets, scoped to the dedicated bucket and prefix. Credential revocation
  must stop new tokens; already-issued tokens remain usable until expiry.
- Gate tenant exposure on tests for same-project pull and push, pull-only write
  denial, cross-project reads/writes/mounts, catalog denial, and expired,
  revoked or wrong-audience credentials.

Quota enforcement, retention, webhooks, project deletion, credential issuance,
workload pull secrets, and migration from the existing registry backend remain
outside the spike.
