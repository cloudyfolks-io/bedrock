package network

import (
	"context"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

func egressSettings(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	bgpSettings(t)
	values := egressValues()
	values[keyEgressManagedAddress] = "91.246.31.10"
	for key, value := range values {
		setSetting(t, key, value)
	}
	objects := EgressObjects(configOf(t, bgpValues(values)))
	if len(objects) == 0 {
		t.Fatal("expected a configured egress router")
	}
	return objects
}

func requireEgressObjects(t *testing.T, c client.Client, objects []*unstructured.Unstructured, present bool) {
	t.Helper()
	for _, obj := range objects {
		got := newObject(obj.GroupVersionKind(), obj.GetName())
		err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), got)
		if !present {
			if !apierrors.IsNotFound(err) {
				t.Errorf("expected %s to be absent, got %v", identity(obj), err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		labels := got.GetLabels()
		if labels[LabelComponent] != ComponentUnderlay || labels[LabelManaged] != "true" {
			t.Errorf("%s labels %v", identity(got), labels)
		}
		managed := false
		for _, field := range got.GetManagedFields() {
			managed = managed || field.Manager == networkv1.NetworkFieldManager
		}
		if !managed {
			t.Errorf("%s has no network field manager", identity(got))
		}
	}
}

func requireEgressWarning(t *testing.T, c client.Client, key, reason, detail string) {
	t.Helper()
	ctx := context.Background()
	var events corev1.EventList
	if err := c.List(ctx, &events, client.InNamespace(clusterEventNamespace)); err != nil {
		t.Fatal(err)
	}
	for _, event := range events.Items {
		if event.Type == corev1.EventTypeWarning && event.InvolvedObject.Kind == "Setting" && event.InvolvedObject.Name == key && event.Reason == reason && strings.Contains(event.Message, detail) {
			t.Cleanup(func() { _ = c.Delete(ctx, &event) })
			return
		}
	}
	t.Fatalf("no %s warning on %s mentioning %s", reason, key, detail)
}

func TestUnderlayRendersEgressRouter(t *testing.T) {
	c := cleanEnv(t)
	withManagementCIDR(t, c)
	objects := egressSettings(t)
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, objects, true)
	if err := fabrictest.MarkVpcStandby(context.Background(), c, EgressVpcName); err != nil {
		t.Fatal(err)
	}
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, objects, true)
	subnet, err := getObject(context.Background(), c, fabric.SubnetGVK, EgressManagedSubnetName)
	if err != nil {
		t.Fatal(err)
	}
	acls := aclsOf(t, subnet)
	if len(acls) == 0 || !strings.Contains(acls[0]["match"].(string), "10.0.10.0/24") {
		t.Fatalf("managed subnet must block the management range: %v", acls)
	}
}

func TestUnderlayPrunesEgressRouter(t *testing.T) {
	c := cleanEnv(t)
	withManagementCIDR(t, c)
	setSetting(t, keyTenantManagementEnabled, "true")
	objects := egressSettings(t)
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, objects, true)
	setSetting(t, keyEgressAddresses, "")
	for range 5 {
		reconcileUnderlay(t, c)
	}
	requireEgressObjects(t, c, objects, false)
	for _, obj := range []*unstructured.Unstructured{VPCAttachment(), newObject(fabric.SubnetGVK, "provider-public")} {
		if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("%s must survive: %v", identity(obj), err)
		}
	}
}

func TestUnderlayEgressInvalidSettings(t *testing.T) {
	c := cleanEnv(t)
	objects := egressSettings(t)
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, objects, true)
	setSetting(t, keyEgressRouterAddress, "100.66.1.2")
	for range 5 {
		reconcileUnderlay(t, c)
	}
	requireEgressWarning(t, c, keyEgressAddresses, "InvalidSettings", keyEgressRouterAddress)
	requireEgressObjects(t, c, objects, true)
	publicSettings(t)
	reconcileUnderlay(t, c)
	requireEgressWarning(t, c, keyEgressAddresses, "InvalidSettings", keyServicesProviderNetwork)
	requireEgressObjects(t, c, objects, true)
}

func TestUnderlayEgressRefusesHeldVrfID(t *testing.T) {
	for _, holder := range []string{"pinned", "annotated", "vpc"} {
		t.Run(holder, func(t *testing.T) {
			c := cleanEnv(t)
			objects := egressSettings(t)
			name := unique(t, "holder")
			switch holder {
			case "pinned":
				pinnedNetwork(t, c, name, 1201)
			case "annotated":
				network := networkOf(name, "acme", "10.100.0.0/16")
				network.Spec.EnableExternal = true
				network.Annotations = map[string]string{AnnotationVrfID: "1201"}
				requireAccepted(t, c, network)
			case "vpc":
				vpc := fabric.Vpc(fabric.Meta{Name: name}, fabric.VpcSpec{
					EnableExternal: true, ExtraExternalSubnets: []string{"provider-transit"},
					Dynamic: &fabric.DynamicRouting{VrfID: 1201, ExternalSubnet: "provider-transit", Redistribute: []string{"nat"}},
				})
				requireAccepted(t, c, vpc)
			}
			reconcileUnderlay(t, c)
			requireEgressObjects(t, c, objects, false)
			requireEgressWarning(t, c, keyEgressVrfID, ReasonVRFInUse, "1201")
		})
	}
}

func TestEgressKeepsForeignVpc(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	foreign := fabric.Vpc(fabric.Meta{Name: EgressVpcName}, fabric.VpcSpec{})
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(foreign).Build()
	r := UnderlayReconciler{Client: c}
	objects, retry, err := r.egressRouter(context.Background(), configOf(t, bgpValues(egressValues())), DefaultClusterRanges())
	if err != nil || len(objects) != 0 || retry != underlayRetry {
		t.Fatalf("foreign Vpc: rendered %d objects, err %v", len(objects), err)
	}
	requireEgressWarning(t, c, keyEgressAddresses, ReasonFabricConflict, EgressVpcName)
}

func TestEgressVrfWatch(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	setting := &platformv1.Setting{}
	setting.Name, setting.Spec.Value = keyEgressVrfID, "1201"
	r := UnderlayReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(setting).Build()}
	network := networkOf("tenant", "acme", "10.100.0.0/16")
	network.Annotations = map[string]string{AnnotationVrfID: "1201"}
	vpc := fabric.Vpc(fabric.Meta{Name: "other"}, fabric.VpcSpec{Dynamic: &fabric.DynamicRouting{VrfID: 1201}})
	for _, obj := range []client.Object{network, vpc} {
		if got := r.toEgressVrf(context.Background(), obj); len(got) != 1 || got[0] != UnderlayRequest {
			t.Errorf("no underlay request for %s holding the egress VRF", obj.GetName())
		}
	}
	network.Annotations[AnnotationVrfID] = "1202"
	if got := r.toEgressVrf(context.Background(), network); len(got) != 0 {
		t.Errorf("unexpected requests for an unrelated VRF: %v", got)
	}
}

func TestEgressVrfReservedBeforeRouterCreation(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []bool{false, true} {
		cfg := configOf(t, bgpValues(egressValues()))
		cfg.Egress.VrfID = firstVrfID
		want := uint32(firstVrfID)
		if enabled {
			want++
		} else {
			cfg.Egress.Addresses = nil
		}
		n := networkOf("new", "acme", "10.0.0.0/16")
		n.Spec.EnableExternal = true
		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(n).Build()
		r := NetworkReconciler{Client: c}
		id, err := r.vrfID(context.Background(), n, cfg)
		if err != nil || id != want {
			t.Fatalf("enabled %t: got VRF %d, want %d, error %v", enabled, id, want, err)
		}
	}
}

func TestEgressVrfClaimKeepsEstablishedRouter(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	cfg := configOf(t, bgpValues(egressValues()))
	claim := networkOf("claim", "acme", "10.100.0.0/16")
	id := int32(cfg.Egress.VrfID)
	claim.Spec.VrfID = &id
	for _, existing := range []uint32{0, 1200, 1201} {
		builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim)
		if existing != 0 {
			builder.WithObjects(fabric.Vpc(underlayMeta("Vpc", EgressVpcName), fabric.VpcSpec{Dynamic: &fabric.DynamicRouting{VrfID: existing}}))
		}
		c := builder.Build()
		r := UnderlayReconciler{Client: c}
		objects, retry, err := r.egressRouter(context.Background(), cfg, DefaultClusterRanges())
		want := 0
		if existing == cfg.Egress.VrfID {
			want = len(EgressObjects(cfg))
		}
		if err != nil || len(objects) != want || (retry == underlayRetry) != (want == 0) {
			t.Fatalf("existing VRF %d: rendered %d objects, want %d, error %v", existing, len(objects), want, err)
		}
		requireEgressWarning(t, c, keyEgressVrfID, ReasonVRFInUse, "1201")
	}
}

func TestEgressRefusesEveryForeignObject(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	cfg := configOf(t, bgpValues(egressValues()))
	for _, obj := range EgressObjects(cfg) {
		t.Run(identity(obj), func(t *testing.T) {
			obj.SetLabels(map[string]string{LabelManaged: "true"})
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).Build()
			r := UnderlayReconciler{Client: c}
			objects, retry, err := r.egressRouter(context.Background(), cfg, DefaultClusterRanges())
			if err != nil || len(objects) != 0 || retry != underlayRetry {
				t.Fatalf("rendered %d objects, error %v", len(objects), err)
			}
			requireEgressWarning(t, c, keyEgressAddresses, ReasonFabricConflict, client.ObjectKeyFromObject(obj).String())
		})
	}
}

func TestEgressPruneWaitsForFinalizers(t *testing.T) {
	ctx := context.Background()
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	cfg := configOf(t, bgpValues(egressValues()))
	objects := byKindAndName(EgressObjects(cfg))
	stages := [][]string{
		{"OvnSnatRule/bedrock-egress-snat-100-67-0-0-26-91-246-31-9", "OvnSnatRule/bedrock-egress-managed-services-snat"},
		{"OvnEip/bedrock-egress-91-246-31-9"},
		{"NetworkAttachmentDefinition/egress-managed", "Subnet/bedrock-egress-managed"},
		{"Vpc/bedrock-egress"},
		{"OvnEip/bedrock-egress-provider-services"},
	}
	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(VPCAttachment())
	for _, stage := range stages {
		for _, key := range stage {
			obj := objects[key]
			obj.SetFinalizers([]string{"fabric.cloudyfolks.io/test"})
			builder.WithObjects(obj)
		}
	}
	c := builder.Build()
	r := UnderlayReconciler{Client: c}
	for i, stage := range stages {
		for range 2 {
			result, err := r.Reconcile(ctx, UnderlayRequest)
			if err != nil || result.RequeueAfter != waitRequeue {
				t.Fatalf("stage %d: result %+v, error %v", i, result, err)
			}
			got := underlayObjects(t, c)
			if got["NetworkAttachmentDefinition/vpc"] != nil {
				t.Fatal("unrelated attachment was held back")
			}
			for j, group := range stages {
				for _, key := range group {
					obj := got[key]
					if (obj == nil) != (j < i) || obj != nil && obj.GetDeletionTimestamp().IsZero() != (j > i) {
						t.Fatalf("stage %d: unexpected state of %s: %v", i, key, obj)
					}
				}
			}
		}
		got := underlayObjects(t, c)
		for _, key := range stage {
			obj := got[key]
			obj.SetFinalizers(nil)
			if err := c.Update(ctx, obj); err != nil {
				t.Fatal(err)
			}
		}
	}
	if result, err := r.Reconcile(ctx, UnderlayRequest); err != nil || result.RequeueAfter != 0 || len(underlayObjects(t, c)) != 0 {
		t.Fatalf("after teardown: result %+v, error %v", result, err)
	}
}

func TestEgressPruneReplacedAddresses(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	values := bgpValues(egressValues())
	values[keyEgressManagedAddress] = "91.246.31.10"
	previous := byKindAndName(EgressObjects(configOf(t, values)))
	values[keyEgressAddresses] = "91.246.31.2,91.246.31.3"
	values[keyEgressManagedAddress] = "91.246.31.4"
	current := byKindAndName(EgressObjects(configOf(t, values)))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	wanted := map[string]bool{}
	for name, obj := range current {
		wanted[name] = true
		builder.WithObjects(obj)
	}
	for name, obj := range previous {
		if !wanted[name] {
			builder.WithObjects(obj)
		}
	}
	c := builder.Build()
	r := UnderlayReconciler{Client: c}
	for pass := range 3 {
		refused, waiting, err := r.prune(context.Background(), wanted, false)
		if err != nil || refused != "" || waiting != (pass < 2) {
			t.Fatalf("pass %d: refused %q, waiting %t, error %v", pass, refused, waiting, err)
		}
		got := underlayObjects(t, c)
		for name := range current {
			if got[name] == nil {
				t.Errorf("pass %d removed desired %s", pass, name)
			}
		}
		for name, old := range previous {
			keep := wanted[name] || pass == 0 && old.GroupVersionKind() == fabric.OvnEipGVK
			if (got[name] != nil) != keep {
				t.Errorf("pass %d: expected %s present=%t", pass, name, keep)
			}
		}
	}
}

func TestUnderlayEgressConflictKeepsEstablishedRouter(t *testing.T) {
	c := cleanEnv(t)
	objects := egressSettings(t)
	requireAccepted(t, c, fabric.Vpc(fabric.Meta{Name: tenantManagementVPC}, fabric.VpcSpec{}))
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, objects, true)

	foreign := fabric.OvnEip(fabric.Meta{Name: "bedrock-egress-91-246-31-3"}, "provider-public", "91.246.31.3")
	requireAccepted(t, c, foreign)
	setSetting(t, keyEgressAddresses, "91.246.31.3")
	r := UnderlayReconciler{Client: c}
	result, err := r.Reconcile(t.Context(), UnderlayRequest)
	if err != nil || result.RequeueAfter != underlayRetry {
		t.Fatalf("conflict: result %+v, error %v", result, err)
	}
	requireEgressWarning(t, c, keyEgressAddresses, ReasonFabricConflict, foreign.GetName())
	requireEgressObjects(t, c, objects, true)
	if err := c.Delete(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	reconcileUnderlay(t, c)
	requireEgressObjects(t, c, []*unstructured.Unstructured{foreign}, true)
}

func TestUnderlayEgressRefusesRouterAddressChange(t *testing.T) {
	c := cleanEnv(t)
	objects := egressSettings(t)
	reconcileUnderlay(t, c)
	setSetting(t, keyEgressRouterAddress, "100.66.0.3")
	result, err := (&UnderlayReconciler{Client: c}).Reconcile(t.Context(), UnderlayRequest)
	if err != nil || result.RequeueAfter != underlayRetry {
		t.Fatalf("address change: result %+v, error %v", result, err)
	}
	requireEgressWarning(t, c, keyEgressRouterAddress, "InvalidSettings", "disable shared egress to change the router address")
	requireEgressObjects(t, c, objects, true)
	port, err := getObject(t.Context(), c, fabric.OvnEipGVK, "bedrock-egress-provider-services")
	if err != nil || specText(port, "v4Ip") != "100.66.0.2" {
		t.Fatalf("pinned port %v, error %v", port, err)
	}
}

func TestUnderlayKeepsEstablishedEgress(t *testing.T) {
	for _, tc := range []struct {
		key, value, reason, detail string
	}{
		{keyBGPRedistributeTables, "198,900", ReasonVRFInUse, "900"},
		{keyEgressManagedCIDR, "100.89.0.0/16", "InvalidSettings", "disable shared egress to change the managed CIDR"},
		{keyEgressManagedCIDR, "100.65.0.0/24", "InvalidSettings", "disable shared egress to change the managed CIDR"},
	} {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			scheme, err := testScheme()
			if err != nil {
				t.Fatal(err)
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(fabric.Vpc(fabric.Meta{Name: tenantManagementVPC}, fabric.VpcSpec{})).Build()
			values := bgpValues(egressValues())
			values[keyEgressVrfID] = "900"
			for key, value := range values {
				putSetting(t, c, key, value)
			}
			reconcileUnderlay(t, c)
			before := underlayObjects(t, c)
			if id, _ := vpcVrfID(vpcOf(t, c, EgressVpcName)); id != 900 {
				t.Fatalf("expected egress VRF 900, got %d", id)
			}
			if err := c.Delete(t.Context(), before["Subnet/provider-public"]); err != nil {
				t.Fatal(err)
			}
			putSetting(t, c, tc.key, tc.value)
			result, err := (&UnderlayReconciler{Client: c}).Reconcile(t.Context(), UnderlayRequest)
			if err != nil || result.RequeueAfter != underlayRetry {
				t.Fatalf("result %+v, error %v", result, err)
			}
			requireEgressWarning(t, c, tc.key, tc.reason, tc.detail)
			after := underlayObjects(t, c)
			if after["Subnet/provider-public"] == nil {
				t.Fatal("the public subnet was not reconciled")
			}
			cfg := configOf(t, values)
			for _, obj := range append(EgressObjects(cfg), bgpConf(cfg)) {
				name := identity(obj)
				if before[name] == nil || after[name] == nil || !reflect.DeepEqual(before[name].Object["spec"], after[name].Object["spec"]) {
					t.Errorf("%s changed or missing", name)
				}
			}
		})
	}
}

func TestUnderlayRejectsRedistributionOfLiveVRFs(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	network := networkOf("tenant", "acme", "10.100.0.0/16")
	network.Annotations = map[string]string{AnnotationVrfID: "901"}
	vpc := fabric.Vpc(fabric.Meta{Name: "other"}, fabric.VpcSpec{Dynamic: &fabric.DynamicRouting{VrfID: 901}})
	for _, holder := range []client.Object{network, vpc} {
		t.Run(holder.GetName(), func(t *testing.T) {
			c := fake.NewClientBuilder().WithScheme(scheme).Build()
			for key, value := range bgpValues(map[string]string{keyBGPRedistributeTables: "901"}) {
				putSetting(t, c, key, value)
			}
			r := UnderlayReconciler{Client: c, Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(holder).Build()}
			result, err := r.Reconcile(t.Context(), UnderlayRequest)
			if err != nil || result.RequeueAfter != underlayRetry {
				t.Fatalf("result %+v, error %v", result, err)
			}
			requireEgressWarning(t, c, keyBGPRedistributeTables, ReasonVRFInUse, "901")
			if got := underlayObjects(t, c); got["BgpConf/"+bgpConfName] != nil || got["Subnet/provider-transit"] == nil {
				t.Fatal("expected only the BgpConf to be withheld")
			}
		})
	}
}

func TestEgressPreflightsImplicitTransitPort(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	cfg := configOf(t, bgpValues(egressValues()))
	port := fabric.OvnEipLRP(fabric.Meta{Name: "bedrock-egress-provider-transit"}, "provider-transit")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(port).Build()
	r := UnderlayReconciler{Client: c}
	objects, retry, err := r.egressRouter(t.Context(), cfg, DefaultClusterRanges())
	if err != nil || len(objects) != 0 || retry != underlayRetry {
		t.Fatalf("pre-existing transit port: rendered %d objects, retry %v, error %v", len(objects), retry, err)
	}
	requireEgressWarning(t, c, keyEgressAddresses, ReasonFabricConflict, port.GetName())
	requireAccepted(t, c, byKindAndName(EgressObjects(cfg))["Vpc/bedrock-egress"])
	objects, retry, err = r.egressRouter(t.Context(), cfg, DefaultClusterRanges())
	if err != nil || len(objects) != len(EgressObjects(cfg)) || retry != 0 {
		t.Fatalf("Fabric transit port: rendered %d objects, retry %v, error %v", len(objects), retry, err)
	}
}

func TestEgressWaitsForDeletingObjects(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	values := bgpValues(egressValues())
	cfg := configOf(t, values)
	objects := EgressObjects(cfg)
	stale := fabric.OvnSnatRule(underlayMeta("OvnSnatRule", "bedrock-egress-snat-obsolete"), "eip", EgressVpcName, "100.67.0.0/25")
	for _, obj := range append(objects, stale) {
		t.Run(identity(obj), func(t *testing.T) {
			ctx := t.Context()
			obj.SetFinalizers([]string{"fabric.cloudyfolks.io/test"})
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(obj).Build()
			for key, value := range values {
				putSetting(t, c, key, value)
			}
			if err := c.Delete(ctx, obj); err != nil {
				t.Fatal(err)
			}
			r := UnderlayReconciler{Client: c}
			result, err := r.Reconcile(ctx, UnderlayRequest)
			if err != nil || result.RequeueAfter != waitRequeue {
				t.Fatalf("deleting: result %+v, error %v", result, err)
			}
			got := underlayObjects(t, c)
			for name, current := range got {
				if underlayPruneStage(current) != pruneIndependent && name != identity(obj) {
					t.Fatalf("created %s during teardown", name)
				}
			}
			deleting := got[identity(obj)]
			if deleting == nil || deleting.GetDeletionTimestamp().IsZero() {
				t.Fatal("expected teardown to still be in progress")
			}
			deleting.SetFinalizers(nil)
			if err := c.Update(ctx, deleting); err != nil {
				t.Fatal(err)
			}
			reconcileUnderlay(t, c)
			got = underlayObjects(t, c)
			for _, want := range objects {
				if got[identity(want)] == nil {
					t.Errorf("missing %s after teardown", identity(want))
				}
			}
		})
	}
}

func TestEgressReenableFinishesTeardownBeforeRebuilding(t *testing.T) {
	scheme, err := testScheme()
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	values := bgpValues(egressValues())
	objects := EgressObjects(configOf(t, values))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, obj := range objects {
		if obj.GetName() == managedServicesSNAT {
			obj.SetFinalizers([]string{"fabric.cloudyfolks.io/test"})
		}
		builder.WithObjects(obj)
	}
	c := builder.Build()
	reconcileUnderlay(t, c)
	values[keyEgressRouterAddress] = "100.66.0.3"
	for key, value := range values {
		putSetting(t, c, key, value)
	}
	for stage := pruneEgressRules; stage <= pruneEgressPort; stage++ {
		result, err := (&UnderlayReconciler{Client: c}).Reconcile(ctx, UnderlayRequest)
		if err != nil || result.RequeueAfter != waitRequeue {
			t.Fatalf("stage %d: result %+v, error %v", stage, result, err)
		}
		got := underlayObjects(t, c)
		for _, obj := range objects {
			current := got[identity(obj)]
			if stage == pruneEgressRules && obj.GetName() == managedServicesSNAT {
				if current == nil || current.GetDeletionTimestamp().IsZero() {
					t.Fatal("expected a terminating SNAT rule")
				}
				current.SetFinalizers(nil)
				if err := c.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if (current != nil) != (underlayPruneStage(obj) > stage) {
				t.Fatalf("stage %d: unexpected state of %s: %v", stage, identity(obj), current)
			}
		}
	}
	reconcileUnderlay(t, c)
	got := underlayObjects(t, c)
	for _, obj := range objects {
		if got[identity(obj)] == nil {
			t.Fatalf("missing %s after re-enabling", identity(obj))
		}
	}
	port := got["OvnEip/bedrock-egress-provider-services"]
	if specText(port, "v4Ip") != "100.66.0.3" || port.GetAnnotations()[egressTeardownAnnotation] != "" {
		t.Fatalf("expected a fresh services port, got %v", port)
	}
}
