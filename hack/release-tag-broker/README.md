# Bedrock tag egress broker — offline draft

Keep `version_tag_creator_app_id = null`. The owner approved the confinement
design. The broker has no listener, default owner configuration, or credential
issuer. Its command-line entry point refuses to run. The only execution entry
point expects a socket from a trusted launcher and that launcher's owner config.

## Independent write boundary

The independent pre-tag verifier runs under a dedicated Linux UID. It sends
one approval triplet: the full version ref, direct commit object ID, and exact
signed tag object (bytes and object ID). It connects to a private Unix socket
owned by the broker deployment. The non-root broker authenticates `SO_PEERCRED`
and requires a configured UID distinct from its own and from the kernel's
overflow UID. It reads `/proc/sys/kernel/overflowuid` and refuses if the
evidence is missing, unreadable, or invalid. Provide a trusted read-only procfs
and prevent untrusted namespace, mount, or sysctl changes. Trusted
configuration and the owner-managed token issuer are local to the broker.
The caller protocol has no URL, method, headers, command, pack, or token fields.

The single message, ending at EOF, is:

```text
bedrock-tag-approval/v1
<full refs/tags/v…>
<approved commit SHA-1>
<approved tag object SHA-1>
<exact raw annotated tag bytes>
```

The broker checks that the bytes hash to the supplied object ID and bind the
ref and commit. OpenPGP framing checks do not authenticate the signature.
Only the independent verifier can authorize this handoff. The owner launcher
must give neither an untrusted process nor a shared runner the verifier UID,
approval socket, or owner configuration. Do not install a CLI that can call the
privileged entry point with user-selected owner settings.

The broker holds the installation credential in memory and performs only
these requests, via verified TLS to `github.com:443`, with no redirect:

- `GET /cloudyfolks-io/bedrock.git/info/refs?service=git-receive-pack`
- `POST /cloudyfolks-io/bedrock.git/git-receive-pack`

Provide the owner-approved PEM CA bundle bytes and their independently
recorded SHA-256 pin in trusted configuration. The broker uses only those
anchors for both requests, with certificate and hostname verification. It
does not load system CA defaults, disables TLS key logging, and refuses
ambient OpenSSL settings before obtaining a token.

The GET checks for an existing ref and atomic capability. The POST is built
inside the broker: one zero-old-ID create command, the approved tag object ID,
`report-status atomic`, and a Git pack containing only the exact annotated
tag object. The approved commit must already exist remotely. An existing
identical or different ref stops the operation, including a race after the GET.
Only `unpack ok` plus an exact success status for the one ref counts as a
successful write. Failures before the POST are refusals. Any unconfirmed
outcome from the POST is `UncertainWrite`, including malformed or rejected
responses, lost connections, and interruption. Stop and reconcile the exact
live ref and object ID using a separate read-only identity. Do not retry the
write. Apply the same rule if the broker dies or the launcher times out
without a confirmed result.

This is the Git Smart HTTP equivalent of the earlier isolated `git push`
plan. The broker builds the Git request itself, so it needs no generic proxy,
TLS interception, `git-upload-pack`, Git subprocess, or issuer connection from
the verifier. It is the independent application-layer method/path policy.
Deploy with default-deny egress for the writer client and no direct write
credential there. The broker should have no generic proxy, arbitrary URL
transport, or unrelated egress. Place the issuer on its own restricted path
to `POST /app/installations/<approved installation ID>/access_tokens`.
`Contents: write` still grants Release API access to a raw token; protect the
broker, issuer, and launcher as the credential boundary. Run with dedicated
UIDs, hardened service limits, and no request/auth diagnostics. Set an
external wall-clock limit for one job.

Launch with an absolute owner-controlled Python executable in isolated mode
(`-I -S`), from an absolute owner-controlled working directory. Build an
allowlisted environment before Python starts, with no ambient Python loader
or OpenSSL settings. Resolve launcher, broker, verifier, CA, and issuer
dependencies by owner-pinned absolute paths, with files and parent directories
not writable by service UIDs or callers. Do not import from cwd, user site,
`PYTHONPATH`, release artifacts, or the checkout. Bind the issuer in trusted
launcher code or over a fixed private IPC endpoint with verified peer
identity. For an executable issuer, use its absolute path and a fixed
argument vector, environment, and cwd under owner control. Do not accept
issuer path, command, or configuration from the approval channel.

## Verifier composition still gated

`hack/release_promotion.py:admission` requires live protected-tag context and a
GitHub tag lookup. Do not manufacture that context. A reviewed pre-tag adapter
must verify source admission and the exact source's qualified PR evidence
through the signed base's checks, authenticate the **local** tag object using
`verify_smoke_tag`, and validate the original attempt, staged bytes and
provenance using `staged_attempt`, `verify_offline_staging`, and
`validate_receipt`. Pin the owner's smoke public key and fingerprint
`C96BE1E772AAB912C6181D46C4185415A62D23FD`, the distinct source-approval key
and trust inputs, and the verifier bundle outside the candidate checkout and
tag YAML. Emit the verified immutable bytes to the private socket only after
all checks succeed. The broker has no deployment launcher or verifier caller.

## Remaining owner evidence

- Record the actual private App ID from its registration, the installation ID
  and repo ID, and verify the `selected` installation contains only
  `cloudyfolks-io/bedrock`. The registered App ID alone goes in the Terraform
  bypass. `15368` is the CI App ID, not the owner-selected creator. No creator
  App or installation ID is known here.
- Select the deployment host/namespace, dedicated verifier and broker UIDs,
  owner-managed launcher, credential issuance mechanism, and reviewed network
  policy. Supply the pinned pre-tag verifier and trusted inputs. Show that
  callers and workflows cannot access the socket as the verifier, obtain the
  installation token, or reach a writer outside the broker. Validate live Git
  atomic support and protected-ref behavior in an owner-approved test context.
- Show effective rules with the freeze and separate, bypass-free immutability;
  prove staging, old release workflows and reruns cannot write GitHub Releases
  or canonical GHCR, obtain publisher/writer credentials, or regain those
  abilities by selecting older YAML. Account for active jobs and the last
  eligible replay window. Verify the designated publisher is the sole
  publication writer before releasing the hold.

## Offline proof

Run `python3 -I -S -m unittest -v` here. HTTPS and Linux socket credentials are
in-process fixtures; the protocol payload and status use real local
`git receive-pack` against a synthetic bare repository. Linux also checks the
actual procfs overflow UID. `fixture-ca.pem` is one public certificate for
testing the isolated trust store; it is not a deployment trust anchor. Tests
use a placeholder auth value and synthetic tag framing, with no credentials
or live network.
