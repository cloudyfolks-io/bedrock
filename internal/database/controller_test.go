package database

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
)

func newSpec() databasev1.DatabaseSpec {
	return databasev1.DatabaseSpec{
		Engine: databasev1.DatabaseEnginePostgreSQL, Version: "17", Class: "small", StorageGi: 10,
		Backup: databasev1.DatabaseBackupSpec{Enabled: true},
	}
}

func mustQuantity(value string) resource.Quantity { return resource.MustParse(value) }

func newDatabase(t testing.TB, c client.Client, namespace, name string, edit func(*databasev1.DatabaseSpec)) *databasev1.Database {
	t.Helper()
	db := &databasev1.Database{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: newSpec()}
	if edit != nil {
		edit(&db.Spec)
	}
	create(t, c, db)
	return db
}

func reconcileOnce(t testing.TB, c client.Client, db *databasev1.Database) ctrl.Result {
	t.Helper()
	result, err := (&Reconciler{Client: c, Live: c}).Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(db)})
	must(t, err)
	return result
}

func readyReason(t testing.TB, c client.Client, db *databasev1.Database) string {
	t.Helper()
	var current databasev1.Database
	must(t, c.Get(context.Background(), client.ObjectKeyFromObject(db), &current))
	ready := meta.FindStatusCondition(current.Status.Conditions, commonv1.ConditionReady)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.Message == "" {
		t.Fatalf("ready condition %+v", ready)
	}
	return ready.Reason
}

func TestDatabaseShowsDatabaseDisabledWhileTheSettingIsOff(t *testing.T) {
	c := startEnv(t)
	setSetting(t, c, "database.enabled", "false")
	setAddon(t, c, "cnpg", true)
	db := newDatabase(t, c, projectNamespace(t, c), "orders", nil)
	reconcileOnce(t, c, db)
	if reason := readyReason(t, c, db); reason != ReasonDatabaseDisabled {
		t.Fatalf("reason %s", reason)
	}
	var current databasev1.Database
	must(t, c.Get(context.Background(), client.ObjectKeyFromObject(db), &current))
	if controllerutil.ContainsFinalizer(&current, Finalizer) {
		t.Fatal("a disabled database got a finalizer")
	}
}

func TestDatabaseShowsEngineNotAvailableWithoutTheAddon(t *testing.T) {
	c := startEnv(t)
	setSetting(t, c, "database.enabled", "true")
	namespace := projectNamespace(t, c)
	db := newDatabase(t, c, namespace, "orders", nil)
	reconcileOnce(t, c, db)
	if reason := readyReason(t, c, db); reason != ReasonEngineNotAvailable {
		t.Fatalf("no addon: reason %s", reason)
	}
	setAddon(t, c, "cnpg", false)
	reconcileOnce(t, c, db)
	if reason := readyReason(t, c, db); reason != ReasonEngineNotAvailable {
		t.Fatalf("addon off: reason %s", reason)
	}
}

func TestDatabaseOfAnotherEngineShowsEngineNotAvailable(t *testing.T) {
	c := startEnv(t)
	setSetting(t, c, "database.enabled", "true")
	setAddon(t, c, "cnpg", true)
	db := newDatabase(t, c, projectNamespace(t, c), "cache", func(spec *databasev1.DatabaseSpec) {
		spec.Engine = databasev1.DatabaseEngineMySQL
	})
	reconcileOnce(t, c, db)
	if reason := readyReason(t, c, db); reason != ReasonEngineNotAvailable {
		t.Fatalf("reason %s", reason)
	}
}

func TestDatabaseOutsideAProjectShowsNotInProject(t *testing.T) {
	c := startEnv(t)
	setSetting(t, c, "database.enabled", "true")
	setAddon(t, c, "cnpg", true)
	namespace := "plain-" + nextSequence()
	create(t, c, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	db := newDatabase(t, c, namespace, "orders", nil)
	reconcileOnce(t, c, db)
	if reason := readyReason(t, c, db); reason != ReasonNotInProject {
		t.Fatalf("reason %s", reason)
	}
}

func TestDeleteRemovesTheEngineObjectsLeavesTheTombstoneThenReleasesTheFinalizer(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	if w.engineObjects() == 0 {
		t.Fatal("no engine object to delete")
	}
	other := engineSecret("other-"+nextSequence(), "someone-else", "other", w.namespace, "other-uid")
	create(t, w.c, other)

	must(t, w.c.Delete(ctx, w.db))
	first, err := w.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.db)})
	must(t, err)
	if first.RequeueAfter == 0 {
		t.Fatal("the first delete step must wait for the objects to go")
	}
	if w.engineObjects() != 0 {
		t.Fatal("an engine object of the database stayed")
	}
	tombstone, found := getTombstone(w.c, w.db)
	if !found || tombstone.Annotations[AnnotationDeleteAfter] == "" || tombstone.Data["namespace"] != w.namespace {
		t.Fatalf("tombstone %v", tombstone)
	}
	if !exists(w.c, other) {
		t.Fatal("the delete removed an object of another database")
	}
	second, err := w.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.db)})
	must(t, err)
	if second.RequeueAfter != 0 {
		t.Fatalf("requeue %v", second.RequeueAfter)
	}
	eventually(t, "the database to go away", func() bool { return !exists(w.c, w.db) })
}

func TestDeleteWithoutTheFinalizerNeedsNoWork(t *testing.T) {
	c := startEnv(t)
	setSetting(t, c, "database.enabled", "false")
	db := newDatabase(t, c, projectNamespace(t, c), "orders", nil)
	must(t, c.Delete(context.Background(), db))
	reconcileOnce(t, c, db)
	eventually(t, "the database to go away", func() bool { return !exists(c, db) })
}

func TestDeleteRemovesTheKeySecretsOfBothCertificatesAndLeavesForeignOnes(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	labels := map[string]string{LabelInstance: Name(w.db.UID), LabelManagedBy: ManagedBy}
	server := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ServerSecretName(w.db.UID), Namespace: PlatformNamespace, Labels: labels}}
	client1 := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: EndpointName(*w.db), Namespace: w.namespace, Labels: labels}}
	foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "orders-other", Namespace: w.namespace}}
	for _, secret := range []*corev1.Secret{server, client1, foreign} {
		create(t, w.c, secret)
	}
	must(t, w.c.Delete(ctx, w.db))
	for i := 0; i < 2; i++ {
		_, err := w.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.db)})
		must(t, err)
	}
	if exists(w.c, server) || exists(w.c, client1) {
		t.Fatal("a key Secret of the database stayed")
	}
	if !exists(w.c, foreign) {
		t.Fatal("the delete removed a Secret of the tenant")
	}
}

func TestDeleteDoesNotTakeASecretOfTheProxyNameThatTheDatabaseDoesNotOwn(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	taken := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: EndpointName(*w.db), Namespace: w.namespace}}
	create(t, w.c, taken)
	must(t, DeleteProxySecret(ctx, w.c, *w.db))
	if !exists(w.c, taken) {
		t.Fatal("a Secret without the instance label was deleted")
	}
}

func TestDeleteRemovesTheSecretsAnEngineOperatorMadeAndLeavesOtherDatabases(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	operatorLabels := func(uid types.UID) map[string]string {
		return map[string]string{LabelInstance: Name(uid), LabelManagedBy: "percona-server-mysql-operator"}
	}
	root := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: Name(w.db.UID) + "-psuser-root", Namespace: PlatformNamespace, Labels: operatorLabels(w.db.UID)}}
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "db-other-psuser-root", Namespace: PlatformNamespace, Labels: operatorLabels("other")}}
	for _, secret := range []*corev1.Secret{root, other} {
		create(t, w.c, secret)
	}
	must(t, w.c.Delete(ctx, w.db))
	for i := 0; i < 2; i++ {
		_, err := w.r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.db)})
		must(t, err)
	}
	if exists(w.c, root) {
		t.Fatal("the root secret of the operator outlived the database")
	}
	if !exists(w.c, other) {
		t.Fatal("the delete removed a secret of another database")
	}
}

func TestDeleteRetiresAPodTheMySQLOperatorOrphanedAndWaitsForItsClaim(t *testing.T) {
	w := newWorld(t, nil)
	ctx := context.Background()
	w.bringUp()
	labels := func(uid types.UID) map[string]string {
		return map[string]string{LabelInstance: Name(uid), LabelManagedBy: "percona-server-mysql-operator"}
	}
	pod := func(name string, uid types.UID) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: PlatformNamespace, Labels: labels(uid)},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "mysql", Image: "mysql", Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			}}}},
		}
	}
	orphan := pod(Name(w.db.UID)+"-mysql-0", w.db.UID)
	controlled := pod(Name(w.db.UID)+"-backup", w.db.UID)
	isController := true
	controlled.OwnerReferences = []metav1.OwnerReference{{APIVersion: "batch/v1", Kind: "Job", Name: "backup", UID: "job-uid", Controller: &isController}}
	referenced := pod(Name(w.db.UID)+"-referenced", w.db.UID)
	referenced.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "holder", UID: "holder-uid"}}
	foreign := pod("db-other-"+nextSequence()+"-mysql-0", types.UID("other-"+nextSequence()))
	t.Cleanup(func() { _ = w.c.Delete(context.Background(), foreign) })
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "datadir-" + orphan.Name, Namespace: PlatformNamespace, Labels: labels(w.db.UID), Finalizers: []string{"kubernetes.io/pvc-protection"}},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("8Gi")}},
		},
	}
	// A claim nobody marked for deletion, as a CR without delete-mysql-pvc leaves.
	stranded := claim.DeepCopy()
	stranded.Name, stranded.Finalizers = "datadir-"+Name(w.db.UID)+"-mysql-1", nil
	for _, obj := range []client.Object{orphan, controlled, referenced, foreign, claim, stranded} {
		create(t, w.c, obj)
	}
	// The operator's delete-mysql-pvc finalizer already deleted the claim; the
	// running pod keeps it terminating.
	must(t, w.c.Delete(ctx, claim))

	must(t, w.c.Delete(ctx, w.db))
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(w.db)}
	for i := 0; i < 2; i++ {
		result, err := w.r.Reconcile(ctx, request)
		must(t, err)
		if result.RequeueAfter == 0 {
			t.Fatalf("reconcile %d released the database while its pod and claim remained", i)
		}
	}
	eventually(t, "the orphaned engine pod to go away", func() bool { return !exists(w.c, orphan) })
	// Envtest admission adds pvc-protection but runs no controller to remove it.
	eventually(t, "the stranded claim to be deleted", func() bool {
		return !exists(w.c, stranded) || !stranded.DeletionTimestamp.IsZero()
	})
	if !exists(w.c, controlled) || !controlled.DeletionTimestamp.IsZero() {
		t.Fatal("the delete removed a pod that its controller still owns")
	}
	if !exists(w.c, referenced) || !referenced.DeletionTimestamp.IsZero() {
		t.Fatal("the delete removed a pod that still has an owner")
	}
	if !exists(w.c, foreign) || !foreign.DeletionTimestamp.IsZero() {
		t.Fatal("the delete removed a pod of another database")
	}
	if !exists(w.c, w.db) {
		t.Fatal("the database went away while its claim and an owned pod remained")
	}

	// The garbage collector and the PVC protection controller finish their work.
	must(t, w.c.Delete(ctx, controlled))
	must(t, w.c.Delete(ctx, referenced))
	eventually(t, "the owned pods to go away", func() bool { return !exists(w.c, controlled) && !exists(w.c, referenced) })
	for _, held := range []*corev1.PersistentVolumeClaim{claim, stranded} {
		if exists(w.c, held) {
			held.Finalizers = nil
			must(t, w.c.Update(ctx, held))
		}
		eventually(t, "the claims to go away", func() bool { return !exists(w.c, held) })
	}

	result, err := w.r.Reconcile(ctx, request)
	must(t, err)
	if result.RequeueAfter != 0 {
		t.Fatalf("requeue %v after the pod and claim went away", result.RequeueAfter)
	}
	eventually(t, "the database to go away", func() bool { return !exists(w.c, w.db) })
	if !exists(w.c, foreign) {
		t.Fatal("the delete removed a pod of another database")
	}
}
