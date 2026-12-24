package operator

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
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

func TestClusterSamplesExportConditions(t *testing.T) {
	started := metav1.NewTime(time.Unix(1700000000, 0))
	cluster := platformv1.Cluster{}
	cluster.Name = "cluster"
	cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionNodePortsScoped, Status: metav1.ConditionFalse, Reason: "Open", LastTransitionTime: started}}
	samples := clusterSamples(cluster)
	if got := labelsOf(samples, "bedrock_condition_status"); len(got) != 1 || got[0][2] != "NodePortsScoped" || got[0][3] != "Open" {
		t.Fatalf("conditions %v", got)
	}
	if samples[0].value != 0 {
		t.Errorf("False condition value %v", samples[0].value)
	}
}

func TestClusterSamplesSkipTenantLegsGuardedWithoutTenantLegs(t *testing.T) {
	cluster := platformv1.Cluster{}
	cluster.Status.Conditions = []metav1.Condition{{Type: platformv1.ConditionTenantLegsGuarded, Status: metav1.ConditionFalse, Reason: "NoTenantLegs"}}
	if got := labelsOf(clusterSamples(cluster), "bedrock_condition_status"); len(got) != 0 {
		t.Fatalf("exported %v", got)
	}
	cluster.Spec.TenantLegs = []platformv1.TenantLegSpec{{Interface: "eno1"}}
	if got := labelsOf(clusterSamples(cluster), "bedrock_condition_status"); len(got) != 1 {
		t.Fatalf("exported %v", got)
	}
}

func TestHostSamplesCountControllersAndExportEtcdHealth(t *testing.T) {
	controller := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{EtcdHealthy: true}}}
	controller.Name = "c1"
	sick := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleControlPlane}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{}}}
	sick.Name = "c2"
	worker := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{platformv1.RoleWorkload}}, Status: platformv1.HostStatus{Checks: &platformv1.HostChecks{}}}
	worker.Name = "w1"
	samples := hostSamples([]platformv1.Host{controller, sick, worker})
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

func TestHostSamplesExportTheMaintenancePhaseStart(t *testing.T) {
	started := metav1.NewTime(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	entered := metav1.NewTime(started.Add(3 * time.Minute))
	leaving := metav1.NewTime(started.Add(time.Hour))
	hosts := []platformv1.Host{
		{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: platformv1.HostStatus{Maintenance: &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseEntering, StartedAt: started}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n2"}, Status: platformv1.HostStatus{Maintenance: &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseInMaintenance, StartedAt: started, EnteredAt: &entered}}},
		{ObjectMeta: metav1.ObjectMeta{Name: "n3"}, Status: platformv1.HostStatus{Maintenance: &platformv1.HostMaintenanceStatus{Phase: platformv1.MaintenancePhaseLeaving, StartedAt: started, EnteredAt: &entered, LeavingAt: &leaving}}},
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

// An alert reads the garbage collection of the registry, which blocks pushes
// while it does not end.
func TestAddonSamplesExportOnlyTheGarbageCollection(t *testing.T) {
	addon := platformv1.Addon{ObjectMeta: metav1.ObjectMeta{Name: "registry"}}
	addon.Status.Conditions = []metav1.Condition{
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Ready"},
		{Type: "GarbageCollection", Status: metav1.ConditionFalse, Reason: "Restoring"},
	}
	got := labelsOf(addonSamples([]platformv1.Addon{addon}), "bedrock_condition_status")
	if len(got) != 1 || !slices.Equal(got[0], []string{"Addon", "registry", "GarbageCollection", "Restoring"}) {
		t.Fatalf("conditions %v", got)
	}
}
