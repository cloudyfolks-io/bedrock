package database

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
)

func TestADatabaseComesUpAndIsReady(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()

	if w.phase() != "Ready" || w.reason() != ReasonReady {
		t.Fatalf("phase %s reason %s conditions %+v", w.phase(), w.reason(), w.db.Status.Conditions)
	}
	for _, name := range []string{commonv1.ConditionReady, ConditionEngineReady, ConditionGateReady, ConditionEndpointReady, ConditionBackupHealthy} {
		if meta.FindStatusCondition(w.db.Status.Conditions, name) == nil {
			t.Errorf("condition %s is missing", name)
		}
	}
	for _, name := range []string{commonv1.ConditionReady, ConditionEngineReady, ConditionGateReady, ConditionEndpointReady} {
		if !meta.IsStatusConditionTrue(w.db.Status.Conditions, name) {
			t.Errorf("condition %s is not true", name)
		}
	}
	if len(w.db.Status.Addresses) != 1 || w.db.Status.Addresses[0].IP != "10.100.0.2" || w.db.Status.Addresses[0].Port != 5432 || w.db.Status.CredentialsSecret != "orders-admin" || w.db.Status.ObservedGeneration != w.db.Generation {
		t.Fatalf("status %+v", w.db.Status)
	}
	if !controllerutil.ContainsFinalizer(w.db, Finalizer) || w.db.Annotations[annotationBootstrapped] != "true" || w.db.Annotations[annotationReadyOnce] != "true" {
		t.Fatalf("finalizer or annotations: %v %v", w.db.Finalizers, w.db.Annotations)
	}

	admin := getSecret(t, w.c, w.namespace, "orders-admin")
	if string(admin.Data["username"]) != "dbadmin" || string(admin.Data["host"]) != "10.100.0.2" || string(admin.Data["database"]) != "app" {
		t.Fatalf("admin secret %v", admin.Data)
	}
	if w.engine.count(`ALTER ROLE "dbadmin" WITH NOSUPERUSER CREATEDB CREATEROLE`) != 1 {
		t.Fatalf("the bootstrap did not run once: %v", w.engine.scripts)
	}

	var pods corev1.PodList
	must(t, w.c.List(ctx, &pods, client.InNamespace(w.namespace)))
	var proxies, engineInProject int
	for _, kind := range []string{"Cluster", "ObjectStore", "ScheduledBackup"} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(ClusterGVK.GroupVersion().WithKind(kind + "List"))
		if kind == "ObjectStore" {
			list.SetGroupVersionKind(ObjectStoreGVK.GroupVersion().WithKind("ObjectStoreList"))
		}
		must(t, w.c.List(ctx, list, client.InNamespace(w.namespace)))
		engineInProject += len(list.Items)
	}
	_ = proxies
	if engineInProject != 0 {
		t.Fatal("an engine object is in the project namespace")
	}
	if w.cluster().GetNamespace() != PlatformNamespace {
		t.Fatal("the cluster is not in the platform namespace")
	}
	select {
	case event := <-w.events.Events:
		if !strings.HasPrefix(event, "Normal Ready") {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("no Ready event")
	}
}

func TestEveryEngineObjectCarriesTheLabelsAndNoOwnerReference(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	objects, err := EngineObjects(context.Background(), w.c, *w.db)
	must(t, err)
	kinds := map[string]bool{}
	for _, obj := range objects {
		kinds[obj.GetKind()] = true
		if obj.GetKind() == "Pod" || obj.GetKind() == "PersistentVolumeClaim" {
			continue
		}
		labels := obj.GetLabels()
		if labels[commonv1.LabelKind] != Kind || labels[commonv1.LabelName] != "orders" || labels[commonv1.LabelTenant] != "acme" || labels[commonv1.LabelProject] != "web" || len(obj.GetOwnerReferences()) != 0 {
			t.Errorf("%s %s: labels %v owners %v", obj.GetKind(), obj.GetName(), labels, obj.GetOwnerReferences())
		}
		if !strings.HasPrefix(obj.GetName(), Name(w.db.UID)) {
			t.Errorf("%s %s is not named with the UID", obj.GetKind(), obj.GetName())
		}
	}
	for _, kind := range []string{"Cluster", "ObjectStore", "ScheduledBackup", "Service", "Secret", "Deployment", "Certificate", "NetworkPolicy", "ConfigMap"} {
		if !kinds[kind] {
			t.Errorf("no %s among %v", kind, kinds)
		}
	}
}

func TestTheClusterRendersFromTheClassVersionAndSettings(t *testing.T) {
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) { spec.StorageGi = 20 })
	w.reconcile()
	spec := w.cluster().Object["spec"].(map[string]any)
	if spec["imageName"] != worldPostgresImage || spec["instances"] != int64(1) {
		t.Fatalf("cluster spec %v", spec)
	}
	storage := spec["storage"].(map[string]any)
	if storage["size"] != "20Gi" || storage["storageClass"] != "block" {
		t.Fatalf("storage %v", storage)
	}
	limits := spec["resources"].(map[string]any)["limits"].(map[string]any)
	if limits["cpu"] != "500m" || limits["memory"] != "1024Mi" {
		t.Fatalf("limits %v", limits)
	}
	stores := spec["plugins"].([]any)[0].(map[string]any)["parameters"].(map[string]any)
	if stores["barmanObjectName"] != Name(w.db.UID) {
		t.Fatalf("plugin %v", stores)
	}
}

func TestAHighAvailabilityClassMakesThreeInstances(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	var class databasev1.DatabaseClass
	must(t, w.c.Get(ctx, client.ObjectKey{Name: w.class}, &class))
	class.Spec.HighAvailability = true
	must(t, w.c.Update(ctx, &class))
	w.reconcile()
	if instances, _, _ := unstructured.NestedInt64(w.cluster().Object, "spec", "instances"); instances != 3 {
		t.Fatalf("instances %d", instances)
	}
}

func TestADatabaseWithoutBackupMakesNoBackupObjects(t *testing.T) {
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) { spec.Backup.Enabled = false })
	w.bringUp()
	for _, gvk := range []schemaKind{{ObjectStoreGVK.Group, "ObjectStore"}, {ScheduledBackupGVK.Group, "ScheduledBackup"}} {
		list := &unstructured.UnstructuredList{}
		list.SetGroupVersionKind(ClusterGVK.GroupVersion().WithKind(gvk.kind + "List"))
		list.SetAPIVersion(gvk.group + "/v1")
		must(t, w.c.List(context.Background(), list, client.InNamespace(PlatformNamespace), InstanceSelector(*w.db)))
		if len(list.Items) != 0 {
			t.Errorf("%s objects %d", gvk.kind, len(list.Items))
		}
	}
	if condition := meta.FindStatusCondition(w.db.Status.Conditions, ConditionBackupHealthy); condition == nil || condition.Reason != "BackupDisabled" || w.db.Status.Backup != nil {
		t.Fatalf("backup condition %+v status %+v", condition, w.db.Status.Backup)
	}
	if w.phase() != "Ready" {
		t.Fatalf("phase %s", w.phase())
	}
}

type schemaKind struct{ group, kind string }

func TestTheProxyAndTheGateAreWiredToTheVIP(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	ctx := context.Background()
	var vip corev1.Service
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: VIPName(w.db.UID)}, &vip))
	address := vip.Annotations[annotationKubeVIP]
	if !strings.HasPrefix(address, "10.") || vip.Spec.Type != corev1.ServiceTypeLoadBalancer {
		t.Fatalf("vip service %+v", vip.Annotations)
	}
	var config corev1.ConfigMap
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: w.namespace, Name: EndpointName(*w.db)}, &config))
	if !strings.Contains(config.Data[ConfigFile], "server gate "+address+":5432") {
		t.Fatalf("proxy config %s", config.Data[ConfigFile])
	}
	var gate corev1.ConfigMap
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: GateName(w.db.UID)}, &gate))
	if !strings.Contains(gate.Data[ConfigFile], string(w.db.UID)) || !strings.Contains(gate.Data[ConfigFile], BackendHost(w.db.UID)) {
		t.Fatalf("gate config %s", gate.Data[ConfigFile])
	}
	var group networkv1.SecurityGroup
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: w.namespace, Name: SecurityGroupName(w.db.UID)}, &group))
	if len(group.Spec.Ingress) != 2 || group.Spec.Ingress[1].CIDR != address+"/32" {
		t.Fatalf("security group %+v", group.Spec.Ingress)
	}
}

func TestAnOperatorRestartInTheMiddleOfACreateKeepsTheAddresses(t *testing.T) {
	w := newWorld(t, nil)
	w.reconcile()
	ctx := context.Background()
	var before corev1.Service
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: VIPName(w.db.UID)}, &before))
	address := w.db.Status.Addresses[0].IP

	w.r = w.reconciler()
	w.setClusterStatus("Setting up primary", 0)
	w.reconcile()
	w.r = w.reconciler()
	w.reconcile()
	var services corev1.ServiceList
	must(t, w.c.List(ctx, &services, client.InNamespace(PlatformNamespace), client.MatchingLabels{LabelInstance: Name(w.db.UID)}))
	vips := 0
	for _, service := range services.Items {
		if service.Name == VIPName(w.db.UID) {
			vips++
			if service.Annotations[annotationKubeVIP] != before.Annotations[annotationKubeVIP] {
				t.Fatalf("the gate address moved from %s to %s", before.Annotations[annotationKubeVIP], service.Annotations[annotationKubeVIP])
			}
		}
	}
	if vips != 1 || w.db.Status.Addresses[0].IP != address {
		t.Fatalf("vips %d proxy address %v (was %s)", vips, w.db.Status.Addresses, address)
	}
}

func TestSuspendHibernatesTheClusterAndShowsSuspended(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	ctx := context.Background()
	w.db.Spec.Suspended = true
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if got := w.cluster().GetAnnotations()["cnpg.io/hibernation"]; got != "on" || w.phase() != "Suspended" || w.reason() != ReasonSuspended {
		t.Fatalf("hibernation %q phase %s reason %s", got, w.phase(), w.reason())
	}
	w.db.Spec.Suspended = false
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if got := w.cluster().GetAnnotations()["cnpg.io/hibernation"]; got != "off" || w.phase() != "Ready" {
		t.Fatalf("after resume: hibernation %q phase %s", got, w.phase())
	}
}

func TestADatabaseThatWasReadyBecomesUnhealthyAndWarns(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	for len(w.events.Events) > 0 {
		<-w.events.Events
	}
	w.setClusterStatus("Failing over", 0)
	w.reconcile()
	if w.phase() != "Unhealthy" || w.reason() != ReasonEngineWaiting || meta.IsStatusConditionTrue(w.db.Status.Conditions, ConditionEngineReady) {
		t.Fatalf("phase %s reason %s", w.phase(), w.reason())
	}
	select {
	case event := <-w.events.Events:
		if !strings.HasPrefix(event, "Warning Unhealthy") {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("no Unhealthy event")
	}
	w.setClusterStatus("Cluster in healthy state", 1)
	w.reconcile()
	if w.phase() != "Ready" {
		t.Fatalf("phase after the recovery %s", w.phase())
	}
}

func TestANewDatabaseThatStaysNotReadyFailsAfterTheProvisionTimeout(t *testing.T) {
	w := newWorld(t, nil)
	w.reconcile()
	if w.phase() != "Provisioning" {
		t.Fatalf("phase %s", w.phase())
	}
	w.clock = w.clock.Add(31 * time.Minute)
	w.reconcile()
	if w.phase() != "Failed" || !strings.Contains(meta.FindStatusCondition(w.db.Status.Conditions, commonv1.ConditionReady).Message, "30m0s") {
		t.Fatalf("phase %s %+v", w.phase(), meta.FindStatusCondition(w.db.Status.Conditions, commonv1.ConditionReady))
	}
	select {
	case event := <-w.events.Events:
		if !strings.HasPrefix(event, "Warning Failed") {
			t.Fatalf("event %q", event)
		}
	default:
		t.Fatal("no Failed event")
	}
	w.setClusterStatus("Cluster in healthy state", 1)
	w.setSecurityGroupReady()
	w.reconcile()
	w.setDeploymentReady(PlatformNamespace, GateName(w.db.UID), 1)
	w.setDeploymentReady(w.namespace, EndpointName(*w.db), 1)
	w.reconcile()
	if w.phase() != "Ready" {
		t.Fatalf("a failed database must recover: %s", w.phase())
	}
}

func TestARestoredDatabaseShowsRestoringAndResetsTheAdminPassword(t *testing.T) {
	sourceUID := string(uuid.NewUUID())
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) {
		spec.Restore = &databasev1.DatabaseRestore{SourceUID: sourceUID}
	})
	w.s3.put(sourceUID+"/base/1", 10)
	source := databasev1.Database{ObjectMeta: metav1.ObjectMeta{Name: "imported", Namespace: w.namespace, UID: types.UID(sourceUID)}}
	must(t, EnsureTombstone(context.Background(), w.c, source, testProject("x"), time.Hour, w.clock))
	w.reconcile()
	if w.phase() != "Restoring" {
		t.Fatalf("phase %s reason %s", w.phase(), w.reason())
	}
	if raw, _, _ := unstructured.NestedMap(w.cluster().Object, "spec", "bootstrap"); raw["recovery"] == nil {
		t.Fatalf("bootstrap %v", raw)
	}
	w.setClusterStatus("Cluster in healthy state", 1)
	w.setSecurityGroupReady()
	w.reconcile()
	w.setDeploymentReady(PlatformNamespace, GateName(w.db.UID), 1)
	w.setDeploymentReady(w.namespace, EndpointName(*w.db), 1)
	w.reconcile()
	if w.phase() != "Ready" || w.engine.count(`ALTER ROLE "dbadmin" PASSWORD 'SCRAM-SHA-256$`) != 1 {
		t.Fatalf("phase %s scripts %v", w.phase(), w.engine.scripts)
	}
}

func TestAdminResetFollowsTheDatabaseAnnotation(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	before := string(getSecret(t, w.c, w.namespace, "orders-admin").Data["password"])
	w.db.Annotations[databasev1.AnnotationResetPassword] = "now"
	must(t, w.c.Update(context.Background(), w.db))
	w.reconcile()
	after := string(getSecret(t, w.c, w.namespace, "orders-admin").Data["password"])
	if after == before || w.engine.count(`ALTER ROLE "dbadmin" PASSWORD`) != 1 {
		t.Fatalf("password changed %v scripts %v", after != before, w.engine.scripts)
	}
}

func TestBackupStatusAndHealthComeFromTheBackupObjects(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	ctx := context.Background()
	w.s3.put(string(w.db.UID)+"/base/1", 700)
	w.clock = w.clock.Add(2 * time.Hour)
	started := w.clock.Add(-time.Hour).UTC().Format(time.RFC3339)
	completed := w.clock.Add(-50 * time.Minute).UTC().Format(time.RFC3339)
	backup := backupObject("first-"+nextSequence(), Name(w.db.UID), "completed", started, completed)
	must(t, w.c.Create(ctx, backup))
	backup.Object["status"] = map[string]any{"phase": "completed", "startedAt": started, "stoppedAt": completed}
	must(t, w.c.Status().Update(ctx, backup))
	w.clock = w.clock.Add(11 * time.Minute)
	w.reconcile()
	status := w.db.Status.Backup
	if status == nil || len(status.Items) != 1 || status.LastAt == nil || status.SizeBytes != 700 ||
		status.PITRFrom != nil || status.PITRTo != nil {
		t.Fatalf("backup status %+v", status)
	}
	if condition := meta.FindStatusCondition(w.db.Status.Conditions, ConditionBackupHealthy); condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != "BackupCurrent" {
		t.Fatalf("condition %+v", condition)
	}

	store := &unstructured.Unstructured{}
	store.SetGroupVersionKind(ObjectStoreGVK)
	key := client.ObjectKey{Name: Name(w.db.UID), Namespace: PlatformNamespace}
	must(t, w.c.Get(ctx, key, store))
	store.Object["status"] = map[string]any{"serverRecoveryWindow": map[string]any{
		string(w.db.UID): map[string]any{
			"firstRecoverabilityPoint": completed,
			"lastSuccessfulBackupTime": completed,
		},
	}}
	must(t, w.c.Status().Update(ctx, store))
	w.reconcile()
	status = w.db.Status.Backup
	if status == nil || status.PITRFrom == nil || status.PITRTo == nil ||
		!status.PITRFrom.Time.Equal(mustTime(completed)) || !status.PITRTo.Time.Equal(mustTime(completed)) {
		t.Fatalf("backup recovery bounds %+v", status)
	}

	must(t, w.c.Delete(ctx, backup))
	w.reconcile()
	status = w.db.Status.Backup
	if status == nil || len(status.Items) != 0 || status.LastAt != nil || status.PITRFrom == nil ||
		status.PITRTo == nil || !status.PITRTo.Time.Equal(mustTime(completed)) {
		t.Fatalf("backup status after removing the Backup record %+v", status)
	}

	must(t, w.c.Get(ctx, key, store))
	store.Object["status"] = map[string]any{}
	must(t, w.c.Status().Update(ctx, store))
	w.reconcile()
	status = w.db.Status.Backup
	if status == nil || len(status.Items) != 0 || status.LastAt != nil || status.SizeBytes != 700 ||
		status.PITRFrom != nil || status.PITRTo != nil {
		t.Fatalf("backup status without current bounds %+v", status)
	}
}

func TestAVersionChangeThatIsNoUpgradeTargetIsRefusedAndNothingIsRendered(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	if w.db.Annotations[annotationAppliedVersion] != "17" || w.db.Status.Applied == nil || w.db.Status.Applied.Version != "17" {
		t.Fatalf("annotations %v applied %+v", w.db.Annotations, w.db.Status.Applied)
	}
	w.addVersion(databasev1.DatabaseVersionSpec{Engine: "postgresql", Major: "16", Image: strings.Replace(worldPostgresImage, "17.9", "16.15", 1), Port: 5432, Enabled: true})
	w.db.Spec.Version = "16"
	must(t, w.c.Update(ctx, w.db))
	image, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "imageName")
	w.reconcile()
	if w.reason() != ReasonVersionNotAllowed || w.phase() != "Unhealthy" {
		t.Fatalf("phase %s reason %s", w.phase(), w.reason())
	}
	if after, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "imageName"); after != image {
		t.Fatal("the image changed")
	}
}

func TestAClassChangeThatFlipsHighAvailabilityIsRefused(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	ha := &databasev1.DatabaseClass{ObjectMeta: metav1.ObjectMeta{Name: w.class + "-ha"}, Spec: databasev1.DatabaseClassSpec{CPU: resource.MustParse("500m"), Memory: resource.MustParse("1Gi"), MinStorageGi: 5, MaxStorageGi: 100, HighAvailability: true, Enabled: true}}
	create(t, w.c, ha)
	w.db.Spec.Class = ha.Name
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if w.reason() != ReasonClassChangeNotSupported {
		t.Fatalf("reason %s", w.reason())
	}
	if instances, _, _ := unstructured.NestedInt64(w.cluster().Object, "spec", "instances"); instances != 1 {
		t.Fatalf("instances %d", instances)
	}
	same := &databasev1.DatabaseClass{ObjectMeta: metav1.ObjectMeta{Name: w.class + "-big"}, Spec: databasev1.DatabaseClassSpec{CPU: resource.MustParse("1"), Memory: resource.MustParse("2Gi"), MinStorageGi: 5, MaxStorageGi: 100, Enabled: true}}
	create(t, w.c, same)
	w.db.Spec.Class = same.Name
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if w.reason() == ReasonClassChangeNotSupported {
		t.Fatal("a class with the same highAvailability was refused")
	}
}

func TestStorageGrowthStaysInsideTheClassRange(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	size := func() string {
		value, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "storage", "size")
		return value
	}
	w.db.Spec.StorageGi = 50
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if size() != "50Gi" {
		t.Fatalf("growth inside the range was not applied: %s", size())
	}
	w.db.Spec.StorageGi = 101
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if w.reason() != ReasonStorageOutOfRange || size() != "50Gi" {
		t.Fatalf("reason %s size %s", w.reason(), size())
	}
}

func TestAForeignSecurityGroupOfTheDatabaseNameIsLeftAlone(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.reconcile()
	must(t, w.c.Delete(ctx, &networkv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: SecurityGroupName(w.db.UID), Namespace: w.namespace}}))
	foreign := &networkv1.SecurityGroup{ObjectMeta: metav1.ObjectMeta{Name: SecurityGroupName(w.db.UID), Namespace: w.namespace}, Spec: networkv1.SecurityGroupSpec{Egress: []networkv1.SecurityGroupRule{{Protocol: "all", CIDR: "10.9.0.0/16"}}}}
	create(t, w.c, foreign)
	w.reconcile()
	if w.reason() != ReasonNameTaken {
		t.Fatalf("reason %s", w.reason())
	}
	var stored networkv1.SecurityGroup
	must(t, w.c.Get(ctx, client.ObjectKeyFromObject(foreign), &stored))
	if len(stored.Spec.Ingress) != 0 || stored.Spec.Egress[0].CIDR != "10.9.0.0/16" || len(stored.OwnerReferences) != 0 {
		t.Fatalf("the foreign group was changed: %+v", stored.Spec)
	}
}

func TestAnExistingVIPServiceWithoutTheAnnotationIsAdoptedOrReported(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	mine, _ := VIPService(*w.db, Project{Namespace: w.namespace, Tenant: "acme", Name: "web"}, "10.1.1.1", "", 5432)
	unstructured.RemoveNestedField(mine.Object, "metadata", "annotations")
	must(t, w.c.Create(ctx, mine))
	w.reconcile()
	var service corev1.Service
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: VIPName(w.db.UID)}, &service))
	if service.Annotations[annotationKubeVIP] == "" {
		t.Fatal("the VIP Service of the database was not adopted")
	}
	must(t, w.c.Delete(ctx, &service))
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: VIPName(w.db.UID), Namespace: PlatformNamespace}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 80}}}}
	create(t, w.c, foreign)
	w.reconcile()
	if w.reason() != ReasonNameTaken {
		t.Fatalf("reason %s", w.reason())
	}
}
