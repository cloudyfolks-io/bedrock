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
