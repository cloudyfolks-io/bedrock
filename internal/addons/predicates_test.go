package addons

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"sigs.k8s.io/controller-runtime/pkg/event"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

func TestHostEventsPassOnlyForPreflightInputs(t *testing.T) {
	yes, no := true, false
	base := platformv1.Host{Spec: platformv1.HostSpec{Roles: []string{"workload"}}}
	withKVM := func(kvm *bool) *platformv1.Host {
		host := base.DeepCopy()
		host.Status.Checks = &platformv1.HostChecks{KVM: kvm, VarLibFreeBytes: 1}
		return host
	}
	busier := withKVM(&yes)
	busier.Status.Checks.VarLibFreeBytes = 2
	rolesChanged := withKVM(&yes)
	rolesChanged.Spec.Roles = []string{"workload", "control-plane"}
	cases := []struct {
		name     string
		old, new *platformv1.Host
		want     bool
	}{
		{"free space only", withKVM(&yes), busier, false},
		{"kvm appears", &base, withKVM(&yes), true},
		{"kvm flips", withKVM(&yes), withKVM(&no), true},
		{"kvm unchanged", withKVM(&no), withKVM(&no), false},
		{"roles change", withKVM(&yes), rolesChanged, true},
	}
	for _, c := range cases {
		if got := hostPreflightInputsChanged(c.old, c.new); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if hostKVMChanged(withKVM(&yes), rolesChanged) {
		t.Error("a role change is not a kvm change")
	}
}

func TestSettingEventsPassOnlyForTheSettingsTheAddonsRead(t *testing.T) {
	setting := func(name, value string) *platformv1.Setting {
		return &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: platformv1.SettingSpec{Value: value}}
	}
	for _, name := range []string{"loki.retention-days", "kata.enabled", "loki.enabled", "saxess.enabled", "saxess.host", "platform.host", "platform.tls-mode", "objectstorage.public-host", "objectstorage.public-aliases"} {
		if !settingValueChanged(setting(name, "1"), setting(name, "2")) {
			t.Errorf("%s change ignored", name)
		}
		if settingValueChanged(setting(name, "1"), setting(name, "1")) {
			t.Errorf("%s status-only change passed", name)
		}
	}
	if settingValueChanged(setting("overcommit.cpu", "1"), setting("overcommit.cpu", "2")) {
		t.Error("an unrelated setting passed")
	}
	if readSetting(setting("audit.level", "")) {
		t.Error("audit.level is read by the observability controller, not the addon controller")
	}
}

func TestNodeEventsPassOnlyForTheKVMLabel(t *testing.T) {
	node := func(labels map[string]string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Labels: labels}}
	}
	if nodeKVMLabelChanged(node(map[string]string{"a": "1"}), node(map[string]string{"a": "2"})) {
		t.Error("another label passed")
	}
	if !nodeKVMLabelChanged(node(map[string]string{LabelKVM: "true"}), node(nil)) {
		t.Error("a removed kvm label was ignored")
	}
	if !nodeKVMLabelChanged(node(nil), node(map[string]string{LabelKVM: "true"})) {
		t.Error("an added kvm label was ignored")
	}
}

func TestAddonWorkloadEventsReachTheirAddon(t *testing.T) {
	owned := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "loki", ResourceVersion: "1", Labels: map[string]string{commonv1.LabelKind: "Addon", commonv1.LabelName: "loki"}}}
	other := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "monitoring", Name: "grafana", ResourceVersion: "1"}}
	p := addonWorkloadPredicate()
	if !p.Delete(event.DeleteEvent{Object: owned}) {
		t.Fatal("deleting an addon workload must reconcile its addon")
	}
	if p.Delete(event.DeleteEvent{Object: other}) {
		t.Fatal("a workload of no addon is ignored")
	}
	changed := owned.DeepCopy()
	changed.ResourceVersion = "2"
	if !p.Update(event.UpdateEvent{ObjectOld: owned, ObjectNew: changed}) {
		t.Fatal("a status change of an addon workload must reconcile its addon")
	}
	if p.Update(event.UpdateEvent{ObjectOld: owned, ObjectNew: owned.DeepCopy()}) {
		t.Fatal("a resync without change is ignored")
	}
	if p.Create(event.CreateEvent{Object: owned}) {
		t.Fatal("the addon itself creates its workloads; a create event adds nothing")
	}
	if name, ok := addonOf(owned); !ok || name != "loki" {
		t.Fatalf("owner %q %v", name, ok)
	}
}
