package database

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

func (w *world) suspendProject(suspended bool) {
	w.t.Helper()
	ctx := context.Background()
	var namespace corev1.Namespace
	must(w.t, w.c.Get(ctx, client.ObjectKey{Name: w.namespace}, &namespace))
	before := namespace.DeepCopy()
	if suspended {
		namespace.Labels[commonv1.LabelSuspended] = "true"
	} else {
		delete(namespace.Labels, commonv1.LabelSuspended)
	}
	must(w.t, w.c.Patch(ctx, &namespace, client.MergeFrom(before)))
}

func (w *world) stopDatabase(stopped bool) {
	w.t.Helper()
	w.db.Spec.Suspended = stopped
	must(w.t, w.c.Update(context.Background(), w.db))
}

func (w *world) replicas(namespace, name string) int32 {
	w.t.Helper()
	var deployment appsv1.Deployment
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &deployment))
	return *deployment.Spec.Replicas
}

func (w *world) endpoints() (int32, int32) {
	w.t.Helper()
	return w.replicas(PlatformNamespace, GateName(w.db.UID)), w.replicas(w.namespace, EndpointName(*w.db))
}

func (w *world) wantEndpoints(replicas int32) {
	w.t.Helper()
	if gate, proxy := w.endpoints(); gate != replicas || proxy != replicas {
		w.t.Fatalf("gate %d proxy %d, want %d", gate, proxy, replicas)
	}
}

func (w *world) hibernation() string {
	w.t.Helper()
	return w.cluster().GetAnnotations()["cnpg.io/hibernation"]
}

// setHibernated does what CNPG does once the last pod is gone.
func (w *world) setHibernated() {
	w.t.Helper()
	cluster := w.cluster()
	conditions := []any{map[string]any{"type": "cnpg.io/hibernation", "status": "True", "reason": "Hibernated",
		"message": "Cluster has been hibernated", "lastTransitionTime": w.clock.UTC().Format(time.RFC3339)}}
	must(w.t, unstructured.SetNestedSlice(cluster.Object, conditions, "status", "conditions"))
	must(w.t, w.c.Status().Update(context.Background(), cluster))
}

func (w *world) scheduleSuspended() bool {
	w.t.Helper()
	schedule := &unstructured.Unstructured{}
	schedule.SetGroupVersionKind(ScheduledBackupGVK)
	must(w.t, w.c.Get(context.Background(), client.ObjectKey{Namespace: PlatformNamespace, Name: Name(w.db.UID) + "-daily"}, schedule))
	suspended, _, _ := unstructured.NestedBool(schedule.Object, "spec", "suspend")
	return suspended
}

func (w *world) mysqlPaused() bool {
	w.t.Helper()
	paused, _, _ := unstructured.NestedBool(w.mysqlCluster().Object, "spec", "pause")
	return paused
}

func TestASuspendedProjectStopsItsPostgreSQLDatabaseAndAResumeStartsIt(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.suspendProject(true)
	w.reconcile()
	w.wantEndpoints(0)
	w.setHibernated()
	w.reconcile()
	if w.hibernation() != "on" || !w.scheduleSuspended() {
		t.Fatalf("hibernation %q, schedule suspended %v", w.hibernation(), w.scheduleSuspended())
	}
	if w.phase() != "Suspended" || w.reason() != commonv1.ReasonProjectSuspended || w.db.Spec.Suspended || !w.db.Status.Applied.Suspended {
		t.Fatalf("phase %s reason %s spec %v applied %v", w.phase(), w.reason(), w.db.Spec.Suspended, w.db.Status.Applied)
	}

	w.suspendProject(false)
	w.reconcile()
	w.wantEndpoints(1)
	if w.hibernation() != "off" || w.scheduleSuspended() || w.db.Status.Applied.Suspended {
		t.Fatalf("after resume: hibernation %q, schedule suspended %v", w.hibernation(), w.scheduleSuspended())
	}
}

func TestAResumedProjectLeavesAStoppedDatabaseStopped(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.stopDatabase(true)
	w.reconcile()
	w.suspendProject(true)
	w.reconcile()
	if w.reason() != commonv1.ReasonProjectSuspended {
		t.Fatalf("reason %s", w.reason())
	}
	w.suspendProject(false)
	w.reconcile()
	w.wantEndpoints(0)
	if w.hibernation() != "on" || !w.db.Spec.Suspended || w.reason() != ReasonSuspended {
		t.Fatalf("hibernation %q spec %v reason %s", w.hibernation(), w.db.Spec.Suspended, w.reason())
	}
}

func TestASuspendedProjectStopsADatabaseThatNoLongerRenders(t *testing.T) {
	cases := map[string]func(w *world){
		"the area is off":   func(w *world) { setSetting(w.t, w.c, "database.enabled", "false") },
		"the class is gone": func(w *world) { w.db.Spec.Class = "gone"; must(w.t, w.c.Update(context.Background(), w.db)) },
		"the engine is off": func(w *world) { setAddon(w.t, w.c, "cnpg", false) },
		"the subnet is not there": func(w *world) {
			must(w.t, w.c.DeleteAllOf(context.Background(), &networkv1.Subnet{}, client.InNamespace(w.namespace)))
		},
	}
	for name, breaks := range cases {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, nil)
			w.bringUp()
			breaks(w)
			w.suspendProject(true)
			w.reconcile()
			w.wantEndpoints(0)
			if w.hibernation() != "on" || w.reason() != commonv1.ReasonProjectSuspended {
				t.Fatalf("hibernation %q reason %s", w.hibernation(), w.reason())
			}
			w.suspendProject(false)
			w.reconcile()
			w.wantEndpoints(1)
			if w.hibernation() != "off" {
				t.Fatalf("after resume: hibernation %q", w.hibernation())
			}
		})
	}
}

func TestAChangeDuringASuspensionWaitsForTheResume(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.suspendProject(true)
	w.reconcile()
	before := w.cluster().Object["spec"]
	w.db.Spec.StorageGi = 20
	must(t, w.c.Update(context.Background(), w.db))
	w.reconcile()
	if size, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "storage", "size"); size != "10Gi" || w.db.Status.Applied.StorageGi != 10 {
		t.Fatalf("a stopped engine changed: %v, was %v", w.cluster().Object["spec"], before)
	}
	w.suspendProject(false)
	w.reconcile()
	if size, _, _ := unstructured.NestedString(w.cluster().Object, "spec", "storage", "size"); size != "20Gi" {
		t.Fatalf("after resume: storage %s", size)
	}
}

func TestADatabaseInDeletionStopsItsProxyInASuspendedProject(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	ctx := context.Background()
	before := w.db.DeepCopy()
	w.db.Finalizers = []string{"example.com/hold"}
	must(t, w.c.Patch(ctx, w.db, client.MergeFrom(before)))
	must(t, w.c.Delete(ctx, w.db))
	must(t, w.c.Get(ctx, client.ObjectKeyFromObject(w.db), w.db))
	w.suspendProject(true)
	w.reconcile()
	if proxy := w.replicas(w.namespace, EndpointName(*w.db)); proxy != 0 {
		t.Fatalf("proxy %d", proxy)
	}
}

func TestASuspendedProjectStopsItsValkeyDatabase(t *testing.T) {
	w := valkeyWorld(t)
	w.bringUpValkey()
	w.suspendProject(true)
	w.reconcile()
	w.wantEndpoints(0)
	if *w.valkeyDeployment().Spec.Replicas != 0 || w.reason() != commonv1.ReasonProjectSuspended {
		t.Fatalf("valkey %d reason %s", *w.valkeyDeployment().Spec.Replicas, w.reason())
	}
	w.suspendProject(false)
	w.reconcile()
	w.wantEndpoints(1)
	if *w.valkeyDeployment().Spec.Replicas != 1 {
		t.Fatalf("after resume: valkey %d", *w.valkeyDeployment().Spec.Replicas)
	}
}

func TestASuspendedProjectPausesItsMySQLDatabase(t *testing.T) {
	w := mysqlWorld(t, "single")
	w.bringUpMySQL()
	w.suspendProject(true)
	w.reconcile()
	w.wantEndpoints(0)
	if !w.mysqlPaused() || w.reason() != commonv1.ReasonProjectSuspended {
		t.Fatalf("paused %v reason %s", w.mysqlPaused(), w.reason())
	}
	w.suspendProject(false)
	w.reconcile()
	if w.mysqlPaused() {
		t.Fatal("after resume the cluster is still paused")
	}
}

func TestAMySQLDatabaseThatWasCreatedStoppedStartsOnTheResume(t *testing.T) {
	w := mysqlWorld(t, "single")
	w.suspendProject(true)
	w.reconcile()
	if !w.mysqlPaused() {
		t.Fatal("the new cluster is not paused")
	}
	w.suspendProject(false)
	w.reconcile()
	if w.mysqlPaused() {
		t.Fatal("after resume the cluster is still paused")
	}
}

func TestAMySQLEngineThatStartsStopsOnceItIsHealthy(t *testing.T) {
	w := mysqlWorld(t, "ha")
	w.reconcile()
	w.setSecurityGroupReady()
	w.reconcile()
	w.suspendProject(true)
	w.reconcile()
	w.wantEndpoints(0)
	if w.mysqlPaused() || w.phase() != "Suspended" || w.db.Status.Applied != nil && w.db.Status.Applied.Suspended {
		t.Fatalf("paused %v phase %s while the cluster starts", w.mysqlPaused(), w.phase())
	}
	w.setMySQLReady()
	w.reconcile()
	if !w.mysqlPaused() {
		t.Fatal("the healthy cluster is not paused")
	}
}

func TestAPostgreSQLEngineCountsAsRunningUntilItHibernates(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.setClusterStatus("Failing over", 0)
	w.suspendProject(true)
	result := w.reconcile()
	w.wantEndpoints(0)
	if w.hibernation() != "on" || w.db.Status.Applied.Suspended || !strings.Contains(w.readyMessage(), "once it is healthy") || result.RequeueAfter != progressRequeue {
		t.Fatalf("hibernation %q applied %v message %q requeue %s", w.hibernation(), w.db.Status.Applied, w.readyMessage(), result.RequeueAfter)
	}
	w.setHibernated()
	w.reconcile()
	if !w.db.Status.Applied.Suspended || strings.Contains(w.readyMessage(), "once it is healthy") {
		t.Fatalf("hibernated: applied %v message %q", w.db.Status.Applied, w.readyMessage())
	}
}

// restoringMySQL returns a MySQL database whose restore is created and runs.
func restoringMySQL(t *testing.T) (*world, *unstructured.Unstructured) {
	t.Helper()
	w := restoringMySQLWorld(t, string(uuid.NewUUID()))
	w.reconcile()
	w.setMySQLReady()
	w.setSecurityGroupReady()
	w.reconcile()
	restore, found := w.mysqlRestore()
	if !found {
		t.Fatal("no restore")
	}
	return w, restore
}

// pauseForRestore does what the Percona restore controller does before its job.
func (w *world) pauseForRestore() {
	w.t.Helper()
	cluster := w.mysqlCluster()
	before := cluster.DeepCopy()
	must(w.t, unstructured.SetNestedField(cluster.Object, true, "spec", "pause"))
	must(w.t, w.c.Patch(context.Background(), cluster, client.MergeFrom(before)))
	must(w.t, unstructured.SetNestedField(cluster.Object, "paused", "status", "state"))
	must(w.t, w.c.Status().Update(context.Background(), cluster))
}

func (w *world) setRestoreState(restore *unstructured.Unstructured, state string) {
	w.t.Helper()
	must(w.t, unstructured.SetNestedField(restore.Object, state, "status", "state"))
	must(w.t, w.c.Status().Update(context.Background(), restore))
}

func TestAResumeLeavesAClusterThatAFailedRestorePaused(t *testing.T) {
	for _, state := range []string{"Failed", "Error"} {
		t.Run("failed before the suspension "+state, func(t *testing.T) {
			w, restore := restoringMySQL(t)
			w.pauseForRestore()
			w.setRestoreState(restore, state)
			w.suspendProject(true)
			w.reconcile()
			w.wantEndpoints(0)
			w.suspendProject(false)
			w.reconcile()
			w.wantEndpoints(1)
			if !w.mysqlPaused() {
				t.Fatal("the resume unpaused a partly restored cluster")
			}
		})
	}
	t.Run("failed during the suspension", func(t *testing.T) {
		w, restore := restoringMySQL(t)
		w.pauseForRestore()
		w.suspendProject(true)
		w.reconcile()
		w.setRestoreState(restore, "Failed")
		w.reconcile()
		w.suspendProject(false)
		w.reconcile()
		w.wantEndpoints(1)
		if !w.mysqlPaused() {
			t.Fatal("the resume unpaused a partly restored cluster")
		}
	})
}

func TestAResumeStartsAClusterWhoseRestoreFailedWithoutAPause(t *testing.T) {
	w, restore := restoringMySQL(t)
	w.setRestoreState(restore, "Error")
	w.suspendProject(true)
	w.reconcile()
	if !w.mysqlPaused() {
		t.Fatal("the cluster is not paused")
	}
	w.reconcile()
	w.suspendProject(false)
	w.reconcile()
	if w.mysqlPaused() {
		t.Fatal("after resume the cluster is still paused")
	}
}

func TestAMySQLRestoreFinishesBeforeTheEngineStops(t *testing.T) {
	source := string(uuid.NewUUID())
	w := restoringMySQLWorld(t, source)
	w.reconcile()
	w.setMySQLReady()
	w.setSecurityGroupReady()
	w.reconcile()
	restore, found := w.mysqlRestore()
	if !found {
		t.Fatal("no restore")
	}
	w.suspendProject(true)
	w.reconcile()
	if w.mysqlPaused() {
		t.Fatal("the cluster is paused during the restore")
	}
	must(t, unstructured.SetNestedField(restore.Object, "Succeeded", "status", "state"))
	must(t, w.c.Status().Update(context.Background(), restore))
	w.reconcile()
	if !w.mysqlPaused() {
		t.Fatal("the restored cluster is not paused")
	}
	w.suspendProject(false)
	w.reconcile()
	if w.mysqlPaused() {
		t.Fatal("after resume the restored cluster is still paused")
	}
}

func TestALegacyDatabaseWithoutApprovalStaysStopped(t *testing.T) {
	w := newWorld(t, func(spec *databasev1.DatabaseSpec) {
		spec.Endpoint = &databasev1.DatabaseEndpointSpec{Address: "192.0.2.10", LoadBalancerRef: "legacy", Port: 5432}
	})
	cluster := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"instances": int64(1)}}}
	cluster.SetGroupVersionKind(ClusterGVK)
	cluster.SetName(Name(w.db.UID))
	cluster.SetNamespace(PlatformNamespace)
	cluster.SetAnnotations(map[string]string{"cnpg.io/hibernation": "on", commonv1.AnnotationStoppedBySuspension: "true"})
	create(t, w.c, cluster)
	w.reconcile()
	if w.hibernation() != "on" || w.reason() != ReasonEndpointAddressInvalid {
		t.Fatalf("hibernation %q reason %s", w.hibernation(), w.reason())
	}
}

type refusingPatches struct{ client.Client }

func (refusingPatches) Patch(context.Context, client.Object, client.Patch, ...client.PatchOption) error {
	return errors.New("refused")
}

func TestAStopThatFailsShowsOnTheDatabase(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.suspendProject(true)
	r := w.reconciler()
	r.Client = refusingPatches{w.c}
	if _, err := r.Reconcile(context.Background(), requestOf(w.db)); err == nil {
		t.Fatal("no error")
	}
	must(t, w.c.Get(context.Background(), client.ObjectKeyFromObject(w.db), w.db))
	if w.reason() != commonv1.ReasonProjectSuspended || w.db.Status.Conditions == nil {
		t.Fatalf("reason %s", w.reason())
	}
}

func (w *world) holdAddress(address, pod string) {
	w.t.Helper()
	subnet := network.FabricName(w.namespace, "default")
	ip := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"namespace": w.namespace, "podName": pod, "subnet": subnet, "v4IpAddress": address},
	}}
	ip.SetName(pod + "." + w.namespace)
	ip.SetGroupVersionKind(fabric.IPGVK)
	ip.SetLabels(map[string]string{"fabric.cloudyfolks.io/subnet": subnet})
	create(w.t, w.c, ip)
}

func TestAResumeWaitsForAProxyAddressThatAnotherPodTook(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.suspendProject(true)
	w.reconcile()
	w.holdAddress(w.db.Status.Addresses[0].IP, "another-pod")
	w.suspendProject(false)
	w.reconcile()
	gate, proxy := w.endpoints()
	if gate != 1 || proxy != 0 || w.hibernation() != "off" || w.reason() != ReasonEndpointAddressTaken {
		t.Fatalf("gate %d proxy %d hibernation %q reason %s", gate, proxy, w.hibernation(), w.reason())
	}
}

func TestAPendingBackupRequestWaitsForTheResume(t *testing.T) {
	w := newWorld(t, nil)
	w.bringUp()
	w.suspendProject(true)
	before := w.db.DeepCopy()
	w.db.Annotations[databasev1.AnnotationBackupRequested] = metav1.NewTime(w.clock).UTC().Format("2006-01-02T15:04:05Z")
	must(t, w.c.Patch(context.Background(), w.db, client.MergeFrom(before)))
	w.reconcile()
	request := w.db.Status.Backup.Request
	if request == nil || request.Phase != databasev1.DatabaseBackupRequestPending {
		t.Fatalf("request %+v", request)
	}
}

func (w *world) readyMessage() string {
	condition := meta.FindStatusCondition(w.db.Status.Conditions, commonv1.ConditionReady)
	if condition == nil {
		return ""
	}
	return condition.Message
}
