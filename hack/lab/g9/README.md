# G9 legacy Ceph lab inputs

These inputs render the legacy side of the isolated G9 lab with Rook `v1.20.6`,
Ceph CSI Operator and Drivers `1.0.4`, and k0s `v1.36.3+k0s.1`.

Place the three local chart archives listed in `rook-charts.sha256` in one
directory. Use the [Rook release repository](https://charts.rook.io/release)
and the [Ceph CSI Operator v1.0.4 release](https://github.com/ceph/ceph-csi-operator/releases/tag/v1.0.4).
Render each set separately with Helm 3:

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
ImageSet together. Exclude archived `SnapshotMetadataService` objects,
which would activate a separate RBD sidecar.

Both Drivers and `ceph-csi-operator-config` reference Rook's digest-pinned
ImageSet ConfigMap. CSI Operator `1.0.4` loads built-in images, overlays the
operator defaults, then overlays the per-Driver image set. Keep both references
on the same ConfigMap. The Drivers retain the legacy `volumeSnapshot` policy
and use `Never` on both plugins. Verify the imported tag and digest aliases in
each worker's k0s containerd before admitting any workloads, including the two
operators. `/var/lib/k0s/kubelet` assumes the default k0s data directory and no
kubelet root override.
