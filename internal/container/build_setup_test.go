package container

import (
	"context"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabrictest"
)

func buildPhase(t *testing.T, c client.Client, namespace, name string) (string, string) {
	t.Helper()
	var build computev1.Build
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &build); err != nil {
		return "", ""
	}
	return build.Status.Phase, build.Status.Reason
}

func TestSetupRunsBuildsAndFollowsTheirJobs(t *testing.T) {
	c, cfg := startFreshEnv(t)
	startManager(t, cfg, SetupBuildsWithManager)
	ns := uniqueNamespace(t, c)
	ensureNetwork(t, c)
	ensureDefaultGroup(t, c, ns)
	ensureRuntimeClass(t, c, "kata")
	createBuildSecrets(t, c, ns)
	setKataAddon(t, c, metav1.ConditionTrue)
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	createBuild(t, c, ns, "shop", noBuildMutation)
	eventually(t, "the disabled gate", func() bool {
		phase, reason := buildPhase(t, c, ns, "shop")
		return phase == computev1.BuildPhasePending && reason == ReasonBuildDisabled
	})
	setSetting(t, c, SettingBuildEnabled, "true")
	eventually(t, "the subnet gate", func() bool {
		phase, reason := buildPhase(t, c, ns, "shop")
		return phase == computev1.BuildPhasePending && reason == ReasonSubnetNotFound
	})

	createSubnet(t, c, ns, "default", metav1.ConditionTrue)
	eventually(t, "the job", func() bool {
		var job batchv1.Job
		return c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: "shop"}, &job) == nil
	})
	eventually(t, "the starting build", func() bool {
		phase, reason := buildPhase(t, c, ns, "shop")
		return phase == computev1.BuildPhasePending && reason == ReasonStarting
	})

	completeJob(t, c, ns, "shop")
	eventually(t, "the finished build", func() bool {
		phase, _ := buildPhase(t, c, ns, "shop")
		return phase == computev1.BuildPhaseSucceeded
	})
}

func TestSetupWithoutTheBuildProductLeavesBuildsAlone(t *testing.T) {
	c, cfg := startFreshEnv(t)
	startManager(t, cfg)
	ns := uniqueNamespace(t, c)
	ensureNetwork(t, c)
	createSubnet(t, c, ns, "default", metav1.ConditionTrue)
	setSetting(t, c, SettingBuildEnabled, "true")
	createBuild(t, c, ns, "ignored", noBuildMutation)
	createContainer(t, c, ns, "web", noMutation)
	eventually(t, "the container controller to work", func() bool {
		status, _ := containerReady(t, c, ns, "web")
		return status != ""
	})
	if build := getBuild(t, c, ns, "ignored"); build.Status.Phase != "" || len(build.Status.Conditions) != 0 {
		t.Fatalf("the core controllers must not reconcile a Build: %+v", build.Status)
	}
	requireNoJob(t, c, ns, "ignored")
}

func TestSetupStartsBuildWhenManagedEgressBecomesReady(t *testing.T) {
	testManagedEgressWatch(t, network.EgressManagedSubnetName)
}

func TestSetupStartsBuildOnRouterReadiness(t *testing.T) {
	for _, pending := range []string{"bedrock-egress-provider-services", "bedrock-egress-provider-transit", "bedrock-egress-snat-100-67-0-0-26-198-51-100-9"} {
		t.Run(pending, func(t *testing.T) {
			testManagedEgressWatch(t, pending)
		})
	}
}

func testManagedEgressWatch(t *testing.T, pending string) {
	t.Helper()
	c, cfg := startFreshEnv(t)
	ctx := t.Context()
	ns := seedBuildWithoutNetwork(t, c)
	setBuildEgressSettings(t, c)
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	seedBuildRouter(t, c, pending)
	createObject(t, c, managedBuildSubnet())
	if pending != network.EgressManagedSubnetName {
		must(t, fabrictest.MarkSubnetReady(ctx, c, network.EgressManagedSubnetName))
	}
	createObject(t, c, network.EgressAttachment(network.Config{}))
	startManager(t, cfg, SetupBuildsWithManager)
	createBuild(t, c, ns, "shop", withoutSubnet)
	eventually(t, "the managed egress gate", func() bool {
		phase, reason := buildPhase(t, c, ns, "shop")
		return phase == computev1.BuildPhasePending && reason == ReasonManagedEgressNotConfigured
	})
	requireNoJob(t, c, ns, "shop")
	switch pending {
	case network.EgressManagedSubnetName:
		must(t, fabrictest.MarkSubnetReady(ctx, c, pending))
	case "bedrock-egress-provider-services":
		must(t, fabrictest.MarkEipAllocated(ctx, c, pending, "100.66.0.2"))
	case "bedrock-egress-provider-transit":
		must(t, fabrictest.MarkEipAllocated(ctx, c, pending, "100.65.0.2"))
	default:
		must(t, fabrictest.MarkSnatRuleReady(ctx, c, pending))
	}
	must(t, wait.PollUntilContextTimeout(ctx, 200*time.Millisecond, buildGateRetry/2, true, func(ctx context.Context) (bool, error) {
		var job batchv1.Job
		err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: "shop"}, &job)
		return err == nil, client.IgnoreNotFound(err)
	}))
}

func TestBuildManagedEgressWatch(t *testing.T) {
	ctx := context.Background()
	c := buildNetworkClient(t)
	subnet := managedBuildSubnet()
	createObject(t, c, subnet)
	changes := managedEgressSubnetChanged()
	other := subnet.DeepCopy()
	other.SetName("other")
	if changes.Create(event.CreateEvent{Object: other}) || changes.Update(event.UpdateEvent{ObjectOld: subnet, ObjectNew: subnet}) {
		t.Fatal("an unrelated subnet or unchanged readiness triggered the watch")
	}
	must(t, fabrictest.MarkSubnetReady(ctx, c, subnet.GetName()))
	ready := subnet.DeepCopy()
	must(t, c.Get(ctx, client.ObjectKeyFromObject(subnet), ready))
	if !changes.Update(event.UpdateEvent{ObjectOld: subnet, ObjectNew: ready}) {
		t.Fatal("the watch missed the managed subnet becoming ready")
	}
	pending := createBuild(t, c, "acme-web", "pending", withoutSubnet)
	project := createBuild(t, c, "acme-web", "project", noBuildMutation)
	started := createBuild(t, c, "acme-api", "started", withoutSubnet)
	createBuild(t, c, "acme-web", "ungated", withoutSubnet)
	for _, build := range []*computev1.Build{&pending, &project, &started} {
		updateStatus(t, c, build, func(b *computev1.Build) {
			b.Status.Phase = computev1.BuildPhasePending
			b.Status.Reason = ReasonManagedEgressNotConfigured
		})
	}
	updateStatus(t, c, &started, func(b *computev1.Build) { b.Status.JobName = b.Name })
	workload := ready.DeepCopy()
	workload.SetName(network.TenantWorkloadSubnet)
	if !changes.Create(event.CreateEvent{Object: workload}) {
		t.Fatal("the watch missed the workload subnet")
	}
	for _, obj := range []client.Object{ready, workload, network.VPCAttachment(), buildNetworkObject(fabric.OvnEipGVK), buildNetworkObject(fabric.OvnSnatRuleGVK), buildNetworkObject(fabric.VpcGVK)} {
		got := newBuildReconciler(c).pendingBuilds(ctx, obj)
		if len(got) != 1 || got[0].NamespacedName != client.ObjectKeyFromObject(&pending) {
			t.Fatalf("managed egress requests %v", got)
		}
	}
}
