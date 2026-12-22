package tenancy

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pauseImage = "registry.k8s.io/pause:3.10"
const kubevirtHandler = "system:serviceaccount:kubevirt:kubevirt-kubevirtHandler"

func editorIn(namespace, user string) *rbacv1.RoleBinding {
	return &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "editor-" + strings.ReplaceAll(user, ":", "-"), Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "bedrock-project-editor"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: user}},
	}
}

func podSpecWith(change func(*corev1.PodSpec)) corev1.PodSpec {
	spec := corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: pauseImage}}}
	change(&spec)
	return spec
}

func plainPod(name, namespace string, change func(*corev1.PodSpec)) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Spec: podSpecWith(change)}
}

func deploymentWith(name, namespace string, change func(*corev1.PodSpec)) *appsv1.Deployment {
	labels := map[string]string{"app": name}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: ptr.To(int32(1)),
			Selector: &metav1.LabelSelector{MatchLabels: labels},
			Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: podSpecWith(change)},
		},
	}
}

func keep(*corev1.PodSpec) {}

type workloadWorld struct {
	admin, eddie, kubevirt client.Client
	cfg                    *rest.Config
	root                   client.Client
}

func newWorkloadWorld(t *testing.T) workloadWorld {
	t.Helper()
	admin, cfg := startEnv(t)
	applyFile(t, admin, manifestPath("86-tenancy", "10-project-roles.yaml"))
	applyFile(t, admin, manifestPath("86-tenancy", "40-workload-policies.yaml"))
	mustCreate(t, admin,
		namespaceNamed("acme-shop", map[string]string{"bedrock.cloudyfolks.io/tenant": "acme"}),
		namespaceNamed("plain", nil),
		editorIn("acme-shop", "bedrock:eddie"), editorIn("plain", "bedrock:eddie"), editorIn("acme-shop", kubevirtHandler),
	)
	mustCreate(t, admin, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "bedrock-root"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "bedrock:root"}},
	})
	world := workloadWorld{cfg: cfg, admin: admin, eddie: actingAs(t, cfg, "bedrock:eddie"), root: actingAs(t, cfg, "bedrock:root"), kubevirt: actingAs(t, cfg, kubevirtHandler)}
	hostNetwork := func(s *corev1.PodSpec) { s.HostNetwork = true }
	for _, probe := range workloadsWith("probe", hostNetwork) {
		if err := eventuallyForbidden(t, denyCreate(admin, world.root, probe)); err == nil {
			t.Fatalf("the policy for %T never denied", probe)
		}
	}
	return world
}

func workloadsWith(name string, change func(*corev1.PodSpec)) []client.Object {
	labels := map[string]string{"app": name}
	template := func(restart corev1.RestartPolicy) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: func() corev1.PodSpec {
			spec := podSpecWith(change)
			spec.RestartPolicy = restart
			return spec
		}()}
	}
	meta := metav1.ObjectMeta{Name: name, Namespace: "acme-shop"}
	return []client.Object{
		plainPod(name, "acme-shop", change),
		deploymentWith(name, "acme-shop", change),
		&appsv1.ReplicaSet{ObjectMeta: meta, Spec: appsv1.ReplicaSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(corev1.RestartPolicyAlways)}},
		&appsv1.StatefulSet{ObjectMeta: meta, Spec: appsv1.StatefulSetSpec{ServiceName: "x", Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(corev1.RestartPolicyAlways)}},
		&appsv1.DaemonSet{ObjectMeta: meta, Spec: appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}, Template: template(corev1.RestartPolicyAlways)}},
		&corev1.ReplicationController{ObjectMeta: meta, Spec: corev1.ReplicationControllerSpec{Selector: labels, Template: ptr.To(template(corev1.RestartPolicyAlways))}},
		&batchv1.Job{ObjectMeta: meta, Spec: batchv1.JobSpec{Template: template(corev1.RestartPolicyNever)}},
		&batchv1.CronJob{ObjectMeta: meta, Spec: batchv1.CronJobSpec{Schedule: "* * * * *", JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: template(corev1.RestartPolicyNever)}}}},
	}
}

func templateOf(obj client.Object) *corev1.PodSpec {
	switch typed := obj.(type) {
	case *appsv1.Deployment:
		return &typed.Spec.Template.Spec
	case *appsv1.ReplicaSet:
		return &typed.Spec.Template.Spec
	case *appsv1.StatefulSet:
		return &typed.Spec.Template.Spec
	case *appsv1.DaemonSet:
		return &typed.Spec.Template.Spec
	case *corev1.ReplicationController:
		return &typed.Spec.Template.Spec
	case *batchv1.Job:
		return &typed.Spec.Template.Spec
	case *batchv1.CronJob:
		return &typed.Spec.JobTemplate.Spec.Template.Spec
	}
	return nil
}

func requireDenied(t *testing.T, err error, message string) {
	t.Helper()
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), message) {
		t.Fatalf("err = %v, want forbidden with %q", err, message)
	}
}

func TestEditorPlainPodAndDeploymentPass(t *testing.T) {
	w := newWorkloadWorld(t)
	mustCreate(t, w.eddie, plainPod("plain-pod", "acme-shop", keep), deploymentWith("plain-deploy", "acme-shop", keep))
}

func TestEditorPodWithHostPathIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	for _, path := range []string{"/", "/var/run"} {
		pod := plainPod("hostpath", "acme-shop", func(s *corev1.PodSpec) {
			s.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: path}}}}
		})
		requireDenied(t, w.eddie.Create(context.Background(), pod), "volumes in a project must be")
	}
}

func TestEditorPrivilegedPodIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	privileged := func(value bool) func(*corev1.PodSpec) {
		return func(s *corev1.PodSpec) {
			s.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(value)}
		}
	}
	requireDenied(t, w.eddie.Create(context.Background(), plainPod("priv", "acme-shop", privileged(true))), "privileged containers are not allowed")
	mustCreate(t, w.eddie, plainPod("unpriv", "acme-shop", privileged(false)))
}

func TestEditorInitContainerPrivilegedIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	pod := plainPod("init-priv", "acme-shop", func(s *corev1.PodSpec) {
		s.InitContainers = []corev1.Container{{Name: "init", Image: pauseImage, SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}
	})
	requireDenied(t, w.eddie.Create(context.Background(), pod), "privileged containers are not allowed")
}

func TestEditorPodWithHostNamespacesIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	changes := map[string]func(*corev1.PodSpec){
		"hostNetwork": func(s *corev1.PodSpec) { s.HostNetwork = true },
		"hostPID":     func(s *corev1.PodSpec) { s.HostPID = true },
		"hostIPC":     func(s *corev1.PodSpec) { s.HostIPC = true },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			requireDenied(t, w.eddie.Create(context.Background(), plainPod(strings.ToLower(name), "acme-shop", change)), "host namespaces are not allowed")
		})
	}
}

func TestEditorPodWithHostPortIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	port := func(host int32) func(*corev1.PodSpec) {
		return func(s *corev1.PodSpec) {
			s.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: host}}
		}
	}
	requireDenied(t, w.eddie.Create(context.Background(), plainPod("hostport", "acme-shop", port(8080))), "host ports are not allowed")
	mustCreate(t, w.eddie, plainPod("noport", "acme-shop", port(0)))
}

func TestEditorPodWithNodeNameIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	pod := plainPod("pinned", "acme-shop", func(s *corev1.PodSpec) { s.NodeName = "node-1" })
	requireDenied(t, w.eddie.Create(context.Background(), pod), "spec.nodeName is not allowed")
}

func TestEditorDeploymentWithHostPathIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	deployment := deploymentWith("hostpath", "acme-shop", func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	})
	requireDenied(t, w.eddie.Create(context.Background(), deployment), "volumes in a project must be")
}

func TestEditorDeploymentWithHostNetworkIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	deployment := deploymentWith("hostnet", "acme-shop", func(s *corev1.PodSpec) { s.HostNetwork = true })
	requireDenied(t, w.eddie.Create(context.Background(), deployment), "host namespaces are not allowed")
}

func TestEditorDeploymentUpdateCannotAddHostPath(t *testing.T) {
	w := newWorkloadWorld(t)
	deployment := deploymentWith("grow", "acme-shop", keep)
	mustCreate(t, w.eddie, deployment)
	deployment.Spec.Template.Spec.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	requireDenied(t, w.eddie.Update(context.Background(), deployment), "volumes in a project must be")
}

func TestPolicyIgnoresNamespacesWithoutTheTenantLabel(t *testing.T) {
	w := newWorkloadWorld(t)
	mustCreate(t, w.eddie, plainPod("priv", "plain", func(s *corev1.PodSpec) {
		s.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}
	}))
}

func TestPolicyIgnoresNonBedrockIdentities(t *testing.T) {
	w := newWorkloadWorld(t)
	mustCreate(t, w.kubevirt, plainPod("launcher", "acme-shop", func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/run"}}}}
	}))
}

func withCapabilities(add ...corev1.Capability) func(*corev1.PodSpec) {
	return func(s *corev1.PodSpec) {
		s.Containers[0].SecurityContext = &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: add}}
	}
}

func withUnmaskedProc(s *corev1.PodSpec) {
	unmasked := corev1.UnmaskedProcMount
	s.HostUsers = ptr.To(false)
	s.Containers[0].SecurityContext = &corev1.SecurityContext{ProcMount: &unmasked}
}

func TestEditorPodWithExtraCapabilitiesIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	for _, name := range []string{"SYS_ADMIN", "NET_ADMIN", "SYS_MODULE", "SYS_PTRACE", "ALL"} {
		pod := plainPod("cap-"+strings.ToLower(strings.ReplaceAll(name, "_", "-")), "acme-shop", withCapabilities(corev1.Capability(name)))
		requireDenied(t, w.eddie.Create(context.Background(), pod), "added capabilities other than NET_BIND_SERVICE")
	}
	mustCreate(t, w.eddie, plainPod("bind", "acme-shop", withCapabilities("NET_BIND_SERVICE")))
}

func TestEditorInitContainerWithExtraCapabilitiesIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	pod := plainPod("init-cap", "acme-shop", func(s *corev1.PodSpec) {
		s.InitContainers = []corev1.Container{{Name: "init", Image: pauseImage, SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}}}}
	})
	requireDenied(t, w.eddie.Create(context.Background(), pod), "added capabilities other than NET_BIND_SERVICE")
}

func TestEditorPodWithUnmaskedProcMountIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	requireDenied(t, w.eddie.Create(context.Background(), plainPod("unmasked", "acme-shop", withUnmaskedProc)), "unmasked procMount")
}

func TestEditorDeploymentTemplateWithExtraCapabilitiesIsDenied(t *testing.T) {
	w := newWorkloadWorld(t)
	requireDenied(t, w.eddie.Create(context.Background(), deploymentWith("cap", "acme-shop", withCapabilities("SYS_ADMIN"))), "added capabilities other than NET_BIND_SERVICE")
	requireDenied(t, w.eddie.Create(context.Background(), deploymentWith("proc", "acme-shop", withUnmaskedProc)), "unmasked procMount")
}

func TestEditorDeploymentUpdateCannotAddCapabilities(t *testing.T) {
	w := newWorkloadWorld(t)
	deployment := deploymentWith("grow-cap", "acme-shop", keep)
	mustCreate(t, w.eddie, deployment)
	withCapabilities("SYS_ADMIN")(&deployment.Spec.Template.Spec)
	requireDenied(t, w.eddie.Update(context.Background(), deployment), "added capabilities other than NET_BIND_SERVICE")
	withUnmaskedProc(&deployment.Spec.Template.Spec)
	requireDenied(t, w.eddie.Update(context.Background(), deployment), "unmasked procMount")
}

func hostPathVolume(s *corev1.PodSpec) {
	s.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
}

func TestOtherWorkloadKindsAreHardenedToo(t *testing.T) {
	w := newWorkloadWorld(t)
	cases := []struct {
		name    string
		change  func(*corev1.PodSpec)
		message string
	}{
		{"caps", withCapabilities("SYS_ADMIN"), "added capabilities other than NET_BIND_SERVICE"},
		{"proc", withUnmaskedProc, "unmasked procMount"},
		{"hostpath", hostPathVolume, "volumes in a project must be"},
	}
	for _, c := range cases {
		for _, obj := range workloadsWith(c.name, c.change) {
			requireDenied(t, w.root.Create(context.Background(), obj), c.message)
		}
	}
}

func TestOtherWorkloadKindsCannotBeUpdatedIntoHostAccess(t *testing.T) {
	w := newWorkloadWorld(t)
	cases := []struct {
		name    string
		change  func(*corev1.PodSpec)
		message string
	}{
		{"caps", withCapabilities("SYS_ADMIN"), "added capabilities other than NET_BIND_SERVICE"},
		{"proc", withUnmaskedProc, "unmasked procMount"},
		{"hostpath", hostPathVolume, "volumes in a project must be"},
	}
	for _, obj := range workloadsWith("grow", keep) {
		if _, isJob := obj.(*batchv1.Job); isJob {
			continue
		}
		if _, isPod := obj.(*corev1.Pod); isPod {
			continue
		}
		mustCreate(t, w.admin, obj)
		for _, c := range cases {
			updated := obj.DeepCopyObject().(client.Object)
			c.change(templateOf(updated))
			requireDenied(t, w.root.Update(context.Background(), updated), c.message)
		}
	}
}

func TestEphemeralContainersAreHardened(t *testing.T) {
	w := newWorkloadWorld(t)
	pod := plainPod("debug", "acme-shop", keep)
	mustCreate(t, w.admin, pod)
	cases := []struct {
		name      string
		container corev1.EphemeralContainer
		message   string
	}{
		{"caps", corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: pauseImage, SecurityContext: &corev1.SecurityContext{Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"SYS_ADMIN"}}}}}, "added capabilities other than NET_BIND_SERVICE"},
		{"privileged", corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg", Image: pauseImage, SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)}}}, "privileged containers are not allowed"},
	}
	for _, c := range cases {
		debug := pod.DeepCopy()
		debug.Spec.EphemeralContainers = []corev1.EphemeralContainer{c.container}
		requireDenied(t, w.root.SubResource("ephemeralcontainers").Update(context.Background(), debug), c.message)
	}
	plain := pod.DeepCopy()
	plain.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "ok", Image: pauseImage}}}
	if err := w.root.SubResource("ephemeralcontainers").Update(context.Background(), plain); err != nil {
		t.Fatalf("a plain ephemeral container was refused: %v", err)
	}
}

const tenantServiceAccount = "system:serviceaccount:acme-shop:builder"

func TestTenantServiceAccountIsCheckedLikeAUser(t *testing.T) {
	w := newWorkloadWorld(t)
	mustCreate(t, w.admin, editorIn("acme-shop", tenantServiceAccount))
	builder := actingAs(t, w.cfg, tenantServiceAccount)
	hostPath := func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{{Name: "host", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}}}
	}
	privileged := func(s *corev1.PodSpec) {
		s.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: ptr.To(true)}
	}
	hostNetwork := func(s *corev1.PodSpec) { s.HostNetwork = true }
	cases := map[string]struct {
		change  func(*corev1.PodSpec)
		message string
	}{
		"hostPath":    {hostPath, "volumes in a project must be"},
		"privileged":  {privileged, "privileged containers are not allowed"},
		"hostNetwork": {hostNetwork, "host namespaces are not allowed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			for _, workload := range workloadsWith("sa-"+strings.ToLower(name), tc.change)[:2] {
				requireDenied(t, builder.Create(context.Background(), workload), tc.message)
			}
		})
	}
	mustCreate(t, builder, plainPod("sa-plain", "acme-shop", keep), deploymentWith("sa-plain-deploy", "acme-shop", keep))
}

func TestSystemIdentitiesKeepTheirExemption(t *testing.T) {
	w := newWorkloadWorld(t)
	hostNetwork := func(s *corev1.PodSpec) { s.HostNetwork = true }
	for _, user := range []string{"system:serviceaccount:kubevirt:virt-controller", "system:serviceaccount:kube-system:replicaset-controller"} {
		mustCreate(t, w.admin, editorIn("acme-shop", user))
		mustCreate(t, actingAs(t, w.cfg, user), plainPod("exempt-"+strings.ReplaceAll(strings.TrimPrefix(user, "system:serviceaccount:"), ":", "-"), "acme-shop", hostNetwork))
	}
}

func TestTenantWorkloadsMustUseTheConfiguredRuntimeClass(t *testing.T) {
	w := newWorkloadWorld(t)
	rules := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: RuntimeRulesConfigMapName, Namespace: "bedrock-system"}, Data: map[string]string{"runtimeClass": "kata"}}
	mustCreate(t, w.admin, namespaceNamed("bedrock-system", nil), &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "kata"}, Handler: "kata"}, &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "runc"}, Handler: "runc"}, rules)
	for _, obj := range workloadsWith("runc", keep) {
		requireDenied(t, eventuallyForbidden(t, denyCreate(w.admin, w.root, obj)), "runtimeClassName must be kata")
	}
	requireDenied(t, w.eddie.Create(context.Background(), deploymentWith("runc", "acme-shop", keep)), "runtimeClassName must be kata")
	other := func(s *corev1.PodSpec) { s.RuntimeClassName = ptr.To("runc") }
	requireDenied(t, w.eddie.Create(context.Background(), plainPod("other", "acme-shop", other)), "runtimeClassName must be kata")
	mustCreate(t, w.root, workloadsWith("kata", func(s *corev1.PodSpec) { s.RuntimeClassName = ptr.To("kata") })...)

	// Submit the precomputed control plane StatefulSet as its shipped author.
	const manager = "system:serviceaccount:k0smotron:k0smotron-controller-manager"
	role := metav1.ObjectMeta{Name: "control-plane-author", Namespace: "acme-shop"}
	mustCreate(t, w.admin,
		&rbacv1.Role{ObjectMeta: role, Rules: []rbacv1.PolicyRule{{APIGroups: []string{"apps"}, Resources: []string{"statefulsets"}, Verbs: []string{"create"}}}},
		&rbacv1.RoleBinding{
			ObjectMeta: role,
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: role.Name},
			Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: "k0smotron", Name: "k0smotron-controller-manager"}},
		},
	)
	author := actingAs(t, w.cfg, manager, "system:serviceaccounts", "system:serviceaccounts:k0smotron", "system:authenticated")
	template := deploymentWith("kmc-hosted", "acme-shop", keep)
	controlPlane := &appsv1.StatefulSet{
		ObjectMeta: template.ObjectMeta,
		Spec: appsv1.StatefulSetSpec{
			ServiceName: "kmc-hosted",
			Selector:    template.Spec.Selector,
			Template:    template.Spec.Template,
		},
	}
	requireDenied(t, author.Create(context.Background(), controlPlane, client.DryRunAll), "runtimeClassName must be kata")
	controlPlane.Spec.Template.Spec.RuntimeClassName = ptr.To("kata")
	mustCreate(t, author, controlPlane)

	rules.Data["runtimeClass"] = RequiredRuntimeClass("none")
	if err := w.admin.Update(context.Background(), rules); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return denyCreate(w.admin, w.eddie, plainPod("runc-again", "acme-shop", keep))() == nil })
}

func TestProjectVolumesAreOnAnAllowList(t *testing.T) {
	w := newWorkloadWorld(t)
	ctx := context.Background()
	volume := func(source corev1.VolumeSource) func(*corev1.PodSpec) {
		return func(s *corev1.PodSpec) { s.Volumes = []corev1.Volume{{Name: "v", VolumeSource: source}} }
	}
	refused := map[string]corev1.VolumeSource{
		"nfs":      {NFS: &corev1.NFSVolumeSource{Server: "10.0.0.1", Path: "/"}},
		"iscsi":    {ISCSI: &corev1.ISCSIVolumeSource{TargetPortal: "10.0.0.1:3260", IQN: "iqn.2001-04.com.example:disk", Lun: 0}},
		"fc":       {FC: &corev1.FCVolumeSource{WWIDs: []string{"3600508b400105e210000900000490000"}}},
		"rbd":      {RBD: &corev1.RBDVolumeSource{CephMonitors: []string{"10.0.0.1:6789"}, RBDImage: "image"}},
		"cephfs":   {CephFS: &corev1.CephFSVolumeSource{Monitors: []string{"10.0.0.1:6789"}}},
		"csi":      {CSI: &corev1.CSIVolumeSource{Driver: "example.com"}},
		"flex":     {FlexVolume: &corev1.FlexVolumeSource{Driver: "example.com/driver"}},
		"git":      {GitRepo: &corev1.GitRepoVolumeSource{Repository: "https://example.com/repo.git"}},
		"image":    {Image: &corev1.ImageVolumeSource{Reference: pauseImage}},
		"hostpath": {HostPath: &corev1.HostPathVolumeSource{Path: "/"}},
	}
	for name, source := range refused {
		t.Run(name, func(t *testing.T) {
			for _, obj := range workloadsWith(name, volume(source)) {
				requireDenied(t, w.root.Create(ctx, obj, client.DryRunAll), "volumes in a project must be")
			}
		})
	}
	mustCreate(t, w.eddie, plainPod("allowed", "acme-shop", func(s *corev1.PodSpec) {
		s.Volumes = []corev1.Volume{
			{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}}},
			{Name: "secret", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "s"}}},
			{Name: "empty", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			{Name: "claim", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}},
			{Name: "ephemeral", VolumeSource: corev1.VolumeSource{Ephemeral: &corev1.EphemeralVolumeSource{VolumeClaimTemplate: &corev1.PersistentVolumeClaimTemplate{Spec: claimSpec(nil)}}}},
			{Name: "projected", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}}}}}},
			{Name: "downward", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{Items: []corev1.DownwardAPIVolumeFile{{Path: "name", FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}}}},
		}
	}))
}
