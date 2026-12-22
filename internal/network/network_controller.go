package network

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const remainingSubnetsShown = 3

type NetworkReconciler struct {
	Client client.Client
	Reader client.Reader
}

func (r *NetworkReconciler) live() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *NetworkReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var network networkv1.Network
	if err := r.Client.Get(ctx, req.NamespacedName, &network); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !network.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &network)
	}
	if err := ensureFinalizer(ctx, r.Client, &network); err != nil {
		return reconcile.Result{}, err
	}
	cfg, err := LoadConfig(ctx, r.Client)
	if err != nil {
		return r.publish(ctx, &network, notReadyStatus(network, ReasonVpcPending, err.Error()))
	}
	breach := NetworkReservedOverlap(network.Spec.Ranges(), append(SettingReserved(cfg), PlaneReserved(cfg)...))
	vrfBreach, err := r.vrfBreach(ctx, &network, cfg)
	if err != nil {
		return reconcile.Result{}, err
	}
	if breach != nil || vrfBreach != nil {
		provisioned, err := liveOwnedObject(ctx, r.Client, fabric.VpcGVK, VpcName(network.Name), &network)
		if err != nil {
			return reconcile.Result{}, err
		}
		refused := RefusalBeforeProvisioning(breach, vrfBreach)
		if provisioned {
			refused = RefusalAfterProvisioning(vrfBreach)
		}
		if refused != nil {
			status := notReadyStatus(network, refused.Reason, refused.Message)
			status.Conditions = withVRFPolicy(withRangePolicy(status.Conditions, network.Generation, nil), network.Generation, nil)
			return r.publish(ctx, &network, status)
		}
	}
	vrf, err := r.vrfID(ctx, &network, cfg)
	if err != nil {
		return reconcile.Result{}, err
	}
	attached, route, err := r.existingAttachment(ctx, &network)
	if err != nil {
		return reconcile.Result{}, err
	}
	peers, err := r.peerLinks(ctx, &network)
	if err != nil {
		return reconcile.Result{}, err
	}
	vpcName := VpcName(network.Name)
	if conflict, err := r.conflicts(ctx, newObject(fabric.VpcGVK, vpcName), &network); err != nil || conflict {
		if err != nil {
			return reconcile.Result{}, err
		}
		return r.publish(ctx, &network, notReadyStatus(network, ReasonFabricConflict, fmt.Sprintf("a Fabric Vpc named %s belongs to another owner", vpcName)))
	}
	in := VpcInput{Network: network, Config: cfg, VrfID: vrf, Attached: attached, AttachedRoute: route, Peers: peers}
	spec, external := planExternal(in)
	refused, err := r.attachServices(ctx, &network, cfg, external)
	if err != nil {
		return reconcile.Result{}, err
	}
	if refused != nil {
		return r.publish(ctx, &network, notReadyStatus(network, refused.Reason, refused.Message))
	}
	in.Network = network
	in.Network.Status.Subnets, err = r.acceptedSubnets(ctx, network)
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := r.egressInputs(ctx, &in); err != nil {
		return reconcile.Result{}, err
	}
	spec = withRouting(spec, in)
	vpc := fabric.Vpc(fabric.Meta{Name: vpcName, Labels: ObjectLabels("Network", network.Name, network.Spec.TenantRef, ""), Annotations: OwnerAnnotations(&network)}, spec)
	if err := ssa.Apply(ctx, r.Client, vpc, networkv1.NetworkFieldManager); err != nil {
		return reconcile.Result{}, err
	}
	if conflict, err := r.applyLBPlane(ctx, &network, cfg); err != nil || conflict {
		if err != nil {
			return reconcile.Result{}, err
		}
		return r.publish(ctx, &network, notReadyStatus(network, ReasonFabricConflict, fmt.Sprintf("a Fabric Subnet named %s belongs to another owner", LBSubnetName(VpcName(network.Name)))))
	}
	observed, err := getObject(ctx, r.Client, fabric.VpcGVK, vpc.GetName())
	if err != nil {
		return reconcile.Result{}, err
	}
	status, err := r.observedStatus(ctx, in, observed, spec, external)
	if err != nil {
		return reconcile.Result{}, err
	}
	status.Conditions = withVRFPolicy(withRangePolicy(status.Conditions, network.Generation, breach), network.Generation, vrfBreach)
	return r.publish(ctx, &network, status)
}

func (r *NetworkReconciler) readyGateway(ctx context.Context, network networkv1.Network) (bool, error) {
	var all networkv1.InternetGatewayList
	if err := r.Client.List(ctx, &all); err != nil {
		return false, err
	}
	gateways := InternetGatewayReconciler{Client: r.Client}
	var oldest *networkv1.InternetGateway
	for i := range all.Items {
		gateway := &all.Items[i]
		if gateway.Spec.NetworkRef != network.Name || oldest != nil && !Older(gateway, oldest) {
			continue
		}
		owned, err := gateways.ownedByTenantOf(ctx, gateway.Namespace, network)
		if err != nil {
			return false, err
		}
		if owned {
			oldest = gateway
		}
	}
	return oldest != nil && commonv1.IsConditionTrue(oldest.Status.Conditions, commonv1.ConditionReady), nil
}

func (r *NetworkReconciler) egressInputs(ctx context.Context, in *VpcInput) error {
	in.EgressReady = false
	in.FIPSources = nil
	in.LBSources = nil
	if !in.Network.Spec.EnableExternal {
		return nil
	}
	gateway, err := r.readyGateway(ctx, in.Network)
	if err != nil {
		return err
	}
	in.Gateway = gateway
	if configuredEgressMode(*in) != egressShared || sharedEgressAddress(*in) == "" {
		return nil
	}
	in.EgressReady, _, err = egressRouterReady(ctx, r.live(), in.Config)
	if err != nil || !in.EgressReady {
		return err
	}
	vpc := VpcName(in.Network.Name)
	fips, err := listObjects(ctx, r.Client, fabric.OvnFipGVK)
	if err != nil {
		return err
	}
	for _, fip := range fips {
		owner, address := fabric.FipLogicalAddress(fip)
		if owner == vpc && isIPv4Address(address) {
			in.FIPSources = append(in.FIPSources, address)
		}
	}
	slices.Sort(in.FIPSources)
	in.FIPSources = slices.Compact(in.FIPSources)
	rules, err := listObjects(ctx, r.Client, fabric.RouterLBRuleGVK)
	if err != nil {
		return err
	}
	for _, rule := range rules {
		if specText(rule, "vpc") == vpc {
			in.LBSources = append(in.LBSources, routerLBSources(rule)...)
		}
	}
	return nil
}

func EgressRouterReady(ctx context.Context, reader client.Reader, cfg Config) (bool, string, error) {
	if !cfg.Egress.Enabled() {
		return false, "shared egress is disabled", nil
	}
	return egressRouterReady(ctx, reader, cfg)
}

func egressRouterReady(ctx context.Context, reader client.Reader, cfg Config) (bool, string, error) {
	vpc, err := getObject(ctx, reader, fabric.VpcGVK, EgressVpcName)
	if err != nil {
		return false, fmt.Sprintf("the Vpc %q is missing", EgressVpcName), client.IgnoreNotFound(err)
	}
	if vpc.GetLabels()[LabelComponent] != ComponentUnderlay || !vpc.GetDeletionTimestamp().IsZero() || !fabric.VpcStandby(vpc) {
		return false, fmt.Sprintf("the underlay Vpc %q is not ready", EgressVpcName), nil
	}
	if !slices.Contains(fabric.VpcSubnets(vpc), EgressManagedSubnetName) {
		return false, fmt.Sprintf("the Vpc %q does not list the Subnet %q", EgressVpcName, EgressManagedSubnetName), nil
	}
	transit := ExternalSubnetName(cfg.BGP.Transit)
	transitName := ServicesPortName(EgressVpcName, transit)
	transitPort, err := getObject(ctx, reader, fabric.OvnEipGVK, transitName)
	if err != nil {
		return false, fmt.Sprintf("the transit port OvnEip %q is missing", transitName), client.IgnoreNotFound(err)
	}
	if !transitPort.GetDeletionTimestamp().IsZero() || specText(transitPort, "type") != "lrp" || specText(transitPort, "externalSubnet") != transit ||
		!fabric.EipReady(transitPort) || fabric.EipAddress(transitPort) == "" {
		return false, fmt.Sprintf("the transit port OvnEip %q is not ready", transitName), nil
	}
	portName := ServicesPortName(EgressVpcName, ExternalSubnetName(cfg.Services.ProviderNetwork))
	port, err := getObject(ctx, reader, fabric.OvnEipGVK, portName)
	if err != nil {
		return false, fmt.Sprintf("the services port OvnEip %q is missing", portName), client.IgnoreNotFound(err)
	}
	if port.GetLabels()[LabelComponent] != ComponentUnderlay || !port.GetDeletionTimestamp().IsZero() || specText(port, "type") != "lrp" ||
		port.GetAnnotations()[egressTeardownAnnotation] == "true" || !fabric.EipReady(port) || fabric.EipAddress(port) != cfg.Egress.RouterAddress.String() {
		return false, fmt.Sprintf("the services port OvnEip %q is not ready with address %s", portName, cfg.Egress.RouterAddress), nil
	}
	rules, err := listObjects(ctx, reader, fabric.OvnSnatRuleGVK, client.MatchingLabels{LabelComponent: ComponentUnderlay})
	if err != nil {
		return false, "", err
	}
	ready := make(map[string]bool, len(rules))
	for _, rule := range rules {
		if !strings.HasPrefix(rule.GetName(), EgressVpcName+"-") {
			continue
		}
		if !rule.GetDeletionTimestamp().IsZero() || !fabric.SnatRuleReady(rule) {
			return false, fmt.Sprintf("the OvnSnatRule %q is not ready", rule.GetName()), nil
		}
		ready[rule.GetName()] = true
	}
	e := cfg.Egress
	for _, name := range []string{managedServicesSNAT, managedSNATName(e)} {
		if !ready[name] {
			return false, fmt.Sprintf("the OvnSnatRule %q is missing", name), nil
		}
	}
	identityRange, _ := netip.ParsePrefix(cfg.Services.IdentityRange)
	for _, block := range EgressBlocks(identityRange, e.BlockPrefix, e.Addresses) {
		if name := egressBlockRuleName(block); !ready[name] {
			return false, fmt.Sprintf("the OvnSnatRule %q is missing", name), nil
		}
	}
	return true, "", nil
}

func isIPv4Address(address string) bool {
	addr, err := netip.ParseAddr(address)
	return err == nil && addr.Is4()
}

func routerLBSources(rule *unstructured.Unstructured) []LBSource {
	addresses, _, _ := unstructured.NestedStringSlice(rule.Object, "spec", "endpoints")
	addresses = slices.DeleteFunc(addresses, func(address string) bool { return !isIPv4Address(address) })
	if len(addresses) == 0 {
		return nil
	}
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)
	ports, _, _ := unstructured.NestedSlice(rule.Object, "spec", "ports")
	var sources []LBSource
	for _, entry := range ports {
		port, _ := entry.(map[string]any)
		protocol, _ := port["protocol"].(string)
		protocol = strings.ToUpper(protocol)
		switch protocol {
		case "":
			protocol = "TCP"
		case "TCP", "UDP", "SCTP":
		default:
			continue
		}
		target, _ := port["targetPort"].(int64)
		if target == 0 {
			target, _ = port["port"].(int64)
		}
		if target > 0 && target <= 65535 {
			sources = append(sources, LBSource{Protocol: protocol, Addresses: addresses, Port: int32(target)})
		}
	}
	return sources
}

func (r *NetworkReconciler) peerLinks(ctx context.Context, network *networkv1.Network) ([]PeerLink, error) {
	var peerings networkv1.NetworkPeeringList
	var networks networkv1.NetworkList
	if err := errors.Join(r.Client.List(ctx, &peerings), r.Client.List(ctx, &networks)); err != nil {
		return nil, err
	}
	return PeerLinks(network.Name, peerings.Items, networks.Items), nil
}

func (r *NetworkReconciler) applyLBPlane(ctx context.Context, network *networkv1.Network, cfg Config) (bool, error) {
	meta := fabric.Meta{Name: LBSubnetName(VpcName(network.Name)), Labels: ObjectLabels("Network", network.Name, network.Spec.TenantRef, ""), Annotations: OwnerAnnotations(network)}
	subnet := fabric.PlaneSubnet(meta, VpcName(network.Name), cfg.LoadBalancer.CIDR.String(), cfg.LoadBalancer.Gateway.String())
	if conflict, err := r.conflicts(ctx, subnet, network); err != nil || conflict {
		return conflict, err
	}
	return false, ssa.Apply(ctx, r.Client, subnet, networkv1.NetworkFieldManager)
}

func (r *NetworkReconciler) existingAttachment(ctx context.Context, network *networkv1.Network) ([]string, string, error) {
	existing, err := getObject(ctx, r.Client, fabric.VpcGVK, VpcName(network.Name))
	if apierrors.IsNotFound(err) || (err == nil && !ownedBy(existing, network)) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	return fabric.VpcSpecExternalSubnets(existing), fabric.VpcDefaultNextHop(existing), nil
}

func (r *NetworkReconciler) conflicts(ctx context.Context, object *unstructured.Unstructured, network *networkv1.Network) (bool, error) {
	existing, err := getObject(ctx, r.Client, object.GroupVersionKind(), object.GetName())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !ownedBy(existing, network), nil
}

func (r *NetworkReconciler) vrfID(ctx context.Context, network *networkv1.Network, cfg Config) (uint32, error) {
	if cfg.EIPMode != EIPModeBGP || !network.Spec.EnableExternal {
		return 0, nil
	}
	if network.Spec.VrfID != nil {
		return uint32(*network.Spec.VrfID), nil
	}
	if recorded, err := strconv.ParseUint(network.Annotations[AnnotationVrfID], 10, 32); err == nil {
		return uint32(recorded), nil
	}
	used, err := usedVrfIDs(ctx, r.live(), func(vpc *unstructured.Unstructured) bool {
		return ownedBy(vpc, network)
	})
	if err != nil {
		return 0, err
	}
	if cfg.Egress.Enabled() {
		used = append(used, cfg.Egress.VrfID)
	}
	id, err := NextVrfID(used)
	if err != nil {
		return 0, err
	}
	return r.recordVrfID(ctx, network, id)
}

func (r *NetworkReconciler) vrfBreach(ctx context.Context, network *networkv1.Network, cfg Config) (*Violation, error) {
	if network.Spec.VrfID == nil {
		return nil, nil
	}
	if reserved := VrfReserved(uint32(*network.Spec.VrfID), cfg.BGP.RedistributeTables); reserved != nil {
		return reserved, nil
	}
	var networks networkv1.NetworkList
	if err := r.live().List(ctx, &networks); err != nil {
		return nil, err
	}
	foreign, err := vpcVrfIDs(ctx, r.Client, func(vpc *unstructured.Unstructured) bool {
		return ownedBy(vpc, network)
	})
	if err != nil {
		return nil, err
	}
	return VrfInUse(*network, networks.Items, foreign), nil
}

func vpcVrfID(vpc *unstructured.Unstructured) (uint32, bool) {
	id, found, _ := unstructured.NestedInt64(vpc.Object, "spec", "dynamicRouting", "vrfId")
	return uint32(id), found
}

func vpcVrfIDs(ctx context.Context, reader client.Reader, exclude func(*unstructured.Unstructured) bool) ([]uint32, error) {
	var ids []uint32
	vpcs, err := listObjects(ctx, reader, fabric.VpcGVK)
	if err != nil {
		return nil, err
	}
	for _, vpc := range vpcs {
		if exclude != nil && exclude(vpc) {
			continue
		}
		if id, found := vpcVrfID(vpc); found {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func usedVrfIDs(ctx context.Context, reader client.Reader, exclude func(*unstructured.Unstructured) bool) ([]uint32, error) {
	used, err := vpcVrfIDs(ctx, reader, exclude)
	if err != nil {
		return nil, err
	}
	var networks networkv1.NetworkList
	if err := reader.List(ctx, &networks); err != nil {
		return nil, err
	}
	for _, n := range networks.Items {
		if id, held := HeldVrfID(n); held {
			used = append(used, id)
		}
	}
	return used, nil
}

func (r *NetworkReconciler) recordVrfID(ctx context.Context, network *networkv1.Network, id uint32) (uint32, error) {
	claimed := id
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := r.live().Get(ctx, client.ObjectKeyFromObject(network), network); err != nil {
			return err
		}
		if recorded, err := strconv.ParseUint(network.Annotations[AnnotationVrfID], 10, 32); err == nil {
			claimed = uint32(recorded)
			return nil
		}
		before := network.DeepCopy()
		network.Annotations = withAnnotation(network.Annotations, AnnotationVrfID, strconv.FormatUint(uint64(id), 10))
		return r.Client.Patch(ctx, network, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}), client.FieldOwner(networkv1.NetworkFieldManager))
	})
	return claimed, err
}

func withAnnotation(annotations map[string]string, key, value string) map[string]string {
	out := make(map[string]string, len(annotations)+1)
	for k, v := range annotations {
		out[k] = v
	}
	out[key] = value
	return out
}

func (r *NetworkReconciler) observedStatus(ctx context.Context, in VpcInput, vpc *unstructured.Unstructured, spec fabric.VpcSpec, external External) (networkv1.NetworkStatus, error) {
	network := in.Network
	conditions := network.Status.Conditions
	ready := falseCondition(commonv1.ConditionReady, network.Generation, ReasonVpcPending, "waiting for Fabric to program the Vpc")
	if fabric.VpcStandby(vpc) {
		ready = trueCondition(commonv1.ConditionReady, network.Generation, ReasonVpcReady)
	}
	conditions = withCondition(conditions, ready)
	if !external.Requested {
		meta.RemoveStatusCondition(&conditions, ConditionExternalReady)
	} else {
		condition, err := r.externalCondition(ctx, network, vpc, spec, external, in.Config)
		if err != nil {
			return networkv1.NetworkStatus{}, err
		}
		conditions = withCondition(conditions, condition)
	}
	status := networkv1.NetworkStatus{
		CommonStatus:     commonv1.CommonStatus{ObservedGeneration: network.Generation, Conditions: conditions},
		VPC:              vpc.GetName(),
		Subnets:          network.Status.Subnets,
		ServicesIdentity: network.Status.ServicesIdentity,
		Egress:           EgressMode(in),
	}
	if status.Egress == egressShared {
		status.EgressAddress = sharedEgressAddress(in)
	}
	return status, nil
}

func (r *NetworkReconciler) externalCondition(ctx context.Context, network networkv1.Network, vpc *unstructured.Unstructured, spec fabric.VpcSpec, external External, cfg Config) (metav1.Condition, error) {
	if external.Reason != ReasonConnected {
		return falseCondition(ConditionExternalReady, network.Generation, external.Reason, external.Message), nil
	}
	if message := r.externalGap(ctx, vpc, spec, cfg); message != "" {
		return falseCondition(ConditionExternalReady, network.Generation, ReasonPending, message), nil
	}
	gap, err := frrAgentGap(ctx, r.Client, cfg)
	if err != nil {
		return metav1.Condition{}, err
	}
	if gap != nil {
		return falseCondition(ConditionExternalReady, network.Generation, gap.Reason, gap.Message), nil
	}
	return trueCondition(ConditionExternalReady, network.Generation, ReasonConnected), nil
}

func (r *NetworkReconciler) externalGap(ctx context.Context, vpc *unstructured.Unstructured, spec fabric.VpcSpec, cfg Config) string {
	enabled, _, _ := unstructured.NestedBool(vpc.Object, "status", "enableExternal")
	if !enabled {
		return "Fabric has not enabled the external connection yet"
	}
	attached := fabric.VpcExternalSubnets(vpc)
	for _, subnet := range spec.ExtraExternalSubnets {
		if !containsString(attached, subnet) {
			return fmt.Sprintf("Fabric has not attached the external subnet %s yet", subnet)
		}
		port, err := getObject(ctx, r.Client, fabric.OvnEipGVK, vpc.GetName()+"-"+subnet)
		if err != nil || fabric.EipAddress(port) == "" || !fabric.EipReady(port) {
			return fmt.Sprintf("the router port of %s has no address yet", subnet)
		}
	}
	if services, ok := ServicesSubnet(cfg); ok && containsString(spec.ExtraExternalSubnets, services) {
		identity, err := getObject(ctx, r.Client, fabric.OvnEipGVK, ServicesIdentityName(vpc.GetName()))
		if err != nil || fabric.EipAddress(identity) == "" || !fabric.EipReady(identity) {
			return "the services identity address has no address yet"
		}
	}
	return ""
}

func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func (r *NetworkReconciler) acceptedSubnets(ctx context.Context, network networkv1.Network) ([]networkv1.NetworkSubnetStatus, error) {
	facts, err := ownedSubnetFacts(ctx, r.Client, network)
	if err != nil {
		return nil, err
	}
	accepted := AcceptedSubnets(facts, VerdictsFor(network.Spec.Ranges(), facts))
	out := make([]networkv1.NetworkSubnetStatus, len(accepted))
	for i, s := range accepted {
		out[i] = networkv1.NetworkSubnetStatus{Namespace: s.Namespace, Name: s.Name, CIDR: s.CIDR}
	}
	return out, nil
}

func ownedSubnetFacts(ctx context.Context, c client.Reader, network networkv1.Network) ([]SubnetFacts, error) {
	var subnets networkv1.SubnetList
	if err := c.List(ctx, &subnets); err != nil {
		return nil, err
	}
	tenants := map[string]string{}
	var facts []SubnetFacts
	for _, s := range subnets.Items {
		if s.Spec.NetworkRef != network.Name {
			continue
		}
		tenant, known := tenants[s.Namespace]
		if !known {
			var namespace corev1.Namespace
			if err := c.Get(ctx, client.ObjectKey{Name: s.Namespace}, &namespace); client.IgnoreNotFound(err) != nil {
				return nil, err
			}
			tenant = namespace.Labels[commonv1.LabelTenant]
			tenants[s.Namespace] = tenant
		}
		if NetworkAllowed(tenant, network) == nil {
			facts = append(facts, SubnetFacts{Namespace: s.Namespace, Name: s.Name, CIDR: s.Spec.CIDR, Created: s.CreationTimestamp.Time})
		}
	}
	return facts, nil
}

func notReadyStatus(network networkv1.Network, reason, message string) networkv1.NetworkStatus {
	status := network.Status
	status.ObservedGeneration = network.Generation
	status.Conditions = withCondition(network.Status.Conditions, falseCondition(commonv1.ConditionReady, network.Generation, reason, message))
	return status
}

func (r *NetworkReconciler) publish(ctx context.Context, network *networkv1.Network, status networkv1.NetworkStatus) (reconcile.Result, error) {
	body := &networkv1.Network{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "Network"},
		ObjectMeta: metav1.ObjectMeta{Name: network.Name},
		Status:     status,
	}
	if err := ssa.ApplyStatus(ctx, r.Client, body, networkv1.NetworkFieldManager); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "write the Network status", "network", network.Name)
		return reconcile.Result{RequeueAfter: waitRequeue}, nil
	}
	if meta.IsStatusConditionTrue(status.Conditions, commonv1.ConditionReady) && externalSettled(status.Conditions) {
		return reconcile.Result{}, nil
	}
	return reconcile.Result{RequeueAfter: waitRequeue}, nil
}

func externalSettled(conditions []metav1.Condition) bool {
	external := meta.FindStatusCondition(conditions, ConditionExternalReady)
	return external == nil || external.Status == metav1.ConditionTrue
}

func (r *NetworkReconciler) finalize(ctx context.Context, network *networkv1.Network) (reconcile.Result, error) {
	facts, err := ownedSubnetFacts(ctx, r.Client, *network)
	if err != nil {
		return reconcile.Result{}, err
	}
	if len(facts) > 0 {
		status := notReadyStatus(*network, ReasonTerminating, remainingSubnets(facts))
		r.writeTerminatingStatus(ctx, network, status)
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	holders, err := r.planeHolders(ctx, network)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "list the load balancers of the plane", "network", network.Name)
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	if len(holders) > 0 {
		r.writeTerminatingStatus(ctx, network, notReadyStatus(*network, ReasonTerminating, remainingBalancers(holders)))
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	planeGone, err := r.deleteServicesPlane(ctx, network)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "delete the services plane of the Network", "network", network.Name)
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	if !planeGone {
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	gone, err := r.deleteOwnedFabric(ctx, network)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "delete the Fabric objects of the Network", "network", network.Name)
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	if !gone {
		r.writeTerminatingStatus(ctx, network, notReadyStatus(*network, ReasonTerminating, fmt.Sprintf("waiting for Fabric to delete the load balancer plane Subnet %s and the Vpc", LBSubnetName(VpcName(network.Name)))))
		return reconcile.Result{RequeueAfter: terminatingRequeue}, nil
	}
	return reconcile.Result{}, releaseFinalizer(ctx, r.Client, network)
}

func (r *NetworkReconciler) writeTerminatingStatus(ctx context.Context, network *networkv1.Network, status networkv1.NetworkStatus) {
	body := &networkv1.Network{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "Network"},
		ObjectMeta: metav1.ObjectMeta{Name: network.Name},
		Status:     status,
	}
	if err := ssa.ApplyStatus(ctx, r.Client, body, networkv1.NetworkFieldManager); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "write the Network status", "network", network.Name)
	}
}

func (r *NetworkReconciler) planeHolders(ctx context.Context, network *networkv1.Network) ([]string, error) {
	vips, err := listObjects(ctx, r.Client, fabric.VipGVK)
	if err != nil {
		return nil, err
	}
	plane := LBSubnetName(VpcName(network.Name))
	var holders []string
	for _, vip := range vips {
		if subnet, _, _ := unstructured.NestedString(vip.Object, "spec", "subnet"); subnet != plane {
			continue
		}
		if owner, _, ok := OwnerOf(vip); ok {
			holders = append(holders, owner.String())
			continue
		}
		holders = append(holders, "Vip "+vip.GetName())
	}
	slices.Sort(holders)
	return holders, nil
}

func remainingBalancers(holders []string) string {
	shown := holders[:min(len(holders), remainingSubnetsShown)]
	return fmt.Sprintf("%d internal load balancers hold the load balancer plane: %s; delete them", len(holders), strings.Join(shown, ", "))
}

func remainingSubnets(facts []SubnetFacts) string {
	names := make([]string, 0, remainingSubnetsShown)
	for i, f := range facts {
		if i == remainingSubnetsShown {
			break
		}
		names = append(names, f.Namespace+"/"+f.Name)
	}
	return fmt.Sprintf("%d subnets remain: %s", len(facts), strings.Join(names, ", "))
}

func (r *NetworkReconciler) deleteOwnedFabric(ctx context.Context, network *networkv1.Network) (bool, error) {
	if gone, err := r.deleteOwned(ctx, network, fabric.SubnetGVK, LBSubnetName(VpcName(network.Name))); err != nil || !gone {
		return false, err
	}
	return r.deleteOwned(ctx, network, fabric.VpcGVK, VpcName(network.Name))
}

func (r *NetworkReconciler) deleteOwned(ctx context.Context, network *networkv1.Network, gvk schema.GroupVersionKind, name string) (bool, error) {
	object, err := getObject(ctx, r.Client, gvk, name)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !ownedBy(object, network) {
		return true, nil
	}
	if err := client.IgnoreNotFound(r.Client.Delete(ctx, object)); err != nil {
		return false, err
	}
	present, err := exists(ctx, r.Client, gvk, name)
	return !present, err
}
