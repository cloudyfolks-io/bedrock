package compute

import (
	"context"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

func pinnedBy(vms []computev1.VirtualMachine, vm computev1.VirtualMachine, subnet, address string) (string, bool) {
	for _, other := range vms {
		pins := slices.ContainsFunc(other.Spec.Networks, func(n computev1.VMNetwork) bool {
			return n.SubnetRef == subnet && n.Address == address
		})
		if pins && other.Name != vm.Name && network.Older(&other, &vm) {
			return other.Name, true
		}
	}
	return "", false
}

// recordedByDatabase finds a Database that keeps the address for its proxy, also while the proxy has no pod.
func recordedByDatabase(databases []databasev1.Database, subnet, address string) (string, bool) {
	for _, db := range databases {
		for _, a := range db.Status.Addresses {
			if a.Subnet == subnet && (a.IP == address || db.Status.ProxyAddress == address) {
				return db.Name, true
			}
		}
	}
	return "", false
}

func holdsAddress(vm computev1.VirtualMachine, nic NIC) bool {
	return slices.ContainsFunc(vm.Status.Addresses, func(a computev1.VMAddress) bool {
		return a.Subnet == nic.Subnet && a.IP == nic.Address
	})
}

func awaitsPinnedAddress(vm computev1.VirtualMachine, obs observation) bool {
	return obs.Phase == computev1.VMPhaseStarting && slices.ContainsFunc(vm.Spec.Networks, func(n computev1.VMNetwork) bool {
		return n.Address != "" && !slices.ContainsFunc(obs.Addresses, func(a computev1.VMAddress) bool {
			return a.Subnet == n.SubnetRef && a.IP == n.Address
		})
	})
}

func (r *VirtualMachineReconciler) stepAddresses(ctx context.Context, vm computev1.VirtualMachine, in RenderInput) (RenderInput, *Gate, error) {
	for _, nic := range in.NICs {
		if nic.Address == "" {
			continue
		}
		if gate, err := r.addressGate(ctx, vm, nic); err != nil || gate != nil {
			return in, gate, err
		}
	}
	return in, nil, nil
}

func (r *VirtualMachineReconciler) addressGate(ctx context.Context, vm computev1.VirtualMachine, nic NIC) (*Gate, error) {
	var subnet networkv1.Subnet
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: vm.Namespace, Name: nic.Subnet}, &subnet); err != nil {
		return nil, err
	}
	if violation := network.CheckNICAddress(subnet, nic.Address); violation != nil {
		return &Gate{Reason: violation.Reason, Message: violation.Message}, nil
	}
	if holdsAddress(vm, nic) {
		return nil, nil
	}
	var vms computev1.VirtualMachineList
	if err := r.Client.List(ctx, &vms, client.InNamespace(vm.Namespace)); err != nil {
		return nil, err
	}
	if other, held := pinnedBy(vms.Items, vm, nic.Subnet, nic.Address); held {
		return gateOf(ReasonAddressInUse, "the address %s of the subnet %q is pinned by the virtual machine %q", nic.Address, nic.Subnet, other), nil
	}
	var databases databasev1.DatabaseList
	if err := r.Client.List(ctx, &databases, client.InNamespace(vm.Namespace)); err != nil {
		return nil, err
	}
	if db, held := recordedByDatabase(databases.Items, nic.Subnet, nic.Address); held {
		return gateOf(ReasonAddressInUse, "the address %s of the subnet %q belongs to the database %q", nic.Address, nic.Subnet, db), nil
	}
	ips, err := network.IPsOfAddress(ctx, r.FabricIPs, network.FabricName(vm.Namespace, nic.Subnet), nic.Address)
	if err != nil {
		return nil, err
	}
	if network.AddressHeldByAnother(ips, nic.Address, vm.Namespace, vm.Name) {
		return gateOf(ReasonAddressInUse, "the address %s of the subnet %q is already allocated to another pod", nic.Address, nic.Subnet), nil
	}
	return nil, nil
}
