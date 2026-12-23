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

func TestAResumeStartsAContainerBehindAGate(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Autoscale = &computev1.ContainerAutoscale{Min: 2, Max: 5, CPUPercent: ptr.To(int32(60))}
	})
	reconcileContainer(t, newReconciler(c), ns, "web")
	container := getContainer(t, c, ns, "web")
	container.Spec.Shares = []computev1.ContainerShare{{ShareRef: "gone", MountPath: "/data"}}
	must(t, c.Update(context.Background(), &container))
	setSuspended(t, c, ns, true)
	reconcileContainer(t, newReconciler(c), ns, "web")

	setSuspended(t, c, ns, false)
	reconcileContainer(t, newReconciler(c), ns, "web")

	requireReplicas(t, c, ns, "web", 2)
	var hpa autoscalingv2.HorizontalPodAutoscaler
	must(t, c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "web"}, &hpa))
	if _, marked := getDeployment(t, c, ns, "web").Annotations[commonv1.AnnotationStoppedBySuspension]; marked {
		t.Fatal("the mark of the suspension stays")
	}
	requireReady(t, getContainer(t, c, ns, "web"), metav1.ConditionFalse, ReasonShareNotFound)
}

func TestAContainerThatAUserScaledToZeroStaysThere(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	createContainer(t, c, ns, "web", func(s *computev1.ContainerSpec) {
		s.Autoscale = &computev1.ContainerAutoscale{Min: 2, Max: 5, CPUPercent: ptr.To(int32(60))}
	})
	reconcileContainer(t, newReconciler(c), ns, "web")
	deployment := getDeployment(t, c, ns, "web")
	must(t, c.Patch(context.Background(), &deployment, client.RawPatch("application/merge-patch+json", []byte(`{"spec":{"replicas":0}}`))))

	reconcileContainer(t, newReconciler(c), ns, "web")
	requireReplicas(t, c, ns, "web", 0)

	setSuspended(t, c, ns, true)
	reconcileContainer(t, newReconciler(c), ns, "web")
	setSuspended(t, c, ns, false)
	reconcileContainer(t, newReconciler(c), ns, "web")
	requireReplicas(t, c, ns, "web", 0)
}

func TestAContainerMadeDuringASuspensionStartsOnTheResume(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setSuspended(t, c, ns, true)
	createContainer(t, c, ns, "web", func(*computev1.ContainerSpec) {})
	reconcileContainer(t, newReconciler(c), ns, "web")
	requireReplicas(t, c, ns, "web", 0)

	setSuspended(t, c, ns, false)
	reconcileContainer(t, newReconciler(c), ns, "web")

	requireReplicas(t, c, ns, "web", 1)
}

func TestSuspensionStopsAContainerAndABuildThatWaitForTheirDeletion(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedBuildPlatform(t, c)
	createContainer(t, c, ns, "web", func(*computev1.ContainerSpec) {})
	reconcileContainer(t, newReconciler(c), ns, "web")
	createBuild(t, c, ns, "running", noBuildMutation)
	reconcileBuild(t, newBuildReconciler(c), ns, "running")
	getJob(t, c, ns, "running")
	container, build := getContainer(t, c, ns, "web"), getBuild(t, c, ns, "running")
	for _, obj := range []client.Object{&container, &build} {
		obj.SetFinalizers([]string{"example.com/keep"})
		must(t, c.Update(context.Background(), obj))
		must(t, c.Delete(context.Background(), obj))
	}

	setSuspended(t, c, ns, true)
	reconcileContainer(t, newReconciler(c), ns, "web")
	reconcileBuild(t, newBuildReconciler(c), ns, "running")

	requireReplicas(t, c, ns, "web", 0)
	requireNoJob(t, c, ns, "running")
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
