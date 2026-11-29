# G9 legacy Ceph lab inputs

These inputs render the legacy side of the isolated G9 lab with Rook `v1.21.0`,
Ceph CSI Operator and Drivers `1.1.0`, and k0s `v1.36.3+k0s.1`. The chart
versions follow the ir-central-1 Rook role at `4b5e560`. The previous lab fixture
(`v1.20.6`/`1.0.4`, `/var/lib/k0s/kubelet`) remains available at Bedrock `a9f0e2d4`.

Place the three local chart archives listed in `rook-charts.sha256` in one
directory. Use the [Rook release repository](https://charts.rook.io/release)
and the [Ceph CSI Operator v1.1.0 release](https://github.com/ceph/ceph-csi-operator/releases/tag/v1.1.0).
The Rook operator chart bundles the CSI Operator chart. The renderer checks all
three archives against the publisher digests in `rook-charts.sha256`. Render
each set with Helm 3 and `kubectl` (used for local Kustomize rendering):

```sh
bash hack/lab/g9/render-rook.sh "$chart_dir" snapshot-crds > snapshot-crds.yaml
bash hack/lab/g9/render-rook.sh "$chart_dir" operator > rook-operator.yaml
bash hack/lab/g9/render-rook.sh "$chart_dir" drivers > ceph-csi-drivers.yaml
bash hack/lab/g9/render-rook.sh "$chart_dir" cluster > rook-cluster.yaml
```

The renderer writes manifests to stdout. Before any API write, verify the
lab-only kubeconfig against the admitted cluster UID and use it explicitly.
Ensure `rook-ceph` exists. Use that namespace for the namespaced resources;
Helm leaves it implicit on some RBAC. Establish the snapshot and operator
CRDs before submitting the Drivers and CephCluster.
Use the three snapshot CRDs only; the fixture has no snapshot controller or
snapshot classes. Use the rendered Drivers, RBAC, OperatorConfig and
ImageSet together. Keep snapshot metadata out of the fixture. CSI Operator
`1.1.0` adds a separate RBD sidecar if the controller plugin has a `tls-key`
volume.

Both Drivers use `volumeSnapshot`; CephFS uses the kernel client. CSI Addons,
NFS and NVMe-oF are disabled. The pins use regional Pod `imageID` index digests
observed on November 29. The ImageSet references in `OperatorConfig`
and both Drivers are offline lab overrides; the observed regional objects have
no ImageSet override. CSI Operator loads built-in images, overlays the operator
defaults, then overlays the per-Driver ImageSet. Keep both Drivers on the same
digest-pinned ConfigMap. The operators, toolbox, CephCluster image and both CSI
plugins use `Never`. Verify the Linux/amd64 image payloads and confirm that each
worker's k0s containerd resolves the exact rendered references, including
`tag@sha256:…`, before admitting any workloads.

Before admitting a selected recovery archive, reconcile its `OperatorConfig`
and both Driver specs with these lab fixtures. Both live Drivers have service
account, toleration and volume overrides. Check these and their RBAC, plus
kubelet root, mount options and features that add containers or images. The
rendered chart defaults do not establish the archive's settings.
Verify the effective kubelet `--root-dir` is `/var/lib/kubelet` on every lab
worker, including any controller/worker. k0s `v1.36.3+k0s.1` exposes the
native `--kubelet-root-dir=/var/lib/kubelet` flag in `worker` and `controller`.
Both node plugins register sockets and mount host paths under that root.
