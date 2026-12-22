package network

import (
	"context"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	iamv1 "github.com/cloudyfolks-io/bedrock/api/iam/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

func fabricObject(kind string) client.Object {
	return newObject(fabric.VpcGVK.GroupVersion().WithKind(kind), "")
}

func settingsOfNetworkArea() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool { return strings.HasPrefix(obj.GetName(), settingPrefix) })
}

func EgressVpcChanged() predicate.Predicate {
	named := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == EgressVpcName })
	return predicate.And(named, predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		old := e.ObjectOld.(*unstructured.Unstructured)
		current := e.ObjectNew.(*unstructured.Unstructured)
		return fabric.VpcStandby(old) != fabric.VpcStandby(current) || !slices.Equal(fabric.VpcSubnets(old), fabric.VpcSubnets(current)) ||
			old.GetLabels()[LabelComponent] != current.GetLabels()[LabelComponent] ||
			old.GetDeletionTimestamp().IsZero() != current.GetDeletionTimestamp().IsZero()
	}})
}

func EgressNATChanged(c client.Reader) predicate.Predicate {
	owned := func(obj client.Object) bool {
		return strings.HasPrefix(obj.GetName(), EgressVpcName+"-") && obj.GetLabels()[LabelComponent] == ComponentUnderlay
	}
	watched := func(obj client.Object) bool {
		if owned(obj) {
			return true
		}
		if obj.GetObjectKind().GroupVersionKind() != fabric.OvnEipGVK || !strings.HasPrefix(obj.GetName(), ServicesPortName(EgressVpcName, ExternalSubnetName(""))) {
			return false
		}
		var transit platformv1.Setting
		return c.Get(context.Background(), client.ObjectKey{Name: keyBGPTransit}, &transit) == nil &&
			obj.GetName() == ServicesPortName(EgressVpcName, ExternalSubnetName(transit.Spec.Value))
	}
	watch := predicate.NewPredicateFuncs(watched)
	watch.UpdateFunc = func(e event.UpdateEvent) bool {
		old := e.ObjectOld.(*unstructured.Unstructured)
		current := e.ObjectNew.(*unstructured.Unstructured)
		if owned(old) != owned(current) {
			return true
		}
		if !watched(current) {
			return false
		}
		if old.GetDeletionTimestamp().IsZero() != current.GetDeletionTimestamp().IsZero() {
			return true
		}
		if current.GroupVersionKind() == fabric.OvnEipGVK {
			return fabric.EipReady(old) != fabric.EipReady(current) || fabric.EipAddress(old) != fabric.EipAddress(current) ||
				specText(old, "type") != specText(current, "type") || specText(old, "externalSubnet") != specText(current, "externalSubnet") ||
				old.GetAnnotations()[egressTeardownAnnotation] != current.GetAnnotations()[egressTeardownAnnotation]
		}
		return fabric.SnatRuleReady(old) != fabric.SnatRuleReady(current)
	}
	return watch
}

func externalNetworks(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, _ client.Object) []reconcile.Request {
		var networks networkv1.NetworkList
		if err := c.List(ctx, &networks); err != nil {
			return nil
		}
		var requests []reconcile.Request
		for _, network := range networks.Items {
			if network.Spec.EnableExternal {
				requests = append(requests, requestOf("", network.Name))
			}
		}
		return requests
	}
}

func egressNetworks(c client.Reader) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		if gateway, ok := obj.(*networkv1.InternetGateway); ok {
			return []reconcile.Request{requestOf("", gateway.Spec.NetworkRef)}
		}
		rule := obj.(*unstructured.Unstructured)
		name := specText(rule, "vpc")
		if rule.GroupVersionKind() == fabric.OvnFipGVK {
			name, _ = fabric.FipLogicalAddress(rule)
		}
		if name == "" {
			return nil
		}
		vpc, err := getObject(ctx, c, fabric.VpcGVK, name)
		if err != nil || vpc.GetLabels()[commonv1.LabelKind] != "Network" {
			return nil
		}
		network := vpc.GetLabels()[commonv1.LabelName]
		if VpcName(network) != name {
			return nil
		}
		return []reconcile.Request{requestOf("", network)}
	}
}

func (r *NetworkReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	egress := handler.EnqueueRequestsFromMapFunc(egressNetworks(c))
	return ctrl.NewControllerManagedBy(mgr).Named("network-network").
		For(&networkv1.Network{}).
		Watches(fabricObject("Vpc"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(fabricObject("Vpc"), handler.EnqueueRequestsFromMapFunc(externalNetworks(c)), builder.WithPredicates(EgressVpcChanged())).
		Watches(fabricObject("OvnEip"), handler.EnqueueRequestsFromMapFunc(externalNetworks(c)), builder.WithPredicates(EgressNATChanged(c))).
		Watches(fabricObject("OvnSnatRule"), handler.EnqueueRequestsFromMapFunc(externalNetworks(c)), builder.WithPredicates(EgressNATChanged(c))).
		Watches(&networkv1.InternetGateway{}, egress).
		Watches(fabricObject("OvnFip"), egress).
		Watches(fabricObject("RouterLBRule"), egress).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return NetworkOfSubnet(*obj.(*networkv1.Subnet))
		}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&networkv1.NetworkPeering{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return NetworksOfPeering(*obj.(*networkv1.NetworkPeering))
		})).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var peerings networkv1.NetworkPeeringList
			if err := c.List(ctx, &peerings); err != nil {
				return nil
			}
			return PeersOfNetwork(peerings.Items, obj.GetName())
		})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(everything(networkLister(c))), builder.WithPredicates(settingsOfNetworkArea())).
		Watches(&appsv1.DaemonSet{}, handler.EnqueueRequestsFromMapFunc(everything(networkLister(c))), builder.WithPredicates(frrAgentOnly())).
		Complete(r)
}

func (r *SubnetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).Named("network-subnet").
		For(&networkv1.Subnet{}, builder.WithPredicates(generationOrDeletion())).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var subnets networkv1.SubnetList
			if err := c.List(ctx, &subnets); err != nil {
				return nil
			}
			return SubnetsOfNetwork(subnets.Items, obj.GetName())
		})).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(everything(subnetLister(c))), builder.WithPredicates(settingsOfNetworkArea())).
		Watches(fabricObject("Subnet"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(newObject(attachmentGVK, ""), handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &networkv1.Subnet{}, handler.OnlyControllerOwner())).
		Watches(fabricObject("SecurityGroup"), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			if obj.GetLabels()[commonv1.LabelKind] != "Namespace" {
				return nil
			}
			var subnets networkv1.SubnetList
			if err := c.List(ctx, &subnets, client.InNamespace(obj.GetLabels()[commonv1.LabelName])); err != nil {
				return nil
			}
			return requestsFrom(subnets.Items)
		}), builder.WithPredicates(managedOnly())).
		Complete(r)
}

func (r *SecurityGroupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	groups := securityGroupLister(c)
	return ctrl.NewControllerManagedBy(mgr).Named("network-securitygroup").
		For(&networkv1.SecurityGroup{}).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(groups))).
		Watches(&networkv1.SecurityGroup{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var list networkv1.SecurityGroupList
			if err := c.List(ctx, &list, client.InNamespace(obj.GetNamespace())); err != nil {
				return nil
			}
			return ReferrersOfGroup(list.Items, obj.GetName())
		})).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return GroupsOfVirtualMachine(*obj.(*computev1.VirtualMachine))
		})).
		Watches(&computev1.Container{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return GroupsOfContainer(*obj.(*computev1.Container))
		})).
		Watches(fabricObject("SecurityGroup"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(&networkingv1.NetworkPolicy{}, handler.EnqueueRequestForOwner(mgr.GetScheme(), mgr.GetRESTMapper(), &networkv1.SecurityGroup{}, handler.OnlyControllerOwner())).
		Complete(r)
}

func deletionsOnly() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func hasTenantLabel() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetLabels()[commonv1.LabelTenant] != "" })
}

func (r *DefaultGroupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("network-defaultgroup").
		For(&corev1.Namespace{}, builder.WithPredicates(hasTenantLabel())).
		Watches(fabricObject("SecurityGroup"), handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			if obj.GetLabels()[commonv1.LabelKind] != "Namespace" {
				return nil
			}
			return []reconcile.Request{requestOf("", obj.GetLabels()[commonv1.LabelName])}
		}), builder.WithPredicates(managedOnly())).
		Complete(r)
}

func (r *ElasticIPReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	eips := elasticIPLister(c)
	ofIP := func(ctx context.Context, obj client.Object) []reconcile.Request {
		namespace, _, _ := fabric.IPOwner(obj.(*unstructured.Unstructured))
		return eips(ctx, client.InNamespace(namespace))
	}
	return ctrl.NewControllerManagedBy(mgr).Named("network-elasticip").
		For(&networkv1.ElasticIP{}).
		Watches(fabricObject("OvnEip"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(fabricObject("OvnFip"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(fabricObject("IP"), handler.EnqueueRequestsFromMapFunc(ofIP)).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(eips))).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(eips))).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(everything(eips))).
		Watches(&networkv1.ElasticIP{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var list networkv1.ElasticIPList
			if err := c.List(ctx, &list); err != nil {
				return nil
			}
			return HolderWaiters(list.Items, *obj.(*networkv1.ElasticIP))
		})).
		Watches(&networkv1.ElasticIP{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var namespace corev1.Namespace
			if err := c.Get(ctx, client.ObjectKey{Name: obj.GetNamespace()}, &namespace); err != nil {
				return nil
			}
			return QuotaWaiters(ctx, c, namespace.Labels[commonv1.LabelTenant])
		}), builder.WithPredicates(deletionsOnly())).
		Watches(&iamv1.Tenant{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			return QuotaWaiters(ctx, c, obj.GetName())
		}), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&networkv1.LoadBalancer{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(eips))).
		Watches(&networkv1.InternetGateway{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(eips))).
		Watches(&appsv1.DaemonSet{}, handler.EnqueueRequestsFromMapFunc(everything(eips)), builder.WithPredicates(frrAgentOnly())).
		Complete(r)
}

func (r *LoadBalancerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	balancers := loadBalancerLister(c)
	ofIP := func(ctx context.Context, obj client.Object) []reconcile.Request {
		namespace, _, _ := fabric.IPOwner(obj.(*unstructured.Unstructured))
		return balancers(ctx, client.InNamespace(namespace))
	}
	return ctrl.NewControllerManagedBy(mgr).Named("network-loadbalancer").
		For(&networkv1.LoadBalancer{}).
		Watches(fabricObject("RouterLBRule"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(fabricObject("SwitchLBRule"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(fabricObject("Vip"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(&networkv1.ElasticIP{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(balancers))).
		Watches(fabricObject("IP"), handler.EnqueueRequestsFromMapFunc(ofIP)).
		Watches(&computev1.VirtualMachine{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(balancers))).
		Watches(&computev1.Container{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(balancers))).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(balancers)), builder.WithPredicates(containerPodsOnly())).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(everything(balancers)), builder.WithPredicates(settingNamed(SettingDefaultHealthCheck))).
		Complete(r)
}

func settingNamed(name string) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == name })
}

func (r *InternetGatewayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	gateways := internetGatewayLister(c)
	return ctrl.NewControllerManagedBy(mgr).Named("network-internetgateway").
		For(&networkv1.InternetGateway{}).
		Watches(fabricObject("OvnSnatRule"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Watches(&networkv1.ElasticIP{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(gateways))).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(inNamespaceOf(gateways))).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(everything(gateways))).
		Watches(&networkv1.InternetGateway{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			var list networkv1.InternetGatewayList
			if err := c.List(ctx, &list); err != nil {
				return nil
			}
			return GatewaysOfNetwork(list.Items, *obj.(*networkv1.InternetGateway))
		})).
		Complete(r)
}

func (r *DNSZoneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := mgr.GetClient()
	return ctrl.NewControllerManagedBy(mgr).Named("network-dnszone").
		For(&networkv1.DNSZone{}).
		Watches(&networkv1.Subnet{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return ZonesOfSubnet(*obj.(*networkv1.Subnet))
		})).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(everything(dnsZoneLister(c)))).
		Watches(fabricObject("DNSZone"), ownerAnnotationHandler(), builder.WithPredicates(managedOnly())).
		Complete(r)
}
