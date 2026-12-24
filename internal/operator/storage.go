package operator

import (
	"fmt"
	"slices"
	"strconv"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

const (
	storageNamespace   = "rook-ceph"
	blockPoolName      = "bedrock-block"
	blockImageFeatures = "layering,exclusive-lock,object-map,fast-diff,deep-flatten"
	objectStoreName    = "bedrock-rgw"
	bucketClassName    = "bucket"
	bucketProvisioner  = "rook-ceph.ceph.rook.io/bucket"
	filesystemName     = "bedrock-fs"
	rbdProvisioner     = "rook-ceph.rbd.csi.ceph.com"
	cephfsProvisioner  = "rook-ceph.cephfs.csi.ceph.com"
	cephFailureDomain  = "host"
	storageReplicasKey = "storage.replicas"
	objectGatewayName  = "rook-ceph-rgw-" + objectStoreName + "-a"
)

var storageAddon = Addon{Name: "storage", Condition: platformv1.ConditionStorageReady, Render: RenderStorage, Advance: advanceStorage}

var cephClusterGVK = schema.GroupVersionKind{Group: "ceph.rook.io", Version: "v1", Kind: "CephCluster"}

func RenderStorage(in AddonInput) (Rendered, error) {
	if adopt := in.Cluster.Spec.Storage.Adopt; adopt != nil {
		return renderAdopted(in, *adopt)
	}
	hosts, refused := acceptedOSDHosts(in)
	if len(hosts) == 0 {
		return withoutDevices(refused), nil
	}
	if in.CephImage == "" {
		return rookPending(), nil
	}
	replicas, err := storageReplicas(in)
	if err != nil {
		return Rendered{}, err
	}
	sizing, err := cephSizingFrom(in.Settings)
	if err != nil {
		return Rendered{}, err
	}
	plan := planCephx(in, nil)
	cluster := cephCluster(in.CephImage, hosts, monCount(replicas), replicas, plan, sizing)
	objects := slices.Concat([]*unstructured.Unstructured{cephConfigOverride(), cluster}, storageObjects(replicas, hosts, hostingNames(in), sizing, in.Pools))
	return Rendered{Objects: objects, Probes: storageProbes(refusedGate(cephGate(deviceCount(hosts)), refused), len(hosts)), Conditions: withPoolCondition(plan.Conditions, in.Pools)}, nil
}

func noDevices() Rendered {
	return Rendered{SkipReason: "NoDevices", SkipMessage: "no host with role ceph-osd lists a storage device"}
}

// withoutDevices is the skip when no device is given to Rook: none listed,
// or all left out (refused lists them).
func withoutDevices(refused string) Rendered {
	if refused != "" {
		return devicesNotAccepted(refused)
	}
	return noDevices()
}

func storageReplicas(in AddonInput) (int, error) {
	replicas, err := replicaCount(in.Settings[storageReplicasKey])
	if err != nil {
		return 0, fmt.Errorf("storage.replicas: %w", err)
	}
	return replicas, nil
}

func rookPending() Rendered {
	reason, message := waitingForRook()
	return Rendered{SkipReason: reason, SkipMessage: message}
}

func withPoolCondition(conditions []metav1.Condition, pools poolState) []metav1.Condition {
	conditions = slices.Clone(conditions)
	for _, condition := range []*metav1.Condition{pools.Condition, pools.Replicas} {
		if condition != nil {
			conditions = append(conditions, *condition)
		}
	}
	return conditions
}

func storageObjects(replicas int, hosts []platformv1.Host, dnsNames []string, sizing cephSizing, pools poolState) []*unstructured.Unstructured {
	objects := []*unstructured.Unstructured{
		cephBlockPool(replicas, pools),
		cephFilesystem(replicas, len(hosts), sizing, pools),
		openToTenants(blockStorageClass("block", "Delete", true), true),
		// A retained image stays in the pool after its claim leaves the quota.
		openToTenants(blockStorageClass("block-retain", "Retain", false), false),
		// A project gets shared files as a FileShare, not as a claim of its own.
		openToTenants(filesystemStorageClass("filesystem"), false),
		// The state of a VM with a persistent TPM or EFI. It is not a file share,
		// so it does not count against the fileStorage quota.
		openToTenants(filesystemStorageClass("vm-state"), false),
		blockSnapshotClass(),
		cephObjectStore(replicas, len(hosts), dnsNames, sizing, pools),
		bucketStorageClass(),
	}
	if pools.rendersMgr() {
		objects = append(objects, cephMgrBlockPool(replicas, pools))
	}
	return objects
}

func cephClusterProbe(gate release.Gate) Probe {
	return Probe{GVK: cephClusterGVK, Key: client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, Gate: gate}
}

func storageProbes(ceph release.Gate, hosts int) []Probe {
	return []Probe{
		cephClusterProbe(ceph),
		{
			GVK: schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"},
			Key: client.ObjectKey{Namespace: storageNamespace, Name: objectGatewayName},
			Gate: func(gateway *unstructured.Unstructured) release.Readiness {
				want := gatewayInstances(hosts)
				replicas, _, _ := unstructured.NestedInt64(gateway.Object, "spec", "replicas")
				if replicas != want {
					return release.Readiness{Reason: "WaitingForObjectGateway", Message: fmt.Sprintf("%s has %d of %d configured replicas", gateway.GetName(), replicas, want)}
				}
				readiness := release.DefaultGate(gateway)
				if !readiness.Ready {
					readiness.Reason = "WaitingForObjectGateway"
				}
				return readiness
			},
		},
	}
}

func osdHosts(hosts []platformv1.Host) []platformv1.Host {
	var out []platformv1.Host
	for _, host := range hosts {
		if slices.Contains(host.Spec.Roles, platformv1.RoleCephOSD) && len(host.Spec.Storage.Devices) > 0 && !removing(host) {
			out = append(out, *host.DeepCopy())
		}
	}
	slices.SortFunc(out, func(a, b platformv1.Host) int { return cmpString(a.Name, b.Name) })
	return out
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func replicaCount(value string) (int, error) {
	if value == "" {
		return 1, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("must be a positive integer, got %q", value)
	}
	return n, nil
}

func monCount(replicas int) int64 {
	if replicas > 1 {
		return 3
	}
	return 1
}

func cephCluster(image string, hosts []platformv1.Host, mons int64, replicas int, plan cephxPlan, sizing cephSizing) *unstructured.Unstructured {
	return object("ceph.rook.io/v1", "CephCluster", storageNamespace, storageNamespace, cephClusterSpec(image, hosts, mons, replicas, plan, sizing))
}

func cephClusterSpec(image string, hosts []platformv1.Host, mons int64, replicas int, plan cephxPlan, sizing cephSizing) map[string]any {
	nodes := make([]any, 0, len(hosts))
	for _, host := range hosts {
		devices := make([]any, 0, len(host.Spec.Storage.Devices))
		for _, device := range host.Spec.Storage.Devices {
			devices = append(devices, map[string]any{"name": device})
		}
		nodes = append(nodes, map[string]any{"name": host.Name, "devices": devices})
	}
	mgrs := int64(2)
	if len(hosts) < 2 {
		mgrs = 1
	}
	return map[string]any{
		"disruptionManagement": disruptionManagement(len(hosts)),
		"cephVersion":          map[string]any{"image": image},
		"dataDirHostPath":      hostpaths.RookDataDir,
		"mon":                  map[string]any{"count": mons, "allowMultiplePerNode": len(hosts) < 3},
		"mgr":                  map[string]any{"count": mgrs, "allowMultiplePerNode": len(hosts) < 2},
		"dashboard":            map[string]any{"enabled": false},
		"monitoring":           map[string]any{"enabled": true},
		"crashCollector":       map[string]any{"disable": true},
		"security":             map[string]any{"cephx": plan.Cephx},
		"healthCheck":          map[string]any{"muteHealthWarning": healthWarnings(plan, replicas)},
		"storage":              map[string]any{"useAllNodes": false, "useAllDevices": false, "nodes": nodes},
		"priorityClassNames":   map[string]any{"mon": "system-node-critical", "osd": "system-node-critical", "mgr": "system-cluster-critical"},
		"resources":            map[string]any{"osd": sizing.osd, "mon": sizing.mon, "mgr": sizing.mgr},
		"cephConfig":           sizing.cephConfig(),
	}
}

// disruptionManagement lets Rook manage the PodDisruptionBudgets of the OSDs
// and the monitors. Without it a second host can drain while the PGs of the
// first are still degraded, taking the PGs under min_size or the monitors
// out of quorum. One host has nothing to protect.
func disruptionManagement(hosts int) map[string]any {
	return map[string]any{"managePodBudgets": hosts > 1}
}

func replicated(replicas int) map[string]any {
	return map[string]any{"size": int64(replicas), "requireSafeReplicaSize": replicas > 1}
}

func cephBlockPool(replicas int, pools poolState) *unstructured.Unstructured {
	return object("ceph.rook.io/v1", "CephBlockPool", storageNamespace, blockPoolName,
		pools.placed(poolBlock, replicas, map[string]any{"failureDomain": cephFailureDomain}))
}

func cephFilesystem(replicas, hosts int, sizing cephSizing, pools poolState) *unstructured.Unstructured {
	mds := map[string]any{"activeCount": int64(1), "activeStandby": hosts > 1, "resources": sizing.mds}
	if placement := spreadPlacement(hosts, map[string]any{"app": "rook-ceph-mds", "rook_file_system": filesystemName}); placement != nil {
		mds["placement"] = placement
	}
	return object("ceph.rook.io/v1", "CephFilesystem", storageNamespace, filesystemName, map[string]any{
		"metadataPool":               pools.placed(poolFSMetadata, replicas, map[string]any{}),
		"dataPools":                  []any{pools.placed(poolFSData, replicas, map[string]any{"name": "data0", "failureDomain": cephFailureDomain})},
		"preserveFilesystemOnDelete": true,
		"metadataServer":             mds,
	})
}

func gatewayInstances(hosts int) int64 {
	if hosts > 1 {
		return 2
	}
	return 1
}

// spreadPlacement keeps the two metadata servers, or the two gateways, on
// different hosts. Rook creates the second one when the second OSD host
// registers: that host is not schedulable yet (it imports its bundle
// images), so the scheduler put both on the first host, and a failure of
// that host took the file system or the object store down with it (round
// 4). With three hosts or more the rule is required: a drain or a reboot
// of one host leaves another host without one. With two hosts it is a
// preference, so a drain does not leave a metadata server or a gateway
// Pending. One host has no second daemon.
func spreadPlacement(hosts int, matchLabels map[string]any) map[string]any {
	term := map[string]any{"labelSelector": map[string]any{"matchLabels": matchLabels}, "topologyKey": "kubernetes.io/hostname"}
	switch {
	case hosts >= 3:
		return map[string]any{"podAntiAffinity": map[string]any{"requiredDuringSchedulingIgnoredDuringExecution": []any{term}}}
	case hosts == 2:
		return map[string]any{"podAntiAffinity": map[string]any{"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{"weight": int64(100), "podAffinityTerm": term}}}}
	}
	return nil
}

func cephObjectStore(replicas, hosts int, dnsNames []string, sizing cephSizing, pools poolState) *unstructured.Unstructured {
	spec := map[string]any{
		"metadataPool":           pools.placed(poolRGWMetadata, replicas, map[string]any{"failureDomain": cephFailureDomain}),
		"dataPool":               pools.placed(poolRGWData, replicas, map[string]any{"failureDomain": cephFailureDomain}),
		"preservePoolsOnDelete":  true,
		"allowUsersInNamespaces": []any{"*"},
		"gateway":                map[string]any{"port": int64(80), "instances": gatewayInstances(hosts), "resources": sizing.rgw, "rgwConfig": rgwConfigTuning},
		"protocols":              map[string]any{"enableAPIs": []any{"s3", "admin", "iam"}},
	}
	if placement := spreadPlacement(hosts, map[string]any{"app": "rook-ceph-rgw", "rook_object_store": objectStoreName}); placement != nil {
		spec["gateway"].(map[string]any)["placement"] = placement
	}
	if len(dnsNames) > 0 {
		names := make([]any, len(dnsNames))
		for i, name := range dnsNames {
			names[i] = name
		}
		spec["hosting"] = map[string]any{"dnsNames": names}
	}
	return object("ceph.rook.io/v1", "CephObjectStore", storageNamespace, objectStoreName, spec)
}

func hostingNames(in AddonInput) []string {
	rules, err := objectstorage.ParseRules(in.Settings)
	if err != nil {
		return nil
	}
	return objectstorage.HostingDNSNames(rules)
}

func bucketStorageClass() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion":        "storage.k8s.io/v1",
		"kind":              "StorageClass",
		"metadata":          map[string]any{"name": bucketClassName},
		"provisioner":       bucketProvisioner,
		"parameters":        map[string]any{"objectStoreName": objectStoreName, "objectStoreNamespace": storageNamespace},
		"reclaimPolicy":     "Delete",
		"volumeBindingMode": "Immediate",
	}}
	obj.SetLabels(map[string]string{"aws-s3/object": ""})
	return obj
}

func csiSecrets(prefix string) map[string]any {
	return map[string]any{
		"csi.storage.k8s.io/provisioner-secret-name":            prefix + "-provisioner",
		"csi.storage.k8s.io/provisioner-secret-namespace":       storageNamespace,
		"csi.storage.k8s.io/controller-expand-secret-name":      prefix + "-provisioner",
		"csi.storage.k8s.io/controller-expand-secret-namespace": storageNamespace,
		"csi.storage.k8s.io/node-stage-secret-name":             prefix + "-node",
		"csi.storage.k8s.io/node-stage-secret-namespace":        storageNamespace,
	}
}

func openToTenants(class *unstructured.Unstructured, open bool) *unstructured.Unstructured {
	class.SetLabels(map[string]string{storagev1.LabelOpenStorageClass: strconv.FormatBool(open)})
	return class
}

func storageClass(name, provisioner, reclaim string, isDefault bool, parameters map[string]any) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion":           "storage.k8s.io/v1",
		"kind":                 "StorageClass",
		"metadata":             map[string]any{"name": name},
		"provisioner":          provisioner,
		"parameters":           parameters,
		"reclaimPolicy":        reclaim,
		"allowVolumeExpansion": true,
		"volumeBindingMode":    "Immediate",
	}}
	if isDefault {
		obj.SetAnnotations(map[string]string{"storageclass.kubernetes.io/is-default-class": "true"})
	}
	return obj
}

func blockStorageClass(name, reclaim string, isDefault bool) *unstructured.Unstructured {
	parameters := csiSecrets("rook-csi-rbd")
	parameters["clusterID"] = storageNamespace
	parameters["pool"] = blockPoolName
	parameters["imageFormat"] = "2"
	parameters["imageFeatures"] = blockImageFeatures
	parameters["csi.storage.k8s.io/fstype"] = "ext4"
	return storageClass(name, rbdProvisioner, reclaim, isDefault, parameters)
}

func filesystemStorageClass(name string) *unstructured.Unstructured {
	parameters := csiSecrets("rook-csi-cephfs")
	parameters["clusterID"] = storageNamespace
	parameters["fsName"] = filesystemName
	parameters["pool"] = filesystemName + "-data0"
	return storageClass(name, cephfsProvisioner, "Delete", false, parameters)
}

func blockSnapshotClass() *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "snapshot.storage.k8s.io/v1",
		"kind":       "VolumeSnapshotClass",
		"metadata":   map[string]any{"name": "block"},
		"driver":     rbdProvisioner,
		"parameters": map[string]any{
			"clusterID": storageNamespace,
			"csi.storage.k8s.io/snapshotter-secret-name":      "rook-csi-rbd-provisioner",
			"csi.storage.k8s.io/snapshotter-secret-namespace": storageNamespace,
		},
		"deletionPolicy": "Delete",
	}}
	obj.SetAnnotations(map[string]string{"snapshot.storage.kubernetes.io/is-default-class": "true"})
	return obj
}

func object(apiVersion, kind, namespace, name string, spec map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": name}
	if namespace != "" {
		metadata["namespace"] = namespace
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": metadata, "spec": spec}}
}

func deviceCount(hosts []platformv1.Host) int {
	count := 0
	for _, host := range hosts {
		count += len(host.Spec.Storage.Devices)
	}
	return count
}

func upOSDs(cluster *unstructured.Unstructured) int64 {
	raw, _, _ := unstructured.NestedFieldNoCopy(cluster.Object, "status", "ceph", "versions", "osd")
	perVersion, _ := raw.(map[string]any)
	var up int64
	for _, count := range perVersion {
		n, _ := count.(int64)
		up += n
	}
	return up
}

func cephGate(wantOSDs int) release.Gate {
	return func(obj *unstructured.Unstructured) release.Readiness {
		if up := upOSDs(obj); up < int64(wantOSDs) {
			return release.Readiness{Reason: "OSDsNotUp", Message: fmt.Sprintf("%s has %d of %d OSDs up", obj.GetName(), up, wantOSDs)}
		}
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		health, found, _ := unstructured.NestedString(obj.Object, "status", "ceph", "health")
		if !found {
			health = "unknown"
		}
		if phase == "Ready" && health == "HEALTH_OK" {
			return release.Readiness{Ready: true}
		}
		return release.Readiness{Message: fmt.Sprintf("%s phase %s, health %s", obj.GetName(), phase, health)}
	}
}
