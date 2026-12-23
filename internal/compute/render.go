package compute

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const diskKeyLength = 20

type ResolvedVolume struct{ Name, Bus string }

type RenderInput struct {
	VirtualMachine computev1.VirtualMachine
	Labels         map[string]string
	RootImage      *ResolvedImage
	// RootClass is the StorageClass of the claim of the root disk.
	RootClass          string
	ImageOS            *computev1.ImageOS
	CDROMs             []ResolvedImage
	NICs               []NIC
	DNSServers         []string
	SSHKeys            []string
	RootVolume         *ResolvedVolume
	PendingRootVolume  string
	EvictionStrategy   string
	Volumes            []ResolvedVolume
	UserData           string
	NetworkData        string
	PreferenceTopology string
	// PreferredDiskBus is spec.devices.preferredDiskBus of the preference.
	PreferredDiskBus string
	// LegacyDiskBus marks a KubeVirt VM rendered before the default bus
	// became virtio: its root and cloud-init disks keep the bus they had.
	LegacyDiskBus bool
}

type Rendered struct {
	Secret         *corev1.Secret
	RootClaim      *unstructured.Unstructured
	CDROMClaims    []*unstructured.Unstructured
	VirtualMachine *unstructured.Unstructured
}

func DiskKey(volume string) string {
	sum := sha256.Sum256([]byte(volume))
	return hex.EncodeToString(sum[:])[:diskKeyLength]
}

func EffectivePreference(vm computev1.VirtualMachine, image *computev1.ImageOS) string {
	if vm.Spec.Preference != "" {
		return vm.Spec.Preference
	}
	if image != nil {
		return image.Preference
	}
	return ""
}

func Render(in RenderInput) (Rendered, error) {
	vm := in.VirtualMachine
	if len(in.NICs) == 0 {
		return Rendered{}, errors.New("a virtual machine needs at least one network")
	}
	userData, err := UserData(in.UserData, in.SSHKeys)
	if err != nil {
		return Rendered{}, err
	}
	affinity, err := ScopedAffinity(schedulingAffinity(vm.Spec.Scheduling))
	if err != nil {
		return Rendered{}, err
	}
	secret := CloudInitSecret(vm, in.Labels, userData, in.NetworkData)
	claims := make([]*unstructured.Unstructured, 0, len(in.CDROMs))
	for index, image := range in.CDROMs {
		claims = append(claims, CDROMClaim(vm, in.Labels, index, image))
	}
	kubeVirt, err := kubeVirtVM(in, affinity)
	if err != nil {
		return Rendered{}, err
	}
	return Rendered{
		Secret:         &secret,
		RootClaim:      rootClaimOf(in),
		CDROMClaims:    claims,
		VirtualMachine: kubeVirt,
	}, nil
}

func rootClaimOf(in RenderInput) *unstructured.Unstructured {
	if in.RootVolume != nil {
		return nil
	}
	return RootClaim(in.VirtualMachine, in.Labels, in.RootImage, in.RootClass)
}

func schedulingAffinity(scheduling *computev1.VMScheduling) *corev1.Affinity {
	if scheduling == nil {
		return nil
	}
	return scheduling.Affinity
}

func kubeVirtVM(in RenderInput, affinity *corev1.Affinity) (*unstructured.Unstructured, error) {
	vm := in.VirtualMachine
	podAnnotations, podLabels := network.PodNetworkMetadata(in.NICs)
	templateLabels := mergeLabels(in.Labels, podLabels)
	// The pod of a worker of a KubernetesCluster carries the cluster, so the
	// anti-affinity of the workers can select all of them with one stable
	// selector.
	if cluster := vm.Labels[computev1.LabelKubernetesCluster]; cluster != "" {
		templateLabels[computev1.LabelKubernetesCluster] = cluster
	}
	templateSpec := map[string]any{
		"evictionStrategy": evictionStrategyOf(vm.Spec.EvictionStrategy, in.EvictionStrategy),
		"domain":           domainOf(in),
		"networks":         networksOf(in.NICs),
		"volumes":          volumesOf(in),
		"tolerations":      launcherTolerations(),
	}
	if len(in.DNSServers) > 0 {
		templateSpec["dnsPolicy"] = "None"
		templateSpec["dnsConfig"] = map[string]any{"nameservers": stringList(in.DNSServers)}
	}
	if vm.Spec.Scheduling != nil && len(vm.Spec.Scheduling.NodeSelector) > 0 {
		templateSpec["nodeSelector"] = stringMap(vm.Spec.Scheduling.NodeSelector)
	}
	if affinity != nil {
		converted, err := runtime.DefaultUnstructuredConverter.ToUnstructured(affinity)
		if err != nil {
			return nil, fmt.Errorf("convert affinity: %w", err)
		}
		templateSpec["affinity"] = converted
	}
	spec := map[string]any{
		"runStrategy": runStrategyOf(vm.Spec.Running),
		"template": map[string]any{
			"metadata": map[string]any{"labels": stringMap(templateLabels), "annotations": stringMap(podAnnotations)},
			"spec":     templateSpec,
		},
	}
	if vm.Spec.InstanceType != "" {
		spec["instancetype"] = map[string]any{"kind": "VirtualMachineClusterInstancetype", "name": vm.Spec.InstanceType}
	}
	if preference := EffectivePreference(vm, in.ImageOS); preference != "" {
		spec["preference"] = map[string]any{"kind": "VirtualMachineClusterPreference", "name": preference}
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata":   map[string]any{"name": vm.Name, "namespace": vm.Namespace},
		"spec":       spec,
	}}
	obj.SetLabels(copyOf(in.Labels))
	if !in.LegacyDiskBus {
		obj.SetAnnotations(map[string]string{AnnotationDefaultDiskBus: computev1.DiskBusVirtio})
	}
	obj.SetOwnerReferences([]metav1.OwnerReference{OwnerRef(vm)})
	return obj, nil
}

// LauncherTolerationSeconds is how long the virt-launcher pod of a VM stays
// on a Node that is not ready or unreachable. The API server default is 30 s
// (internal/k0s), after which the pod is marked for deletion: the deletion
// ends only when the kubelet answers again, and then it stops the VM, which
// runStrategy Always starts again (S1-A F-tol: a 58 s and a 2 min partition
// restarted healthy VMs).
//
// The eviction never moves a VM sooner: KubeVirt starts it elsewhere only
// when the old pod is gone, and the pod of a host that does not answer is
// gone only after fencing, which force-deletes the pods of a host it has
// powered off whatever their tolerations. So the toleration only decides
// when a cut-off host that comes back restarts its VMs. It equals the
// default fencing grace period (fencing.grace-period, 5 minutes): a shorter
// cut keeps its VMs; a host away longer than that is a fencing case.
const LauncherTolerationSeconds = 300

func launcherTolerations() []any {
	out := make([]any, 0, 2)
	for _, key := range []string{corev1.TaintNodeNotReady, corev1.TaintNodeUnreachable} {
		out = append(out, map[string]any{
			"key":               key,
			"operator":          string(corev1.TolerationOpExists),
			"effect":            string(corev1.TaintEffectNoExecute),
			"tolerationSeconds": int64(LauncherTolerationSeconds),
		})
	}
	return out
}

func runStrategyOf(running bool) string {
	if running {
		return "Always"
	}
	return "Halted"
}

func evictionStrategyOf(spec, fallback string) string {
	switch {
	case spec != "":
		return spec
	case fallback != "":
		return fallback
	}
	return computev1.EvictionStrategyLiveMigrateIfPossible
}

func mergeLabels(first, second map[string]string) map[string]string {
	out := copyOf(first)
	for key, value := range second {
		out[key] = value
	}
	return out
}

func stringMap(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func stringList(in []string) []any {
	out := make([]any, 0, len(in))
	for _, value := range in {
		out = append(out, value)
	}
	return out
}

func domainOf(in RenderInput) map[string]any {
	vm := in.VirtualMachine
	domain := map[string]any{"devices": devicesOf(vm, in)}
	if cpu := cpuOf(vm.Spec.CPU, vm.Spec.Compute, in.PreferenceTopology); cpu != nil {
		domain["cpu"] = cpu
	}
	if vm.Spec.Compute != nil {
		domain["memory"] = map[string]any{"guest": fmt.Sprintf("%dMi", vm.Spec.Compute.MemoryMiB)}
	}
	if firmware := firmwareOf(vm.Spec.Firmware); firmware != nil {
		domain["firmware"] = firmware
	}
	if vm.Spec.Firmware != nil && vm.Spec.Firmware.SecureBoot {
		domain["features"] = map[string]any{"smm": map[string]any{"enabled": true}}
	}
	return domain
}

func firmwareOf(firmware *computev1.VMFirmware) map[string]any {
	if firmware == nil {
		return nil
	}
	out := map[string]any{}
	if firmware.UEFI {
		out["bootloader"] = map[string]any{"efi": map[string]any{"secureBoot": firmware.SecureBoot}}
	}
	if firmware.UUID != "" {
		out["uuid"] = firmware.UUID
	}
	if firmware.Serial != "" {
		out["serial"] = firmware.Serial
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func cpuOf(cpu *computev1.VMCPU, compute *computev1.VMCompute, topology string) map[string]any {
	out := map[string]any{}
	if compute != nil {
		counted := countedCPUField(topology)
		for _, field := range []string{"sockets", "cores", "threads"} {
			out[field] = int64(1)
		}
		out[counted] = int64(compute.Cores)
	}
	if cpu != nil && cpu.Dedicated {
		out["dedicatedCpuPlacement"] = true
	}
	if cpu != nil && cpu.Model != "" {
		out["model"] = cpu.Model
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func countedCPUField(topology string) string {
	switch topology {
	case "preferCores", "cores":
		return "cores"
	case "preferThreads", "threads":
		return "threads"
	}
	return "sockets"
}

func devicesOf(vm computev1.VirtualMachine, in RenderInput) map[string]any {
	devices := map[string]any{
		"autoattachPodInterface": false,
		"logSerialConsole":       true,
		"disks":                  disksOf(in),
		"interfaces":             interfacesOf(in.NICs),
	}
	if vm.Spec.Firmware != nil && vm.Spec.Firmware.TPM {
		devices["tpm"] = map[string]any{"persistent": true}
	}
	if len(vm.Spec.Shares) > 0 {
		devices["filesystems"] = filesystemsOf(vm.Spec.Shares)
	}
	if len(vm.Spec.HostDevices) > 0 {
		devices["hostDevices"] = hostDevicesOf(vm.Spec.HostDevices)
	}
	return devices
}

func disksOf(in RenderInput) []any {
	disks := []any{rootDiskEntry(in)}
	for index := 0; index < len(in.CDROMs); index++ {
		disks = append(disks, map[string]any{
			"name":      cdromDiskName(index),
			"cdrom":     map[string]any{"readonly": true},
			"bootOrder": int64(index + 2),
		})
	}
	for _, volume := range in.Volumes {
		key := DiskKey(volume.Name)
		disk := map[string]any{}
		if volume.Bus != "" {
			disk["bus"] = volume.Bus
		}
		disks = append(disks, map[string]any{"name": dataDiskName(volume.Name), "disk": disk, "serial": serialOf(in.VirtualMachine.Spec.Disks, volume.Name, key)})
	}
	return append(disks, map[string]any{"name": "cloudinit", "disk": busDevice(cloudInitDiskBus(in))})
}

func rootDiskEntry(in RenderInput) map[string]any {
	entry := map[string]any{"name": "rootdisk", "disk": busDevice(rootDiskBus(in)), "bootOrder": int64(1)}
	if serial := in.VirtualMachine.Spec.RootDisk.Serial; serial != "" {
		entry["serial"] = serial
	}
	return entry
}

// rootDiskBus is rootDisk.bus, else the bus of the root Volume, else the
// preferred bus of the preference (left to KubeVirt), else virtio. KubeVirt's
// own default is sata: a Ceph stall of about 30 s makes the guest reset its
// AHCI link, and QEMU freezes the whole VM until Ceph answers. virtio-blk
// waits without a reset. An empty result leaves the bus to KubeVirt.
func rootDiskBus(in RenderInput) string {
	if bus := in.VirtualMachine.Spec.RootDisk.Bus; bus != "" {
		return bus
	}
	if in.RootVolume != nil && in.RootVolume.Bus != "" {
		return in.RootVolume.Bus
	}
	if in.LegacyDiskBus || in.PreferredDiskBus != "" {
		return ""
	}
	return computev1.DiskBusVirtio
}

// cloudInitDiskBus follows the root disk: a guest that boots from a bus has
// its driver.
func cloudInitDiskBus(in RenderInput) string {
	if in.LegacyDiskBus && in.VirtualMachine.Spec.RootDisk.Bus == "" {
		return ""
	}
	return rootDiskBus(in)
}

func busDevice(bus string) map[string]any {
	if bus == "" {
		return map[string]any{}
	}
	return map[string]any{"bus": bus}
}

func serialOf(declared []computev1.VMDisk, volume, fallback string) string {
	for _, disk := range declared {
		if disk.VolumeRef == volume && disk.Serial != "" {
			return disk.Serial
		}
	}
	return fallback
}

func dataDiskName(volume string) string {
	return "vol-" + DiskKey(volume)
}

func cdromDiskName(index int) string {
	return fmt.Sprintf("cdrom-%d", index)
}

func interfacesOf(nics []NIC) []any {
	out := make([]any, 0, len(nics))
	for _, nic := range nics {
		iface := map[string]any{"name": nic.Subnet, "bridge": map[string]any{}}
		if nic.MAC != "" {
			iface["macAddress"] = nic.MAC
		}
		out = append(out, iface)
	}
	return out
}

func networksOf(nics []NIC) []any {
	attachments := network.Attachments(nics)
	out := make([]any, 0, len(nics))
	for index, nic := range nics {
		multus := map[string]any{"networkName": attachments[index]}
		if index == 0 {
			multus["default"] = true
		}
		out = append(out, map[string]any{"name": nic.Subnet, "multus": multus})
	}
	return out
}

func hostDevicesOf(devices []computev1.VMHostDevice) []any {
	out := make([]any, 0, len(devices))
	for index, device := range devices {
		out = append(out, map[string]any{"name": fmt.Sprintf("hostdev-%d", index), "deviceName": device.ClaimRef})
	}
	return out
}

func rootVolumeOf(in RenderInput) map[string]any {
	if in.RootVolume != nil {
		return map[string]any{"name": "rootdisk", "persistentVolumeClaim": map[string]any{"claimName": in.RootVolume.Name}}
	}
	return map[string]any{"name": "rootdisk", "dataVolume": map[string]any{"name": RootClaimName(in.VirtualMachine.Name)}}
}

func volumesOf(in RenderInput) []any {
	vm := in.VirtualMachine
	out := []any{rootVolumeOf(in)}
	for index := 0; index < len(in.CDROMs); index++ {
		out = append(out, map[string]any{"name": cdromDiskName(index), "dataVolume": map[string]any{"name": CDROMClaimName(vm.Name, index)}})
	}
	for _, volume := range in.Volumes {
		out = append(out, map[string]any{
			"name":                  dataDiskName(volume.Name),
			"persistentVolumeClaim": map[string]any{"claimName": volume.Name, "hotpluggable": true},
		})
	}
	out = append(out, shareVolumesOf(vm.Spec.Shares)...)
	return append(out, cloudInitVolume(vm.Name, in.NetworkData))
}

func cloudInitVolume(vm, networkData string) map[string]any {
	noCloud := map[string]any{"secretRef": map[string]any{"name": CloudInitSecretName(vm)}}
	if networkData != "" {
		noCloud["networkDataSecretRef"] = map[string]any{"name": CloudInitSecretName(vm)}
	}
	return map[string]any{"name": "cloudinit", "cloudInitNoCloud": noCloud}
}
