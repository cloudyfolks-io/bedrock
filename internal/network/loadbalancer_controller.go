package network

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	defaultSubnetName = "default"
	ConditionIdle     = "Idle"
)

type LoadBalancerReconciler struct {
	Client client.Client
	Kinds  KindProbe
}

type resolvedTargets struct {
	addresses map[string][]string
	idle      []string
	vpc       string
	subnets   []string
}

type targetInfo struct {
	vpc       string
	subnet    string
	addresses []string
	container bool
}

func (r *LoadBalancerReconciler) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	var lb networkv1.LoadBalancer
	if err := r.Client.Get(ctx, req.NamespacedName, &lb); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	if !lb.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &lb)
	}
	if err := ensureFinalizer(ctx, r.Client, &lb); err != nil {
		return reconcile.Result{}, err
	}
	var idle []string
	cond, requeue, err := r.program(ctx, lb, &idle)
	if err != nil {
		return reconcile.Result{}, err
	}
	address, internal, err := r.addresses(ctx, lb)
	if err != nil {
		return reconcile.Result{}, err
	}
	return r.publish(ctx, lb, cond, idle, requeue, address, internal), nil
}

func (r *LoadBalancerReconciler) addresses(ctx context.Context, lb networkv1.LoadBalancer) (string, string, error) {
	vip, err := r.vipAddress(ctx, lb)
	if err != nil || lb.Spec.ElasticIPRef == "" {
		return vip, "", err
	}
	eip, v, err := r.elasticIP(ctx, lb)
	if err != nil || v != nil {
		return "", vip, err
	}
	return eip.Status.Address, vip, nil
}

func (r *LoadBalancerReconciler) vipAddress(ctx context.Context, lb networkv1.LoadBalancer) (string, error) {
	vip, err := getObject(ctx, r.Client, fabric.VipGVK, InternalVipName(lb.Namespace, lb.Name))
	if apierrors.IsNotFound(err) || (err == nil && !ownedBy(vip, &lb)) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fabric.VipAddress(vip), nil
}

func (r *LoadBalancerReconciler) publish(ctx context.Context, lb networkv1.LoadBalancer, cond metav1.Condition, idle []string, requeue time.Duration, address, internal string) reconcile.Result {
	body := &networkv1.LoadBalancer{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "LoadBalancer"},
		ObjectMeta: metav1.ObjectMeta{Namespace: lb.Namespace, Name: lb.Name},
		Status:     networkv1.LoadBalancerStatus{CommonStatus: commonv1.CommonStatus{ObservedGeneration: lb.Generation, Conditions: withIdle(withCondition(lb.Status.Conditions, cond), lb.Generation, idle)}, Address: address, InternalAddress: internal},
	}
	if err := applyStatus(ctx, r.Client, body); err != nil && requeue == 0 {
		return reconcile.Result{RequeueAfter: waitRequeue}
	}
	return reconcile.Result{RequeueAfter: requeue}
}

func refused(lb networkv1.LoadBalancer, v *Violation) (metav1.Condition, time.Duration, error) {
	requeue := time.Duration(0)
	switch v.Reason {
	case ReasonElasticIPNotReady, ReasonFabricNotReady, ReasonWaitingForAddress:
		requeue = waitRequeue
	}
	return violationCondition(commonv1.ConditionReady, lb.Generation, v), requeue, nil
}

func (r *LoadBalancerReconciler) program(ctx context.Context, lb networkv1.LoadBalancer, idle *[]string) (metav1.Condition, time.Duration, error) {
	var namespace corev1.Namespace
	if err := r.Client.Get(ctx, client.ObjectKey{Name: lb.Namespace}, &namespace); err != nil {
		return metav1.Condition{}, 0, err
	}
	tenant, project := namespace.Labels[commonv1.LabelTenant], namespace.Labels[commonv1.LabelProject]
	if tenant == "" || project == "" {
		return refused(lb, &Violation{Reason: ReasonNamespaceNotLabeled, Message: "the namespace has no tenant and project labels; only project namespaces hold load balancers"})
	}
	if lb.Spec.ElasticIPRef == "" {
		return r.programInternal(ctx, lb, tenant, project, idle)
	}
	for _, kind := range []string{"RouterLBRule", "SwitchLBRule", "Vip"} {
		if v := missingKind(r.Kinds, kind); v != nil {
			return refused(lb, v)
		}
	}
	eip, v, err := r.elasticIP(ctx, lb)
	if err != nil || v != nil {
		if err != nil {
			return metav1.Condition{}, 0, err
		}
		if v.Reason == ReasonElasticIPNotFound {
			if err := r.deleteOwned(ctx, &lb); err != nil {
				return metav1.Condition{}, 0, err
			}
		}
		return refused(lb, v)
	}
	targets, v, err := r.resolve(ctx, lb)
	if err != nil || v != nil {
		if err != nil {
			return metav1.Condition{}, 0, err
		}
		return refused(lb, v)
	}
	tcpHealthCheck, err := DefaultHealthCheck(ctx, r.Client)
	if err != nil {
		return metav1.Condition{}, 0, err
	}
	listeners, missing, v := BuildListeners(lb.Spec.Listeners, targets.addresses, tcpHealthCheck)
	if v != nil {
		return refused(lb, v)
	}
	*idle = targets.idle
	withEndpoints := programmable(listeners)
	if len(withEndpoints) == 0 && len(targets.idle) == 0 {
		return refused(lb, &Violation{Reason: ReasonNoTargets, Message: "no target has an address yet"})
	}
	rules := ListenerRules(ListenerInput{
		Namespace: lb.Namespace, Name: lb.Name, EIP: FabricName(eip.Namespace, eip.Name), Vpc: targets.vpc,
		Labels: ObjectLabels("LoadBalancer", lb.Name, tenant, project), Annotations: OwnerAnnotations(&lb), Listeners: withEndpoints,
	})
	if len(targets.subnets) > 1 {
		return r.apply(ctx, lb, rules, missing)
	}
	internal, v, err := r.internalObjects(ctx, lb, tenant, project, withEndpoints, targets.vpc)
	if err != nil {
		return metav1.Condition{}, 0, err
	}
	if v != nil {
		cond, requeue, err := r.apply(ctx, lb, append(rules, internal...), missing)
		return cond, max(requeue, waitRequeue), err
	}
	return r.apply(ctx, lb, append(rules, internal...), missing)
}

func programmable(listeners []Listener) []Listener {
	return slices.DeleteFunc(slices.Clone(listeners), func(l Listener) bool { return len(l.Endpoints) == 0 })
}

func withIdle(conditions []metav1.Condition, generation int64, idle []string) []metav1.Condition {
	if len(idle) == 0 {
		return slices.DeleteFunc(slices.Clone(conditions), func(c metav1.Condition) bool { return c.Type == ConditionIdle })
	}
	warning := trueCondition(ConditionIdle, generation, ReasonNoReadyPods)
	warning.Message = fmt.Sprintf("no ready pod stands behind the Containers %s, so the rules of their listeners are removed", strings.Join(idle, ", "))
	return withCondition(conditions, warning)
}

func (r *LoadBalancerReconciler) elasticIP(ctx context.Context, lb networkv1.LoadBalancer) (networkv1.ElasticIP, *Violation, error) {
	var eip networkv1.ElasticIP
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: lb.Namespace, Name: lb.Spec.ElasticIPRef}, &eip)
	if apierrors.IsNotFound(err) {
		return eip, &Violation{Reason: ReasonElasticIPNotFound, Message: fmt.Sprintf("the ElasticIP %q does not exist", lb.Spec.ElasticIPRef)}, nil
	}
	if err != nil {
		return eip, nil, err
	}
	if !eip.DeletionTimestamp.IsZero() {
		return eip, &Violation{Reason: ReasonElasticIPNotFound, Message: fmt.Sprintf("the ElasticIP %q is being deleted", lb.Spec.ElasticIPRef)}, nil
	}
	target := eip.Spec.Target
	if target == nil || target.Kind != networkv1.ElasticIPTargetLoadBalancer || target.Name != lb.Name {
		return eip, &Violation{Reason: ReasonTargetMismatch, Message: fmt.Sprintf("the ElasticIP %q must name this LoadBalancer as its target", eip.Name)}, nil
	}
	if !commonv1.IsConditionTrue(eip.Status.Conditions, commonv1.ConditionReady) || eip.Status.Address == "" {
		return eip, &Violation{Reason: ReasonElasticIPNotReady, Message: fmt.Sprintf("the ElasticIP %q is not ready yet", eip.Name)}, nil
	}
	return eip, nil, nil
}

func (r *LoadBalancerReconciler) resolve(ctx context.Context, lb networkv1.LoadBalancer) (resolvedTargets, *Violation, error) {
	ips, err := listObjects(ctx, r.Client, fabric.IPGVK)
	if err != nil {
		return resolvedTargets{}, nil, err
	}
	resolved := resolvedTargets{addresses: map[string][]string{}}
	for _, key := range targetKeys(lb) {
		info, v, err := r.resolveTarget(ctx, lb, key, ips)
		if err != nil || v != nil {
			return resolvedTargets{}, v, err
		}
		if resolved.vpc != "" && resolved.vpc != info.vpc {
			return resolvedTargets{}, &Violation{Reason: ReasonTargetNetworkMismatch, Message: "all targets of a LoadBalancer must be on one Network"}, nil
		}
		resolved.vpc = info.vpc
		if !slices.Contains(resolved.subnets, info.subnet) {
			resolved.subnets = append(resolved.subnets, info.subnet)
		}
		if info.container && len(info.addresses) == 0 {
			resolved.idle = append(resolved.idle, strings.TrimPrefix(key, containerTargetPrefix))
		}
		if info.container || len(info.addresses) > 0 {
			resolved.addresses[key] = info.addresses
		}
	}
	return resolved, nil, nil
}

func targetKeys(lb networkv1.LoadBalancer) []string {
	var keys []string
	for _, l := range lb.Spec.Listeners {
		for _, t := range l.Targets {
			if key := TargetKey(t); !slices.Contains(keys, key) {
				keys = append(keys, key)
			}
		}
	}
	slices.Sort(keys)
	return keys
}

func (r *LoadBalancerReconciler) resolveTarget(ctx context.Context, lb networkv1.LoadBalancer, key string, ips []*unstructured.Unstructured) (targetInfo, *Violation, error) {
	if name, isContainer := strings.CutPrefix(key, containerTargetPrefix); isContainer {
		return r.resolveContainerTarget(ctx, lb, name, ips)
	}
	return r.resolveVMTarget(ctx, lb, key, ips)
}

func (r *LoadBalancerReconciler) resolveVMTarget(ctx context.Context, lb networkv1.LoadBalancer, name string, ips []*unstructured.Unstructured) (targetInfo, *Violation, error) {
	var vm computev1.VirtualMachine
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: lb.Namespace, Name: name}, &vm); err != nil || len(vm.Spec.Networks) == 0 {
		if err == nil || apierrors.IsNotFound(err) {
			return targetInfo{}, &Violation{Reason: ReasonTargetNotFound, Message: fmt.Sprintf("the VirtualMachine %q does not exist or has no interface", name)}, nil
		}
		return targetInfo{}, nil, err
	}
	info, v, err := r.networkOf(ctx, lb.Namespace, vm.Spec.Networks[0].SubnetRef, "VirtualMachine", name)
	if err != nil || v != nil {
		return targetInfo{}, v, err
	}
	if ipName, found := FindIP(ips, lb.Namespace, name, FabricName(lb.Namespace, info.subnet)); found {
		if address := ipAddress(ips, ipName); address != "" {
			info.addresses = []string{address}
		}
	}
	return info, nil, nil
}

func (r *LoadBalancerReconciler) resolveContainerTarget(ctx context.Context, lb networkv1.LoadBalancer, name string, ips []*unstructured.Unstructured) (targetInfo, *Violation, error) {
	var container computev1.Container
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: lb.Namespace, Name: name}, &container)
	if apierrors.IsNotFound(err) {
		return targetInfo{}, &Violation{Reason: ReasonTargetNotFound, Message: fmt.Sprintf("the Container %q does not exist", name)}, nil
	}
	if err != nil {
		return targetInfo{}, nil, err
	}
	subnet := container.Spec.Network.SubnetRef
	if subnet == "" {
		subnet = defaultSubnetName
	}
	info, v, err := r.networkOf(ctx, lb.Namespace, subnet, "Container", name)
	if err != nil || v != nil {
		return targetInfo{}, v, err
	}
	info.container = true
	pods, err := PodsOfContainer(ctx, r.Client, container)
	if err != nil {
		return targetInfo{}, nil, err
	}
	for _, pod := range pods {
		if !PodReady(pod) {
			continue
		}
		if ipName, found := FindIP(ips, lb.Namespace, pod.Name, FabricName(lb.Namespace, subnet)); found {
			if address := ipAddress(ips, ipName); address != "" {
				info.addresses = append(info.addresses, address)
			}
		}
	}
	slices.Sort(info.addresses)
	return info, nil, nil
}

func PodReady(pod corev1.Pod) bool {
	if !pod.DeletionTimestamp.IsZero() {
		return false
	}
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

func (r *LoadBalancerReconciler) networkOf(ctx context.Context, namespace, subnetName, kind, owner string) (targetInfo, *Violation, error) {
	var subnet networkv1.Subnet
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: subnetName}, &subnet); err != nil {
		if apierrors.IsNotFound(err) {
			return targetInfo{}, &Violation{Reason: ReasonTargetNotFound, Message: fmt.Sprintf("the Subnet %q of the %s %q does not exist", subnetName, kind, owner)}, nil
		}
		return targetInfo{}, nil, err
	}
	var parent networkv1.Network
	err := r.Client.Get(ctx, client.ObjectKey{Name: subnet.Spec.NetworkRef}, &parent)
	if err != nil && !apierrors.IsNotFound(err) {
		return targetInfo{}, nil, err
	}
	if err != nil || parent.Status.VPC == "" {
		return targetInfo{}, &Violation{Reason: ReasonFabricNotReady, Message: fmt.Sprintf("the Network %q has no Vpc yet", subnet.Spec.NetworkRef)}, nil
	}
	return targetInfo{vpc: parent.Status.VPC, subnet: subnetName}, nil, nil
}

func ipAddress(ips []*unstructured.Unstructured, name string) string {
	for _, ip := range ips {
		if ip.GetName() == name {
			return fabric.IPAddress(ip)
		}
	}
	return ""
}

func objectKey(u *unstructured.Unstructured) string {
	return u.GetKind() + "/" + u.GetName()
}

func isRule(u *unstructured.Unstructured) bool {
	return u.GetKind() == fabric.RouterLBRuleGVK.Kind || u.GetKind() == fabric.SwitchLBRuleGVK.Kind
}

func (r *LoadBalancerReconciler) apply(ctx context.Context, lb networkv1.LoadBalancer, objects []*unstructured.Unstructured, missing []string) (metav1.Condition, time.Duration, error) {
	wanted := map[string]bool{}
	for _, object := range objects {
		if existing, err := getObject(ctx, r.Client, object.GroupVersionKind(), object.GetName()); err == nil && !ownedBy(existing, &lb) {
			return refused(lb, &Violation{Reason: ReasonFabricConflict, Message: fmt.Sprintf("a Fabric %s named %s belongs to another owner", object.GetKind(), object.GetName())})
		}
		if err := ssa.Apply(ctx, r.Client, object, networkv1.NetworkFieldManager); err != nil {
			return metav1.Condition{}, 0, err
		}
		wanted[objectKey(object)] = true
	}
	owned, err := r.ownedObjects(ctx, &lb)
	if err != nil {
		return metav1.Condition{}, 0, err
	}
	for _, object := range owned {
		if !wanted[objectKey(object)] {
			if err := client.IgnoreNotFound(r.Client.Delete(ctx, object)); err != nil {
				return metav1.Condition{}, 0, err
			}
		}
	}
	if len(missing) > 0 {
		return refused(lb, &Violation{Reason: ReasonWaitingForAddress, Message: fmt.Sprintf("the VirtualMachines %s have no address yet", strings.Join(missing, ", "))})
	}
	for _, object := range objects {
		if !isRule(object) {
			continue
		}
		observed, err := getObject(ctx, r.Client, object.GroupVersionKind(), object.GetName())
		if err != nil {
			return metav1.Condition{}, 0, err
		}
		if fabric.RouterLBRuleService(observed) == "" {
			return refused(lb, &Violation{Reason: ReasonFabricNotReady, Message: "waiting for Fabric to program the rules"})
		}
	}
	return trueCondition(commonv1.ConditionReady, lb.Generation, ReasonProgrammed), 0, nil
}

var balancerKinds = []schema.GroupVersionKind{fabric.RouterLBRuleGVK, fabric.SwitchLBRuleGVK, fabric.VipGVK}

func (r *LoadBalancerReconciler) ownedObjects(ctx context.Context, lb *networkv1.LoadBalancer) ([]*unstructured.Unstructured, error) {
	var owned []*unstructured.Unstructured
	for _, gvk := range balancerKinds {
		objects, err := listObjects(ctx, r.Client, gvk)
		if meta.IsNoMatchError(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		owned = append(owned, slices.DeleteFunc(objects, func(o *unstructured.Unstructured) bool { return !ownedBy(o, lb) })...)
	}
	return owned, nil
}

func (r *LoadBalancerReconciler) programInternal(ctx context.Context, lb networkv1.LoadBalancer, tenant, project string, idle *[]string) (metav1.Condition, time.Duration, error) {
	for _, kind := range []string{"SwitchLBRule", "Vip"} {
		if v := missingKind(r.Kinds, kind); v != nil {
			return refused(lb, v)
		}
	}
	targets, v, err := r.resolve(ctx, lb)
	if err != nil || v != nil {
		if err != nil {
			return metav1.Condition{}, 0, err
		}
		return refused(lb, v)
	}
	if len(targets.subnets) > 1 {
		return refused(lb, &Violation{Reason: ReasonTargetNetworkMismatch, Message: "all targets of an internal LoadBalancer must use one Subnet"})
	}
	tcpHealthCheck, err := DefaultHealthCheck(ctx, r.Client)
	if err != nil {
		return metav1.Condition{}, 0, err
	}
	listeners, missing, v := BuildListeners(lb.Spec.Listeners, targets.addresses, tcpHealthCheck)
	if v != nil {
		return refused(lb, v)
	}
	*idle = targets.idle
	withEndpoints := programmable(listeners)
	if len(withEndpoints) == 0 && len(targets.idle) == 0 {
		return refused(lb, &Violation{Reason: ReasonNoTargets, Message: "no target has an address yet"})
	}
	objects, v, err := r.internalObjects(ctx, lb, tenant, project, withEndpoints, targets.vpc)
	if err != nil || v != nil {
		if err != nil {
			return metav1.Condition{}, 0, err
		}
		return refused(lb, v)
	}
	return r.apply(ctx, lb, objects, missing)
}

func (r *LoadBalancerReconciler) internalObjects(ctx context.Context, lb networkv1.LoadBalancer, tenant, project string, listeners []Listener, vpc string) ([]*unstructured.Unstructured, *Violation, error) {
	in := InternalInput{Namespace: lb.Namespace, Name: lb.Name, Labels: ObjectLabels("LoadBalancer", lb.Name, tenant, project), Annotations: OwnerAnnotations(&lb), Listeners: listeners}
	plane := LBSubnetName(vpc)
	if present, err := exists(ctx, r.Client, fabric.SubnetGVK, plane); err != nil || !present {
		return nil, &Violation{Reason: ReasonFabricNotReady, Message: fmt.Sprintf("waiting for the load balancer Subnet %s of the Network", plane)}, err
	}
	vip := InternalVip(in, plane)
	address, v, err := r.allocateVip(ctx, lb, vip)
	if err != nil || v != nil {
		return []*unstructured.Unstructured{vip}, v, err
	}
	in.Vip = address
	return append([]*unstructured.Unstructured{vip}, InternalRules(in)...), nil, nil
}

func (r *LoadBalancerReconciler) allocateVip(ctx context.Context, lb networkv1.LoadBalancer, vip *unstructured.Unstructured) (string, *Violation, error) {
	if existing, err := getObject(ctx, r.Client, fabric.VipGVK, vip.GetName()); err == nil && !ownedBy(existing, &lb) {
		return "", &Violation{Reason: ReasonFabricConflict, Message: fmt.Sprintf("a Fabric Vip named %s belongs to another owner", vip.GetName())}, nil
	}
	if err := ssa.Apply(ctx, r.Client, vip, networkv1.NetworkFieldManager); err != nil {
		return "", nil, err
	}
	observed, err := getObject(ctx, r.Client, fabric.VipGVK, vip.GetName())
	if err != nil {
		return "", nil, err
	}
	address := fabric.VipAddress(observed)
	if address == "" {
		return "", &Violation{Reason: ReasonFabricNotReady, Message: "waiting for Fabric to allocate the virtual address"}, nil
	}
	return address, nil, nil
}

func (r *LoadBalancerReconciler) deleteOwned(ctx context.Context, lb *networkv1.LoadBalancer) error {
	owned, err := r.ownedObjects(ctx, lb)
	if err != nil {
		return err
	}
	for _, object := range owned {
		if err := client.IgnoreNotFound(r.Client.Delete(ctx, object)); err != nil {
			return err
		}
	}
	return nil
}

func (r *LoadBalancerReconciler) finalize(ctx context.Context, lb *networkv1.LoadBalancer) (reconcile.Result, error) {
	if err := r.deleteOwned(ctx, lb); err != nil {
		return reconcile.Result{}, err
	}
	remaining, err := r.ownedObjects(ctx, lb)
	if err != nil || len(remaining) > 0 {
		return reconcile.Result{RequeueAfter: waitRequeue}, err
	}
	return reconcile.Result{}, releaseFinalizer(ctx, r.Client, lb)
}

// SettingDefaultHealthCheck decides the health check of a TCP listener that
// omits healthCheck. Its catalog default false keeps the behavior of a cluster
// installed before it existed; bedrock init sets true on a new cluster.
const SettingDefaultHealthCheck = "network.load-balancer.default-health-check"

// DefaultHealthCheck reads SettingDefaultHealthCheck. A missing or empty
// Setting is the catalog default.
func DefaultHealthCheck(ctx context.Context, c client.Reader) (bool, error) {
	var setting platformv1.Setting
	err := c.Get(ctx, client.ObjectKey{Name: SettingDefaultHealthCheck}, &setting)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	value := settings.OrDefault(setting.Spec.Value, SettingDefaultHealthCheck)
	checked, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("the setting %s %q is not a boolean", SettingDefaultHealthCheck, value)
	}
	return checked, nil
}
