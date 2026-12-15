package operator

import (
	"maps"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
)

func labelsOf(samples []sample, desc string) [][]string {
	var all [][]string
	for _, s := range samples {
		if strings.Contains(s.desc.String(), `"`+desc+`"`) {
			all = append(all, s.labels)
		}
	}
	return all
}

func TestClusterSamplesExportConditionsPhaseAndPhaseStart(t *testing.T) {
	started := metav1.NewTime(time.Unix(1700000000, 0))
	cluster := v1alpha1.Cluster{}
	cluster.Name = "cluster"
	cluster.Status.Phase = v1alpha1.PhaseWorkers
	cluster.Status.Upgrade = &v1alpha1.UpgradeStatus{PhaseStartedAt: started}
	cluster.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionNodePortsScoped, Status: metav1.ConditionFalse, Reason: "Open", LastTransitionTime: started}}
	samples := clusterSamples(cluster)
	if got := labelsOf(samples, "bedrock_condition_status"); len(got) != 1 || got[0][2] != "NodePortsScoped" || got[0][3] != "Open" {
		t.Fatalf("conditions %v", got)
	}
	if samples[0].value != 0 {
		t.Errorf("False condition value %v", samples[0].value)
	}
	if got := labelsOf(samples, "bedrock_cluster_phase"); len(got) != 1 || got[0][0] != "Workers" {
		t.Errorf("phase %v", got)
	}
	if got := labelsOf(samples, "bedrock_cluster_upgrade_phase_start_timestamp_seconds"); len(got) != 1 {
		t.Errorf("phase start %v", got)
	}
}

func TestClusterSamplesSkipTenantLegsGuardedWithoutTenantLegs(t *testing.T) {
	cluster := v1alpha1.Cluster{}
	cluster.Status.Conditions = []metav1.Condition{{Type: v1alpha1.ConditionTenantLegsGuarded, Status: metav1.ConditionFalse, Reason: "NoTenantLegs"}}
	if got := labelsOf(clusterSamples(cluster), "bedrock_condition_status"); len(got) != 0 {
		t.Fatalf("exported %v", got)
	}
	cluster.Spec.TenantLegs = []v1alpha1.TenantLegSpec{{Interface: "eno1"}}
	if got := labelsOf(clusterSamples(cluster), "bedrock_condition_status"); len(got) != 1 {
		t.Fatalf("exported %v", got)
	}
}

func TestNodeUpgradeSamplesSkipSucceededSteps(t *testing.T) {
	upgrade := v1alpha1.NodeUpgrade{}
	upgrade.Spec.Node = "host-01"
	upgrade.Status.Steps = []v1alpha1.NodeUpgradeStepStatus{
		{Name: v1alpha1.StepBackup, State: v1alpha1.StepSucceeded, Attempt: 1},
		{Name: v1alpha1.StepK0sUpdate, State: v1alpha1.StepFailed, Attempt: 3},
	}
	samples := nodeUpgradeSamples(upgrade)
	if len(samples) != 2 || samples[0].value != 1 || samples[1].value != 3 || samples[0].labels[1] != "K0sUpdate" {
		t.Fatalf("samples %+v", samples)
	}
}

func TestHostSamplesCountControllersAndExportEtcdHealth(t *testing.T) {
	controller := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{EtcdHealthy: true}}}
	controller.Name = "c1"
	sick := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleControlPlane}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{}}}
	sick.Name = "c2"
	worker := v1alpha1.Host{Spec: v1alpha1.HostSpec{Roles: []string{v1alpha1.RoleWorkload}}, Status: v1alpha1.HostStatus{Checks: &v1alpha1.HostChecks{}}}
	worker.Name = "w1"
	samples := hostSamples([]v1alpha1.Host{controller, sick, worker})
	values := map[string]float64{}
	for _, s := range samples {
		if strings.Contains(s.desc.String(), `"bedrock_host_etcd_healthy"`) {
			values[s.labels[0]] = s.value
		}
		if strings.Contains(s.desc.String(), `"bedrock_controller_hosts"`) && s.value != 2 {
			t.Errorf("controllers %v", s.value)
		}
	}
	if len(values) != 2 || values["c1"] != 1 || values["c2"] != 0 {
		t.Fatalf("etcd health %v: workers have no etcd", values)
	}
}

// A host that needs a reboot and whose pre-lock check holds it is drained
// by no one; the alert BedrockHostRebootHeld reads these series.
func TestHostSamplesExportThePendingRebootAndItsPrecheck(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC))
	held := v1alpha1.Host{Status: v1alpha1.HostStatus{RebootRequired: true, RebootPrecheck: &v1alpha1.RebootGateStatus{CheckedAt: at, Message: "the Node n1 is cordoned"}}}
	held.Name = "n2"
	allowed := v1alpha1.Host{Status: v1alpha1.HostStatus{RebootRequired: true, RebootPrecheck: &v1alpha1.RebootGateStatus{Allowed: true, CheckedAt: at}}}
	allowed.Name = "n3"
	idle := v1alpha1.Host{}
	idle.Name = "n1"
	values := map[string]float64{}
	for _, s := range hostSamples([]v1alpha1.Host{held, allowed, idle}) {
		for _, name := range []string{"bedrock_host_reboot_required", "bedrock_host_reboot_precheck_allowed", "bedrock_host_reboot_precheck_timestamp_seconds"} {
			if strings.Contains(s.desc.String(), `"`+name+`"`) {
				values[name+"/"+s.labels[0]] = s.value
			}
		}
	}
	want := map[string]float64{
		"bedrock_host_reboot_required/n2": 1, "bedrock_host_reboot_required/n3": 1,
		"bedrock_host_reboot_precheck_allowed/n2": 0, "bedrock_host_reboot_precheck_allowed/n3": 1,
		"bedrock_host_reboot_precheck_timestamp_seconds/n2": float64(at.Unix()), "bedrock_host_reboot_precheck_timestamp_seconds/n3": float64(at.Unix()),
	}
	if !maps.Equal(values, want) {
		t.Fatalf("samples %v, want %v", values, want)
	}
}

func TestHostSamplesExportTheMaintenancePhaseStart(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	entered := metav1.NewTime(started.Add(3 * time.Minute))
	leaving := metav1.NewTime(started.Add(time.Hour))
	hosts := []v1alpha1.Host{
		{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.HostStatus{Maintenance: &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseEntering, StartedAt: started}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Status: v1alpha1.HostStatus{Maintenance: &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseInMaintenance, StartedAt: started, EnteredAt: &entered}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Status: v1alpha1.HostStatus{Maintenance: &v1alpha1.HostMaintenanceStatus{Phase: v1alpha1.MaintenancePhaseLeaving, StartedAt: started, EnteredAt: &entered, LeavingAt: &leaving}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n4"}},
	}
	values := map[string]float64{}
	for _, s := range hostSamples(hosts) {
		if strings.Contains(s.desc.String(), `"bedrock_host_maintenance_phase_start_timestamp_seconds"`) {
			values[s.labels[0]+"/"+s.labels[1]] = s.value
		}
	}
	want := map[string]float64{"n1/Entering": float64(started.Unix()), "n2/InMaintenance": float64(entered.Unix()), "n3/Leaving": float64(leaving.Unix())}
	if !maps.Equal(values, want) {
		t.Fatalf("samples %v, want %v", values, want)
	}
}

// H2: Fabric labels a gateway node whose provider uplink lost carrier; the
// label key names the provider network, so the operator exports it.
func TestUplinkSamplesExportTheProviderUplinksThatFabricMarksDown(t *testing.T) {
	node := func(name string, labels map[string]string) corev1.Node {
		return corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels}}
	}
	samples := uplinkSamples([]corev1.Node{
		node("e2e-0", map[string]string{"public.provider-network.cloudyfolks.io/uplink_down": "true", "public.provider-network.cloudyfolks.io/ready": "true"}),
		node("e2e-1", map[string]string{"services.provider-network.cloudyfolks.io/uplink_down": "false"}),
		node("e2e-2", map[string]string{".provider-network.cloudyfolks.io/uplink_down": "true"}),
	})
	got := labelsOf(samples, "bedrock_fabric_provider_uplink_down")
	if len(got) != 1 || strings.Join(got[0], "/") != "e2e-0/public" || samples[0].value != 1 {
		t.Fatalf("samples %v", got)
	}
}
