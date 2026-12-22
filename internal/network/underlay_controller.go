package network

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	settingPrefix            = "network."
	underlayRetry            = time.Minute
	underlayControllerID     = "network-underlay"
	egressTeardownAnnotation = "network.bedrock.cloudyfolks.io/egress-teardown"
)

var UnderlayRequest = reconcile.Request{NamespacedName: types.NamespacedName{Name: "underlay"}}

var underlayKinds = []schema.GroupVersionKind{
	attachmentGVK, fabric.OvnSnatRuleGVK, fabric.OvnEipGVK, fabric.SubnetGVK, fabric.VpcGVK,
	fabric.VlanGVK, fabric.ProviderNetworkGVK, fabric.BgpConfGVK,
}

type UnderlayReconciler struct {
	Client client.Client
	Reader client.Reader
}

func (r *UnderlayReconciler) live() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *UnderlayReconciler) Reconcile(ctx context.Context, _ reconcile.Request) (reconcile.Result, error) {
	cfg, err := LoadConfig(ctx, r.Client)
	if err != nil {
		return reconcile.Result{}, warn(ctx, r.Client, settingReference(keyProviderNetwork), "InvalidSettings", err.Error())
	}
	if name := cfg.BGP.PasswordSecret; name != "" && cfg.EIPMode == EIPModeBGP {
		password, err := bgpPassword(ctx, r.Client, name)
		if err != nil {
			cfg.BGP.PasswordProblem = err.Error()
		}
		cfg.BGP.Password = password
	}
	existing, err := r.existingCarriers(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects, warnings, err := RenderUnderlayOver(cfg, existing)
	if err != nil {
		return reconcile.Result{}, warn(ctx, r.Client, settingReference(keyProviderNetwork), "InvalidSettings", err.Error())
	}
	for _, message := range warnings {
		if err := warn(ctx, r.Client, settingReference(keyProviderNetwork), ReasonBGPNotConfigured, message); err != nil {
			return reconcile.Result{}, err
		}
	}
	wanted := map[string]bool{}
	if cfg.BGP.PasswordProblem != "" {
		// A Secret that cannot be read must not drop every session: the
		// BgpConf keeps its last password until the Secret is fixed.
		wanted[fabric.BgpConfGVK.Kind+"/"+bgpConfName] = true
	}
	ranges, err := r.clusterRanges(ctx)
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := TenantManagementMissing(cfg, ranges); err != nil {
		if err := warn(ctx, r.Client, settingReference(keyTenantManagementEnabled), "InvalidSettings", err.Error()); err != nil {
			return reconcile.Result{}, err
		}
		cfg.TenantManagement.Enabled = false
	}
	if cfg.TenantManagement.Enabled {
		if err := TenantManagementConflict(cfg, ranges); err != nil {
			return reconcile.Result{}, warn(ctx, r.Client, settingReference(keyTenantManagementEnabled), "InvalidSettings", err.Error())
		}
	}
	objects = append(objects, TenantManagementSubnets(cfg, ranges)...)
	if cfg.TenantManagement.Enabled {
		objects = append(objects, VPCAttachment())
	}
	egress, egressRetry, err := r.egressRouter(ctx, cfg, ranges)
	if err != nil {
		return reconcile.Result{}, err
	}
	objects = append(objects, egress...)
	bgpConflict := false
	for _, object := range objects {
		wanted[identity(object)] = true
		if object.GroupVersionKind() == fabric.BgpConfGVK && len(cfg.BGP.RedistributeTables) != 0 {
			bgpConflict, err = r.redistributeConflict(ctx, cfg.BGP.RedistributeTables)
			if err != nil {
				return reconcile.Result{}, err
			}
			if bgpConflict {
				continue
			}
		}
		if err := ssa.Apply(ctx, r.Client, object, networkv1.NetworkFieldManager); err != nil {
			return reconcile.Result{}, withoutPassword(object, err)
		}
	}
	servicesReady, err := r.syncServicesPool(ctx, cfg)
	if err != nil {
		return reconcile.Result{}, err
	}
	if err := r.ensureOVNTLS(ctx, cfg.OVNTLS); err != nil {
		return reconcile.Result{}, err
	}
	refused, waiting, err := r.prune(ctx, wanted, egressRetry != 0)
	if err != nil {
		return reconcile.Result{}, err
	}
	if refused != "" {
		return reconcile.Result{RequeueAfter: underlayRetry}, warn(ctx, r.Client, settingReference(keyProviderNetwork), ReasonInUse, refused)
	}
	if bgpConflict {
		return reconcile.Result{RequeueAfter: underlayRetry}, nil
	}
	if egressRetry != 0 {
		return reconcile.Result{RequeueAfter: egressRetry}, nil
	}
	if waiting {
		return reconcile.Result{RequeueAfter: waitRequeue}, nil
	}
	if !servicesReady {
		return reconcile.Result{RequeueAfter: underlayRetry}, nil
	}
	if cfg.BGP.PasswordSecret != "" && cfg.EIPMode == EIPModeBGP {
		// Secrets are not watched: read the password again, so a changed
		// Secret reaches the BgpConf.
		return reconcile.Result{RequeueAfter: bgpPasswordRecheck * time.Second}, nil
	}
	return reconcile.Result{}, nil
}

func (r *UnderlayReconciler) redistributeConflict(ctx context.Context, tables []uint32) (bool, error) {
	used, err := usedVrfIDs(ctx, r.live(), nil)
	if err != nil {
		return false, err
	}
	for _, id := range tables {
		if slices.Contains(used, id) {
			message := fmt.Sprintf("a Network or Fabric Vpc holds VRF id %d, so the BgpConf cannot redistribute that table", id)
			return true, warn(ctx, r.Client, settingReference(keyBGPRedistributeTables), ReasonVRFInUse, message)
		}
	}
	return false, nil
}

func (r *UnderlayReconciler) clusterRanges(ctx context.Context) (ClusterRanges, error) {
	var cluster platformv1.Cluster
	err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if apierrors.IsNotFound(err) {
		return DefaultClusterRanges(), nil
	}
	return ClusterRangesOf(cluster), err
}

func (r *UnderlayReconciler) egressRouter(ctx context.Context, cfg Config, ranges ClusterRanges) ([]*unstructured.Unstructured, time.Duration, error) {
	objects, missing := egressObjects(cfg, ranges)
	if len(missing) > 0 {
		subnet, err := getObject(ctx, r.live(), fabric.SubnetGVK, EgressManagedSubnetName)
		if client.IgnoreNotFound(err) != nil {
			return nil, 0, err
		}
		if message := managedCIDRChange(subnet, cfg.Egress); message != "" {
			return nil, underlayRetry, warn(ctx, r.Client, settingReference(keyEgressManagedCIDR), "InvalidSettings", message+". "+strings.Join(missing, ", "))
		}
		return nil, underlayRetry, warn(ctx, r.Client, settingReference(keyEgressAddresses), "InvalidSettings", strings.Join(missing, ", "))
	}
	if len(objects) == 0 {
		return nil, 0, nil
	}
	reader := r.live()
	existing, err := existingEgress(ctx, reader, objects)
	if err != nil {
		return nil, 0, err
	}
	tearingDown := false
	for _, obj := range existing {
		if !obj.GetDeletionTimestamp().IsZero() {
			return nil, waitRequeue, nil
		}
		if underlayPruneStage(obj) == pruneEgressPort && obj.GetLabels()[LabelComponent] == ComponentUnderlay && obj.GetAnnotations()[egressTeardownAnnotation] == "true" {
			tearingDown = true
		}
	}
	if tearingDown {
		return nil, 0, nil
	}
	servicesPort := ServicesPortName(EgressVpcName, ExternalSubnetName(cfg.Services.ProviderNetwork))
	if conflict := egressConflict(objects, existing, servicesPort); conflict != nil {
		message := fmt.Sprintf("the %s %s belongs to another owner", conflict.GetKind(), client.ObjectKeyFromObject(conflict))
		return nil, underlayRetry, warn(ctx, r.Client, settingReference(keyEgressAddresses), ReasonFabricConflict, message)
	}
	if port := existing["OvnEip/"+servicesPort]; port != nil && specText(port, "v4Ip") != cfg.Egress.RouterAddress.String() {
		message := fmt.Sprintf("the OvnEip %s is pinned to %s. Please disable shared egress to change the router address", servicesPort, specText(port, "v4Ip"))
		return nil, underlayRetry, warn(ctx, r.Client, settingReference(keyEgressRouterAddress), "InvalidSettings", message)
	}
	if message := managedCIDRChange(existing["Subnet/"+EgressManagedSubnetName], cfg.Egress); message != "" {
		return nil, underlayRetry, warn(ctx, r.Client, settingReference(keyEgressManagedCIDR), "InvalidSettings", message)
	}
	established := false
	used, err := usedVrfIDs(ctx, reader, func(vpc *unstructured.Unstructured) bool {
		if vpc.GetName() != EgressVpcName || vpc.GetLabels()[LabelComponent] != ComponentUnderlay {
			return false
		}
		id, _ := vpcVrfID(vpc)
		established = id == cfg.Egress.VrfID
		return true
	})
	if err != nil {
		return nil, 0, err
	}
	if slices.Contains(used, cfg.Egress.VrfID) {
		message := fmt.Sprintf("%s=%d is held by a Network or another Fabric Vpc", keyEgressVrfID, cfg.Egress.VrfID)
		if err := warn(ctx, r.Client, settingReference(keyEgressVrfID), ReasonVRFInUse, message); err != nil || !established {
			return nil, underlayRetry, err
		}
	}
	return objects, 0, nil
}

func managedCIDRChange(subnet *unstructured.Unstructured, e Egress) string {
	if subnet == nil || subnet.GetLabels()[LabelComponent] != ComponentUnderlay || specText(subnet, "cidrBlock") == e.ManagedCIDR.String() {
		return ""
	}
	return fmt.Sprintf("the Subnet %s is pinned to %s. Please disable shared egress to change the managed CIDR", EgressManagedSubnetName, specText(subnet, "cidrBlock"))
}

func existingEgress(ctx context.Context, reader client.Reader, objects []*unstructured.Unstructured) (map[string]*unstructured.Unstructured, error) {
	existing := map[string]*unstructured.Unstructured{}
	for _, gvk := range []schema.GroupVersionKind{fabric.OvnSnatRuleGVK, fabric.OvnEipGVK} {
		items, err := listObjects(ctx, reader, gvk)
		if err != nil {
			return nil, err
		}
		for _, obj := range items {
			if underlayPruneStage(obj) != pruneIndependent {
				existing[identity(obj)] = obj
			}
		}
	}
	for _, obj := range objects {
		gvk := obj.GroupVersionKind()
		if gvk == fabric.OvnSnatRuleGVK || gvk == fabric.OvnEipGVK {
			continue
		}
		current := newObject(gvk, obj.GetName())
		err := reader.Get(ctx, client.ObjectKeyFromObject(obj), current)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		existing[identity(current)] = current
	}
	return existing, nil
}

func egressConflict(objects []*unstructured.Unstructured, existing map[string]*unstructured.Unstructured, servicesPort string) *unstructured.Unstructured {
	for _, obj := range objects {
		current := existing[identity(obj)]
		if current != nil && current.GetLabels()[LabelComponent] != ComponentUnderlay {
			return current
		}
		if obj.GroupVersionKind() != fabric.VpcGVK {
			continue
		}
		for _, subnet := range fabric.VpcSpecExternalSubnets(obj) {
			name := ServicesPortName(obj.GetName(), subnet)
			if name == servicesPort {
				continue
			}
			port := existing["OvnEip/"+name]
			if port != nil && (current == nil || specText(port, "type") != "lrp" || specText(port, "externalSubnet") != subnet) {
				return port
			}
		}
	}
	return nil
}

func (r *UnderlayReconciler) ensureOVNTLS(ctx context.Context, enabled bool) error {
	if !enabled {
		return nil
	}
	_, err := ensureOVNTLS(ctx, r.Client, time.Now())
	return err
}

func (r *UnderlayReconciler) existingCarriers(ctx context.Context) ([]*unstructured.Unstructured, error) {
	var existing []*unstructured.Unstructured
	for _, gvk := range []schema.GroupVersionKind{fabric.ProviderNetworkGVK, fabric.VlanGVK} {
		objects, err := listObjects(ctx, r.Client, gvk, client.MatchingLabels{LabelComponent: ComponentUnderlay})
		if err != nil {
			return nil, err
		}
		existing = append(existing, objects...)
	}
	return existing, nil
}

// withoutPassword keeps the BGP password out of an apply error: an API
// server or webhook message can quote the values of the object.
func withoutPassword(object *unstructured.Unstructured, err error) error {
	if _, found, _ := unstructured.NestedString(object.Object, "spec", "password"); !found {
		return err
	}
	return fmt.Errorf("apply the %s %s: %s", object.GetKind(), object.GetName(), apierrors.ReasonForError(err))
}

func identity(u *unstructured.Unstructured) string {
	return u.GetKind() + "/" + u.GetName()
}

const (
	pruneIndependent = iota
	pruneEgressRules
	pruneEgressAddresses
	pruneEgressSubnet
	pruneEgressVpc
	pruneEgressPort
	pruneStageCount
)

func underlayPruneStage(obj *unstructured.Unstructured) int {
	name := obj.GetName()
	switch obj.GroupVersionKind() {
	case fabric.OvnSnatRuleGVK:
		if strings.HasPrefix(name, EgressVpcName+"-") {
			return pruneEgressRules
		}
	case fabric.OvnEipGVK:
		if strings.HasPrefix(name, EgressVpcName+"-") {
			if specText(obj, "type") == "lrp" {
				return pruneEgressPort
			}
			return pruneEgressAddresses
		}
	case attachmentGVK:
		if name == EgressAttachmentName && obj.GetNamespace() == EgressAttachmentNamespace {
			return pruneEgressSubnet
		}
	case fabric.SubnetGVK:
		if name == EgressManagedSubnetName {
			return pruneEgressSubnet
		}
	case fabric.VpcGVK:
		if name == EgressVpcName {
			return pruneEgressVpc
		}
	}
	return pruneIndependent
}

func (r *UnderlayReconciler) markEgressTeardown(ctx context.Context, port *unstructured.Unstructured) error {
	if !port.GetDeletionTimestamp().IsZero() || port.GetAnnotations()[egressTeardownAnnotation] == "true" {
		return nil
	}
	before := port.DeepCopy()
	if err := unstructured.SetNestedField(port.Object, "true", "metadata", "annotations", egressTeardownAnnotation); err != nil {
		return err
	}
	return client.IgnoreNotFound(r.Client.Patch(ctx, port, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})))
}

func (r *UnderlayReconciler) prune(ctx context.Context, wanted map[string]bool, keepEgress bool) (string, bool, error) {
	var stages [pruneStageCount][]*unstructured.Unstructured
	for _, gvk := range underlayKinds {
		opts := []client.ListOption{client.MatchingLabels{LabelComponent: ComponentUnderlay}}
		if gvk == attachmentGVK {
			opts = append(opts, client.InNamespace(EgressAttachmentNamespace))
		}
		existing, err := listObjects(ctx, r.Client, gvk, opts...)
		if err != nil {
			return "", false, err
		}
		for _, object := range existing {
			stage := underlayPruneStage(object)
			if keepEgress && stage != pruneIndependent {
				continue
			}
			if !wanted[identity(object)] {
				stages[stage] = append(stages[stage], object)
			}
		}
	}
	if len(stages[pruneEgressVpc]) != 0 {
		for _, port := range stages[pruneEgressPort] {
			if err := r.markEgressTeardown(ctx, port); err != nil {
				return "", false, err
			}
		}
	}
	var refused []string
	for stage, objects := range stages {
		if stage == pruneEgressPort && len(objects) != 0 {
			if present, err := exists(ctx, r.live(), fabric.VpcGVK, EgressVpcName); err != nil || present {
				return strings.Join(refused, "; "), true, err
			}
		}
		for _, object := range objects {
			if stage != pruneIndependent && !object.GetDeletionTimestamp().IsZero() {
				continue
			}
			if holder, held, err := r.holder(ctx, object.GroupVersionKind(), object.GetName()); err != nil {
				return "", false, err
			} else if held {
				refused = append(refused, identity(object)+": still used by "+holder)
				continue
			}
			if err := client.IgnoreNotFound(r.Client.Delete(ctx, object)); err != nil {
				refused = append(refused, identity(object)+": "+err.Error())
			}
		}
		if stage != pruneIndependent && len(objects) != 0 {
			return strings.Join(refused, "; "), true, nil
		}
	}
	return strings.Join(refused, "; "), false, nil
}

func (r *UnderlayReconciler) holder(ctx context.Context, gvk schema.GroupVersionKind, name string) (string, bool, error) {
	var holderGVK schema.GroupVersionKind
	var field string
	switch gvk {
	case fabric.SubnetGVK:
		holderGVK, field = fabric.LoadBalancerPoolGVK, "subnet"
	case fabric.VlanGVK:
		holderGVK, field = fabric.SubnetGVK, "vlan"
	case fabric.ProviderNetworkGVK:
		holderGVK, field = fabric.VlanGVK, "provider"
	default:
		return "", false, nil
	}
	holders, err := listObjects(ctx, r.Client, holderGVK)
	if err != nil {
		return "", false, err
	}
	for _, h := range holders {
		if nestedStringOf(h, "spec", field) == name {
			return identity(h), true, nil
		}
	}
	return "", false, nil
}

func toUnderlay(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{UnderlayRequest}
}

func (r *UnderlayReconciler) toEgressVrf(ctx context.Context, obj client.Object) []reconcile.Request {
	var id uint32
	switch holder := obj.(type) {
	case *networkv1.Network:
		id, _ = HeldVrfID(*holder)
	case *unstructured.Unstructured:
		if holder.GetName() == tenantManagementVPC || holder.GetName() == EgressVpcName {
			return toUnderlay(ctx, obj)
		}
		id, _ = vpcVrfID(holder)
	}
	if id == 0 {
		return nil
	}
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: keyEgressVrfID}, &setting)
	if apierrors.IsNotFound(err) {
		return nil
	}
	configured, _ := strconv.ParseUint(setting.Spec.Value, 10, 16)
	if err != nil || uint32(configured) == id {
		return toUnderlay(ctx, obj)
	}
	return nil
}

func (r *UnderlayReconciler) SetupWithManager(mgr ctrl.Manager) error {
	networkSettings := predicate.NewPredicateFuncs(func(obj client.Object) bool { return strings.HasPrefix(obj.GetName(), settingPrefix) })
	underlayLabel := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetLabels()[LabelComponent] == ComponentUnderlay })
	b := ctrl.NewControllerManagedBy(mgr).Named(underlayControllerID).
		Watches(&platformv1.Setting{}, handler.EnqueueRequestsFromMapFunc(toUnderlay), builder.WithPredicates(networkSettings)).
		Watches(&platformv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(toUnderlay))
	for _, gvk := range underlayKinds {
		if gvk != fabric.VpcGVK {
			b = b.Watches(newObject(gvk, ""), handler.EnqueueRequestsFromMapFunc(toUnderlay), builder.WithPredicates(underlayLabel))
		}
	}
	servicesPool := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetName() == servicesLoadBalancerPoolName
	})
	return b.Watches(newObject(fabric.LoadBalancerPoolGVK, ""), handler.EnqueueRequestsFromMapFunc(toUnderlay), builder.WithPredicates(servicesPool)).
		Watches(newObject(fabric.VpcGVK, ""), handler.EnqueueRequestsFromMapFunc(r.toEgressVrf)).
		Watches(&networkv1.Network{}, handler.EnqueueRequestsFromMapFunc(r.toEgressVrf), builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Complete(r)
}
