package backup

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

const (
	e2eTarget     = "s3://seaweedfs.backup-e2e.svc:8333/bedrock-backups?insecure=true"
	e2eSecretName = "backup-e2e"
)

func setSetting(t *testing.T, key, value string) {
	t.Helper()
	ctx := context.Background()
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: key}}
	err := k8sClient.Get(ctx, client.ObjectKeyFromObject(setting), setting)
	if errors.IsNotFound(err) {
		setting.Spec.Value = value
		if err := k8sClient.Create(ctx, setting); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	setting.Spec.Value = value
	if err := k8sClient.Update(ctx, setting); err != nil {
		t.Fatal(err)
	}
}

func setCredentialsSecret(t *testing.T, data map[string]string) {
	t.Helper()
	ctx := context.Background()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: e2eSecretName, Namespace: SystemNamespace}, StringData: data}
	_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: e2eSecretName, Namespace: SystemNamespace}})
	if err := k8sClient.Create(ctx, secret); err != nil {
		t.Fatal(err)
	}
}

const (
	testAccessKey  = "AKIAIOSFODNN7EXAMPLE"
	testSecretKey  = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	testRepoPasswd = "repository-password-0123456789"
)

func validCredentials() map[string]string {
	return map[string]string{"access-key-id": testAccessKey, "secret-access-key": testSecretKey, "repository-password": testRepoPasswd}
}

func resetTargetState(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	location := &unstructured.Unstructured{}
	location.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupStorageLocation"})
	location.SetNamespace(VeleroNamespace)
	location.SetName(LocationName)
	_ = k8sClient.Delete(ctx, location)
	for _, name := range []string{CredentialsSecretName, RepositorySecretName, "other"} {
		_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: VeleroNamespace}})
	}
	_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: AgentCredentialsName, Namespace: SystemNamespace}})
	class := &unstructured.Unstructured{}
	class.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"})
	class.SetName(SnapshotClassName)
	_ = k8sClient.Delete(ctx, class)
}

func newTargetReconciler() (*TargetReconciler, *record.FakeRecorder) {
	recorder := record.NewFakeRecorder(50)
	return &TargetReconciler{Client: k8sClient, APIReader: k8sClient, Recorder: recorder}, recorder
}

func reconcileTarget(t *testing.T, r *TargetReconciler) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(context.Background(), ctrl.Request{})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case e := <-recorder.Events:
			events = append(events, e)
		default:
			return events
		}
	}
}

func getVelero(t *testing.T, kind, name string) (*unstructured.Unstructured, error) {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: kind})
	err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: name}, u)
	return u, err
}

func requireGone(t *testing.T, err error) {
	t.Helper()
	if !errors.IsNotFound(err) {
		t.Fatalf("object must be gone, got %v", err)
	}
}

func TestTargetRendersTheLocation(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	r, recorder := newTargetReconciler()
	result := reconcileTarget(t, r)
	if result.RequeueAfter != time.Minute {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	location, err := getVelero(t, "BackupStorageLocation", LocationName)
	if err != nil {
		t.Fatal(err)
	}
	bucket, _, _ := unstructured.NestedString(location.Object, "spec", "objectStorage", "bucket")
	s3Url, _, _ := unstructured.NestedString(location.Object, "spec", "config", "s3Url")
	if bucket != "bedrock-backups" || s3Url != "http://seaweedfs.backup-e2e.svc:8333" {
		t.Fatalf("location spec %v", location.Object["spec"])
	}
	credentials := &corev1.Secret{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: CredentialsSecretName}, credentials); err != nil {
		t.Fatal(err)
	}
	if string(credentials.Data[CredentialsKey]) != "[default]\naws_access_key_id="+testAccessKey+"\naws_secret_access_key="+testSecretKey+"\n" {
		t.Fatalf("credentials %q", credentials.Data[CredentialsKey])
	}
	agent := &corev1.Secret{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: SystemNamespace, Name: AgentCredentialsName}, agent); err != nil {
		t.Fatal(err)
	}
	if string(agent.Data["access-key-id"]) != testAccessKey || string(agent.Data["secret-access-key"]) != testSecretKey || len(agent.Data) != 2 {
		t.Fatalf("agent credentials %v", agent.Data)
	}
	repository := &corev1.Secret{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: RepositorySecretName}, repository); err != nil {
		t.Fatal(err)
	}
	if string(repository.Data[RepositoryKey]) != testRepoPasswd {
		t.Fatalf("repository %q", repository.Data[RepositoryKey])
	}
	class := &unstructured.Unstructured{}
	class.SetGroupVersionKind(schema.GroupVersionKind{Group: "snapshot.storage.k8s.io", Version: "v1", Kind: "VolumeSnapshotClass"})
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: SnapshotClassName}, class); err != nil {
		t.Fatal(err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events %v", events)
	}
}

func TestTargetRendersTheCABundle(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	data := validCredentials()
	data["ca.crt"] = "-----BEGIN CERTIFICATE-----\nabc\n-----END CERTIFICATE-----\n"
	setCredentialsSecret(t, data)
	r, _ := newTargetReconciler()
	reconcileTarget(t, r)
	location, err := getVelero(t, "BackupStorageLocation", LocationName)
	if err != nil {
		t.Fatal(err)
	}
	ca, _, _ := unstructured.NestedString(location.Object, "spec", "objectStorage", "caCert")
	want := "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCmFiYwotLS0tLUVORCBDRVJUSUZJQ0FURS0tLS0tCg=="
	if ca != want {
		t.Fatalf("caCert %q", ca)
	}
}

func TestTargetKeepsTheLocationOnBadCredentials(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	r, recorder := newTargetReconciler()
	reconcileTarget(t, r)
	before, err := getVelero(t, "BackupStorageLocation", LocationName)
	if err != nil {
		t.Fatal(err)
	}
	drainEvents(recorder)
	broken := validCredentials()
	delete(broken, "repository-password")
	setCredentialsSecret(t, broken)
	reconcileTarget(t, r)
	after, err := getVelero(t, "BackupStorageLocation", LocationName)
	if err != nil {
		t.Fatal(err)
	}
	if after.GetResourceVersion() != before.GetResourceVersion() {
		t.Fatal("location changed")
	}
	repository := &corev1.Secret{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: RepositorySecretName}, repository); err != nil || string(repository.Data[RepositoryKey]) != testRepoPasswd {
		t.Fatalf("repository secret changed: %v", err)
	}
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "Warning") || !strings.Contains(events[0], "BackupCredentialsInvalid") || !strings.Contains(events[0], "repository-password") {
		t.Fatalf("events %v", events)
	}
}

func TestTargetEmptyRemovesTheLocation(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: VeleroNamespace}}
	if err := k8sClient.Create(context.Background(), other); err != nil && !errors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
	r, _ := newTargetReconciler()
	reconcileTarget(t, r)
	setSetting(t, "backup.target", "")
	reconcileTarget(t, r)
	_, err := getVelero(t, "BackupStorageLocation", LocationName)
	requireGone(t, err)
	for _, name := range []string{CredentialsSecretName, RepositorySecretName} {
		err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: name}, &corev1.Secret{})
		requireGone(t, err)
	}
	requireGone(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: SystemNamespace, Name: AgentCredentialsName}, &corev1.Secret{}))
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Namespace: VeleroNamespace, Name: "other"}, &corev1.Secret{}); err != nil {
		t.Fatalf("foreign secret removed: %v", err)
	}
}

func TestTargetIgnoresNFS(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", "nfs://nas.example.com/export")
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	r, recorder := newTargetReconciler()
	reconcileTarget(t, r)
	_, err := getVelero(t, "BackupStorageLocation", LocationName)
	requireGone(t, err)
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], "BackupTargetInvalid") || !strings.Contains(events[0], "nfs targets are not supported") {
		t.Fatalf("events %v", events)
	}
}

func TestTargetEventsHideSecretValues(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	broken := validCredentials()
	delete(broken, "secret-access-key")
	setCredentialsSecret(t, broken)
	r, recorder := newTargetReconciler()
	reconcileTarget(t, r)
	setSetting(t, "backup.target", "nfs://nas/export")
	reconcileTarget(t, r)
	for _, event := range drainEvents(recorder) {
		for _, secret := range []string{testAccessKey, testSecretKey, testRepoPasswd} {
			if strings.Contains(event, secret) {
				t.Fatalf("event %q leaks %s", event, secret)
			}
		}
	}
}

func TestTargetWithoutVeleroCRDsRequeues(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{
		&platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "backup.target"}, Spec: platformv1.SettingSpec{Value: e2eTarget}},
		&platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: "backup.credentials-secret"}, Spec: platformv1.SettingSpec{Value: e2eSecretName}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: e2eSecretName, Namespace: SystemNamespace}, Data: map[string][]byte{"access-key-id": []byte(testAccessKey), "secret-access-key": []byte(testSecretKey), "repository-password": []byte(testRepoPasswd)}},
	}
	missing := func(context.Context, client.WithWatch, runtime.ApplyConfiguration, ...client.ApplyOption) error {
		return &meta.NoKindMatchError{GroupKind: schema.GroupKind{Group: "velero.io", Kind: "BackupStorageLocation"}}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{Apply: missing}).Build()
	recorder := record.NewFakeRecorder(10)
	r := &TargetReconciler{Client: c, APIReader: c, Recorder: recorder}
	result, err := r.Reconcile(context.Background(), ctrl.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter != 30*time.Second {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events %v", events)
	}
}

func TestTargetEventsHideCredentialsInTheURL(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", "s3://"+testAccessKey+":"+testSecretKey+"@seaweedfs.backup-e2e.svc:8333/bedrock-backups")
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	r, recorder := newTargetReconciler()
	reconcileTarget(t, r)
	events := drainEvents(recorder)
	if len(events) != 1 || !strings.Contains(events[0], ReasonTargetInvalid) {
		t.Fatalf("events %v", events)
	}
	if strings.Contains(events[0], testAccessKey) || strings.Contains(events[0], "wJalrXUtnFEMI") {
		t.Fatalf("event leaks the URL: %s", events[0])
	}
	setting := &platformv1.Setting{}
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: "backup.target"}, setting); err != nil {
		t.Fatal(err)
	}
	for _, condition := range setting.Status.Conditions {
		if strings.Contains(condition.Message, testAccessKey) || strings.Contains(condition.Message, "wJalrXUtnFEMI") {
			t.Fatalf("condition leaks the URL: %s", condition.Message)
		}
	}
}

func TestTargetReadsCredentialsThroughTheAPIReader(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	watching, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	noSecretInformer := interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, isSecret := obj.(*corev1.Secret); isSecret && key.Namespace == SystemNamespace {
			return errors.NewNotFound(corev1.Resource("secrets"), key.Name)
		}
		return c.Get(ctx, key, obj, opts...)
	}}
	recorder := record.NewFakeRecorder(10)
	r := &TargetReconciler{Client: interceptor.NewClient(watching, noSecretInformer), APIReader: k8sClient, Recorder: recorder}
	reconcileTarget(t, r)
	if _, err := getVelero(t, "BackupStorageLocation", LocationName); err != nil {
		t.Fatalf("the location needs the credentials from the API reader: %v", err)
	}
	if events := drainEvents(recorder); len(events) != 0 {
		t.Fatalf("events %v", events)
	}
}

func ensureCluster(t *testing.T) {
	t.Helper()
	cluster := &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}, Spec: platformv1.ClusterSpec{API: platformv1.APISpec{VIP: "10.0.0.250"}}}
	if err := k8sClient.Create(context.Background(), cluster); err != nil && !errors.IsAlreadyExists(err) {
		t.Fatal(err)
	}
}

func targetAvailable(t *testing.T) *metav1.Condition {
	t.Helper()
	var cluster platformv1.Cluster
	if err := k8sClient.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	return meta.FindStatusCondition(cluster.Status.Conditions, platformv1.ConditionBackupTargetAvailable)
}

func setLocationPhase(t *testing.T, phase, message string) {
	t.Helper()
	location, err := getVelero(t, "BackupStorageLocation", LocationName)
	if err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(location.Object, map[string]any{"phase": phase, "message": message}, "status"); err != nil {
		t.Fatal(err)
	}
	// The test CRD has no status subresource, so the status goes with Update.
	if err := k8sClient.Update(context.Background(), location); err != nil {
		t.Fatal(err)
	}
}

// On the 3-node lab the location pointed at the bucket of a deleted test
// fixture and stayed Unavailable without any Bedrock signal.
func TestTargetReportsAnUnavailableLocationOnTheCluster(t *testing.T) {
	resetTargetState(t)
	ensureCluster(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	r, _ := newTargetReconciler()
	reconcileTarget(t, r)
	if c := targetAvailable(t); c == nil || c.Status != metav1.ConditionUnknown || c.Reason != "Validating" {
		t.Fatalf("a new location is not validated yet: %+v", c)
	}

	setLocationPhase(t, "Unavailable", "BackupStorageLocation \"default\" is unavailable: rpc error: NoSuchBucket")
	if result := reconcileTarget(t, r); result.RequeueAfter != time.Minute {
		t.Fatalf("an unavailable location is read again every minute, requeue %v", result.RequeueAfter)
	}
	c := targetAvailable(t)
	if c == nil || c.Status != metav1.ConditionFalse || c.Reason != "Unavailable" || !strings.Contains(c.Message, "NoSuchBucket") || !strings.Contains(c.Message, "backup.credentials-secret") {
		t.Fatalf("condition %+v", c)
	}

	setLocationPhase(t, "Available", "")
	if result := reconcileTarget(t, r); result.RequeueAfter != 5*time.Minute {
		t.Fatalf("requeue %v", result.RequeueAfter)
	}
	if c := targetAvailable(t); c == nil || c.Status != metav1.ConditionTrue || c.Reason != "Available" {
		t.Fatalf("condition %+v", c)
	}

	setSetting(t, "backup.target", "")
	reconcileTarget(t, r)
	if c := targetAvailable(t); c != nil {
		t.Fatalf("no target, no condition: %+v", c)
	}
}

func TestTargetReportsBadCredentialsOnTheCluster(t *testing.T) {
	resetTargetState(t)
	ensureCluster(t)
	setSetting(t, "backup.target", e2eTarget)
	setSetting(t, "backup.credentials-secret", "missing-secret")
	r, _ := newTargetReconciler()
	reconcileTarget(t, r)
	if c := targetAvailable(t); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonCredentialsInvalid {
		t.Fatalf("condition %+v", c)
	}
	setSetting(t, "backup.target", "")
	reconcileTarget(t, r)
}

func createRepository(t *testing.T, name, location string) {
	t.Helper()
	repository := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"backupStorageLocation": location, "maintenanceFrequency": "1h", "volumeNamespace": "acme-web"},
	}}
	repository.SetGroupVersionKind(schema.GroupVersionKind{Group: "velero.io", Version: "v1", Kind: "BackupRepository"})
	repository.SetNamespace(VeleroNamespace)
	repository.SetName(name)
	repository.SetLabels(map[string]string{RepositoryLocationLabel: location})
	_ = k8sClient.Delete(context.Background(), repository.DeepCopy())
	if err := k8sClient.Create(context.Background(), repository); err != nil {
		t.Fatal(err)
	}
}

// S1-A O-repo: Velero marks the BackupRepositories NotReady when the
// location is deleted and ignores a new location with the same name, so the
// first backups after backup.target was removed and set again failed with
// "re-establish on BSL change, create or delete".
func TestTargetDropsTheRepositoriesOfAnEarlierLocation(t *testing.T) {
	resetTargetState(t)
	setSetting(t, "backup.target", "")
	setSetting(t, "backup.credentials-secret", e2eSecretName)
	setCredentialsSecret(t, validCredentials())
	createRepository(t, "acme-web-default-kopia", LocationName)
	createRepository(t, "acme-web-other-kopia", "other")
	time.Sleep(1100 * time.Millisecond) // creation times have whole seconds
	setSetting(t, "backup.target", e2eTarget)
	r, recorder := newTargetReconciler()
	reconcileTarget(t, r)
	_, err := getVelero(t, "BackupRepository", "acme-web-default-kopia")
	requireGone(t, err)
	if _, err := getVelero(t, "BackupRepository", "acme-web-other-kopia"); err != nil {
		t.Fatalf("the repository of another location must stay: %v", err)
	}
	if events := strings.Join(drainEvents(recorder), "\n"); !strings.Contains(events, ReasonStaleRepositoriesRemoved) || !strings.Contains(events, "acme-web-default-kopia") {
		t.Fatalf("events %s", events)
	}
	createRepository(t, "acme-db-default-kopia", LocationName)
	reconcileTarget(t, r)
	if _, err := getVelero(t, "BackupRepository", "acme-db-default-kopia"); err != nil {
		t.Fatalf("a repository of the current location must stay: %v", err)
	}
	setSetting(t, "backup.target", "")
	reconcileTarget(t, r)
	_, err = getVelero(t, "BackupRepository", "acme-db-default-kopia")
	requireGone(t, err)
	if _, err := getVelero(t, "BackupRepository", "acme-web-other-kopia"); err != nil {
		t.Fatalf("the repository of another location must stay: %v", err)
	}
}
