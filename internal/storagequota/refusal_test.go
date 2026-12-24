package storagequota

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/internal/testenv"
)

func TestMain(m *testing.M) { testenv.Main(m) }

const refusedFast = `persistentvolumeclaims "data" is forbidden: exceeded quota: project-quota-x, requested: requests.storage=10Gi,vt-fast.storageclass.storage.k8s.io/requests.storage=10Gi, used: requests.storage=5Gi,vt-fast.storageclass.storage.k8s.io/requests.storage=5Gi, limited: requests.storage=12Gi,vt-fast.storageclass.storage.k8s.io/requests.storage=12Gi`

func TestSentenceNamesTheVolumeType(t *testing.T) {
	for message, want := range map[string]string{
		refusedFast: `the quota of the project for the volume type "fast" is too small: 10Gi more are requested and 5Gi of 12Gi are used`,
		`exceeded quota: q, requested: block.storageclass.storage.k8s.io/requests.storage=1Gi, used: block.storageclass.storage.k8s.io/requests.storage=0, limited: block.storageclass.storage.k8s.io/requests.storage=0`: `the quota of the project for the volume type "block" is too small: 1Gi more are requested and 0 of 0 are used`,
		`exceeded quota: q, requested: requests.storage=2Gi, used: requests.storage=9Gi, limited: requests.storage=10Gi`:                                                                                                  `the storage quota of the project is too small: 2Gi more are requested and 9Gi of 10Gi are used`,
	} {
		if got, ok := Sentence(message); !ok || got != want {
			t.Errorf("Sentence(%q) = %q, %v", message, got, ok)
		}
	}
	for _, message := range []string{
		"",
		"admission webhook refused",
		`exceeded quota: q, requested: count/virtualmachines.compute.cloudyfolks.io=1, used: count/virtualmachines.compute.cloudyfolks.io=1, limited: count/virtualmachines.compute.cloudyfolks.io=1`,
	} {
		if got, ok := Sentence(message); ok {
			t.Errorf("Sentence(%q) = %q", message, got)
		}
	}
}

// The API server writes the message that Sentence reads.
func TestSentenceReadsTheRefusalOfTheAPIServer(t *testing.T) {
	ctx := context.Background()
	c, err := client.New(testenv.Start(t, testenv.Options{}), client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "refusal"}}
	if err := c.Create(ctx, namespace); err != nil {
		t.Fatal(err)
	}
	limit := corev1.ResourceList{Key("fast"): resource.MustParse("1Gi")}
	quota := &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Namespace: "refusal", Name: "project"},
		Spec:       corev1.ResourceQuotaSpec{Hard: limit},
	}
	if err := c.Create(ctx, quota); err != nil {
		t.Fatal(err)
	}
	quota.Status = corev1.ResourceQuotaStatus{Hard: limit, Used: corev1.ResourceList{Key("fast"): resource.MustParse("0")}}
	if err := c.Status().Update(ctx, quota); err != nil {
		t.Fatal(err)
	}
	class := "vt-fast"
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "refusal", Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: &class,
			Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
		},
	}
	// The API server checks a claim against its cache of the quota, which gets
	// the status a moment later. A dry run is checked and leaves nothing.
	var refused error
	for deadline := time.Now().Add(30 * time.Second); refused == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the claim over the type quota is not refused")
		}
		refused = c.Create(ctx, claim.DeepCopy(), client.DryRunAll)
	}
	want := `the quota of the project for the volume type "fast" is too small: 2Gi more are requested and 0 of 1Gi are used`
	if got, ok := Sentence(refused.Error()); !ok || got != want {
		t.Fatalf("Sentence(%q) = %q, %v", refused.Error(), got, ok)
	}
}

func dataVolume(conditions ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1", "kind": "DataVolume",
		"metadata": map[string]any{"name": "data", "namespace": "ns"},
		"status":   map[string]any{"conditions": conditions},
	}}
}

func claim(name string, phase corev1.PersistentVolumeClaimPhase) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: name, UID: "target"},
		Status:     corev1.PersistentVolumeClaimStatus{Phase: phase},
	}
}

func claimEvent(reason, message string) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Namespace: "ns", Name: "data." + reason},
		InvolvedObject: corev1.ObjectReference{Kind: "PersistentVolumeClaim", Namespace: "ns", Name: "data", UID: "target"},
		Reason:         reason,
		Message:        message,
	}
}

func eventReader(objects ...client.Object) client.Reader {
	index := func(field func(*corev1.Event) string) client.IndexerFunc {
		return func(o client.Object) []string { return []string{field(o.(*corev1.Event))} }
	}
	return fake.NewClientBuilder().WithObjects(objects...).
		WithIndex(&corev1.Event{}, "involvedObject.kind", index(func(e *corev1.Event) string { return e.InvolvedObject.Kind })).
		WithIndex(&corev1.Event{}, "involvedObject.name", index(func(e *corev1.Event) string { return e.InvolvedObject.Name })).
		Build()
}

func TestOfClaim(t *testing.T) {
	ofType := `the quota of the project for the volume type "fast" is too small: 10Gi more are requested and 5Gi of 12Gi are used`
	temporary := ofType + temporaryNote
	refusedCondition := map[string]any{"type": "Bound", "status": "False", "reason": "ErrExceededQuota", "message": refusedFast}
	prime := claim("prime-target", corev1.ClaimPending)
	prime.UID = "prime"
	// CDI copies the event of its prime claim with the name in front.
	copied := claimEvent("ErrExceededQuota", "[prime-target] : "+refusedFast)
	scratch := claim("prime-target-scratch", corev1.ClaimPending)
	scratch.UID = "scratch"
	old := claimEvent("ErrCreatingPVCPrime", refusedFast)
	old.InvolvedObject.UID = "gone"
	for name, test := range map[string]struct {
		dv      *unstructured.Unstructured
		objects []client.Object
		want    string
	}{
		"the claim itself is refused":      {dv: dataVolume(refusedCondition), want: ofType},
		"a claim that exists is admitted":  {dv: dataVolume(refusedCondition), objects: []client.Object{claim("data", corev1.ClaimBound)}},
		"the temporary claim is refused":   {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), claimEvent("ErrCreatingPVCPrime", refusedFast)}, want: temporary},
		"the temporary claim exists now":   {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), prime, claimEvent("ErrCreatingPVCPrime", refusedFast)}},
		"a scratch or clone claim":         {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), prime, claimEvent("ErrExceededQuota", refusedFast)}, want: temporary},
		"a refused scratch claim":          {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), prime, copied}, want: temporary},
		"the scratch claim exists now":     {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), prime, scratch, copied}},
		"the disk is bound":                {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimBound), claimEvent("ErrExceededQuota", refusedFast)}},
		"the event of an earlier claim":    {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), old}},
		"an event that is not about quota": {dv: dataVolume(), objects: []client.Object{claim("data", corev1.ClaimPending), claimEvent("ErrCreatingPVCPrime", "boom")}},
		"no claim yet":                     {dv: dataVolume()},
	} {
		got, err := OfClaim(context.Background(), eventReader(test.objects...), test.dv)
		if err != nil || got != test.want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
}

func TestRoom(t *testing.T) {
	quota := func(used map[corev1.ResourceName]string, hard map[corev1.ResourceName]string) corev1.ResourceQuota {
		list := func(in map[corev1.ResourceName]string) corev1.ResourceList {
			out := corev1.ResourceList{}
			for name, value := range in {
				out[name] = resource.MustParse(value)
			}
			return out
		}
		return corev1.ResourceQuota{Status: corev1.ResourceQuotaStatus{Hard: list(hard), Used: list(used)}}
	}
	typed := quota(map[corev1.ResourceName]string{Key("fast"): "5Gi"}, map[corev1.ResourceName]string{Key("fast"): "12Gi"})
	total := quota(map[corev1.ResourceName]string{corev1.ResourceRequestsStorage: "9Gi"}, map[corev1.ResourceName]string{corev1.ResourceRequestsStorage: "10Gi"})
	for name, test := range map[string]struct {
		quotas     []corev1.ResourceQuota
		volumeType string
		need       string
		want       string
	}{
		"fits":          {quotas: []corev1.ResourceQuota{typed}, volumeType: "fast", need: "7Gi"},
		"other type":    {quotas: []corev1.ResourceQuota{typed}, volumeType: "block", need: "70Gi"},
		"type is full":  {quotas: []corev1.ResourceQuota{typed}, volumeType: "fast", need: "8Gi", want: `the quota of the project for the volume type "fast" is too small: 8Gi more are requested and 5Gi of 12Gi are used`},
		"total is full": {quotas: []corev1.ResourceQuota{total}, volumeType: "block", need: "2Gi", want: `the storage quota of the project is too small: 2Gi more are requested and 9Gi of 10Gi are used`},
		"no quota":      {volumeType: "block", need: "2Gi"},
	} {
		if got := Room(test.quotas, test.volumeType, resource.MustParse(test.need)); got != test.want {
			t.Errorf("%s: %q", name, got)
		}
	}
}
