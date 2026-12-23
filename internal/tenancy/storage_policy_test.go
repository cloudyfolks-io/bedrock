package tenancy

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	bedrockstoragev1 "github.com/cloudyfolks-io/bedrock/api/storage/v1alpha1"
)

const (
	openLabel     = "storage.bedrock.cloudyfolks.io/open-to-tenants"
	velero        = "system:serviceaccount:velero:velero"
	closedRefusal = `storage class "block-retain" is not open to projects`
	closedType    = `volume type "retain" is not open to projects`
)

func classNamed(name string, labels map[string]string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}, Provisioner: "example.com/none"}
}

func startStorageRules(t *testing.T) (client.Client, client.Client, client.Client, client.Client) {
	t.Helper()
	admin, cfg := startEnv(t)
	applyFile(t, admin, manifestPath("86-tenancy", "10-project-roles.yaml"))
	applyFile(t, admin, manifestPath("86-tenancy", "45-storage-class-policy.yaml"))
	mustCreate(t, admin,
		namespaceNamed(systemNamespace, nil),
		namespaceNamed("acme-shop", map[string]string{"bedrock.cloudyfolks.io/tenant": "acme"}),
		editorIn("acme-shop", "bedrock:eddie"), editorIn("acme-shop", velero),
		classNamed("block", map[string]string{openLabel: "true"}),
		classNamed("block-retain", map[string]string{openLabel: "false"}),
		classNamed("internal", nil),
		classNamed("vt-retain", map[string]string{openLabel: "false"}),
		classNamed("vt-fast", map[string]string{openLabel: "true"}),
	)
	// Custom RoleBindings may give a tenant claims, which the project roles do not.
	mustCreate(t, admin, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "claims"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:carol"}, {APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:root"}},
	})
	startManager(t, cfg, func(mgr ctrl.Manager) error {
		return (&StorageRulesReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
	})
	eddie := actingAs(t, cfg, "bedrock:eddie")
	root := actingAs(t, cfg, "bedrock:root", "bedrock:bedrock-admins")
	denied := func() error {
		return eddie.Create(context.Background(), volumeOn("probe", "internal"), client.DryRunAll)
	}
	if err := eventuallyForbidden(t, denied); err == nil {
		t.Fatal("the storage class policy never denied")
	}
	waitFor(t, func() bool {
		return eddie.Create(context.Background(), volumeOn("probe", "block"), client.DryRunAll) == nil
	})
	return admin, eddie, root, actingAs(t, cfg, "bedrock:carol")
}

func volumeOn(name, volumeType string) *bedrockstoragev1.Volume {
	return &bedrockstoragev1.Volume{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "acme-shop"},
		Spec:       bedrockstoragev1.VolumeSpec{SizeGi: 1, Type: volumeType},
	}
}

func machineOn(name, volumeType string) *computev1.VirtualMachine {
	return &computev1.VirtualMachine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "acme-shop"},
		Spec: computev1.VirtualMachineSpec{
			InstanceType: "u1.small",
			RootDisk:     computev1.VMRootDisk{SizeGi: 1, Type: volumeType},
		},
	}
}

func claimSpec(class *string) corev1.PersistentVolumeClaimSpec {
	return corev1.PersistentVolumeClaimSpec{
		StorageClassName: class,
		AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
		Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
	}
}

func scratch(class *string) func(*corev1.PodSpec) {
	return func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{{Name: "scratch", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{
			VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: claimSpec(class)},
		}}}}
	}
}

func pinned(volume string) func(*corev1.PodSpec) {
	return func(s *corev1.PodSpec) {
		scratch(ptr.To("block"))(s)
		s.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec.VolumeName = volume
	}
}

func claimOn(name string, class *string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "acme-shop"}, Spec: claimSpec(class)}
}

func dataVolumeOn(name, field, class string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata":   map[string]any{"name": name, "namespace": "acme-shop"},
		"spec": map[string]any{
			"source": map[string]any{"blank": map[string]any{}},
			field:    map[string]any{"storageClassName": class, "resources": map[string]any{"requests": map[string]any{"storage": "1Gi"}}, "accessModes": []any{"ReadWriteOnce"}},
		},
	}}
}

func TestTenantCannotNameAClosedStorageClass(t *testing.T) {
	_, eddie, _, carol := startStorageRules(t)
	ctx := context.Background()
	cron := &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "cron", Namespace: "acme-shop"},
		Spec: batchv1.CronJobSpec{Schedule: "* * * * *", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{Spec: podSpecWith(func(s *corev1.PodSpec) {
				scratch(ptr.To("block-retain"))(s)
				s.RestartPolicy = corev1.RestartPolicyNever
			})},
		}}},
	}
	controller := &corev1.ReplicationController{
		ObjectMeta: metav1.ObjectMeta{Name: "rc", Namespace: "acme-shop"},
		Spec: corev1.ReplicationControllerSpec{Selector: map[string]string{"app": "rc"}, Template: &corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "rc"}},
			Spec:       podSpecWith(scratch(ptr.To("block-retain"))),
		}},
	}
	requireDenied(t, eddie.Create(ctx, volumeOn("v", "retain"), client.DryRunAll), closedType)
	requireDenied(t, eddie.Create(ctx, machineOn("vm", "retain"), client.DryRunAll), closedType)
	attempts := map[string]struct {
		actor client.Client
		obj   client.Object
	}{
		"ephemeral volume of a pod": {eddie, plainPod("pod", "acme-shop", scratch(ptr.To("block-retain")))},
		"deployment":                {eddie, deploymentWith("deploy", "acme-shop", scratch(ptr.To("block-retain")))},
		"cronjob":                   {carol, cron},
		"replication controller":    {carol, controller},
		"claim":                     {carol, claimOn("claim", ptr.To("block-retain"))},
		"datavolume storage":        {carol, dataVolumeOn("dv-storage", "storage", "block-retain")},
		"datavolume pvc":            {carol, dataVolumeOn("dv-pvc", "pvc", "block-retain")},
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, attempt.actor.Create(ctx, attempt.obj, client.DryRunAll), closedRefusal)
		})
	}
}

func TestTheRefusalSaysWhatToDo(t *testing.T) {
	_, eddie, _, carol := startStorageRules(t)
	err := carol.Create(context.Background(), claimOn("v", ptr.To("internal")))
	requireDenied(t, err, `storage class "internal" is not open to projects: use block, vt-fast or leave it empty for the default class; an administrator opens a class with the label storage.bedrock.cloudyfolks.io/open-to-tenants=true`)
	requireDenied(t, eddie.Create(context.Background(), volumeOn("v", "missing")), `volume type "missing" is not open to projects: an administrator opens it with the label storage.bedrock.cloudyfolks.io/open-to-tenants=true on the StorageClass vt-missing`)
}

func TestTenantCannotBindAClaimToAnExistingVolume(t *testing.T) {
	_, eddie, _, carol := startStorageRules(t)
	ctx := context.Background()
	requireDenied(t, eddie.Create(ctx, plainPod("static", "acme-shop", scratch(ptr.To("")))), `storage class "" is not open to projects`)
	requireDenied(t, eddie.Create(ctx, plainPod("pinned", "acme-shop", pinned("pv-of-another"))), "must not name a PersistentVolume")
	claim := claimOn("pinned", ptr.To("block"))
	claim.Spec.VolumeName = "pv-of-another"
	requireDenied(t, carol.Create(ctx, claim), "must not name a PersistentVolume")
}

func TestTenantCannotChangeTheVolumeThatAnAdministratorPinned(t *testing.T) {
	admin, eddie, _, _ := startStorageRules(t)
	ctx := context.Background()
	mustCreate(t, admin, deploymentWith("pinned", "acme-shop", pinned("pv-admin")))
	var live appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKey{Namespace: "acme-shop", Name: "pinned"}, &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Template.Spec.Containers[0].Image = pauseImage + "x"
	if err := eddie.Update(ctx, &live, client.DryRunAll); err != nil {
		t.Fatalf("an update that keeps the volume: %v", err)
	}
	live.Spec.Template.Spec.Volumes[0].Ephemeral.VolumeClaimTemplate.Spec.VolumeName = "pv-of-another"
	requireDenied(t, eddie.Update(ctx, &live), "must not name a PersistentVolume")
}

func TestOpenDefaultAndPlatformRequestsPass(t *testing.T) {
	admin, eddie, root, carol := startStorageRules(t)
	mustCreate(t, eddie,
		volumeOn("open", "block"), volumeOn("default", ""),
		machineOn("open", "block"), machineOn("default", ""),
		volumeOn("fast", "fast"), machineOn("fast", "fast"),
		plainPod("open", "acme-shop", scratch(ptr.To("block"))), plainPod("default", "acme-shop", scratch(nil)),
		deploymentWith("open", "acme-shop", scratch(ptr.To("block"))),
	)
	mustCreate(t, carol, claimOn("open", ptr.To("block")), claimOn("default", nil))
	mustCreate(t, root, volumeOn("by-admin", "retain"))
	mustCreate(t, admin, volumeOn("by-platform", "retain"), claimOn("by-platform", ptr.To("internal")))
}

func TestAClassThatIsNoLongerOpenKeepsExistingObjects(t *testing.T) {
	admin, eddie, _, _ := startStorageRules(t)
	ctx := context.Background()
	volume := volumeOn("kept", "block")
	machine := machineOn("kept", "block")
	deployment := deploymentWith("kept", "acme-shop", scratch(ptr.To("block")))
	mustCreate(t, eddie, volume, machine, deployment)

	var class storagev1.StorageClass
	if err := admin.Get(ctx, client.ObjectKey{Name: "block"}, &class); err != nil {
		t.Fatal(err)
	}
	class.Labels[openLabel] = "false"
	if err := admin.Update(ctx, &class); err != nil {
		t.Fatal(err)
	}
	if err := eventuallyForbidden(t, func() error {
		return eddie.Create(ctx, volumeOn("new", "block"), client.DryRunAll)
	}); err == nil {
		t.Fatal("the closed class is still accepted")
	}

	volume.Spec.SizeGi = 2
	machine.Spec.Running = false
	var live appsv1.Deployment
	if err := admin.Get(ctx, client.ObjectKeyFromObject(deployment), &live); err != nil {
		t.Fatal(err)
	}
	live.Spec.Template.Spec.Containers[0].Image = pauseImage + "x"
	for _, obj := range []client.Object{volume, machine, &live} {
		if err := eddie.Update(ctx, obj); err != nil {
			t.Fatalf("update %T %s: %v", obj, obj.GetName(), err)
		}
	}
	requireDenied(t, eddie.Create(ctx, machineOn("new", "block"), client.DryRunAll), `volume type "block" is not open to projects`)
	mustCreate(t, eddie, volumeOn("untyped", ""))
}

func TestStorageRulesListTheOpenClasses(t *testing.T) {
	admin, cfg := startEnv(t)
	mustCreate(t, admin, namespaceNamed(systemNamespace, nil),
		classNamed("zeta", map[string]string{openLabel: "true"}),
		classNamed("alpha", map[string]string{openLabel: "true"}),
		classNamed("closed", map[string]string{openLabel: "no"}),
	)
	startManager(t, cfg, func(mgr ctrl.Manager) error {
		return (&StorageRulesReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr)
	})
	var rules corev1.ConfigMap
	waitFor(t, func() bool {
		err := admin.Get(context.Background(), client.ObjectKey{Namespace: systemNamespace, Name: "tenant-storage-rules"}, &rules)
		return err == nil && rules.Data["openClasses"] == "alpha,zeta"
	})
}

const classAnnotation = "volume.beta.kubernetes.io/storage-class"

// The annotation wins over storageClassName, and the ephemeral volume controller copies it to the claim.
func annotated(class string) func(*corev1.PodSpec) {
	return func(s *corev1.PodSpec) {
		scratch(ptr.To("block"))(s)
		s.Volumes[0].Ephemeral.VolumeClaimTemplate.Annotations = map[string]string{classAnnotation: class}
	}
}

func annotatedClaim(name, class string) *corev1.PersistentVolumeClaim {
	claim := claimOn(name, nil)
	claim.Annotations = map[string]string{classAnnotation: class}
	return claim
}

func TestTenantCannotNameAClosedStorageClassByAnnotation(t *testing.T) {
	admin, eddie, _, carol := startStorageRules(t)
	ctx := context.Background()
	claim := claimOn("template", ptr.To("block"))
	claim.Namespace = ""
	claim.Annotations = map[string]string{classAnnotation: "block-retain"}
	set := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: "set", Namespace: "acme-shop"},
		Spec: appsv1.StatefulSetSpec{
			ServiceName:          "x",
			Selector:             &metav1.LabelSelector{MatchLabels: map[string]string{"app": "set"}},
			Template:             corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "set"}}, Spec: podSpecWith(keep)},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{*claim},
		},
	}
	volume := dataVolumeOn("dv", "storage", "block")
	volume.SetAnnotations(map[string]string{classAnnotation: "block-retain"})
	attempts := map[string]struct {
		actor client.Client
		obj   client.Object
	}{
		"ephemeral volume of a pod": {eddie, plainPod("pod", "acme-shop", annotated("block-retain"))},
		"deployment":                {eddie, deploymentWith("deploy", "acme-shop", annotated("block-retain"))},
		"statefulset template":      {carol, set},
		"claim":                     {carol, annotatedClaim("claim", "block-retain")},
		"datavolume":                {carol, volume},
	}
	for name, attempt := range attempts {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, attempt.actor.Create(ctx, attempt.obj, client.DryRunAll), closedRefusal)
		})
	}

	mustCreate(t, eddie, plainPod("open", "acme-shop", annotated("block")))
	kept := annotatedClaim("kept", "block-retain")
	mustCreate(t, admin, kept)
	kept.Labels = map[string]string{"app": "kept"}
	if err := carol.Update(ctx, kept); err != nil {
		t.Fatalf("update a claim that had the annotation: %v", err)
	}
}

func TestTenantCannotBindADataVolumeToAnExistingVolume(t *testing.T) {
	_, _, _, carol := startStorageRules(t)
	ctx := context.Background()
	for _, field := range []string{"pvc", "storage"} {
		t.Run(field, func(t *testing.T) {
			requireDenied(t, carol.Create(ctx, dataVolumeOn("classless", field, ""), client.DryRunAll), `storage class "" is not open to projects`)
			pinned := dataVolumeOn("pinned", field, "block")
			if err := unstructured.SetNestedField(pinned.Object, "pv-of-another", "spec", field, "volumeName"); err != nil {
				t.Fatal(err)
			}
			requireDenied(t, carol.Create(ctx, pinned, client.DryRunAll), "must not name a PersistentVolume")
			mustCreate(t, carol, dataVolumeOn("open-"+field, field, "block"))
		})
	}
}

func TestSignedInUsersReadVolumeTypesAndNobodyDeletesBlock(t *testing.T) {
	admin, cfg := startEnv(t)
	applyFile(t, admin, manifestPath("86-tenancy", "48-volume-types.yaml"))
	ctx := context.Background()
	named := func(name string) *bedrockstoragev1.VolumeType {
		return &bedrockstoragev1.VolumeType{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	mustCreate(t, admin, named("block"), named("fast"))
	if err := eventuallyForbidden(t, func() error { return admin.Delete(ctx, named("block"), client.DryRunAll) }); err == nil {
		t.Fatal("the type block can be deleted")
	}
	requireDenied(t, admin.Delete(ctx, named("block")), "the volume type block cannot be deleted")
	eve := actingAs(t, cfg, "bedrock:eve")
	var types bedrockstoragev1.VolumeTypeList
	waitFor(t, func() bool { return eve.List(ctx, &types) == nil })
	if len(types.Items) != 2 {
		t.Fatalf("types %+v", types.Items)
	}
	requireDenied(t, eve.Create(ctx, named("own")), `cannot create resource "volumetypes"`)
	requireDenied(t, eve.Delete(ctx, named("fast")), `cannot delete resource "volumetypes"`)
	if err := admin.Delete(ctx, named("fast")); err != nil {
		t.Fatal(err)
	}
}
