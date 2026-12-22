package network

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/k0s"
	"github.com/cloudyfolks-io/bedrock/internal/release"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// The renewal of fabric-tls.
//
// With the CA key kept, the operator signs the certificate again 14 months
// before it ends and the CA certificate again for its key 2 years before it
// ends. Neither changes whom the members trust, so they take the files in
// any order.
//
// A cluster made before Bedrock kept the key gets a new CA in three steps.
// Each step waits until every member loaded the files of the step:
//
//  1. TrustBoth: cacert holds the old and the new CA; cert and key stay.
//  2. NewLeaf: cert and key come from the new CA; both CAs are trusted, so
//     a member with the old files and one with the new files talk.
//  3. NewCAOnly: cacert holds only the new CA.
//
// Fabric v1.2.7 reloads the files without a restart of the pod
// (dist/images/fabric-tls-reload.sh, started by start-db.sh and
// start-ovs.sh): ovn-central sets the new files on both ovsdb-servers
// (ovsdb-server/set-ssl, then ovsdb-server/reconnect) and restarts northd,
// ovs-ovn restarts ovn-controller inside the pod. Each writes the hash of
// the three files to /tmp only after the reload worked. The Fabric
// controller reads cert and key at every TLS handshake
// (pkg/ovsdb/client/client.go GetClientCertificate) and does not check the
// server certificate (InsecureSkipVerify). OVS reads every certificate of
// the cacert file (lib/stream-ssl.c, SSL_CTX_load_verify_locations), so
// a bundle of two CAs works.
const (
	AnnotationOVNCARotation        = "bedrock.cloudyfolks.io/ovn-ca-rotation"
	AnnotationOVNCARotationStarted = "bedrock.cloudyfolks.io/ovn-ca-rotation-started"

	OVNRotationTrustBoth = "TrustBoth"
	OVNRotationNewLeaf   = "NewLeaf"
	OVNRotationNewCAOnly = "NewCAOnly"

	ovnTLSDir        = "/var/run/tls"
	ovnTLSIdle       = 10 * time.Minute
	ovnTLSBusy       = 30 * time.Second
	ovnTLSExecTimout = 20 * time.Second
)

// ExecFunc runs a command in a container and returns its output.
type ExecFunc func(ctx context.Context, namespace, pod, container string, command []string) ([]byte, error)

// ovnMember is a workload that mounts fabric-tls and how to see that its
// pods loaded the current files.
type ovnMember struct {
	kind      string
	name      string
	app       string
	container string
	command   []string
	optional  bool
}

var ovnMembers = []ovnMember{
	{kind: "Deployment", name: "ovn-central", app: "ovn-central", container: "ovn-central", command: []string{"cat", "/tmp/fabric-central-tls.hash"}},
	{kind: "DaemonSet", name: "ovs-ovn", app: "ovs", container: "openvswitch", command: []string{"cat", "/tmp/fabric-tls.hash"}},
	{kind: "DaemonSet", name: "ovs-ovn-dpdk", app: "ovs-dpdk", container: "openvswitch", command: []string{"cat", "/tmp/fabric-tls.hash"}, optional: true},
	{kind: "Deployment", name: "fabric-controller", app: "fabric-controller", container: "fabric-controller", command: []string{"sh", "-c", "sha256sum " + ovnTLSDir + "/cacert " + ovnTLSDir + "/cert " + ovnTLSDir + "/key | sha256sum"}},
}

// OVNTLSFilesHash is what fabric-tls-reload.sh writes after a reload:
// sha256sum of the three files, hashed again.
func OVNTLSFilesHash(dir string, data map[string][]byte) string {
	var listing bytes.Buffer
	for _, name := range []string{"cacert", "cert", "key"} {
		sum := sha256.Sum256(data[name])
		fmt.Fprintf(&listing, "%s  %s/%s\n", hex.EncodeToString(sum[:]), dir, name)
	}
	sum := sha256.Sum256(listing.Bytes())
	return hex.EncodeToString(sum[:])
}

// OVNTLSState is what the metrics and the renewal read from the two
// Secrets.
type OVNTLSState struct {
	// Kept is true when the CA Secret holds the key of the CA that
	// signed the certificate in fabric-tls.
	Kept         bool
	Phase        string
	PhaseStarted time.Time
	CAs          []*x509.Certificate
	Leaf         *x509.Certificate
	KeptCA       *x509.Certificate
}

func readOVNTLSState(fabric corev1.Secret, ca *corev1.Secret) OVNTLSState {
	state := OVNTLSState{CAs: parseCertificates(fabric.Data["cacert"])}
	state.Leaf, _ = parseCertificatePEM(fabric.Data["cert"])
	if ca == nil {
		return state
	}
	state.Phase = ca.Annotations[AnnotationOVNCARotation]
	if started, err := time.Parse(time.RFC3339, ca.Annotations[AnnotationOVNCARotationStarted]); err == nil {
		state.PhaseStarted = started
	}
	kept, problem := keptCA(*ca)
	if problem != "" || state.Leaf == nil {
		return state
	}
	state.KeptCA = kept
	trusted := slices.ContainsFunc(state.CAs, func(cert *x509.Certificate) bool { return k0s.SamePublicKey(cert.PublicKey, kept.PublicKey) })
	state.Kept = state.Phase == "" && trusted && state.Leaf.CheckSignatureFrom(kept) == nil
	return state
}

// ReadOVNTLSState reads fabric-tls and the CA Secret. found is false
// without fabric-tls.
func ReadOVNTLSState(ctx context.Context, reader client.Reader) (OVNTLSState, bool) {
	var fabric corev1.Secret
	if reader.Get(ctx, client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: OVNTLSSecretName}, &fabric) != nil {
		return OVNTLSState{}, false
	}
	var ca corev1.Secret
	if reader.Get(ctx, client.ObjectKey{Namespace: OVNCASecretNamespace, Name: OVNCASecretName}, &ca) != nil {
		return readOVNTLSState(fabric, nil), true
	}
	return readOVNTLSState(fabric, &ca), true
}

// OVNTLSRenewer renews fabric-tls. It runs on the operator leader only.
type OVNTLSRenewer struct {
	Client client.Client
	Reader client.Reader
	Exec   ExecFunc
	Now    func() time.Time
	// Release is the version of the release that the operator embeds.
	Release string
}

func (r *OVNTLSRenewer) NeedLeaderElection() bool { return true }

func (r *OVNTLSRenewer) Start(ctx context.Context) error {
	log := logf.FromContext(ctx).WithName("ovn-tls")
	for {
		wait, err := r.Tick(ctx)
		if err != nil {
			log.Error(err, "renew fabric-tls")
			wait = ovnTLSBusy
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func (r *OVNTLSRenewer) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *OVNTLSRenewer) reader() client.Reader {
	if r.Reader != nil {
		return r.Reader
	}
	return r.Client
}

func (r *OVNTLSRenewer) enabled(ctx context.Context) (bool, error) {
	var setting platformv1.Setting
	err := r.Client.Get(ctx, client.ObjectKey{Name: settings.OVNTLSAutoRenew}, &setting)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	return setting.Spec.Value != "false", nil
}

// Tick runs one step and returns when to run the next.
func (r *OVNTLSRenewer) Tick(ctx context.Context) (time.Duration, error) {
	var fabric corev1.Secret
	err := r.Client.Get(ctx, client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: OVNTLSSecretName}, &fabric)
	if apierrors.IsNotFound(err) {
		return ovnTLSIdle, nil
	}
	if err != nil {
		return 0, err
	}
	var caSecret corev1.Secret
	err = r.Client.Get(ctx, client.ObjectKey{Namespace: OVNCASecretNamespace, Name: OVNCASecretName}, &caSecret)
	if err != nil && !apierrors.IsNotFound(err) {
		return 0, err
	}
	var ca *corev1.Secret
	if err == nil {
		ca = &caSecret
	}
	enabled, err := r.enabled(ctx)
	if err != nil {
		return 0, err
	}
	state := readOVNTLSState(fabric, ca)
	now := r.now()
	switch {
	case !enabled:
		return ovnTLSIdle, nil
	case state.Phase != "":
		return r.rotate(ctx, fabric, caSecret, state, now)
	case state.Kept:
		return ovnTLSIdle, r.renew(ctx, fabric, caSecret, state, now)
	}
	return r.startRotation(ctx, ca, now)
}

func (r *OVNTLSRenewer) patchFabricTLS(ctx context.Context, data map[string][]byte) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: OVNTLSSecretNamespace, Name: OVNTLSSecretName}}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return err
	}
	return r.Client.Patch(ctx, secret, client.RawPatch(types.MergePatchType, body))
}

// renew signs the CA certificate again for its kept key, then the
// certificate, when they are due.
func (r *OVNTLSRenewer) renew(ctx context.Context, fabric, caSecret corev1.Secret, state OVNTLSState, now time.Time) error {
	log := logf.FromContext(ctx).WithName("ovn-tls")
	caCert, caKey := caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey]
	if state.KeptCA.NotAfter.Sub(now) < OVNCARenewBefore {
		renewed, err := k0s.RenewCA(caCert, caKey, now, OVNCALifetime, rand.Reader)
		if err != nil {
			return fmt.Errorf("sign the OVN CA again: %w", err)
		}
		caSecret.Data[corev1.TLSCertKey] = renewed
		if err := r.Client.Update(ctx, &caSecret); err != nil {
			return err
		}
		caCert = renewed
		log.Info("signed the OVN CA again for its key")
	}
	if !bytes.Equal(fabric.Data["cacert"], caCert) {
		// The same subject and key: every member trusts both CA
		// certificates, so the order of the reload does not matter.
		if err := r.patchFabricTLS(ctx, map[string][]byte{"cacert": caCert}); err != nil {
			return err
		}
	}
	if state.Leaf.NotAfter.Sub(now) >= OVNLeafRenewBefore {
		return nil
	}
	cert, key, err := SignOVNCertificate(caCert, caKey, now)
	if err != nil {
		return err
	}
	if err := r.patchFabricTLS(ctx, map[string][]byte{"cert": cert, "key": key}); err != nil {
		return err
	}
	log.Info("renewed the OVN certificate", "notAfter", now.Add(OVNLeafLifetime).UTC().Format(time.RFC3339))
	return nil
}

// startRotation keeps a new CA with the phase TrustBoth, once Fabric runs
// fully and no release is being applied.
func (r *OVNTLSRenewer) startRotation(ctx context.Context, ca *corev1.Secret, now time.Time) (time.Duration, error) {
	if problem, err := r.fabricProblem(ctx); err != nil || problem != "" {
		if problem != "" {
			logf.FromContext(ctx).WithName("ovn-tls").Info("the OVN CA rotation waits", "reason", problem)
		}
		return ovnTLSBusy, err
	}
	caCert, caKey, err := NewOVNCA(now)
	if err != nil {
		return 0, err
	}
	if err := ensureOVNCANamespace(ctx, r.Client); err != nil {
		return 0, err
	}
	secret := OVNCASecret(caCert, caKey)
	secret.Annotations = map[string]string{AnnotationOVNCARotation: OVNRotationTrustBoth, AnnotationOVNCARotationStarted: now.UTC().Format(time.RFC3339)}
	if ca == nil {
		err = r.Client.Create(ctx, secret)
	} else {
		updated := ca.DeepCopy()
		updated.Data, updated.Annotations = secret.Data, mergeAnnotations(updated.Annotations, secret.Annotations)
		err = r.Client.Update(ctx, updated)
	}
	if err != nil {
		return 0, err
	}
	logf.FromContext(ctx).WithName("ovn-tls").Info("started the rotation of the OVN CA: the old CA key is not kept")
	return ovnTLSBusy, nil
}

func mergeAnnotations(current, extra map[string]string) map[string]string {
	out := map[string]string{}
	for key, value := range current {
		out[key] = value
	}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

func (r *OVNTLSRenewer) setPhase(ctx context.Context, phase string, now time.Time) error {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: OVNCASecretNamespace, Name: OVNCASecretName}}
	var body []byte
	if phase == "" {
		body = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:null,%q:null}}}`, AnnotationOVNCARotation, AnnotationOVNCARotationStarted)
	} else {
		body = fmt.Appendf(nil, `{"metadata":{"annotations":{%q:%q,%q:%q}}}`, AnnotationOVNCARotation, phase, AnnotationOVNCARotationStarted, now.UTC().Format(time.RFC3339))
	}
	return r.Client.Patch(ctx, secret, client.RawPatch(types.MergePatchType, body))
}

// rotate runs the step of the phase. A step first writes fabric-tls, then
// waits until every member reports the hash of the files, then moves on.
func (r *OVNTLSRenewer) rotate(ctx context.Context, fabric, caSecret corev1.Secret, state OVNTLSState, now time.Time) (time.Duration, error) {
	log := logf.FromContext(ctx).WithName("ovn-tls")
	newCA, err := parseCertificatePEM(caSecret.Data[corev1.TLSCertKey])
	if err != nil {
		return 0, fmt.Errorf("the OVN CA Secret has no certificate: %w", err)
	}
	if _, problem := keptCA(caSecret); problem != "" {
		return 0, fmt.Errorf("the OVN CA rotation cannot go on: %s", problem)
	}
	var old []*x509.Certificate
	for _, cert := range state.CAs {
		if !bytes.Equal(cert.Raw, newCA.Raw) {
			old = append(old, cert)
		}
	}
	desired := map[string][]byte{}
	next := ""
	switch state.Phase {
	case OVNRotationTrustBoth:
		desired["cacert"] = encodeCertificates(append(old, newCA))
		next = OVNRotationNewLeaf
	case OVNRotationNewLeaf:
		desired["cacert"] = encodeCertificates(append(old, newCA))
		if state.Leaf == nil || state.Leaf.CheckSignatureFrom(newCA) != nil {
			cert, key, err := SignOVNCertificate(caSecret.Data[corev1.TLSCertKey], caSecret.Data[corev1.TLSPrivateKeyKey], now)
			if err != nil {
				return 0, err
			}
			desired["cert"], desired["key"] = cert, key
		}
		next = OVNRotationNewCAOnly
	case OVNRotationNewCAOnly:
		if state.Leaf == nil || state.Leaf.CheckSignatureFrom(newCA) != nil {
			log.Info("the OVN certificate is not from the new CA: back to the step NewLeaf")
			return ovnTLSBusy, r.setPhase(ctx, OVNRotationNewLeaf, now)
		}
		desired["cacert"] = encodeCertificates([]*x509.Certificate{newCA})
	default:
		return 0, fmt.Errorf("unknown OVN CA rotation phase %q", state.Phase)
	}
	changed := map[string][]byte{}
	for key, value := range desired {
		if !bytes.Equal(fabric.Data[key], value) {
			changed[key] = value
		}
	}
	if len(changed) > 0 {
		if err := r.patchFabricTLS(ctx, changed); err != nil {
			return 0, err
		}
		log.Info("wrote fabric-tls for the OVN CA rotation", "phase", state.Phase)
		return ovnTLSBusy, nil
	}
	if problem, err := r.membersLoaded(ctx, fabric.Data); err != nil || problem != "" {
		if problem != "" {
			log.Info("the OVN CA rotation waits for the members", "phase", state.Phase, "reason", problem)
		}
		return ovnTLSBusy, err
	}
	if err := r.setPhase(ctx, next, now); err != nil {
		return 0, err
	}
	if next == "" {
		log.Info("finished the rotation of the OVN CA: the CA key is kept")
		return ovnTLSIdle, nil
	}
	log.Info("every OVN member loaded fabric-tls", "phase", state.Phase, "next", next)
	return ovnTLSBusy, nil
}

// ovnSSLEnabled tells if Fabric runs OVN with TLS (ENABLE_SSL of
// ovn-central): only then the members load fabric-tls.
func (r *OVNTLSRenewer) ovnSSLEnabled(ctx context.Context) (bool, error) {
	var central appsv1.Deployment
	err := r.reader().Get(ctx, client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: "ovn-central"}, &central)
	if err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for _, container := range central.Spec.Template.Spec.Containers {
		for _, env := range container.Env {
			if container.Name == "ovn-central" && env.Name == "ENABLE_SSL" {
				return env.Value == "true", nil
			}
		}
	}
	return false, nil
}

// fabricProblem says why the OVN members are not all up, or "".
func (r *OVNTLSRenewer) fabricProblem(ctx context.Context) (string, error) {
	var cluster platformv1.Cluster
	err := r.Client.Get(ctx, client.ObjectKey{Name: platformv1.ClusterName}, &cluster)
	if err != nil && !apierrors.IsNotFound(err) {
		return "", err
	}
	if release.Pending(cluster, r.Release) {
		return "the release is being applied", nil
	}
	for _, member := range ovnMembers {
		problem, err := r.workloadProblem(ctx, member)
		if err != nil || problem != "" {
			return problem, err
		}
	}
	return "", nil
}

func (r *OVNTLSRenewer) workloadProblem(ctx context.Context, member ovnMember) (string, error) {
	key := client.ObjectKey{Namespace: OVNTLSSecretNamespace, Name: member.name}
	switch member.kind {
	case "Deployment":
		var deployment appsv1.Deployment
		err := r.reader().Get(ctx, key, &deployment)
		if apierrors.IsNotFound(err) && member.optional {
			return "", nil
		}
		if err != nil {
			return member.name + " is not readable", client.IgnoreNotFound(err)
		}
		want := int32(1)
		if deployment.Spec.Replicas != nil {
			want = *deployment.Spec.Replicas
		}
		if deployment.Status.ReadyReplicas < want || deployment.Status.UpdatedReplicas < want || deployment.Status.Replicas != want {
			return fmt.Sprintf("%s has %d of %d pods ready and updated", member.name, deployment.Status.ReadyReplicas, want), nil
		}
	default:
		var daemonSet appsv1.DaemonSet
		err := r.reader().Get(ctx, key, &daemonSet)
		if apierrors.IsNotFound(err) && member.optional {
			return "", nil
		}
		if err != nil {
			return member.name + " is not readable", client.IgnoreNotFound(err)
		}
		if status := daemonSet.Status; status.NumberReady < status.DesiredNumberScheduled || status.NumberUnavailable > 0 {
			return fmt.Sprintf("%s has %d of %d pods ready", member.name, status.NumberReady, status.DesiredNumberScheduled), nil
		}
	}
	return "", nil
}

// membersLoaded says which member has not loaded the files of fabric-tls
// yet, or "" when every pod of every member did.
func (r *OVNTLSRenewer) membersLoaded(ctx context.Context, data map[string][]byte) (string, error) {
	if problem, err := r.fabricProblem(ctx); err != nil || problem != "" {
		return problem, err
	}
	if enabled, err := r.ovnSSLEnabled(ctx); err != nil || !enabled {
		// Without TLS no member reads the files.
		return "", err
	}
	want := OVNTLSFilesHash(ovnTLSDir, data)
	for _, member := range ovnMembers {
		var pods corev1.PodList
		if err := r.reader().List(ctx, &pods, client.InNamespace(OVNTLSSecretNamespace), client.MatchingLabels{"app": member.app}); err != nil {
			return "", err
		}
		for _, pod := range pods.Items {
			if !pod.DeletionTimestamp.IsZero() {
				return "the pod " + pod.Name + " terminates", nil
			}
			if pod.Status.Phase != corev1.PodRunning {
				return "the pod " + pod.Name + " does not run", nil
			}
			execCtx, cancel := context.WithTimeout(ctx, ovnTLSExecTimout)
			output, err := r.Exec(execCtx, pod.Namespace, pod.Name, member.container, member.command)
			cancel()
			if err != nil {
				return fmt.Sprintf("the pod %s does not answer: %v", pod.Name, err), nil
			}
			if got, _, _ := strings.Cut(strings.TrimSpace(string(output)), " "); got != want {
				return "the pod " + pod.Name + " has not loaded the new files", nil
			}
		}
	}
	return "", nil
}
