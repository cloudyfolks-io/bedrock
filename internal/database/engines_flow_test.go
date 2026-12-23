package database

import (
	"context"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/database/mysql"
)

const (
	valkeyImageOld = "docker.io/valkey/valkey:9.0.6@sha256:63346cb24a61221e76bdf41acce99b3968a9fa83d8122144deab45394b27b4f2"
	valkeyImageNew = "docker.io/valkey/valkey:9.0.7@sha256:73346cb24a61221e76bdf41acce99b3968a9fa83d8122144deab45394b27b4f2"
	exporterImage  = "docker.io/oliver006/redis_exporter:v1.94.0@sha256:0842ef7110e62b40bbde2d5c11f38c6fbd99f7100c75e3866637c1b335a1eff7"
	mysqlImage     = "docker.io/percona/percona-server:8.4.10-10.1@sha256:01cf1439241e11c5d49312db1b18ee01a5947869c1a1dec18417d88ffaeb5717"
	haproxyPercona = "docker.io/percona/haproxy:2.8.18-1@sha256:726b65930d86f7342eb6bce97a38b9af934c935345e4524afda6b65c2b3213b3"
)

func (w *world) addVersion(spec databasev1.DatabaseVersionSpec) {
	w.t.Helper()
	version := &databasev1.DatabaseVersion{ObjectMeta: metav1.ObjectMeta{Name: spec.Engine + "-" + spec.Major}, Spec: spec}
	if err := w.c.Create(context.Background(), version); err != nil && !apierrors.IsAlreadyExists(err) {
		w.t.Fatal(err)
	}
}

func valkeyWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) {
		spec.Engine, spec.Version, spec.Backup.Enabled = databasev1.DatabaseEngineValkey, "9.0", false
	})
	w.addVersion(databasev1.DatabaseVersionSpec{Engine: "valkey", Major: "9.0", Image: valkeyImageOld, Port: 6379, Enabled: true, Companions: map[string]string{"exporter": exporterImage}})
	return w
}

func (w *world) valkeyDeployment() appsv1.Deployment {
	w.t.Helper()
	var deployment appsv1.Deployment
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Namespace: PlatformNamespace, Name: Name(w.db.UID)}, &deployment))
	return deployment
}

func (w *world) bringUpValkey() {
	w.t.Helper()
	w.reconcile()
	w.setDeploymentReady(PlatformNamespace, Name(w.db.UID), 1)
	w.setSecurityGroupReady()
	w.reconcile()
	w.setDeploymentReady(PlatformNamespace, GateName(w.db.UID), 1)
	w.setDeploymentReady(w.namespace, EndpointName(*w.db), 1)
	w.reconcile()
}

func TestAValkeyDatabaseComesUpAndRecordsWhatItApplied(t *testing.T) {
	w := valkeyWorld(t)
	w.bringUpValkey()
	if w.phase() != "Ready" {
		t.Fatalf("phase %s reason %s", w.phase(), w.reason())
	}
	if got := w.valkeyDeployment().Spec.Template.Spec.Containers[1].Image; got != exporterImage {
		t.Errorf("exporter image %s", got)
	}
	if w.db.Status.Image != valkeyImageOld || w.db.Status.Applied == nil || w.db.Status.Applied.Version != "9.0" || w.db.Status.Instances != 1 {
		t.Fatalf("status image %q applied %+v instances %d", w.db.Status.Image, w.db.Status.Applied, w.db.Status.Instances)
	}
	if w.engine.count("INFO") == 0 {
		t.Error("the stats were not sampled")
	}
}

func TestSuspendScalesValkeyTheGateAndTheProxyToZero(t *testing.T) {
	w := valkeyWorld(t)
	w.bringUpValkey()
	ctx := context.Background()
	w.db.Spec.Suspended = true
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	var gate, proxy appsv1.Deployment
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: PlatformNamespace, Name: GateName(w.db.UID)}, &gate))
	must(t, w.c.Get(ctx, client.ObjectKey{Namespace: w.namespace, Name: EndpointName(*w.db)}, &proxy))
	if *w.valkeyDeployment().Spec.Replicas != 0 || *gate.Spec.Replicas != 0 || *proxy.Spec.Replicas != 0 || w.phase() != "Suspended" {
		t.Fatalf("replicas %d %d %d phase %s", *w.valkeyDeployment().Spec.Replicas, *gate.Spec.Replicas, *proxy.Spec.Replicas, w.phase())
	}
	w.db.Spec.Suspended = false
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	if *w.valkeyDeployment().Spec.Replicas != 1 {
		t.Fatal("resume did not scale the engine back")
	}
}

func TestACatalogChangeDoesNotRollAValkeyDatabaseButTheRefreshDoes(t *testing.T) {
	w := valkeyWorld(t)
	w.bringUpValkey()
	ctx := context.Background()
	var version databasev1.DatabaseVersion
	must(t, w.c.Get(ctx, client.ObjectKey{Name: "valkey-9.0"}, &version))
	version.Spec.Image = valkeyImageNew
	must(t, w.c.Update(ctx, &version))
	w.reconcile()
	if got := w.valkeyDeployment().Spec.Template.Spec.Containers[0].Image; got != valkeyImageOld {
		t.Fatalf("a catalog change rolled the database to %s", got)
	}
	w.db.Annotations = map[string]string{databasev1.AnnotationRestart: "t1", databasev1.AnnotationRefreshImage: "true"}
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	deployment := w.valkeyDeployment()
	if deployment.Spec.Template.Spec.Containers[0].Image != valkeyImageNew || deployment.Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"] != "t1" {
		t.Fatalf("refresh: image %s annotations %v", deployment.Spec.Template.Spec.Containers[0].Image, deployment.Spec.Template.Annotations)
	}
	w.reconcile()
	if w.db.Status.Image != valkeyImageNew || w.db.Status.Applied.RestartToken != "t1" {
		t.Fatalf("status image %s applied %+v", w.db.Status.Image, w.db.Status.Applied)
	}
	w.reconcile()
	if got := w.valkeyDeployment().Spec.Template.Annotations["kubectl.kubernetes.io/restartedAt"]; got != "t1" {
		t.Fatalf("a second reconcile restarted again: %s", got)
	}
}

func TestAnUpgradeWaitsForOneFreshBackup(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	ctx := context.Background()
	var current databasev1.DatabaseVersion
	must(t, w.c.Get(ctx, client.ObjectKey{Name: "postgresql-17"}, &current))
	current.Spec.UpgradeTo = []string{"18"}
	must(t, w.c.Update(ctx, &current))
	w.addVersion(databasev1.DatabaseVersionSpec{Engine: "postgresql", Major: "18", Image: strings.Replace(worldPostgresImage, "17.9", "18.6", 1), Port: 5432, Enabled: true})
	w.db.Spec.Version = "18"
	must(t, w.c.Update(ctx, w.db))
	w.reconcile()
	w.reconcile()
	if w.phase() != "Upgrading" || w.reason() != ReasonBackupRequired {
		t.Fatalf("phase %s reason %s", w.phase(), w.reason())
	}
	pre := 0
	backups, err := ListBackups(ctx, w.c, *w.db)
	must(t, err)
	for _, backup := range backups {
		if strings.Contains(backup.GetName(), "-pre-") {
			pre++
			must(t, unstructured.SetNestedField(backup.Object, "completed", "status", "phase"))
			must(t, unstructured.SetNestedField(backup.Object, w.clock.UTC().Format(time.RFC3339), "status", "stoppedAt"))
			must(t, w.c.Status().Update(ctx, backup))
		}
	}
	if pre != 1 {
		t.Fatalf("%d pre-upgrade backups", pre)
	}
	w.reconcile()
	image, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "imageName")
	if !strings.Contains(image, ":18.6") || w.phase() != "Upgrading" || w.db.Status.Image != image {
		t.Fatalf("image %s phase %s status image %s", image, w.phase(), w.db.Status.Image)
	}
}

func (w *world) mysqlCluster() *unstructured.Unstructured {
	w.t.Helper()
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(mysql.ClusterGVK)
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Namespace: PlatformNamespace, Name: Name(w.db.UID)}, cluster))
	return cluster
}

func (w *world) setMySQLReady() {
	w.t.Helper()
	cluster := w.mysqlCluster()
	must(w.t, unstructured.SetNestedField(cluster.Object, "ready", "status", "state"))
	must(w.t, unstructured.SetNestedField(cluster.Object, int64(1), "status", "mysql", "ready"))
	must(w.t, w.c.Status().Update(context.Background(), cluster))
}

func TestAMySQLDatabaseComesUpThroughThePerconaCluster(t *testing.T) {
	w := mysqlWorld(t, "single")
	w.reconcile()
	cluster := w.mysqlCluster()
	if image, _, _ := unstructured.NestedString(cluster.Object, "spec", "mysql", "image"); image != mysqlImage {
		t.Fatalf("mysql image %q", image)
	}
	w.setMySQLReady()
	w.setSecurityGroupReady()
	w.reconcile()
	w.setDeploymentReady(PlatformNamespace, GateName(w.db.UID), 1)
	w.setDeploymentReady(w.namespace, EndpointName(*w.db), 1)
	w.reconcile()
	if w.phase() != "Ready" || w.db.Status.Instances != 1 {
		t.Fatalf("phase %s reason %s instances %d", w.phase(), w.reason(), w.db.Status.Instances)
	}
	if w.engine.count("CREATE USER IF NOT EXISTS 'dbadmin'") == 0 {
		t.Error("the MySQL bootstrap did not run")
	}
	secret := getSecret(t, w.c, w.namespace, AdminCopyName(*w.db))
	if !strings.HasPrefix(string(secret.Data["uri"]), "mysql://dbadmin:") || string(secret.Data["database"]) != "app" {
		t.Fatalf("admin copy %v", secret.Data)
	}
}

func TestExistingMySQLKeepsTheDefaultRuntime(t *testing.T) {
	w := mysqlWorld(t, "single")
	w.reconcile()
	class := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "mysql-runtime-existing"}, Handler: "test-runtime"}
	create(t, w.c, class)
	t.Cleanup(func() { _ = w.c.Delete(context.Background(), class) })
	setSetting(t, w.c, keyMySQLRuntime, class.Name)
	w.reconcile()
	if name, found, err := unstructured.NestedString(w.mysqlCluster().Object, "spec", "mysql", "runtimeClassName"); found || err != nil {
		t.Fatalf("the existing cluster changed from the default runtime to %q with error %v", name, err)
	}
	if w.reason() == ReasonRuntimeUnavailable {
		t.Fatal("the setting blocked an existing cluster")
	}
}

func TestNewMySQLRequiresAndKeepsTheConfiguredRuntime(t *testing.T) {
	w := mysqlWorld(t, "single")
	class := &nodev1.RuntimeClass{
		ObjectMeta: metav1.ObjectMeta{Name: "mysql-runtime-provision"},
		Handler:    "test-runtime",
		Overhead: &nodev1.Overhead{PodFixed: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse("250m"),
			corev1.ResourceMemory: resource.MustParse("512Mi"),
		}},
	}
	setSetting(t, w.c, keyMySQLRuntime, class.Name)
	w.reconcile()
	requireRefusal(t, w, ReasonRuntimeUnavailable)
	if exists(w.c, secretKey(PlatformNamespace, Suffixed(w.db.UID, SecretApp))) {
		t.Fatal("the engine secrets were made before the RuntimeClass check")
	}
	create(t, w.c, class)
	t.Cleanup(func() { _ = w.c.Delete(context.Background(), class) })
	setQuotaStatus(t, w.c, "800m", "0", "400Gi", "0")
	w.reconcile()
	requireRefusal(t, w, ReasonCapacityExceeded)
	setQuotaStatus(t, w.c, "100", "0", "400Gi", "0")
	w.reconcile()
	want := class.Name
	got, _, err := unstructured.NestedString(w.mysqlCluster().Object, "spec", "mysql", "runtimeClassName")
	if got != want || err != nil {
		t.Fatalf("new MySQL RuntimeClass %q, want %q with no error, got %v", got, want, err)
	}
	must(t, w.c.Delete(context.Background(), class))
	for _, setting := range []string{"mysql-runtime-other", ""} {
		setSetting(t, w.c, keyMySQLRuntime, setting)
		w.reconcile()
		got, _, err := unstructured.NestedString(w.mysqlCluster().Object, "spec", "mysql", "runtimeClassName")
		if got != want || err != nil || w.reason() == ReasonRuntimeUnavailable {
			t.Fatalf("setting %q left runtime %q, reason %s and error %v, want runtime %q without a refusal", setting, got, w.reason(), err, want)
		}
	}
}

func TestMySQLRuntimeDoesNotOverwriteAConcurrentWrite(t *testing.T) {
	w := mysqlWorld(t, "single")
	ctx := context.Background()
	class := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "mysql-runtime-concurrent"}, Handler: "test-runtime"}
	create(t, w.c, class)
	t.Cleanup(func() { _ = w.c.Delete(ctx, class) })
	setSetting(t, w.c, keyMySQLRuntime, class.Name)
	cfg, err := LoadConfig(ctx, w.c)
	must(t, err)
	project, _, err := ProjectOf(ctx, w.c, w.namespace)
	must(t, err)
	pending := &flow{cfg: cfg, db: w.db, project: project}
	refused, err := w.r.prepare(ctx, pending)
	must(t, err)
	if refused != nil {
		t.Fatalf("prepare refused the new cluster %+v", refused)
	}
	setSetting(t, w.c, keyMySQLRuntime, "")
	w.reconcile()
	if err := w.r.applyEngine(ctx, pending); !apierrors.IsAlreadyExists(err) {
		t.Fatalf("the stale create returned %v, want AlreadyExists", err)
	}
	pending = &flow{cfg: cfg, db: w.db, project: project}
	refused, err = w.r.prepare(ctx, pending)
	must(t, err)
	if refused != nil {
		t.Fatalf("prepare refused the existing cluster %+v", refused)
	}
	cluster := w.mysqlCluster()
	must(t, unstructured.SetNestedField(cluster.Object, class.Name, "spec", "mysql", "runtimeClassName"))
	must(t, w.c.Update(ctx, cluster))
	if err := w.r.applyEngine(ctx, pending); !apierrors.IsConflict(err) {
		t.Fatalf("the stale update returned %v, want Conflict", err)
	}
	w.reconcile()
	if name, _, err := unstructured.NestedString(w.mysqlCluster().Object, "spec", "mysql", "runtimeClassName"); name != class.Name || err != nil {
		t.Fatalf("reconcile left runtime %q with error %v, want %q", name, err, class.Name)
	}
}

func TestValkeyAndMySQLUsersGoThroughTheirOwnEngineScripts(t *testing.T) {
	c := startEnv(t)
	cases := []struct {
		kind, fragment string
		edit           func(*databasev1.DatabaseUser)
	}{
		{databasev1.DatabaseEngineMySQL, "CREATE USER 'alice'", nil},
		{databasev1.DatabaseEngineValkey, "~orders:*", func(user *databasev1.DatabaseUser) { user.Spec.KeyPrefix = "orders:" }},
	}
	for _, tc := range cases {
		engine := &fakeEngine{}
		db := readyEngineDatabase(t, c, tc.kind)
		user := newUser(t, c, db, "alice", tc.edit)
		reconcileUserOf(t, c, engine, tc.kind, user)
		reloadUser(t, c, user)
		if reason, _ := readyReasonOf(user.Status.Conditions); reason != ReasonReady || engine.occurrences(tc.fragment) == 0 {
			t.Fatalf("%s: reason %s scripts %v", tc.kind, reason, engine.scripts)
		}
		secret := getSecret(t, c, db.Namespace, "alice-db")
		if scheme := map[string]string{databasev1.DatabaseEngineMySQL: "mysql://", databasev1.DatabaseEngineValkey: "redis://"}[tc.kind]; !strings.HasPrefix(string(secret.Data["uri"]), scheme) {
			t.Fatalf("%s: uri %s", tc.kind, secret.Data["uri"])
		}
	}
}

func TestValkeyUsersAndSchemasAreRefusedWhenInvalid(t *testing.T) {
	c, engine := startEnv(t), &fakeEngine{}
	db := readyEngineDatabase(t, c, databasev1.DatabaseEngineValkey)
	user := newUser(t, c, db, "bob", func(user *databasev1.DatabaseUser) {
		user.Spec.Grants = []databasev1.DatabaseGrant{{Database: "other", Level: "readonly"}}
	})
	reconcileUserOf(t, c, engine, databasev1.DatabaseEngineValkey, user)
	reloadUser(t, c, user)
	if reason, _ := readyReasonOf(user.Status.Conditions); reason != ReasonInvalidSpec && reason != ReasonGrantDatabaseNotFound {
		t.Fatalf("reason %s", reason)
	}
	reserved := newUser(t, c, db, "svc", func(user *databasev1.DatabaseUser) { user.Spec.Username = "dbadmin" })
	reconcileUserOf(t, c, engine, databasev1.DatabaseEngineValkey, reserved)
	reloadUser(t, c, reserved)
	if reason, _ := readyReasonOf(reserved.Status.Conditions); reason != ReasonInvalidSpec || len(engine.scripts) != 0 {
		t.Fatalf("reserved name: reason %s scripts %v", reason, engine.scripts)
	}
	schema := &databasev1.DatabaseSchema{ObjectMeta: metav1.ObjectMeta{Name: "reports", Namespace: db.Namespace}, Spec: databasev1.DatabaseSchemaSpec{DatabaseRef: db.Name}}
	create(t, c, schema)
	_, err := (&SchemaReconciler{Client: c, Engine: engine.factoryOf(databasev1.DatabaseEngineValkey)}).Reconcile(context.Background(), requestOf(schema))
	must(t, err)
	must(t, c.Get(context.Background(), client.ObjectKeyFromObject(schema), schema))
	if reason, _ := readyReasonOf(schema.Status.Conditions); reason != ReasonUnsupportedForEngine {
		t.Fatalf("schema reason %s", reason)
	}
}

func (f *fakeEngine) factoryOf(kind string) EngineFactory {
	return func(context.Context, databasev1.Database) (Engine, error) {
		return Engine{Kind: kind, Run: f.run, Timeout: 2 * time.Minute}, nil
	}
}

func readyEngineDatabase(t *testing.T, c client.Client, kind string) *databasev1.Database {
	t.Helper()
	namespace := projectNamespace(t, c)
	spec := newSpec()
	spec.Engine = kind
	if kind == databasev1.DatabaseEngineValkey {
		spec.Backup.Enabled = false
	}
	db := &databasev1.Database{ObjectMeta: metav1.ObjectMeta{Name: "orders", Namespace: namespace}, Spec: spec}
	create(t, c, db)
	markEngineReady(t, c, db, true)
	return db
}

func reconcileUserOf(t *testing.T, c client.Client, engine *fakeEngine, kind string, user *databasev1.DatabaseUser) {
	t.Helper()
	_, err := (&UserReconciler{Client: c, Engine: engine.factoryOf(kind)}).Reconcile(context.Background(), requestOf(user))
	must(t, err)
}

func requestOf(object client.Object) ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKeyFromObject(object)}
}

func (w *world) mysqlRestore() (*unstructured.Unstructured, bool) {
	w.t.Helper()
	restore := &unstructured.Unstructured{}
	restore.SetGroupVersionKind(mysql.RestoreGVK)
	err := w.c.Get(context.Background(), client.ObjectKey{Namespace: PlatformNamespace, Name: mysql.RestoreName(Name(w.db.UID))}, restore)
	if client.IgnoreNotFound(err) != nil {
		w.t.Fatal(err)
	}
	return restore, err == nil
}

func restoringMySQLWorld(t *testing.T, source string) *world {
	t.Helper()
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) {
		spec.Engine, spec.Version = databasev1.DatabaseEngineMySQL, "8.4"
		spec.Restore = &databasev1.DatabaseRestore{SourceUID: source}
	})
	setAddon(t, w.c, "percona-ps", true)
	w.addVersion(databasev1.DatabaseVersionSpec{Engine: "mysql", Major: "8.4", Image: mysqlImage, Port: 3306, Enabled: true, Companions: map[string]string{"haproxy": haproxyPercona}})
	w.s3.put(source+"/db-"+source+"-2026-11-04-15:14:24-full/xtrabackup_checkpoints", 10)
	imported := databasev1.Database{ObjectMeta: metav1.ObjectMeta{Name: "imported", Namespace: w.namespace, UID: types.UID(source)}}
	must(t, EnsureTombstone(context.Background(), w.c, imported, testProject("x"), time.Hour, w.clock))
	create(t, w.c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: TombstoneName(types.UID(source)), Namespace: PlatformNamespace}, Data: map[string][]byte{"root": []byte("source-root")}})
	return w
}

func TestAMySQLRestoreStartsOnAReadyClusterAndHoldsTheDatabaseUntilItSucceeds(t *testing.T) {
	source := string(uuid.NewUUID())
	w := restoringMySQLWorld(t, source)
	w.reconcile()
	if root := getSecret(t, w.c, PlatformNamespace, Suffixed(w.db.UID, SecretSuperuser)).Data["root"]; string(root) != "source-root" {
		t.Fatalf("the restore target has its own root password %q", root)
	}
	if _, found := w.mysqlRestore(); found || w.phase() != "Restoring" {
		t.Fatalf("restore made before the cluster was ready: %v, phase %s", found, w.phase())
	}
	w.setMySQLReady()
	w.setSecurityGroupReady()
	w.reconcile()
	restore, found := w.mysqlRestore()
	if !found || !strings.HasSuffix(mysql.RestoreDestination(restore), "/"+source+"/db-"+source+"-2026-11-04-15:14:24-full") {
		t.Fatalf("restore %v found %v", restore, found)
	}
	w.setDeploymentReady(PlatformNamespace, GateName(w.db.UID), 1)
	w.setDeploymentReady(w.namespace, EndpointName(*w.db), 1)
	w.reconcile()
	if w.phase() != "Restoring" || w.engine.count("CREATE USER IF NOT EXISTS 'dbadmin'") != 0 {
		t.Fatalf("phase %s before the restore ended, scripts %v", w.phase(), w.engine.scripts)
	}
	must(t, unstructured.SetNestedField(restore.Object, "Succeeded", "status", "state"))
	must(t, w.c.Status().Update(context.Background(), restore))
	w.reconcile()
	if w.phase() != "Ready" || w.engine.count("CREATE USER IF NOT EXISTS 'dbadmin'") == 0 {
		t.Fatalf("phase %s reason %s after the restore", w.phase(), w.reason())
	}
}
