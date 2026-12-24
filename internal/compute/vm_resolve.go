package compute

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	storagev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/container"
	"github.com/cloudyfolks-io/bedrock/internal/images"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

type resolveStep func(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error)

func gateOf(reason, format string, args ...any) *Gate {
	return &Gate{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func notFound(err error) bool {
	return apierrors.IsNotFound(err) || meta.IsNoMatchError(err)
}

func EffectiveNetworks(vm computev1.VirtualMachine) []computev1.VMNetwork {
	if len(vm.Spec.Networks) == 0 {
		return []computev1.VMNetwork{{SubnetRef: DefaultSubnetName}}
	}
	return vm.Spec.Networks
}

// VolumeOwner is the virtual machine that holds the volume: the oldest one that lists it.
func VolumeOwner(vms []computev1.VirtualMachine, volume string) string {
	var owner *computev1.VirtualMachine
	for index := range vms {
		vm := &vms[index]
		if !slices.Contains(computev1.VolumeRefs(*vm), volume) {
			continue
		}
		if owner == nil || network.Older(vm, owner) || (network.CompareAge(vm, owner) == 0 && vm.Name < owner.Name) {
			owner = vm
		}
	}
	if owner == nil {
		return ""
	}
	return owner.Name
}

func (r *VirtualMachineReconciler) resolve(ctx context.Context, vm computev1.VirtualMachine, labels map[string]string) (RenderInput, *Gate, error) {
	in := RenderInput{VirtualMachine: vm, Labels: labels}
	holders := &holderCache{reader: r.Client, namespace: vm.Namespace}
	withHolders := func(step func(context.Context, computev1.VirtualMachine, RenderInput, *holderCache) (RenderInput, *Gate, error)) resolveStep {
		return func(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
			return step(ctx, vm, in, holders)
		}
	}
	steps := []resolveStep{r.stepRootImage, r.stepRootDisk, r.stepRootClass, withHolders(r.stepRootVolume), r.stepCompute, r.stepEvictionStrategy, r.stepCDROMs, r.stepInstanceType, r.stepPreference, r.stepLegacyDiskBus, r.stepSubnets, r.stepAddresses, r.stepSecurityGroups, r.stepDefaultGroup, r.stepSSHKeys, r.stepCloudInit, withHolders(r.stepVolumes), r.stepShares}
	for _, step := range steps {
		next, gate, err := step(ctx, vm, in)
		if err != nil || gate != nil {
			return in, gate, err
		}
		in = next
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) stepRootImage(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if vm.Spec.Image == nil {
		return in, nil, nil
	}
	image, imageOS, gate, err := lookupImage(ctx, r.Client, vm.Namespace, *vm.Spec.Image, computev1.ImageTypeDisk)
	if err != nil || gate != nil {
		return in, gate, err
	}
	in.RootImage, in.ImageOS = &image, imageOS
	return in, nil, nil
}

func lookupImage(ctx context.Context, c client.Client, namespace string, ref commonv1.ImageRef, wantType string) (ResolvedImage, *computev1.ImageOS, *Gate, error) {
	if ref.Scope == commonv1.ImageScopeProject {
		var img computev1.Image
		if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: ref.Name}, &img); err != nil {
			return ResolvedImage{}, nil, imageLookupGate(err, ref.Name), ignoreNotFound(err)
		}
		return resolveFound(img.Spec, img.Status, namespace, wantType)
	}
	var img computev1.ClusterImage
	if err := c.Get(ctx, client.ObjectKey{Name: ref.Name}, &img); err != nil {
		return ResolvedImage{}, nil, imageLookupGate(err, ref.Name), ignoreNotFound(err)
	}
	return resolveFound(img.Spec, img.Status, images.CatalogNamespace, wantType)
}

func resolveFound(spec computev1.ImageSpec, status computev1.ImageStatus, namespace, wantType string) (ResolvedImage, *computev1.ImageOS, *Gate, error) {
	image, err := ResolveImage(spec, status, namespace, wantType)
	if imageErr, ok := err.(ImageError); ok {
		return ResolvedImage{}, nil, &Gate{Reason: imageErr.Reason, Message: imageErr.Message}, nil
	}
	return image, spec.OS, nil, err
}

func imageLookupGate(err error, name string) *Gate {
	if notFound(err) {
		return gateOf(ReasonImageNotFound, "the image %q does not exist", name)
	}
	return nil
}

func ignoreNotFound(err error) error {
	if notFound(err) {
		return nil
	}
	return err
}

func (r *VirtualMachineReconciler) stepRootDisk(_ context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if issue := RootDiskIssue(vm.Spec.RootDisk.SizeGi, in.RootImage); issue != nil {
		return in, &Gate{Reason: issue.Reason, Message: issue.Message}, nil
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) stepRootClass(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if vm.Spec.RootDisk.VolumeRef != "" {
		return in, nil, nil
	}
	class, claimed, err := claimClass(ctx, r.Client, client.ObjectKey{Namespace: vm.Namespace, Name: RootClaimName(vm.Name)})
	if err != nil || claimed {
		in.RootClass = class
		return in, nil, err
	}
	name := vm.Spec.RootDisk.Type
	if name == "" {
		if name, err = defaultVolumeType(ctx, r.Client); err != nil {
			return in, nil, err
		}
	}
	gate, err := volumeTypeGate(ctx, r.Client, name)
	in.RootClass = storagev1.ClassOfType(name)
	if err != nil || gate != nil || in.RootImage == nil {
		return in, gate, err
	}
	image, gate, err := encryptedCopy(ctx, r.Client, in.RootClass, vm.Spec.RootDisk.SizeGi, *in.RootImage)
	in.RootImage = &image
	return in, gate, err
}

// holderCache lists the volume holders of a namespace at most once per reconcile, however many disks the VM has.
type holderCache struct {
	reader    client.Reader
	namespace string
	loaded    *volumeHolders
}

func (h *holderCache) get(ctx context.Context) (volumeHolders, error) {
	if h.loaded == nil {
		holders, err := listVolumeHolders(ctx, h.reader, h.namespace)
		if err != nil {
			return holders, err
		}
		h.loaded = &holders
	}
	return *h.loaded, nil
}

func (r *VirtualMachineReconciler) stepRootVolume(ctx context.Context, vm computev1.VirtualMachine, in RenderInput, holders *holderCache) (RenderInput, *Gate, error) {
	ref := vm.Spec.RootDisk.VolumeRef
	if ref == "" {
		return in, nil, nil
	}
	mounted, err := r.mountedRootClaim(ctx, vm)
	if err != nil {
		return in, nil, err
	}
	if mounted != "" && mounted != ref {
		in.RootVolume = &ResolvedVolume{Name: mounted, Bus: r.busOf(ctx, vm.Namespace, mounted)}
		in.PendingRootVolume = ref
		return in, nil, nil
	}
	volume, gate, err := r.attachableVolume(ctx, vm, ref, holders)
	if err != nil || gate != nil {
		return in, gate, err
	}
	in.RootVolume = &ResolvedVolume{Name: ref, Bus: volume.Spec.Bus}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) mountedRootClaim(ctx context.Context, vm computev1.VirtualMachine) (string, error) {
	instance := emptyOf(kubeVirtVMIGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&vm), instance)
	if notFound(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return rootClaimNameIn(instance), nil
}

func (r *VirtualMachineReconciler) busOf(ctx context.Context, namespace, name string) string {
	var volume storagev1.Volume
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &volume); err != nil {
		return ""
	}
	return volume.Spec.Bus
}

func rootClaimNameIn(obj *unstructured.Unstructured) string {
	volumes, _, _ := unstructured.NestedSlice(obj.Object, "spec", "volumes")
	for _, item := range volumes {
		entry, ok := item.(map[string]any)
		if !ok || entry["name"] != "rootdisk" {
			continue
		}
		claim, _, _ := unstructured.NestedString(entry, "persistentVolumeClaim", "claimName")
		return claim
	}
	return ""
}

func (r *VirtualMachineReconciler) stepCDROMs(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, cdrom := range vm.Spec.CDROMs {
		image, gate, err := r.isoNamed(ctx, vm.Namespace, cdrom.ImageRef)
		if err != nil || gate != nil {
			return in, gate, err
		}
		in.CDROMs = append(slices.Clone(in.CDROMs), image)
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) isoNamed(ctx context.Context, namespace, name string) (ResolvedImage, *Gate, error) {
	image, _, gate, err := lookupImage(ctx, r.Client, namespace, commonv1.ImageRef{Name: name, Scope: commonv1.ImageScopeProject}, computev1.ImageTypeISO)
	if gate == nil || gate.Reason != ReasonImageNotFound {
		return image, gate, err
	}
	image, _, gate, err = lookupImage(ctx, r.Client, namespace, commonv1.ImageRef{Name: name, Scope: commonv1.ImageScopeCluster}, computev1.ImageTypeISO)
	return image, gate, err
}

func (r *VirtualMachineReconciler) stepInstanceType(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if vm.Spec.InstanceType == "" {
		return in, nil, nil
	}
	err := r.Client.Get(ctx, client.ObjectKey{Name: vm.Spec.InstanceType}, emptyOf(instanceTypeGVK))
	if notFound(err) {
		return in, gateOf(ReasonInstanceTypeNotFound, "the instance type %q does not exist", vm.Spec.InstanceType), nil
	}
	return in, nil, err
}

func (r *VirtualMachineReconciler) stepPreference(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	name := EffectivePreference(vm, in.ImageOS)
	if name == "" {
		return in, nil, nil
	}
	preference := emptyOf(preferenceGVK)
	err := r.Client.Get(ctx, client.ObjectKey{Name: name}, preference)
	if notFound(err) {
		return in, gateOf(ReasonPreferenceNotFound, "the preference %q does not exist", name), nil
	}
	if err != nil {
		return in, nil, err
	}
	in.PreferenceTopology, _, _ = unstructured.NestedString(preference.Object, "spec", "cpu", "preferredCPUTopology")
	in.PreferredDiskBus, _, _ = unstructured.NestedString(preference.Object, "spec", "devices", "preferredDiskBus")
	return in, nil, nil
}

// stepLegacyDiskBus keeps the disk bus of a KubeVirt VM that an older release
// rendered with KubeVirt's default bus: a new bus renames the boot disk of the
// guest, and a guest without the driver does not boot.
func (r *VirtualMachineReconciler) stepLegacyDiskBus(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	existing := emptyOf(kubeVirtVMGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&vm), existing)
	if notFound(err) {
		return in, nil, nil
	}
	if err != nil {
		return in, nil, err
	}
	_, marked := existing.GetAnnotations()[AnnotationDefaultDiskBus]
	in.LegacyDiskBus = !marked
	return in, nil, nil
}

func portSecurityOff(network computev1.VMNetwork) bool {
	return network.PortSecurity != nil && !*network.PortSecurity
}

func (r *VirtualMachineReconciler) stepSubnets(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, network := range EffectiveNetworks(vm) {
		var subnet networkv1.Subnet
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: network.SubnetRef}, &subnet)
		if notFound(err) || (err == nil && SubnetReady(subnet) != nil) {
			return in, gateOf(ReasonSubnetNotReady, "the subnet %q is not ready", network.SubnetRef), nil
		}
		if err != nil {
			return in, nil, err
		}
		if len(in.NICs) == 0 {
			servers, err := r.primaryDNSServers(ctx, subnet)
			if err != nil {
				return in, nil, err
			}
			in.DNSServers = servers
		}
		in.NICs = append(slices.Clone(in.NICs), NIC{Namespace: vm.Namespace, Subnet: network.SubnetRef, MAC: network.MACAddress, Address: network.Address, SecurityGroups: slices.Clone(network.SecurityGroups), PortSecurityOff: portSecurityOff(network)})
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) primaryDNSServers(ctx context.Context, subnet networkv1.Subnet) ([]string, error) {
	if len(subnet.Spec.DNSServers) > 0 {
		return container.DNSServersOf(subnet, nil), nil
	}
	cfg, err := network.LoadConfig(ctx, r.Client)
	if err != nil {
		return nil, err
	}
	return container.DNSServersOf(subnet, cfg.DNSServers), nil
}

func (r *VirtualMachineReconciler) stepSecurityGroups(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, nic := range in.NICs {
		for _, name := range nic.SecurityGroups {
			var group networkv1.SecurityGroup
			err := r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: name}, &group)
			if notFound(err) || (err == nil && !meta.IsStatusConditionTrue(group.Status.Conditions, commonv1.ConditionReady)) {
				return in, gateOf(ReasonSecurityGroupNotReady, "the security group %q is not ready", name), nil
			}
			if err != nil {
				return in, nil, err
			}
		}
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) stepDefaultGroup(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	if !slices.ContainsFunc(in.NICs, func(nic NIC) bool { return len(nic.SecurityGroups) == 0 }) {
		return in, nil, nil
	}
	name := network.DefaultSecurityGroupName(vm.Namespace)
	err := r.Client.Get(ctx, client.ObjectKey{Name: name}, emptyOf(fabricGroupGVK))
	if notFound(err) {
		return in, gateOf(ReasonWaitingForDefaultGroup, "the default security group %q does not exist yet", name), nil
	}
	return in, nil, err
}

func (r *VirtualMachineReconciler) stepSSHKeys(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, name := range vm.Spec.SSHKeys {
		var key computev1.SSHKey
		err := r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: name}, &key)
		if notFound(err) || (err == nil && !meta.IsStatusConditionTrue(key.Status.Conditions, commonv1.ConditionReady)) {
			return in, gateOf(ReasonSSHKeyNotReady, "the SSH key %q is not ready", name), nil
		}
		if err != nil {
			return in, nil, err
		}
		normalized, parseErr := AuthorizedKey(key.Spec.PublicKey)
		if parseErr != nil {
			return in, gateOf(ReasonSSHKeyNotReady, "the SSH key %q is not valid", name), nil
		}
		in.SSHKeys = append(slices.Clone(in.SSHKeys), normalized)
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) stepCloudInit(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	var referenced *corev1.Secret
	if vm.Spec.CloudInit != nil && vm.Spec.CloudInit.SecretRef != "" {
		var secret corev1.Secret
		err := r.secretReader().Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: vm.Spec.CloudInit.SecretRef}, &secret)
		if err != nil && !notFound(err) {
			return in, nil, err
		}
		if err == nil {
			referenced = &secret
		}
	}
	userData, networkData, err := CloudInitSources(vm.Spec.CloudInit, referenced)
	if err != nil {
		return in, gateOf(ReasonInvalidUserData, "%s", err.Error()), nil
	}
	if _, err := UserData(userData, in.SSHKeys); err != nil {
		return in, gateOf(ReasonInvalidUserData, "%s", err.Error()), nil
	}
	in.UserData, in.NetworkData = userData, networkData
	return in, nil, nil
}

func (r *VirtualMachineReconciler) stepVolumes(ctx context.Context, vm computev1.VirtualMachine, in RenderInput, holders *holderCache) (RenderInput, *Gate, error) {
	for _, disk := range vm.Spec.Disks {
		volume, gate, err := r.attachableVolume(ctx, vm, disk.VolumeRef, holders)
		if err != nil || gate != nil {
			return in, gate, err
		}
		in.Volumes = append(slices.Clone(in.Volumes), ResolvedVolume{Name: disk.VolumeRef, Bus: effectiveBus(disk, volume)})
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) attachableVolume(ctx context.Context, vm computev1.VirtualMachine, name string, holders *holderCache) (storagev1.Volume, *Gate, error) {
	listed, err := holders.get(ctx)
	if err != nil {
		return storagev1.Volume{}, nil, err
	}
	var volume storagev1.Volume
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: name}, &volume)
	if notFound(err) {
		return volume, gateOf(ReasonVolumeNotFound, "the volume %q does not exist", name), nil
	}
	if err != nil {
		return volume, nil, err
	}
	if owner := listed.owner(name); owner != vm.Name {
		return volume, gateOf(ReasonVolumeInUse, "the volume %q is used by %q", name, owner), nil
	}
	gate, err := r.usable(ctx, volume)
	return volume, gate, err
}

func (r *VirtualMachineReconciler) usable(ctx context.Context, volume storagev1.Volume) (*Gate, error) {
	unusable := gateOf(ReasonVolumeNotUsable, "the volume %q is not ready to attach", volume.Name)
	if !meta.IsStatusConditionTrue(volume.Status.Conditions, commonv1.ConditionReady) {
		return unusable, nil
	}
	claim := emptyOf(dataVolumeGVK)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), claim)
	if notFound(err) {
		return unusable, nil
	}
	if err != nil {
		return nil, err
	}
	if controllerUID(claim) != volume.UID && (controllerUID(claim) != "" || !labelledFor(claim, "Volume", volume.Name)) {
		return unusable, nil
	}
	var pvc corev1.PersistentVolumeClaim
	err = r.Client.Get(ctx, client.ObjectKeyFromObject(&volume), &pvc)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if owner := controllerUID(&pvc); owner != "" && owner != claim.GetUID() && owner != volume.UID {
		return unusable, nil
	}
	return nil, nil
}

func effectiveBus(disk computev1.VMDisk, volume storagev1.Volume) string {
	if disk.Bus != "" {
		return disk.Bus
	}
	return volume.Spec.Bus
}

func issueMessage(issues []Issue) string {
	parts := make([]string, 0, len(issues))
	for _, issue := range issues {
		parts = append(parts, issue.Field+": "+issue.Message)
	}
	return strings.Join(parts, "; ")
}
