# Grouped smoke database endpoint diagnostics

The signed guest code collects diagnostics in the already seeded, independently
admitted services-plane guest. The launcher must verify the exact artifact and
the isolated disposable fixture before it mints an `endpoint_request` with the
fresh guest name and cluster UID. Run
`python3 -B -E -s hack/release_smoke_database_endpoint_guest.py '<request JSON>'`
as root in that guest. Exit `3` means both diagnostics and owned cleanup
completed. `endpoint_diagnostics(run, request, stdout, guest_exit=...)` validates
and returns diagnostic records. `endpoint_proofs` rejects them; the current
adapter cannot produce passing stage leaves. Do not use this diagnostic result
for slot admission or release signing.

The collector matches the admin kubeconfig CA to the local k0s CA before any
authenticated API call. It uses the same sealed kubeconfig throughout. It
hashes the admitted Bedrock and Fabric OCI indexes, platform manifests, and
image configs from the guest's local containerd content store. Each sample
checks the running Bedrock operator, Fabric controller, Fabric CNI server,
OVN central, and `ovs-ovn/openvswitch` before and after the measurement.
This requires `crictl` pointed at the local k0s socket, live CRI image config
digests, and matching running containerd tasks. Missing or mismatched identity
blocks measurement. Cleanup
still checks the local CA-bound cluster UID and uses the Database UID,
ownership marker, and delete preconditions even if `platform.host` changes.
Admission and measurement still require the fixture's `platform.host`.
Cleanup verifies that the owned Database, endpoint workload and Pods, and gate
Service are absent.

Two live dependencies block qualification for **each** engine:

- **Active HAProxy revision.** The existing health handler and exact
  `/certs/haproxy.cfg` comparison see readiness and the projected file. The
  projection can change without changing HAProxy's loaded state. The signed
  product renderer provides no runtime endpoint that binds the live HAProxy
  process to its loaded configuration, client certificate, and CA revisions.
  An approved fixture must provide that binding and observe healthy,
  authenticated TLS to the exact expected gate under those loaded revisions
  in the same endpoint container. Report only non-secret revision identifiers
  and typed results; never export private keys, credentials, or raw diagnostics.
- **Probe-specific NAT correlation.** `br-services` capture only observes
  post-NAT packets. An HAProxy check or another flow can use the same
  translated address and gate tuple in the same window. The approved fixture
  needs a controlled probe socket in the endpoint's network namespace, a
  kernel-observed initial SYN for that socket before translation, and the
  corresponding post-translation SYN on `br-services`. Anchor both to the
  fresh same-container sample. Match the TCP initial sequence and exact
  tuples through the confirmed NAT mapping, including source-port changes,
  and reject ambiguous, stale, or replayed matches. A source CIDR, destination
  tuple, and timestamp alone cannot substitute for that observation.
