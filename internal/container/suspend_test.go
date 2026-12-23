package container

import (
	"context"
	"testing"

	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

func setSuspended(t *testing.T, c client.Client, namespace string, suspended bool) {
	t.Helper()
	value := "null"
	if suspended {
		value = `"true"`
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}}
	must(t, c.Patch(context.Background(), ns, client.RawPatch("application/merge-patch+json", []byte(`{"metadata":{"labels":{"`+commonv1.LabelSuspended+`":`+value+`}}}`))))
}

func requireReplicas(t *testing.T, c client.Client, namespace, name string, want int32) {
	t.Helper()
	if got := getDeployment(t, c, namespace, name).Spec.Replicas; got == nil || *got != want {
		t.Fatalf("replicas %v, want %d", ptr.Deref(got, -1), want)
	}
}

func TestSuspensionScalesTheContainerToZeroAndBack(t *testing.T) {
	cases := []struct {
		name    string
		spec    func(*computev1.ContainerSpec)
		resumed int32
	}{
		{"default replicas", func(*computev1.ContainerSpec) {}, 1},
		{"set replicas", func(s *computev1.ContainerSpec) { s.Replicas = ptr.To(int32(3)) }, 3},
		{"autoscale", func(s *computev1.ContainerSpec) {
			s.Autoscale = &computev1.ContainerAutoscale{Min: 2, Max: 5, CPUPercent: ptr.To(int32(60))}
		}, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := startEnv(t)
			ns := seedPlatform(t, c)
			createContainer(t, c, ns, "web", tc.spec)
			want := getContainer(t, c, ns, "web").Spec
			reconcileContainer(t, newReconciler(c), ns, "web")

			setSuspended(t, c, ns, true)
			reconcileContainer(t, newReconciler(c), ns, "web")

			requireReplicas(t, c, ns, "web", 0)
			var hpa autoscalingv2.HorizontalPodAutoscaler
			if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web"}, &hpa); !apierrors.IsNotFound(err) {
				t.Fatalf("the autoscaler must go: %v", err)
			}
			container := getContainer(t, c, ns, "web")
			requireReady(t, container, metav1.ConditionTrue, commonv1.ReasonProjectSuspended)
			if container.Status.Phase != computev1.ContainerPhaseStopped || container.Spec.Autoscale == nil != (want.Autoscale == nil) || ptr.Deref(container.Spec.Replicas, -1) != ptr.Deref(want.Replicas, -1) {
				t.Fatalf("phase %q, spec %+v", container.Status.Phase, container.Spec)
			}

			setSuspended(t, c, ns, false)
			reconcileContainer(t, newReconciler(c), ns, "web")

			requireReplicas(t, c, ns, "web", tc.resumed)
		})
	}
}

func TestSuspensionStopsAContainerThatNoLongerRenders(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createContainer(t, c, ns, "web", func(*computev1.ContainerSpec) {})
	reconcileContainer(t, newReconciler(c), ns, "web")
	container := getContainer(t, c, ns, "web")
	container.Spec.Shares = []computev1.ContainerShare{{ShareRef: "gone", MountPath: "/data"}}
	must(t, c.Update(context.Background(), &container))

	setSuspended(t, c, ns, true)
	reconcileContainer(t, newReconciler(c), ns, "web")

	requireReplicas(t, c, ns, "web", 0)
	requireReady(t, getContainer(t, c, ns, "web"), metav1.ConditionFalse, ReasonShareNotFound)
}

// A resume after a stop behind a gate: no apply wrote the zero.
func TestAResumeStartsAContainerThatWasStoppedBehindAGate(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createContainer(t, c, ns, "web", func(*computev1.ContainerSpec) {})
	reconcileContainer(t, newReconciler(c), ns, "web")
	container := getContainer(t, c, ns, "web")
	container.Spec.Shares = []computev1.ContainerShare{{ShareRef: "gone", MountPath: "/data"}}
	must(t, c.Update(context.Background(), &container))
	setSuspended(t, c, ns, true)
	reconcileContainer(t, newReconciler(c), ns, "web")

	setSuspended(t, c, ns, false)
	container = getContainer(t, c, ns, "web")
	container.Spec.Shares = nil
	must(t, c.Update(context.Background(), &container))
	reconcileContainer(t, newReconciler(c), ns, "web")

	requireReplicas(t, c, ns, "web", 1)
}

func TestSuspensionFailsARunningBuildAndStartsNoNewOne(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedBuildPlatform(t, c)
	createBuild(t, c, ns, "running", noBuildMutation)
	reconcileBuild(t, newBuildReconciler(c), ns, "running")
	getJob(t, c, ns, "running")
	createBuild(t, c, ns, "done", noBuildMutation)
	reconcileBuild(t, newBuildReconciler(c), ns, "done")
	completeJob(t, c, ns, "done")

	setSuspended(t, c, ns, true)
	createBuild(t, c, ns, "late", noBuildMutation)
	for _, name := range []string{"running", "late", "done"} {
		reconcileBuild(t, newBuildReconciler(c), ns, name)
	}

	requireNoJob(t, c, ns, "late")
	requireNoJob(t, c, ns, "running")
	for _, name := range []string{"running", "late"} {
		requireBuildState(t, getBuild(t, c, ns, name), computev1.BuildPhaseFailed, commonv1.ReasonProjectSuspended)
	}
	requireBuildState(t, getBuild(t, c, ns, "done"), computev1.BuildPhaseSucceeded, ReasonSucceeded)
}
