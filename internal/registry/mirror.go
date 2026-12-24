package registry

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	sigyaml "sigs.k8s.io/yaml"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	registryv1 "github.com/cloudyfolks-io/bedrock/api/registry/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/config"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/admin"
	"github.com/cloudyfolks-io/bedrock/internal/objectstorage/s3"
	"github.com/cloudyfolks-io/bedrock/internal/platform"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
	"github.com/cloudyfolks-io/bedrock/internal/ssa"
)

const (
	mirrorBucketSetting  = "registry.mirror-bucket"
	mirrorMaxSizeSetting = "registry.mirror-max-size"
	proxySetting         = "egress.http-proxy"

	// MirrorStoreIdentity owns the bucket of the mirrors and nothing else, so
	// no mirror can write an image of the hosted registry.
	MirrorStoreIdentity = "bedrock-registry-mirrors"
	// MirrorHostsSecret holds the password with which containerd on the Hosts
	// pulls through the mirrors.
	MirrorHostsSecret = "registry-mirror-hosts"
	MirrorHostsKey    = "password"
	MirrorHostsUser   = "bedrock-hosts"
	// The type of the Secret with the login of an upstream. A mirror takes no
	// other Secret, or whoever may write a mirror could send any Secret of the
	// namespace to an address of their choice.
	MirrorSecretType = corev1.SecretType("registry.cloudyfolks.io/upstream")

	mirrorLabel  = "bedrock.cloudyfolks.io/registry-mirror"
	mirrorApp    = "registry-mirror"
	mirrorCapKey = "mirrorCap"

	reasonUpstreamTaken      = "UpstreamTaken"
	reasonUpstreamNotAllowed = "UpstreamNotAllowed"
	reasonRolloutPending     = "RolloutPending"
)

func mirrorWorkload(name string) string { return "mirror-" + name }

// mirrorPrefix is where a mirror keeps its cache in the bucket. The UID is
// part of it: a new mirror of an old name never serves what an old one cached.
func mirrorPrefix(mirror *registryv1.RegistryMirror) string {
	return mirror.Name + "/" + string(mirror.UID) + "/"
}

// openToAll says that every login and every Host may pull through a mirror.
// What a login of the upstream can read is open only when the mirror says so.
func openToAll(mirror *registryv1.RegistryMirror) bool {
	return mirror.Spec.CredentialsSecretRef == nil || mirror.Spec.Shared
}

func upstreamURL(mirror *registryv1.RegistryMirror) string {
	if mirror.Spec.URL != "" {
		return strings.TrimSuffix(mirror.Spec.URL, "/")
	}
	if mirror.Spec.Upstream == "docker.io" {
		return "https://registry-1.docker.io"
	}
	return "https://" + mirror.Spec.Upstream
}

// MirrorReconciler runs one pull-through cache for each RegistryMirror.
type MirrorReconciler struct {
	Client   client.Client
	S3       *s3.Client
	Endpoint string
	// Admin sets the quota of the bucket; nil means a new client.
	Admin *admin.Client
	// Release is the version of the embedded release. The workloads change
	// only when the cluster runs it.
	Release string
	// Image is the Distribution image.
	Image string
	Now   func() time.Time
}

func (r *MirrorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var mirror registryv1.RegistryMirror
	if err := r.Client.Get(ctx, req.NamespacedName, &mirror); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !mirror.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &mirror)
	}
	if controllerutil.AddFinalizer(&mirror, finalizer) {
		if err := r.Client.Update(ctx, &mirror); err != nil {
			return ctrl.Result{}, err
		}
	}
	endpoint, ready, err := r.converge(ctx, &mirror)
	if err != nil {
		return ctrl.Result{}, err
	}
	requeue := steadyRequeue
	if ready.Status != metav1.ConditionTrue {
		requeue = pendingRequeue
	}
	status := mirror.Status.DeepCopy()
	status.Endpoint, status.ObservedGeneration = endpoint, mirror.Generation
	ready.Type, ready.ObservedGeneration = commonv1.ConditionReady, mirror.Generation
	commonv1.SetCondition(&status.Conditions, ready)
	if !equality.Semantic.DeepEqual(mirror.Status, *status) {
		mirror.Status = *status
		if err := r.Client.Status().Update(ctx, &mirror); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

func notReady(reason, message string) metav1.Condition {
	return metav1.Condition{Status: metav1.ConditionFalse, Reason: reason, Message: message}
}

// converge brings the workloads of a mirror up and returns the path that the
// gate and the Hosts may use, empty when the mirror serves nothing.
func (r *MirrorReconciler) converge(ctx context.Context, mirror *registryv1.RegistryMirror) (string, metav1.Condition, error) {
	none := func(reason, message string) (string, metav1.Condition, error) {
		return "", notReady(reason, message), r.removeWorkloads(ctx, mirror.Name)
	}
	host, ok, err := available(ctx, r.Client)
	if err != nil {
		return "", metav1.Condition{}, err
	}
	if !ok {
		return none(reasonNotAvailable, "the addon registry is off or the Setting "+hostSetting+" is empty")
	}
	if mirror.Spec.Upstream == host {
		return none(reasonUpstreamNotAllowed, "the upstream is this registry")
	}
	owner, err := r.ownerOf(ctx, mirror)
	if err != nil {
		return "", metav1.Condition{}, err
	}
	if owner != "" {
		return none(reasonUpstreamTaken, "the RegistryMirror "+owner+" has this upstream")
	}
	login, problem, err := r.login(ctx, mirror)
	if err != nil {
		return "", metav1.Condition{}, err
	}
	if problem != "" {
		return none(reasonSecretMissing, problem)
	}
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return "", metav1.Condition{}, err
	}
	bucket := values[mirrorBucketSetting]
	if def, _ := settings.Lookup(mirrorBucketSetting); def.Validate(bucket) != nil || bucket == "" || bucket == values[bucketSetting] {
		return none("InvalidSettings", "setting "+mirrorBucketSetting+" must be a bucket name other than the one of "+bucketSetting)
	}
	endpoint := host + "/mirrors/" + mirror.Name
	if reason, err := r.ensureStore(ctx, bucket, values[mirrorMaxSizeSetting]); err != nil {
		if reason == "" {
			return "", metav1.Condition{}, err
		}
		return endpoint, notReady(reason, err.Error()), nil
	}
	// The next pass tries again: the mirror works without this.
	if store, found, err := r.bucket(ctx, bucket); err != nil {
		return "", metav1.Condition{}, err
	} else if found {
		if err := abortStaleUploads(ctx, r.S3, r.Endpoint, store, mirrorPrefix(mirror), r.Now); err != nil {
			logf.FromContext(ctx).Error(err, "remove the unfinished uploads")
		}
	}
	var cluster platformv1.Cluster
	if err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster); client.IgnoreNotFound(err) != nil {
		return "", metav1.Condition{}, err
	}
	if release.Settled(cluster, r.Release) {
		objects, err := mirrorObjects(r.input(mirror, values, cluster, bucket, login))
		if err != nil {
			return "", metav1.Condition{}, err
		}
		for _, object := range objects {
			if err := ssa.Apply(ctx, r.Client, object, fieldManager); err != nil {
				return endpoint, notReady("ApplyFailed", fmt.Sprintf("apply %T: %v", object, err)), nil
			}
		}
	}
	var deployment appsv1.Deployment
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: mirrorWorkload(mirror.Name)}, &deployment)
	if client.IgnoreNotFound(err) != nil {
		return "", metav1.Condition{}, err
	}
	// The Pod of the old configuration serves while the new one starts.
	if err != nil || deployment.Status.AvailableReplicas == 0 {
		return endpoint, notReady(reasonRolloutPending, "the mirror is not running yet; it does not start while its upstream does not answer"), nil
	}
	return endpoint, metav1.Condition{Status: metav1.ConditionTrue, Reason: reasonReady, Message: "pull " + endpoint + "/<repository>"}, nil
}

// ownerOf returns the name of an older mirror of the same upstream, empty
// when there is none.
func (r *MirrorReconciler) ownerOf(ctx context.Context, mirror *registryv1.RegistryMirror) (string, error) {
	var mirrors registryv1.RegistryMirrorList
	if err := r.Client.List(ctx, &mirrors); err != nil {
		return "", err
	}
	for _, other := range mirrors.Items {
		if other.Name == mirror.Name || other.Spec.Upstream != mirror.Spec.Upstream || !other.DeletionTimestamp.IsZero() {
			continue
		}
		older := other.CreationTimestamp.Before(&mirror.CreationTimestamp) ||
			(other.CreationTimestamp.Equal(&mirror.CreationTimestamp) && other.Name < mirror.Name)
		if older {
			return other.Name, nil
		}
	}
	return "", nil
}

// login returns the Secret of the upstream login, nil for a mirror without
// one, or what is wrong with it.
func (r *MirrorReconciler) login(ctx context.Context, mirror *registryv1.RegistryMirror) (*corev1.Secret, string, error) {
	ref := mirror.Spec.CredentialsSecretRef
	if ref == nil {
		return nil, "", nil
	}
	var secret corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: ref.Name}, &secret)
	if apierrors.IsNotFound(err) {
		return nil, "the Secret " + ref.Name + " does not exist in " + Namespace, nil
	}
	if err != nil {
		return nil, "", err
	}
	if secret.Type != MirrorSecretType {
		return nil, "the Secret " + ref.Name + " has not the type " + string(MirrorSecretType), nil
	}
	if strings.TrimSuffix(string(secret.Data["url"]), "/") != upstreamURL(mirror) {
		return nil, "the key url of the Secret " + ref.Name + " is not " + upstreamURL(mirror), nil
	}
	if len(secret.Data["username"]) == 0 || len(secret.Data["password"]) == 0 {
		return nil, "the Secret " + ref.Name + " has no username or no password", nil
	}
	return &secret, "", nil
}

func mirrorStoreIdentity() platform.Identity {
	return platform.Identity{
		Store:           objectstorage.Store(),
		Name:            MirrorStoreIdentity,
		TargetNamespace: Namespace,
		AccessKeyNames:  []string{StoreAccessKey},
		SecretKeyNames:  []string{StoreSecretKey},
		Manager:         fieldManager,
	}
}

// ensureStore makes the user and the bucket of the mirrors and holds the
// bucket to its size. A reason names an error that passes or that the
// administrator can fix.
func (r *MirrorReconciler) ensureStore(ctx context.Context, bucket, size string) (string, error) {
	ready, err := platform.EnsureStoreIdentity(ctx, r.Client, mirrorStoreIdentity())
	if meta.IsNoMatchError(err) {
		return "MissingCRD", err
	}
	if err != nil {
		return "", err
	}
	if !ready {
		return "StorePending", errors.New("the object store identity is not ready")
	}
	store, _, err := r.bucket(ctx, bucket)
	if err != nil {
		return "", err
	}
	err = platform.EnsureStoreBucket(ctx, r.S3, r.Endpoint, objectstorage.Region, store.Credentials, bucket)
	if s3.IsCode(err, s3.BucketAlreadyExists) {
		return "BucketNotOwned", errors.New("the bucket of the mirrors exists and another identity owns it")
	}
	if s3.IsUnavailable(err) {
		return "StorePending", errors.New("the object store does not answer")
	}
	if err != nil {
		return "", err
	}
	quota := bucketCap{Client: r.Client, Admin: r.Admin, Endpoint: r.Endpoint, User: MirrorStoreIdentity, Bucket: bucket, Setting: mirrorMaxSizeSetting, Key: mirrorCapKey}
	return quota.ensure(ctx, r.Client, size)
}

func (r *MirrorReconciler) bucket(ctx context.Context, name string) (storeBucket, bool, error) {
	var identity corev1.Secret
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: MirrorStoreIdentity}, &identity); err != nil {
		return storeBucket{}, false, client.IgnoreNotFound(err)
	}
	bucket := bucketWith(identity, r.S3, r.Endpoint, name)
	return storeBucket{Name: bucket.Name, Credentials: bucket.Credentials}, true, nil
}

type storeBucket struct {
	Name        string
	Credentials s3.Credentials
}

// finalize stops the mirror and removes its cache from the bucket.
func (r *MirrorReconciler) finalize(ctx context.Context, mirror *registryv1.RegistryMirror) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(mirror, finalizer) {
		return ctrl.Result{}, nil
	}
	if err := r.removeWorkloads(ctx, mirror.Name); err != nil {
		return ctrl.Result{}, err
	}
	// A Pod that still runs would write into what is removed.
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(Namespace), client.MatchingLabels{mirrorLabel: mirror.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) > 0 {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}
	values, err := settings.Effective(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	store, found, err := r.bucket(ctx, values[mirrorBucketSetting])
	if err != nil {
		return ctrl.Result{}, err
	}
	// Without its user there was never a cache.
	if found {
		if err := r.purge(ctx, store, mirrorPrefix(mirror)); err != nil && !s3.IsCode(err, "NoSuchBucket") {
			return ctrl.Result{}, err
		}
	}
	controllerutil.RemoveFinalizer(mirror, finalizer)
	return ctrl.Result{}, r.Client.Update(ctx, mirror)
}

func (r *MirrorReconciler) purge(ctx context.Context, store storeBucket, prefix string) error {
	uploads, err := r.S3.ListUploads(ctx, r.Endpoint, objectstorage.Region, store.Credentials, store.Name, prefix)
	if err != nil {
		return err
	}
	for _, upload := range uploads {
		if err := r.S3.AbortUpload(ctx, r.Endpoint, objectstorage.Region, store.Credentials, store.Name, upload); err != nil {
			return err
		}
	}
	return r.S3.DeletePrefix(ctx, r.Endpoint, objectstorage.Region, store.Credentials, store.Name, prefix)
}

func (r *MirrorReconciler) removeWorkloads(ctx context.Context, name string) error {
	meta := metav1.ObjectMeta{Namespace: Namespace, Name: mirrorWorkload(name)}
	// The policy goes last: nothing serves without it.
	for _, object := range []client.Object{
		&appsv1.Deployment{ObjectMeta: meta}, &corev1.Service{ObjectMeta: meta},
		&corev1.ConfigMap{ObjectMeta: meta}, &networkingv1.NetworkPolicy{ObjectMeta: meta},
	} {
		if err := r.Client.Delete(ctx, object); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete %T %s: %w", object, meta.Name, err)
		}
	}
	return nil
}

type mirrorInput struct {
	Mirror *registryv1.RegistryMirror
	Image  string
	Bucket string
	Login  *corev1.Secret
	// Proxy and NoProxy reach the upstream of an installation behind a proxy.
	Proxy, NoProxy string
	// Sources are the addresses of the Hosts, which probe the Pod.
	Sources []string
}

func (r *MirrorReconciler) input(mirror *registryv1.RegistryMirror, values map[string]string, cluster platformv1.Cluster, bucket string, login *corev1.Secret) mirrorInput {
	in := mirrorInput{Mirror: mirror, Image: r.Image, Bucket: bucket, Login: login, Sources: []string{config.DefaultJoinCIDR}}
	if cluster.Spec.JoinCIDR != "" {
		in.Sources = []string{cluster.Spec.JoinCIDR}
	}
	if proxy := values[proxySetting]; proxy != "" {
		in.Proxy = proxy
		in.NoProxy = release.NoProxy(values["egress.no-proxy"], cluster.Spec.API.VIP, config.ClusterNetworksOf(cluster.Spec))
	}
	return in
}

// mirrorConfig is the configuration of Distribution as a pull-through cache.
// It has no authentication: only the gate reaches it.
func mirrorConfig(mirror *registryv1.RegistryMirror, bucket string) (string, error) {
	ttl := 168 * time.Hour
	if mirror.Spec.TTL != nil {
		ttl = mirror.Spec.TTL.Duration
	}
	proxy := map[string]any{
		"remoteurl": upstreamURL(mirror),
		"ttl":       ttl.String(),
		// A cold pull waits until the whole blob is fetched, stored and
		// verified. The default of 5m is too short for a large layer.
		"cachewritetimeout": "1h",
	}
	if len(mirror.Spec.TrustedRealms) > 0 {
		proxy["trustedrealms"] = mirror.Spec.TrustedRealms
	}
	raw, err := sigyaml.Marshal(map[string]any{
		"version": "0.1",
		"log":     map[string]any{"level": "info", "formatter": "json"},
		"storage": map[string]any{
			"s3": map[string]any{
				"region": objectstorage.Region, "regionendpoint": objectstorage.Endpoint, "forcepathstyle": true, "secure": false,
				"bucket": bucket, "rootdirectory": "/" + strings.TrimSuffix(mirrorPrefix(mirror), "/"),
			},
			"redirect": map[string]any{"disable": true},
			// The cache drops what is older than its ttl.
			"delete": map[string]any{"enabled": true},
			// There is no descriptor cache here: it outlives a layer that the
			// eviction of another repository removed.
			"maintenance": map[string]any{"uploadpurging": map[string]any{
				"enabled": true, "age": "24h", "interval": "1h", "dryrun": false,
			}},
		},
		"http":   map[string]any{"addr": ":5000", "relativeurls": true, "debug": map[string]any{"addr": ":5001", "prometheus": map[string]any{"enabled": true}}},
		"health": map[string]any{"storagedriver": map[string]any{"enabled": true, "interval": "30s", "threshold": 3}},
		"proxy":  proxy,
	})
	return string(raw), err
}

func mirrorObjects(in mirrorInput) ([]client.Object, error) {
	name := mirrorWorkload(in.Mirror.Name)
	labels := map[string]string{"app": mirrorApp, mirrorLabel: in.Mirror.Name}
	selector := metav1.LabelSelector{MatchLabels: map[string]string{mirrorLabel: in.Mirror.Name}}
	objectMeta := metav1.ObjectMeta{Namespace: Namespace, Name: name, Labels: labels}
	configuration, err := mirrorConfig(in.Mirror, in.Bucket)
	if err != nil {
		return nil, err
	}
	data := map[string]string{"config.yml": configuration}
	if in.Mirror.Spec.CABundle != "" {
		data["ca.crt"] = in.Mirror.Spec.CABundle
	}

	secretEnv := func(variable, secret, key string) corev1.EnvVar {
		return corev1.EnvVar{Name: variable, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: secret}, Key: key,
		}}}
	}
	env := []corev1.EnvVar{
		{Name: "OTEL_TRACES_EXPORTER", Value: "none"},
		secretEnv(StoreAccessKey, MirrorStoreIdentity, StoreAccessKey),
		secretEnv(StoreSecretKey, MirrorStoreIdentity, StoreSecretKey),
	}
	mounts := []corev1.VolumeMount{{Name: "config", MountPath: "/etc/registry/config", ReadOnly: true}}
	volumes := []corev1.Volume{{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
		LocalObjectReference: corev1.LocalObjectReference{Name: name},
	}}}}
	if in.Mirror.Spec.CABundle != "" {
		// Distribution has no option for a CA. This adds a directory: the
		// public CAs of the image stay, which come from one file.
		env = append(env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/registry/config"})
	}
	// A changed login or configuration starts a new Pod.
	hashed := []any{data}
	if in.Login != nil {
		env = append(env, secretEnv("REGISTRY_PROXY_USERNAME", in.Login.Name, "username"), secretEnv("REGISTRY_PROXY_PASSWORD", in.Login.Name, "password"))
		hashed = append(hashed, in.Login.Data)
	}
	if in.Proxy != "" {
		env = append(env, corev1.EnvVar{Name: "HTTP_PROXY", Value: in.Proxy}, corev1.EnvVar{Name: "HTTPS_PROXY", Value: in.Proxy}, corev1.EnvVar{Name: "NO_PROXY", Value: in.NoProxy})
	}
	raw, err := json.Marshal(hashed)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)

	port := func(number int32) []networkingv1.NetworkPolicyPort {
		value, protocol := intstr.FromInt32(number), corev1.ProtocolTCP
		return []networkingv1.NetworkPolicyPort{{Protocol: &protocol, Port: &value}}
	}
	var hosts []networkingv1.NetworkPolicyPeer
	for _, cidr := range in.Sources {
		hosts = append(hosts, networkingv1.NetworkPolicyPeer{IPBlock: &networkingv1.IPBlock{CIDR: cidr}})
	}
	// The gate authorizes each pull: nothing else reaches the mirror.
	policy := &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: networkingv1.SchemeGroupVersion.String(), Kind: "NetworkPolicy"},
		ObjectMeta: objectMeta,
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: selector,
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "registry-gate"}}}}, Ports: port(5000)},
				{From: hosts, Ports: port(5001)},
			},
		},
	}
	configMap := &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: objectMeta, Data: data}
	service := &corev1.Service{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
		ObjectMeta: objectMeta,
		Spec: corev1.ServiceSpec{Selector: selector.MatchLabels, Ports: []corev1.ServicePort{
			{Name: "http", Port: 5000, TargetPort: intstr.FromString("http")},
		}},
	}
	probe := func(path string) *corev1.Probe {
		return &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: path, Port: intstr.FromString("debug")}}, InitialDelaySeconds: 10, PeriodSeconds: 10}
	}
	toleration := func(taint string) corev1.Toleration {
		seconds := int64(30)
		return corev1.Toleration{Key: taint, Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds}
	}
	yes, no, user, replicas := true, false, int64(10000), int32(1)
	deployment := &appsv1.Deployment{
		TypeMeta:   metav1.TypeMeta{APIVersion: appsv1.SchemeGroupVersion.String(), Kind: "Deployment"},
		ObjectMeta: objectMeta,
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &selector,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{"bedrock.cloudyfolks.io/config-hash": hex.EncodeToString(sum[:])}},
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: &no,
					SecurityContext: &corev1.PodSecurityContext{
						RunAsNonRoot: &yes, RunAsUser: &user, RunAsGroup: &user,
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
					},
					Tolerations: []corev1.Toleration{toleration(corev1.TaintNodeUnreachable), toleration(corev1.TaintNodeNotReady)},
					Containers: []corev1.Container{{
						Name: "registry", Image: in.Image,
						Command: []string{"registry"}, Args: []string{"serve", "/etc/registry/config/config.yml"},
						Env:            env,
						Ports:          []corev1.ContainerPort{{Name: "http", ContainerPort: 5000}, {Name: "debug", ContainerPort: 5001}},
						ReadinessProbe: probe("/debug/health"),
						LivenessProbe:  probe("/metrics"),
						SecurityContext: &corev1.SecurityContext{
							AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
							Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("50m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
							Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("1Gi")},
						},
						VolumeMounts: mounts,
					}},
					Volumes: volumes,
				},
			},
		},
	}
	// The policy goes first: an apply that fails later leaves no mirror open.
	return []client.Object{policy, configMap, service, deployment}, nil
}

func (r *MirrorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Every Setting and the state of the add-on can change every mirror.
	all := handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, _ client.Object) []reconcile.Request {
		var mirrors registryv1.RegistryMirrorList
		if err := r.Client.List(ctx, &mirrors); err != nil {
			return nil
		}
		requests := make([]reconcile.Request, 0, len(mirrors.Items))
		for _, mirror := range mirrors.Items {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Name: mirror.Name}})
		}
		return requests
	})
	ofWorkload := handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
		name := obj.GetLabels()[mirrorLabel]
		if obj.GetNamespace() != Namespace || name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: client.ObjectKey{Name: name}}}
	})
	inputs := predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return watchedSetting(obj) || slices.Contains([]string{proxySetting, "egress.no-proxy"}, obj.GetName())
	})
	// A mirror that is gone frees its upstream.
	gone := predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false }, UpdateFunc: func(event.UpdateEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	registryAddon := predicate.NewPredicateFuncs(func(obj client.Object) bool { return obj.GetName() == "registry" })
	return ctrl.NewControllerManagedBy(mgr).Named("registry-mirrors").
		For(&registryv1.RegistryMirror{}).
		Watches(&registryv1.RegistryMirror{}, all, builder.WithPredicates(gone)).
		Watches(&platformv1.Addon{}, all, builder.WithPredicates(registryAddon, predicate.GenerationChangedPredicate{})).
		Watches(&platformv1.Setting{}, all, builder.WithPredicates(inputs)).
		Watches(&platformv1.Cluster{}, all, builder.WithPredicates(releaseChanged())).
		Watches(&appsv1.Deployment{}, ofWorkload).
		Complete(r)
}
