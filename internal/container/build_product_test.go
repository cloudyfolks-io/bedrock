package container

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	testCommit = "0123456789abcdef0123456789abcdef01234567"
)

func testCA(t testing.TB) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "gitlab.test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	must(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestValidCABundleAcceptsOnlyCertificates(t *testing.T) {
	ca := testCA(t)
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("secret")})
	cases := map[string]struct {
		raw  []byte
		want bool
	}{
		"one certificate":         {ca, true},
		"two certificates":        {append(append([]byte{}, ca...), ca...), true},
		"empty":                   {nil, false},
		"a token":                 {[]byte("glpat-0123456789"), false},
		"a private key":           {key, false},
		"certificate then key":    {append(append([]byte{}, ca...), key...), false},
		"certificate then text":   {append(append([]byte{}, ca...), []byte("token")...), false},
		"broken certificate body": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte("nope")}), false},
	}
	for name, tc := range cases {
		if got := validCABundle(tc.raw); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
}

func TestGitCAReachesOnlyTheCloneContainerAsAFile(t *testing.T) {
	for _, buildType := range []string{computev1.BuildTypeDockerfile, computev1.BuildTypeBuildpacks} {
		for _, auth := range []bool{true, false} {
			in := baseBuildInput()
			in.Build.Spec.Type = buildType
			in.GitAuth, in.GitCA = auth, true
			job, _ := mustRenderBuild(t, in)
			pod := job.Spec.Template.Spec
			var volume *corev1.Volume
			for i := range pod.Volumes {
				if pod.Volumes[i].Name == "git-ca" {
					volume = &pod.Volumes[i]
				}
			}
			if volume == nil || volume.Secret == nil || volume.Secret.SecretName != "git-credentials" ||
				!reflect.DeepEqual(volume.Secret.Items, []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}}) {
				t.Fatalf("%s: the CA volume must project only the key ca.crt: %+v", buildType, volume)
			}
			for _, c := range append(append([]corev1.Container{}, pod.InitContainers...), pod.Containers...) {
				mounted := false
				for _, mount := range c.VolumeMounts {
					mounted = mounted || mount.Name == "git-ca"
					if mount.Name == "git-ca" && (!mount.ReadOnly || mount.MountPath != "/git-ca") {
						t.Errorf("%s: mount %+v", c.Name, mount)
					}
				}
				env := map[string]corev1.EnvVar{}
				for _, e := range c.Env {
					env[e.Name] = e
				}
				if isClone := c.Name == "git-clone"; mounted != isClone || (env["GIT_SSL_CAINFO"].Value == "/git-ca/ca.crt") != isClone {
					t.Errorf("%s/%s: CA mounted %v, env %+v", buildType, c.Name, mounted, env["GIT_SSL_CAINFO"])
				}
				if _, hasToken := env["GIT_TOKEN"]; hasToken != (auth && c.Name == "git-clone") {
					t.Errorf("%s/%s: token env %v with auth %v", buildType, c.Name, hasToken, auth)
				}
			}
		}
	}
	job, _ := mustRenderBuild(t, baseBuildInput())
	for _, volume := range job.Spec.Template.Spec.Volumes {
		if volume.Name == "git-ca" {
			t.Fatal("a build with no CA must have no CA volume")
		}
	}
}

func runReportScript(t *testing.T, script string, fakes map[string]string, env ...string) (string, int) {
	t.Helper()
	bin, out := t.TempDir(), filepath.Join(t.TempDir(), "termination-log")
	for name, body := range fakes {
		must(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755))
	}
	script = strings.ReplaceAll(script, cnbLifecycleDir, bin+"/")
	cmd := exec.Command("sh", "-c", script, "step", "build", "--output", "type=image")
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH"), "TERMINATION_LOG=" + out}, env...)
	code := 0
	if raw, err := cmd.CombinedOutput(); err != nil {
		exit, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("%v\n%s", err, raw)
		}
		code = exit.ExitCode()
	}
	message, _ := os.ReadFile(out)
	return string(message), code
}

func TestBuildKitScriptReportsTheDigestOnlyAfterASuccessfulPush(t *testing.T) {
	metadata := filepath.Join(t.TempDir(), "metadata.json")
	writer := func(body string) string {
		return `for last; do :; done
[ "$1" = build ] || exit 64
[ "$last" = "` + metadata + `" ] || exit 65
cat > "$last" <<'JSON'
` + body + `
JSON
`
	}
	pretty := "{\n  \"containerimage.config.digest\": \"sha256:" + strings.Repeat("c", 64) + "\",\n  \"containerimage.digest\": \"" + testDigest + "\",\n  \"image.name\": \"registry.test/acme/shop:1\"\n}"
	compact := `{"containerimage.digest":"` + testDigest + `","image.name":"r.test/a:1"}`
	for name, body := range map[string]string{"pretty": pretty, "compact": compact} {
		if message, code := runReportScript(t, buildkitScript, map[string]string{"buildctl-daemonless.sh": writer(body)}, "BUILD_METADATA_FILE="+metadata); code != 0 || message != testDigest {
			t.Errorf("%s: exit %d, message %q", name, code, message)
		}
	}
	for name, body := range map[string]string{"no digest": `{"image.name":"r.test/a:1"}`, "short digest": `{"containerimage.digest":"sha256:abc"}`, "not json": "<html>"} {
		if message, code := runReportScript(t, buildkitScript, map[string]string{"buildctl-daemonless.sh": writer(body)}, "BUILD_METADATA_FILE="+metadata); code != 0 || message != "" {
			t.Errorf("%s: exit %d, message %q; a build with no readable digest still succeeds with no message", name, code, message)
		}
	}
	failing := writer(compact) + "exit 7\n"
	if message, code := runReportScript(t, buildkitScript, map[string]string{"buildctl-daemonless.sh": failing}, "BUILD_METADATA_FILE="+metadata); code != 7 || message != "" {
		t.Errorf("failed build: exit %d, message %q; the message must stay empty so the kubelet reads the log", code, message)
	}
}

func TestExporterScriptReportsTheDigestOfTheReport(t *testing.T) {
	report := filepath.Join(t.TempDir(), "report.toml")
	must(t, os.WriteFile(report, []byte("[build]\n[image]\n  tags = [\"registry.test/acme/shop:1\"]\n  digest = \""+testDigest+"\"\n  image-id = \"\"\n"), 0o644))
	if message, code := runReportScript(t, cnbExporterScript, map[string]string{"exporter": "exit 0\n"}, "CNB_REPORT_FILE="+report); code != 0 || message != testDigest {
		t.Errorf("exit %d, message %q", code, message)
	}
	if message, code := runReportScript(t, cnbExporterScript, map[string]string{"exporter": "exit 3\n"}, "CNB_REPORT_FILE="+report); code != 3 || message != "" {
		t.Errorf("failed export: exit %d, message %q", code, message)
	}
	if message, code := runReportScript(t, cnbExporterScript, map[string]string{"exporter": "exit 0\n"}, "CNB_REPORT_FILE="+filepath.Join(t.TempDir(), "absent")); code != 0 || message != "" {
		t.Errorf("no report: exit %d, message %q", code, message)
	}
}

func TestReportedDigestAndCommitAcceptOnlyExactValues(t *testing.T) {
	pod := func(clone, build corev1.ContainerStatus) []corev1.Pod {
		return []corev1.Pod{{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{clone}, ContainerStatuses: []corev1.ContainerStatus{build}}}}
	}
	good := pod(terminated("git-clone", 0, testCommit+"\n"), terminated("build", 0, " "+testDigest+"\n"))
	if ReportedDigest(good) != testDigest || ReportedCommit(good) != testCommit {
		t.Fatalf("digest %q commit %q", ReportedDigest(good), ReportedCommit(good))
	}
	for name, message := range map[string]string{
		"log tail":     "#12 pushing manifest " + testDigest + " done",
		"other hash":   "sha512:" + strings.Repeat("a", 128),
		"upper case":   strings.ToUpper(testDigest),
		"two lines":    testDigest + "\n" + testDigest,
		"with a ref":   "evil.test/x@" + testDigest,
		"empty":        "",
		"shell tricks": testDigest + "; rm -rf /",
	} {
		if got := ReportedDigest(pod(terminated("git-clone", 0, message), terminated("build", 0, message))); got != "" {
			t.Errorf("%s: digest %q", name, got)
		}
		if got := ReportedCommit(pod(terminated("git-clone", 0, message), terminated("build", 0, message))); got != "" {
			t.Errorf("%s: commit %q", name, got)
		}
	}
	if got := ReportedDigest(pod(terminated("git-clone", 0, testCommit), terminated("build", 1, testDigest))); got != "" {
		t.Errorf("a failed container reports no digest: %q", got)
	}
	if got := ReportedCommit(pod(terminated("other", 0, testCommit), terminated("build", 0, testDigest))); got != "" {
		t.Errorf("only git-clone reports the commit: %q", got)
	}
}

func TestBuildDisabledStartsNoJobAndReadsNoSecret(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	setKataAddon(t, c, metav1.ConditionTrue)
	setSetting(t, c, "network.dns-servers", "10.100.0.2")
	createBuild(t, c, ns, "off", noBuildMutation)
	r := newBuildReconciler(c)
	for _, value := range []string{"", "false", "yes-please"} {
		if value != "" {
			setSetting(t, c, SettingBuildEnabled, value)
		}
		result := reconcileBuild(t, r, ns, "off")
		got := getBuild(t, c, ns, "off")
		requireBuildState(t, got, computev1.BuildPhasePending, ReasonBuildDisabled)
		requireNoJob(t, c, ns, "off")
		if result.RequeueAfter == 0 || got.Status.JobName != "" {
			t.Fatalf("value %q: result %+v, jobName %q", value, result, got.Status.JobName)
		}
	}
	createBuildSecrets(t, c, ns)
	setSetting(t, c, SettingBuildEnabled, "true")
	reconcileBuild(t, r, ns, "off")
	getJob(t, c, ns, "off")
	requireBuildState(t, getBuild(t, c, ns, "off"), computev1.BuildPhasePending, ReasonStarting)
}

func TestBuildGitSecretShapes(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedBuildPlatform(t, c)
	ca := testCA(t)
	cases := []struct {
		name   string
		data   map[string][]byte
		reason string
		auth   bool
		ca     bool
	}{
		{"deploy-token", map[string][]byte{"username": []byte("gitlab+deploy-token-7"), "token": []byte("gldt-secret")}, ReasonStarting, true, false},
		{"token-and-ca", map[string][]byte{"username": []byte("gitlab+deploy-token-7"), "token": []byte("gldt-secret"), "ca.crt": ca}, ReasonStarting, true, true},
		{"ca-only", map[string][]byte{"ca.crt": ca}, ReasonStarting, false, true},
		{"token-no-user", map[string][]byte{"token": []byte("gldt-secret"), "ca.crt": ca}, ReasonSecretTypeInvalid, false, false},
		{"user-no-token", map[string][]byte{"username": []byte("robot")}, ReasonSecretTypeInvalid, false, false},
		{"empty", map[string][]byte{"other": []byte("x")}, ReasonSecretTypeInvalid, false, false},
		{"key-as-ca", map[string][]byte{"username": []byte("robot"), "token": []byte("t"), "ca.crt": []byte("gldt-secret-pasted-in-the-wrong-key")}, ReasonSecretTypeInvalid, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			createObject(t, c, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: tc.name}, Data: tc.data})
			createBuild(t, c, ns, tc.name, func(spec *computev1.BuildSpec) { spec.Source.Git.SecretRef = tc.name })
			reconcileBuild(t, newBuildReconciler(c), ns, tc.name)
			got := getBuild(t, c, ns, tc.name)
			requireBuildState(t, got, computev1.BuildPhasePending, tc.reason)
			for _, condition := range got.Status.Conditions {
				if strings.Contains(condition.Message, "gldt-secret") {
					t.Fatalf("the status shows a credential: %q", condition.Message)
				}
			}
			if tc.reason != ReasonStarting {
				requireNoJob(t, c, ns, tc.name)
				return
			}
			job := getJob(t, c, ns, tc.name)
			encoded, err := json.Marshal(job)
			must(t, err)
			raw := string(encoded)
			if strings.Contains(raw, "gldt-secret") || strings.Contains(raw, "BEGIN CERTIFICATE") {
				t.Fatalf("the Job holds secret data: %s", raw)
			}
			clone := job.Spec.Template.Spec.InitContainers[0]
			hasToken, hasCA := false, false
			for _, e := range clone.Env {
				hasToken = hasToken || e.Name == "GIT_TOKEN"
				hasCA = hasCA || e.Name == "GIT_SSL_CAINFO"
			}
			if hasToken != tc.auth || hasCA != tc.ca {
				t.Fatalf("token env %v, CA env %v; want %v, %v", hasToken, hasCA, tc.auth, tc.ca)
			}
		})
	}
}

func TestBuildRecordsTheDigestAndTheCommitOfItsOwnPod(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedBuildPlatform(t, c)
	r := newBuildReconciler(c)
	report := func(pod *corev1.Pod, digest string) {
		updateStatus(t, c, pod, func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodSucceeded
			p.Status.InitContainerStatuses = []corev1.ContainerStatus{terminated("git-clone", 0, testCommit)}
			p.Status.ContainerStatuses = []corev1.ContainerStatus{terminated("build", 0, digest)}
		})
	}

	createBuild(t, c, ns, "digest", noBuildMutation)
	reconcileBuild(t, r, ns, "digest")
	own := ownedBuildPod(t, c, ns, "digest-abc", "digest")
	report(&own, testDigest)
	forged := forgedBuildPod(t, c, ns, "digest-forged", "digest")
	report(&forged, "sha256:"+strings.Repeat("f", 64))
	completeJob(t, c, ns, "digest")
	reconcileBuild(t, r, ns, "digest")
	done := getBuild(t, c, ns, "digest")
	requireBuildState(t, done, computev1.BuildPhaseSucceeded, ReasonSucceeded)
	if done.Status.Digest != testDigest || done.Status.Commit != testCommit || done.Status.Image != "registry.test/acme/shop:1" {
		t.Fatalf("status %+v", done.Status)
	}

	createBuild(t, c, ns, "garbled", noBuildMutation)
	reconcileBuild(t, r, ns, "garbled")
	garbled := ownedBuildPod(t, c, ns, "garbled-abc", "garbled")
	report(&garbled, "pushed "+testDigest)
	completeJob(t, c, ns, "garbled")
	reconcileBuild(t, r, ns, "garbled")
	plain := getBuild(t, c, ns, "garbled")
	requireBuildState(t, plain, computev1.BuildPhaseSucceeded, ReasonSucceeded)
	if plain.Status.Digest != "" || plain.Status.Commit != testCommit {
		t.Fatalf("a message that is not exactly a digest is not recorded: %+v", plain.Status)
	}

	createBuild(t, c, ns, "broken", noBuildMutation)
	reconcileBuild(t, r, ns, "broken")
	broken := ownedBuildPod(t, c, ns, "broken-abc", "broken")
	updateStatus(t, c, &broken, func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{terminated("build", 1, testDigest)}
	})
	failJob(t, c, ns, "broken", "BackoffLimitExceeded")
	reconcileBuild(t, r, ns, "broken")
	if failed := getBuild(t, c, ns, "broken"); failed.Status.Phase != computev1.BuildPhaseFailed || failed.Status.Digest != "" || failed.Status.Image != "" {
		t.Fatalf("a failed build has no image and no digest: %+v", failed.Status)
	}
}

func TestBuildReadsTheDigestWithoutTheCacheWhenTheCacheIsLate(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedBuildPlatform(t, c)
	createBuild(t, c, ns, "late-cache", noBuildMutation)
	reconcileBuild(t, newBuildReconciler(c), ns, "late-cache")
	pod := ownedBuildPod(t, c, ns, "late-cache-abc", "late-cache")
	updateStatus(t, c, &pod, func(p *corev1.Pod) {
		p.Status.ContainerStatuses = []corev1.ContainerStatus{terminated("build", 0, testDigest)}
	})
	completeJob(t, c, ns, "late-cache")
	stale := &BuildReconciler{Client: withoutPods{c}, Secrets: c, Now: func() time.Time { return fixedNow }}
	reconcileBuild(t, stale, ns, "late-cache")
	if got := getBuild(t, c, ns, "late-cache"); got.Status.Digest != testDigest {
		t.Fatalf("status %+v", got.Status)
	}
}

type withoutPods struct{ client.Client }

func (w withoutPods) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, pods := list.(*corev1.PodList); pods {
		return nil
	}
	return w.Client.List(ctx, list, opts...)
}

func historyBuild(name, phase string, age time.Duration, config computev1.BuildConfig) computev1.Build {
	b := fixtureBuild(config.Namespace, name)
	b.Labels = map[string]string{computev1.LabelBuildConfig: config.Name}
	b.Annotations = map[string]string{computev1.AnnotationBuildConfigUID: string(config.UID)}
	b.CreationTimestamp = metav1.NewTime(fixedNow.Add(-age))
	b.Status.Phase = phase
	return b
}

func namesOf(builds []computev1.Build) []string {
	names := []string{}
	for _, b := range builds {
		names = append(names, b.Name)
	}
	return names
}

func TestBuildsBeyondHistoryKeepsTheNewestOfEachPhase(t *testing.T) {
	config := computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "shop", UID: "uid-1"}}
	config.Spec.SuccessfulBuildsHistoryLimit, config.Spec.FailedBuildsHistoryLimit = ptr.To(int32(2)), ptr.To(int32(1))
	other := computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "acme", Name: "shop", UID: "uid-of-a-deleted-shop"}}
	deleting := historyBuild("ok-deleting", computev1.BuildPhaseSucceeded, 9*time.Hour, config)
	deleting.DeletionTimestamp = ptr.To(metav1.NewTime(fixedNow))
	unlabelled := historyBuild("ok-unlabelled", computev1.BuildPhaseSucceeded, 9*time.Hour, config)
	unlabelled.Labels = nil
	builds := []computev1.Build{
		historyBuild("ok-3h", computev1.BuildPhaseSucceeded, 3*time.Hour, config),
		historyBuild("ok-1h", computev1.BuildPhaseSucceeded, time.Hour, config),
		historyBuild("ok-4h", computev1.BuildPhaseSucceeded, 4*time.Hour, config),
		historyBuild("ok-2h", computev1.BuildPhaseSucceeded, 2*time.Hour, config),
		historyBuild("bad-1h", computev1.BuildPhaseFailed, time.Hour, config),
		historyBuild("bad-2h", computev1.BuildPhaseFailed, 2*time.Hour, config),
		historyBuild("running-9h", computev1.BuildPhaseRunning, 9*time.Hour, config),
		historyBuild("pending-9h", computev1.BuildPhasePending, 9*time.Hour, config),
		historyBuild("new-9h", "", 9*time.Hour, config),
		historyBuild("old-shop-9h", computev1.BuildPhaseSucceeded, 9*time.Hour, other),
		deleting, unlabelled,
	}
	if got, want := namesOf(BuildsBeyondHistory(config, builds)), []string{"ok-3h", "ok-4h", "bad-2h"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("beyond history %v, want %v", got, want)
	}
	config.Spec.SuccessfulBuildsHistoryLimit, config.Spec.FailedBuildsHistoryLimit = nil, nil
	if got := BuildsBeyondHistory(config, builds); len(got) != 0 {
		t.Fatalf("the default limits keep five of each: %v", namesOf(got))
	}
	config.Spec.SuccessfulBuildsHistoryLimit, config.Spec.FailedBuildsHistoryLimit = ptr.To(int32(0)), ptr.To(int32(0))
	if got := namesOf(BuildsBeyondHistory(config, builds)); len(got) != 6 {
		t.Fatalf("a limit of zero keeps no finished build and every unfinished one: %v", got)
	}
}

func TestBuildConfigReconcilePrunesOnlyItsOwnFinishedBuilds(t *testing.T) {
	c, _ := startEnv(t)
	ns := seedPlatform(t, c)
	ctx := context.Background()
	config := computev1.BuildConfig{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "shop"}, Spec: computev1.BuildConfigSpec{BuildSpec: fixtureBuild(ns, "shop").Spec}}
	config.Spec.SuccessfulBuildsHistoryLimit, config.Spec.FailedBuildsHistoryLimit = ptr.To(int32(1)), ptr.To(int32(0))
	createObject(t, c, &config)
	make := func(name, phase string, mutate func(*computev1.Build)) {
		b := fixtureBuild(ns, name)
		b.Labels = map[string]string{computev1.LabelBuildConfig: "shop"}
		b.Annotations = map[string]string{computev1.AnnotationBuildConfigUID: string(config.UID)}
		mutate(&b)
		createObject(t, c, &b)
		if phase != "" {
			updateStatus(t, c, &b, func(b *computev1.Build) { b.Status.Phase = phase })
		}
		time.Sleep(1100 * time.Millisecond)
	}
	keep := func(*computev1.Build) {}
	make("ok-old", computev1.BuildPhaseSucceeded, keep)
	make("bad", computev1.BuildPhaseFailed, keep)
	make("ok-new", computev1.BuildPhaseSucceeded, keep)
	make("running", computev1.BuildPhaseRunning, keep)
	make("fresh", "", keep)
	make("manual", computev1.BuildPhaseSucceeded, func(b *computev1.Build) { b.Labels, b.Annotations = nil, nil })
	make("other-uid", computev1.BuildPhaseFailed, func(b *computev1.Build) { b.Annotations[computev1.AnnotationBuildConfigUID] = "not-this-one" })

	r := &BuildConfigReconciler{Client: c}
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
	must(t, err)
	for name, kept := range map[string]bool{"ok-old": false, "bad": false, "ok-new": true, "running": true, "fresh": true, "manual": true, "other-uid": true} {
		var b computev1.Build
		err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &b)
		if gone := apierrors.IsNotFound(err) || (err == nil && !b.DeletionTimestamp.IsZero()); gone == kept {
			t.Errorf("%s: kept %v, want %v (%v)", name, !gone, kept, err)
		}
	}
	if got := configOfBuild(ctx, &computev1.Build{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x", Labels: map[string]string{computev1.LabelBuildConfig: "shop"}}}); len(got) != 1 || got[0].Name != "shop" || got[0].Namespace != ns {
		t.Errorf("a Build wakes its BuildConfig: %v", got)
	}
	if got := configOfBuild(ctx, &computev1.Build{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "x"}}); len(got) != 0 {
		t.Errorf("a Build with no label wakes nothing: %v", got)
	}
	must(t, c.Delete(ctx, &config))
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)}); err != nil {
		t.Fatalf("a deleted BuildConfig is not an error: %v", err)
	}
}
