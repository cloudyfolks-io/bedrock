# Ceph-CSI must delete RBD volumes that are deleted together with the pods
# that use them. While the pods stop, the provisioner retries the delete of
# each PV ("still attached to node") and can call DeleteVolume twice for one
# volume. ceph-csi before v3.18.2 failed the second call with "image ID is
# empty, cannot remove ... from trash" (plan issue 18): the first call had
# already removed the image and its journal. The PV went away, but the
# provisioner logged VolumeFailedDelete, and a retry of a PV that kept its
# finalizer failed the same way until someone removed it by hand.

storage_parallel_namespace=storage-parallel-e2e
storage_parallel_count=${E2E_STORAGE_PARALLEL_COUNT:-12}

storage_parallel_objects() {
  local i
  for ((i = 1; i <= storage_parallel_count; i++)); do
    cat <<VOLUME
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: v$i
  namespace: $storage_parallel_namespace
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: block
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: p$i
  namespace: $storage_parallel_namespace
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: sleep
      image: docker.io/library/busybox:1.37.0
      imagePullPolicy: IfNotPresent
      command: ["sleep", "3600"]
      volumeMounts:
        - name: data
          mountPath: /data
  volumes:
    - name: data
      persistentVolumeClaim:
        claimName: v$i
VOLUME
  done
}

# storage_parallel_pvs: the PVs bound to the claims of the namespace.
storage_parallel_pvs() {
  kubectl get pv -o json | jq -r --arg ns "$storage_parallel_namespace" \
    '.items[] | select(.spec.claimRef.namespace == $ns) | .metadata.name' | sort
}

# storage_failed_deletes PV...: the VolumeFailedDelete events of the PVs
# other than "still attached", which is the provisioner waiting for the
# detach and not an error of the driver.
storage_failed_deletes() {
  kubectl get events -n default --field-selector reason=VolumeFailedDelete -o json |
    jq -r --args '.items[] | select(.involvedObject.kind == "PersistentVolume")
      | select(.involvedObject.name as $pv | $ARGS.positional | index($pv))
      | select(.message | test("is still attached to node") | not)
      | "\(.involvedObject.name): \(.message)"' "$@"
}

storage_parallel_delete() {
  local -a pvs
  record_namespace "$storage_parallel_namespace"
  kubectl create namespace "$storage_parallel_namespace"
  storage_parallel_objects | kubectl apply -f -
  kubectl -n "$storage_parallel_namespace" wait --for=condition=Ready pod --all --timeout=300s
  mapfile -t pvs < <(storage_parallel_pvs)
  expect_equal "$storage_parallel_count" "${#pvs[@]}" "bound PVs"
  kubectl delete namespace "$storage_parallel_namespace" --wait=false
  wait_gone 300 namespace "$storage_parallel_namespace"
  wait_gone 300 pv "${pvs[@]}"
  # a second DeleteVolume can end just after the PV is gone
  sleep 10
  local failed
  failed=$(storage_failed_deletes "${pvs[@]}")
  if [ -n "$failed" ]; then
    echo "ceph-csi failed to delete volumes that it deleted:" >&2
    echo "$failed" >&2
    return 1
  fi
}

# An OSD must start while its host has volumes in use that only this OSD can
# serve. ceph-volume and LVM read the devices of these volumes before the OSD
# starts, and such a read waits for the OSD (images/ceph/README.md). The pod
# has a mounted volume and a raw one; a kubelet puts a loop device on the
# latter. All OSDs stop at the same time, so this also counts with replicas.

storage_osd_restart_namespace=storage-osd-restart-e2e

storage_osd_restart_objects() {
  cat <<OBJECTS
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: mounted
  namespace: $storage_osd_restart_namespace
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: block
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: raw
  namespace: $storage_osd_restart_namespace
spec:
  accessModes: [ReadWriteOnce]
  volumeMode: Block
  storageClassName: block
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: volumes
  namespace: $storage_osd_restart_namespace
spec:
  terminationGracePeriodSeconds: 0
  containers:
    - name: sleep
      image: docker.io/library/busybox:1.37.0
      imagePullPolicy: IfNotPresent
      command: ["sleep", "3600"]
      volumeMounts:
        - name: mounted
          mountPath: /mounted
      volumeDevices:
        - name: raw
          devicePath: /raw
  volumes:
    - name: mounted
      persistentVolumeClaim:
        claimName: mounted
    - name: raw
      persistentVolumeClaim:
        claimName: raw
OBJECTS
}

# storage_osd_restart_write: write to both volumes and wait for the storage.
storage_osd_restart_write() {
  timeout --kill-after=5s 120 kubectl -n "$storage_osd_restart_namespace" exec volumes -- sh -c \
    'for f in /mounted/file /raw; do dd if=/dev/urandom of=$f bs=1M count=8 conv=fsync,notrunc 2>/dev/null || exit 1; done'
}

storage_osds_stopped() {
  list_empty -n rook-ceph get pods -l app=rook-ceph-osd
}

storage_osd_restart() {
  record_namespace "$storage_osd_restart_namespace"
  # The records run last first: the namespace cannot go while the OSDs are off.
  restore_record osds kubectl -n rook-ceph scale deployment -l app=rook-ceph-osd --replicas=1
  kubectl create namespace "$storage_osd_restart_namespace"
  storage_osd_restart_objects | kubectl apply -f -
  kubectl -n "$storage_osd_restart_namespace" wait --for=condition=Ready pod/volumes --timeout=300s
  storage_osd_restart_write
  kubectl -n rook-ceph scale deployment -l app=rook-ceph-osd --replicas=0
  retry_until 180 storage_osds_stopped
  # The page cache of this host would answer the reads without the OSD.
  echo 3 >/proc/sys/vm/drop_caches
  kubectl -n rook-ceph scale deployment -l app=rook-ceph-osd --replicas=1
  kubectl -n rook-ceph rollout status deployment -l app=rook-ceph-osd --timeout=300s || {
    echo "an OSD does not start while volumes are in use" >&2
    return 1
  }
  storage_osd_restart_write
  kubectl delete namespace "$storage_osd_restart_namespace" --wait=false
  wait_gone 300 namespace "$storage_osd_restart_namespace"
}
