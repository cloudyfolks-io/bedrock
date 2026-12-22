package network

import (
	"context"
	"crypto/x509"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	bedrockapi "github.com/cloudyfolks-io/bedrock/api"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

var ovnEpoch = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

func TestOVNTLSFilesHashIsWhatTheReloadScriptWrites(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum is not installed")
	}
	dir := t.TempDir()
	data := map[string][]byte{"cacert": []byte("ca\n"), "cert": []byte("cert\n"), "key": []byte("key\n")}
	for name, content := range data {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The pipeline of tls_files_hash in Fabric's fabric-tls-reload.sh.
	script := fmt.Sprintf("sha256sum %[1]s/cacert %[1]s/cert %[1]s/key | sha256sum | awk '{print $1}'", dir)
	output, err := exec.Command("sh", "-c", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := OVNTLSFilesHash(dir, data), strings.TrimSpace(string(output)); got != want {
		t.Fatalf("hash %s, the script writes %s", got, want)
	}
}

func TestNewOVNSecretsKeepTheCAKeyAndChooseTheLifetimes(t *testing.T) {
	fabricTLS, ca, err := OVNTLSSecrets(ovnEpoch)
	if err != nil {
		t.Fatal(err)
	}
	state := readOVNTLSState(*fabricTLS, ca)
	if !state.Kept || state.KeptCA == nil {
		t.Fatalf("the CA Secret must hold the key of the CA: %+v", state)
	}
	if got := state.Leaf.NotAfter.Sub(ovnEpoch); got != OVNLeafLifetime || OVNLeafLifetime != 2*365*24*time.Hour {
		t.Errorf("leaf lifetime %s", got)
	}
	if got := state.KeptCA.NotAfter.Sub(ovnEpoch); got != OVNCALifetime || OVNCALifetime != 10*365*24*time.Hour {
		t.Errorf("CA lifetime %s", got)
	}
	if ca.Namespace != "bedrock-pki" || ca.Name != "fabric-tls-ca" || ca.Type != corev1.SecretTypeTLS {
		t.Errorf("CA Secret %s/%s %s", ca.Namespace, ca.Name, ca.Type)
	}
	if err := validateOVNTLSSecret(*fabricTLS, ovnEpoch); err != nil {
		t.Fatal(err)
	}
	half := OVNLeafLifetime / 2
	if OVNLeafRenewBefore <= half || OVNLeafRenewBefore >= OVNLeafLifetime {
		t.Errorf("the renewal at %s before the end must come before half of the life (%s), where Fabric's own rotation makes a new CA", OVNLeafRenewBefore, half)
	}
}

func TestTheReleaseTurnsOffTheRotationOfTheFabricController(t *testing.T) {
	values, err := os.ReadFile(filepath.Join("..", "..", "release", "values", "fabric.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(values), `kubeOvnTlsRotationInterval: "0"`) {
		t.Fatal("release/values/fabric.yaml must set networking.kubeOvnTlsRotationInterval to 0: Fabric would replace fabric-tls with a new CA at half of the life of the certificate")
	}
}

// ovnWorld is a Fabric with TLS: three ovn-central pods, three ovs-ovn pods
// and one Fabric controller. Each pod holds the files it loaded last; sync
// plays the kubelet and the reload script.
type ovnWorld struct {
	t      *testing.T
	c      client.Client
	now    time.Time
	loaded map[string]map[string][]byte
	down   map[string]bool
}

var ovnPods = map[string]string{
	"ovn-central-0": "ovn-central", "ovn-central-1": "ovn-central", "ovn-central-2": "ovn-central",
	"ovs-ovn-a": "ovs", "ovs-ovn-b": "ovs", "ovs-ovn-c": "ovs",
	"fabric-controller-x": "fabric-controller",
}

func ovnScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := bedrockapi.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

func ovnWorkloads() []client.Object {
	central := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "ovn-central"},
		Spec: appsv1.DeploymentSpec{Replicas: ptr.To[int32](3), Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{
			{Name: "ovn-central", Env: []corev1.EnvVar{{Name: "ENABLE_SSL", Value: "true"}}},
		}}}},
		Status: appsv1.DeploymentStatus{Replicas: 3, ReadyReplicas: 3, UpdatedReplicas: 3},
	}
	controller := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "fabric-controller"},
		Spec:       appsv1.DeploymentSpec{Replicas: ptr.To[int32](1)},
		Status:     appsv1.DeploymentStatus{Replicas: 1, ReadyReplicas: 1, UpdatedReplicas: 1},
	}
	ovs := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: "ovs-ovn"},
		Status:     appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberReady: 3},
	}
	objects := []client.Object{central, controller, ovs, &platformv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: platformv1.ClusterName}}}
	for name, app := range ovnPods {
		objects = append(objects, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: name, Labels: map[string]string{"app": app}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		})
	}
	return objects
}

func newOVNWorld(t *testing.T, objects ...client.Object) *ovnWorld {
	t.Helper()
	w := &ovnWorld{t: t, now: ovnEpoch, loaded: map[string]map[string][]byte{}, down: map[string]bool{}}
	w.c = fake.NewClientBuilder().WithScheme(ovnScheme(t)).WithObjects(append(ovnWorkloads(), objects...)...).Build()
	w.sync()
	return w
}

func (w *ovnWorld) renewer() *OVNTLSRenewer {
	return &OVNTLSRenewer{Client: w.c, Reader: w.c, Exec: w.exec, Now: func() time.Time { return w.now }}
}

func (w *ovnWorld) exec(_ context.Context, _, pod, container string, command []string) ([]byte, error) {
	if w.down[pod] {
		return nil, fmt.Errorf("pod %s is away", pod)
	}
	data := w.loaded[pod]
	if data == nil {
		return nil, fmt.Errorf("no files")
	}
	hash := OVNTLSFilesHash(ovnTLSDir, data)
	if container == "fabric-controller" {
		if command[0] != "sh" {
			w.t.Errorf("the controller has no hash file: %v", command)
		}
		return []byte(hash + "  -\n"), nil
	}
	if command[0] != "cat" || !strings.HasPrefix(command[1], "/tmp/fabric-") {
		w.t.Errorf("command %v", command)
	}
	return []byte(hash), nil
}

func (w *ovnWorld) secret(namespace, name string) (corev1.Secret, bool) {
	w.t.Helper()
	var secret corev1.Secret
	err := w.c.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: name}, &secret)
	if err != nil {
		return secret, false
	}
	return secret, true
}

func (w *ovnWorld) fabricTLS() map[string][]byte {
	w.t.Helper()
	secret, found := w.secret(OVNTLSSecretNamespace, OVNTLSSecretName)
	if !found {
		return nil
	}
	return secret.Data
}

// sync loads the current fabric-tls into the given pods, or all.
func (w *ovnWorld) sync(pods ...string) {
	if len(pods) == 0 {
		for name := range ovnPods {
			pods = append(pods, name)
		}
	}
	data := w.fabricTLS()
	for _, pod := range pods {
		if data != nil {
			w.loaded[pod] = map[string][]byte{"cacert": data["cacert"], "cert": data["cert"], "key": data["key"]}
		}
	}
}

// talk checks that every pair of pods accepts the certificate of the
// other with the files each holds: a TLS connection between them works.
func (w *ovnWorld) talk() {
	w.t.Helper()
	for a, filesA := range w.loaded {
		for b, filesB := range w.loaded {
			roots := x509.NewCertPool()
			if !roots.AppendCertsFromPEM(filesB["cacert"]) {
				w.t.Fatalf("%s has no CA", b)
			}
			leaf, err := parseCertificatePEM(filesA["cert"])
			if err != nil {
				w.t.Fatal(err)
			}
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: w.now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
				w.t.Fatalf("%s refuses %s: %v", b, a, err)
			}
		}
	}
}

func (w *ovnWorld) tick() time.Duration {
	w.t.Helper()
	wait, err := w.renewer().Tick(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return wait
}

func (w *ovnWorld) phase() string {
	ca, _ := w.secret(OVNCASecretNamespace, OVNCASecretName)
	return ca.Annotations[AnnotationOVNCARotation]
}

func legacyFabricTLS(t *testing.T) *corev1.Secret {
	t.Helper()
	secret, err := OVNTLSSecret(ovnEpoch.Add(-400 * 24 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestAClusterWithoutTheCAKeyMovesToANewCAInThreeStepsWithoutABreak(t *testing.T) {
	legacy := legacyFabricTLS(t)
	w := newOVNWorld(t, legacy)
	oldKey := string(legacy.Data["key"])
	w.tick()
	if w.phase() != OVNRotationTrustBoth {
		t.Fatalf("phase %q", w.phase())
	}
	ca, _ := w.secret(OVNCASecretNamespace, OVNCASecretName)
	if _, problem := keptCA(ca); problem != "" {
		t.Fatal(problem)
	}
	steps := []struct{ phase, next string }{{OVNRotationTrustBoth, OVNRotationNewLeaf}, {OVNRotationNewLeaf, OVNRotationNewCAOnly}, {OVNRotationNewCAOnly, ""}}
	for _, step := range steps {
		before := w.fabricTLS()
		w.tick()
		after := w.fabricTLS()
		if string(before["cacert"]) == string(after["cacert"]) && string(before["cert"]) == string(after["cert"]) {
			t.Fatalf("%s: fabric-tls did not change", step.phase)
		}
		switch step.phase {
		case OVNRotationTrustBoth:
			if len(parseCertificates(after["cacert"])) != 2 || string(after["key"]) != oldKey {
				t.Fatalf("step 1 trusts both CAs and keeps the key")
			}
		case OVNRotationNewLeaf:
			if len(parseCertificates(after["cacert"])) != 2 || string(after["key"]) == oldKey {
				t.Fatalf("step 2 brings a new key and still trusts both")
			}
		case OVNRotationNewCAOnly:
			if len(parseCertificates(after["cacert"])) != 1 {
				t.Fatalf("step 3 trusts only the new CA")
			}
		}
		// Half of the members load the new files: everyone still talks,
		// and the step waits for the rest.
		w.sync("ovn-central-0", "ovs-ovn-a", "fabric-controller-x")
		w.talk()
		w.tick()
		if w.phase() != step.phase {
			t.Fatalf("%s: moved on before every member loaded the files", step.phase)
		}
		w.down["ovs-ovn-b"] = true
		w.sync()
		w.talk()
		w.tick()
		if w.phase() != step.phase {
			t.Fatalf("%s: moved on without an answer of ovs-ovn-b", step.phase)
		}
		delete(w.down, "ovs-ovn-b")
		w.tick()
		if w.phase() != step.next {
			t.Fatalf("%s: phase %q, want %q", step.phase, w.phase(), step.next)
		}
	}
	state, _ := ReadOVNTLSState(context.Background(), w.c)
	if !state.Kept || len(state.CAs) != 1 {
		t.Fatalf("the key of the new CA is kept: %+v", state)
	}
}

func TestTheRotationResumesWithANewOperatorAndPausesWithTheSetting(t *testing.T) {
	w := newOVNWorld(t, legacyFabricTLS(t))
	w.tick()
	w.tick()
	w.sync()
	setting := &platformv1.Setting{ObjectMeta: metav1.ObjectMeta{Name: settings.OVNTLSAutoRenew}, Spec: platformv1.SettingSpec{Value: "false"}}
	if err := w.c.Create(context.Background(), setting); err != nil {
		t.Fatal(err)
	}
	before := w.fabricTLS()
	w.tick()
	if w.phase() != OVNRotationTrustBoth || string(w.fabricTLS()["cert"]) != string(before["cert"]) {
		t.Fatal("the Setting false pauses the rotation")
	}
	if err := w.c.Delete(context.Background(), setting); err != nil {
		t.Fatal(err)
	}
	// Every tick uses a new renewer: the phase is only in the CA Secret.
	w.tick()
	if w.phase() != OVNRotationNewLeaf {
		t.Fatalf("phase %q", w.phase())
	}
}

func TestTheRotationWaitsForAFullFabric(t *testing.T) {
	w := newOVNWorld(t, legacyFabricTLS(t))
	var ovs appsv1.DaemonSet
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: "ovs-ovn"}, &ovs); err != nil {
		t.Fatal(err)
	}
	ovs.Status.NumberReady = 2
	if err := w.c.Status().Update(context.Background(), &ovs); err != nil {
		t.Fatal(err)
	}
	w.tick()
	if _, found := w.secret(OVNCASecretNamespace, OVNCASecretName); found {
		t.Fatal("no rotation while an ovs-ovn pod is not ready")
	}
}

func TestAKeptCARenewsTheCertificateAndItsOwnCertificate(t *testing.T) {
	fabricTLS, ca, err := OVNTLSSecrets(ovnEpoch)
	if err != nil {
		t.Fatal(err)
	}
	w := newOVNWorld(t, fabricTLS, ca)
	w.now = ovnEpoch.Add(OVNLeafLifetime - OVNLeafRenewBefore - time.Hour)
	if wait := w.tick(); wait != ovnTLSIdle || string(w.fabricTLS()["cert"]) != string(fabricTLS.Data["cert"]) {
		t.Fatal("nothing is due yet")
	}
	w.now = ovnEpoch.Add(OVNLeafLifetime - OVNLeafRenewBefore + time.Hour)
	w.tick()
	renewed := w.fabricTLS()
	if string(renewed["cert"]) == string(fabricTLS.Data["cert"]) || string(renewed["cacert"]) != string(fabricTLS.Data["cacert"]) {
		t.Fatal("the certificate is renewed from the same CA")
	}
	w.sync("ovs-ovn-a")
	w.talk()
	leaf, _ := parseCertificatePEM(renewed["cert"])
	if !leaf.NotAfter.Equal(w.now.Add(OVNLeafLifetime).Truncate(time.Second)) {
		t.Fatalf("leaf ends at %s", leaf.NotAfter)
	}
	// Every year the certificate is renewed again, until the CA itself is
	// due eight years later: same key, a new end date.
	for w.now.Before(ovnEpoch.Add(OVNCALifetime - OVNCARenewBefore)) {
		w.now = w.now.Add(30 * 24 * time.Hour)
		w.tick()
		w.sync()
		w.talk()
	}
	after := w.fabricTLS()
	newCA, _ := parseCertificatePEM(after["cacert"])
	oldCA, _ := parseCertificatePEM(fabricTLS.Data["cacert"])
	if newCA.NotAfter.Before(w.now.Add(OVNCALifetime-time.Hour)) || string(newCA.RawSubject) != string(oldCA.RawSubject) || string(newCA.SubjectKeyId) != string(oldCA.SubjectKeyId) {
		t.Fatalf("the CA is signed again for its key: %s", newCA.NotAfter)
	}
	// A member with the old CA certificate and one with the new one talk.
	w.sync("ovn-central-1")
	w.talk()
	if state, _ := ReadOVNTLSState(context.Background(), w.c); !state.Kept {
		t.Fatal("the renewed CA is still kept")
	}
}

func TestOVNTLSRenewalWaitsForANewerRelease(t *testing.T) {
	w := newOVNWorld(t)
	var cluster platformv1.Cluster
	if err := w.c.Get(context.Background(), client.ObjectKey{Name: platformv1.ClusterName}, &cluster); err != nil {
		t.Fatal(err)
	}
	cluster.Status.Version = "v0.1.0"
	if err := w.c.Update(context.Background(), &cluster); err != nil {
		t.Fatal(err)
	}
	for embedded, want := range map[string]string{"v0.2.0": "the release is being applied", "v0.1.0": ""} {
		r := w.renewer()
		r.Release = embedded
		if got, err := r.fabricProblem(context.Background()); err != nil || got != want {
			t.Errorf("operator %s: problem %q, %v", embedded, got, err)
		}
	}
}
