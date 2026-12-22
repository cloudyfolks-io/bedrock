package operator

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	preflightcheck "github.com/cloudyfolks-io/bedrock/internal/preflight"
	"github.com/cloudyfolks-io/bedrock/internal/release"
)

// reasonDevicesNotAccepted of StorageReady: a device of a Host is left out
// of the CephCluster, the Host condition StorageDevicesAccepted says why.
const reasonDevicesNotAccepted = "DevicesNotAccepted"

// deviceRefusal is a device of spec.storage.devices that the operator
// leaves out of the CephCluster.
type deviceRefusal struct {
	device  string
	reason  string
	message string
}

// readCephDevices returns the devices of each node in the live CephCluster.
// Rook has these already: the operator never takes one away.
func readCephDevices(ctx context.Context, c client.Reader) (map[string][]string, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(cephClusterGVK)
	err := c.Get(ctx, client.ObjectKey{Namespace: storageNamespace, Name: storageNamespace}, cluster)
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return cephDevices(cluster), nil
}

func cephDevices(cluster *unstructured.Unstructured) map[string][]string {
	nodes, _, _ := unstructured.NestedSlice(cluster.Object, "spec", "storage", "nodes")
	devices := map[string][]string{}
	for _, raw := range nodes {
		node, _ := raw.(map[string]any)
		name, _ := node["name"].(string)
		list, _ := node["devices"].([]any)
		for _, rawDevice := range list {
			device, _ := rawDevice.(map[string]any)
			if path, _ := device["name"].(string); name != "" && path != "" {
				devices[name] = append(devices[name], path)
			}
		}
	}
	return devices
}

// acceptDevices splits the devices of a host into those the operator gives
// to Rook and those it leaves out. A device is given when the live
// CephCluster has it already (an existing cluster, also one upgraded from a
// release without the probe), when the agent of the host found it clean,
// or when it holds a Ceph label of storage.adopt.fsid. Otherwise Rook would
// skip a disk with an old signature without an OSD, or start a stale OSD of
// this cluster from it. bedrock init refuses the same devices.
func acceptDevices(host platformv1.Host, live []string, adoptFSID string) ([]string, []deviceRefusal) {
	var accepted []string
	var refused []deviceRefusal
	for _, device := range host.Spec.Storage.Devices {
		if slices.Contains(live, device) {
			accepted = append(accepted, device)
			continue
		}
		if refusal := deviceVerdict(host, device, adoptFSID); refusal != nil {
			refused = append(refused, *refusal)
			continue
		}
		accepted = append(accepted, device)
	}
	return accepted, refused
}

func deviceVerdict(host platformv1.Host, device, adoptFSID string) *deviceRefusal {
	probe := deviceProbe(host, device)
	switch {
	case probe == nil:
		return &deviceRefusal{device: device, reason: platformv1.ReasonDeviceNotProbed, message: "the agent of the host has not probed it yet"}
	case probe.Error != "":
		return &deviceRefusal{device: device, reason: platformv1.ReasonDeviceProbeFailed, message: "the agent of the host cannot probe it: " + probe.Error}
	}
	if problem := preflightcheck.DeviceProblem(preflightcheck.ProbedDevice(*probe), adoptFSID); problem != "" {
		return &deviceRefusal{device: device, reason: platformv1.ReasonDeviceNotClean, message: problem}
	}
	return nil
}

func deviceProbe(host platformv1.Host, device string) *platformv1.DeviceProbe {
	if host.Status.Storage == nil {
		return nil
	}
	for i := range host.Status.Storage.Devices {
		if host.Status.Storage.Devices[i].Path == device {
			return &host.Status.Storage.Devices[i]
		}
	}
	return nil
}

func clusterAdoptFSID(cluster platformv1.Cluster) string {
	if cluster.Spec.Storage.Adopt == nil {
		return ""
	}
	return cluster.Spec.Storage.Adopt.FSID
}

// acceptedOSDHosts are the OSD hosts with only the devices that the
// operator gives to Rook, and a host is left out when it has none. The
// message lists the devices left out.
func acceptedOSDHosts(in AddonInput) ([]platformv1.Host, string) {
	var hosts []platformv1.Host
	var refusals []string
	for _, host := range osdHosts(in.Hosts) {
		accepted, refused := acceptDevices(host, in.CephDevices[host.Name], clusterAdoptFSID(in.Cluster))
		for _, refusal := range refused {
			refusals = append(refusals, fmt.Sprintf("%s %s: %s", host.Name, refusal.device, refusal.message))
		}
		if len(accepted) == 0 {
			continue
		}
		host.Spec.Storage.Devices = accepted
		hosts = append(hosts, host)
	}
	if len(refusals) == 0 {
		return hosts, ""
	}
	return hosts, "devices left out of the CephCluster (see the condition StorageDevicesAccepted of the Host): " + strings.Join(refusals, "; ")
}

func devicesNotAccepted(message string) Rendered {
	return Rendered{SkipReason: reasonDevicesNotAccepted, SkipMessage: message}
}

// storageDevicesCondition is the condition StorageDevicesAccepted of a
// host, or nil when the host gives Rook no device.
func storageDevicesCondition(host platformv1.Host, live []string, adoptFSID string) *metav1.Condition {
	if !slices.Contains(host.Spec.Roles, platformv1.RoleCephOSD) || len(host.Spec.Storage.Devices) == 0 || removing(host) {
		return nil
	}
	_, refused := acceptDevices(host, live, adoptFSID)
	if len(refused) == 0 {
		return &metav1.Condition{Type: platformv1.ConditionStorageDevicesAccepted, Status: metav1.ConditionTrue, Reason: platformv1.ReasonDevicesAccepted, Message: "every device is given to Rook", ObservedGeneration: host.Generation}
	}
	reason := platformv1.ReasonDeviceNotProbed
	messages := make([]string, 0, len(refused))
	for _, refusal := range refused {
		messages = append(messages, refusal.device+": "+refusal.message)
		reason = worseRefusal(reason, refusal.reason)
	}
	message := "left out of the CephCluster: " + strings.Join(messages, "; ")
	return &metav1.Condition{Type: platformv1.ConditionStorageDevicesAccepted, Status: metav1.ConditionFalse, Reason: reason, Message: message, ObservedGeneration: host.Generation}
}

// worseRefusal picks the reason that needs the admin: a device to wipe
// first, then a probe that fails, then a probe that has not come yet.
func worseRefusal(a, b string) string {
	order := []string{platformv1.ReasonDeviceNotProbed, platformv1.ReasonDeviceProbeFailed, platformv1.ReasonDeviceNotClean}
	if slices.Index(order, b) > slices.Index(order, a) {
		return b
	}
	return a
}

// refusedGate keeps StorageReady false while a device is left out of the
// CephCluster: an OSD is missing. While the OSDs that Rook has are not up
// yet, the reason of the gate stays.
func refusedGate(gate release.Gate, refused string) release.Gate {
	if refused == "" {
		return gate
	}
	return func(obj *unstructured.Unstructured) release.Readiness {
		readiness := gate(obj)
		switch {
		case readiness.Failed:
			return readiness
		case readiness.Ready:
			return release.Readiness{Reason: reasonDevicesNotAccepted, Message: refused}
		}
		readiness.Message = readiness.Message + "; " + refused
		return readiness
	}
}
