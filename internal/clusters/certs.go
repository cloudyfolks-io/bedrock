package clusters

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// The certificates of a child control plane that nothing renews:
//
//   - k0smotron (v2.1.0, ensureEtcdCertificates) signs the Secrets
//     <cluster>-etcd-server, <cluster>-etcd-peer and
//     <cluster>-apiserver-etcd-client of a control plane with etcd once,
//     with the cfssl default of 8760h, and only makes a missing Secret
//     again. The etcd pods mount them; the control plane pods copy the
//     client certificate into /var/lib/k0s/pki when the pod starts.
//   - k0s in a control plane pod signs the API server, kubelet client,
//     front proxy, konnectivity and the other leaf certificates from the
//     CAs when it starts, for spec.api.ca.certificatesExpireAfter (8760h,
//     Bedrock does not set it). It does not renew them while it runs.
//
// So Bedrock deletes the three Secrets 60 days before they expire, waits
// until k0smotron signs them again from the etcd CA, and then replaces the
// etcd pods and the control plane pods one at a time. The CAs (cluster-api,
// 10 years) are only reported.
const (
	CertificateRenewBefore = 60 * 24 * time.Hour
	// K0sCertificateLifetime is the k0s default of certificatesExpireAfter.
	K0sCertificateLifetime = 8760 * time.Hour

	// AnnotationEtcdCertificatesRequested on the metadata of the etcd
	// StatefulSet makes k0smotron reconcile, so it signs the deleted
	// Secrets again: k0smotron does not watch Secrets, but it owns the
	// StatefulSet and reconciles its Cluster on every change of it
	// (v2.1.0, SetupWithManager: Owns(&apps.StatefulSet{}) without
	// predicates). The etcd pod template takes no annotations of the
	// StatefulSet, and k0smotron applies only its own annotations to the
	// metadata, so the annotation stays and rolls no pod.
	AnnotationEtcdCertificatesRequested = "bedrock.cloudyfolks.io/etcd-certificates-requested"
	// AnnotationCertificateRenew is what Bedrock set on the k0smotron
	// Cluster up to round 3. k0smotron v2.1.0 copies every annotation of
	// the Cluster into the pod template of the control plane
	// (generateStatefulSet, AnnotationsForK0smotronCluster), so each
	// change of it rolled the control plane outside the phases. Bedrock
	// no longer writes it, and leaves an old value in place: removing it
	// changes the pod template and rolls the control plane once.
	AnnotationCertificateRenew = "bedrock.cloudyfolks.io/certificate-renew"

	K0smotronNamespace  = "k0smotron"
	K0smotronDeployment = "k0smotron-controller-manager"

	controlPlaneContainer = "controller"
	renewalPokeInterval   = time.Minute
	renewalRequeue        = 10 * time.Second

	certificateSettingKey = settings.ClustersCertificateAutoRenew

	ReasonRenewalWaiting = "RenewalWaiting"
)

// EtcdLeafSecretNames are the Secrets of the etcd certificates that
// k0smotron signs once.
func EtcdLeafSecretNames(cluster string) []string {
	return []string{cluster + "-apiserver-etcd-client", cluster + "-etcd-peer", cluster + "-etcd-server"}
}

// CASecretNames are the CA Secrets of a cluster (cluster-api names: ca,
// proxy, etcd).
func CASecretNames(cluster string, highlyAvailable bool) []string {
	names := []string{cluster + "-ca", cluster + "-proxy"}
	if highlyAvailable {
		names = append(names, cluster+"-etcd")
	}
	return names
}

type secretCert struct {
	Name     string
	Exists   bool
	Owned    bool
	NotAfter time.Time
	Created  time.Time
}

type podState struct {
	Name        string
	UID         string
	Exists      bool
	Ready       bool
	Terminating bool
	Created     time.Time
	// Started is the start of k0s in a control plane pod.
	Started time.Time
}

type certificateView struct {
	Leaf               []secretCert
	CAs                []secretCert
	ControlPlane       []podState
	Etcd               []podState
	K0smotronAvailable bool
	LastPoke           time.Time
	// EtcdRolling and ControlPlaneRolling are true while the StatefulSet
	// controller replaces the pods with a new revision. Bedrock evicts no
	// pod meanwhile: the StatefulSet controller deletes pods without the
	// disruption budget.
	EtcdRolling         bool
	ControlPlaneRolling bool
}

type renewalInput struct {
	Now             time.Time
	Enabled         bool
	HighlyAvailable bool
	Replicas        int32
	// Healthy is true when the cluster has no gate and its control plane
	// is ready.
	Healthy       bool
	OtherRenewing string
	View          certificateView
	Current       *computev1.KubernetesCertificateRenewal
}

type renewalStep struct {
	Renewal  *computev1.KubernetesCertificateRenewal
	Finished bool
	Delete   []string
	Poke     bool
	Evict    string
	// Waiting says why no step runs while a renewal is due or runs.
	Waiting string
}

// changed tells if the step moves the renewal to another phase. The new
// phase is written before any action of it.
func (s renewalStep) changed(current *computev1.KubernetesCertificateRenewal) bool {
	if s.Finished || (current == nil) != (s.Renewal == nil) {
		return true
	}
	return current != nil && current.Phase != s.Renewal.Phase
}

func parseNotAfter(data []byte) (time.Time, bool) {
	block, _ := pem.Decode(data)
	if block == nil {
		return time.Time{}, false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	return cert.NotAfter, true
}

func expiresSoon(notAfter, now time.Time) bool {
	return notAfter.Sub(now) < CertificateRenewBefore
}

func (p podState) k0sNotAfter() time.Time {
	return p.Started.Add(K0sCertificateLifetime)
}

func leafCreated(view certificateView) time.Time {
	var newest time.Time
	for _, secret := range view.Leaf {
		if secret.Exists && secret.Created.After(newest) {
			newest = secret.Created
		}
	}
	return newest
}

func clientSecret(view certificateView) (secretCert, bool) {
	for _, secret := range view.Leaf {
		if strings.HasSuffix(secret.Name, "-apiserver-etcd-client") {
			return secret, secret.Exists
		}
	}
	return secretCert{}, false
}

// dueReason tells why the certificates of a cluster need a renewal, or
// returns "" when they do not.
func dueReason(in renewalInput) string {
	if in.HighlyAvailable {
		for _, secret := range in.View.Leaf {
			if secret.Exists && expiresSoon(secret.NotAfter, in.Now) {
				return fmt.Sprintf("the Secret %s expires at %s", secret.Name, secret.NotAfter.UTC().Format(time.RFC3339))
			}
		}
	}
	client, hasClient := clientSecret(in.View)
	for _, pod := range in.View.ControlPlane {
		if !pod.Exists || pod.Started.IsZero() {
			continue
		}
		if expiresSoon(pod.k0sNotAfter(), in.Now) {
			return fmt.Sprintf("the k0s certificates of the pod %s expire at %s", pod.Name, pod.k0sNotAfter().UTC().Format(time.RFC3339))
		}
		if in.HighlyAvailable && hasClient && pod.Created.Before(client.Created) {
			return fmt.Sprintf("the pod %s holds an older copy of the Secret %s", pod.Name, client.Name)
		}
	}
	return ""
}

func countReady(pods []podState) int32 {
	var ready int32
	for _, pod := range pods {
		if pod.Exists && pod.Ready && !pod.Terminating {
			ready++
		}
	}
	return ready
}

// uidsOf lists the UIDs of the pods that exist and pass the filter. Pods
// and Secrets compare by their API server times only: the clock of the
// operator may differ.
func uidsOf(pods []podState, keep func(podState) bool) []string {
	var uids []string
	for _, pod := range pods {
		if pod.Exists && pod.UID != "" && keep(pod) {
			uids = append(uids, pod.UID)
		}
	}
	slices.Sort(uids)
	return uids
}

// stale lists the names of the pods that the phase still has to replace.
func stale(pods []podState, uids []string) []string {
	var names []string
	for _, pod := range pods {
		if pod.Exists && pod.UID != "" && slices.Contains(uids, pod.UID) {
			names = append(names, pod.Name)
		}
	}
	slices.Sort(names)
	return names
}

func allPods(podState) bool { return true }

func withPhase(current *computev1.KubernetesCertificateRenewal, phase string, now time.Time, pods []string) *computev1.KubernetesCertificateRenewal {
	next := current.DeepCopy()
	next.Phase = phase
	next.PhaseStartedAt = &metav1.Time{Time: now}
	next.Pods = pods
	next.Message = ""
	return next
}

func waiting(current *computev1.KubernetesCertificateRenewal, format string, args ...any) renewalStep {
	message := fmt.Sprintf(format, args...)
	next := current.DeepCopy()
	if next != nil {
		next.Message = message
	}
	return renewalStep{Renewal: next, Waiting: message}
}

// nextRenewal decides the next step of the certificate renewal of one
// cluster. It acts on the state of the Secrets and pods, so it resumes
// after a restart of the operator from the phase in the status.
func nextRenewal(in renewalInput) renewalStep {
	current := in.Current
	if current == nil {
		reason := dueReason(in)
		if reason == "" {
			return renewalStep{}
		}
		switch {
		case !in.Enabled:
			return waiting(nil, "%s; the Setting %s is false", reason, certificateSettingKey)
		case !in.Healthy:
			return waiting(nil, "%s; the cluster is not ready", reason)
		case in.OtherRenewing != "":
			return waiting(nil, "%s; the cluster %s renews its certificates", reason, in.OtherRenewing)
		case in.HighlyAvailable && !in.View.K0smotronAvailable:
			return waiting(nil, "%s; the k0smotron controller is not available", reason)
		}
		now := metav1.NewTime(in.Now)
		renewal := &computev1.KubernetesCertificateRenewal{Phase: computev1.KubernetesRenewalSecrets, StartedAt: now, PhaseStartedAt: &now, Message: reason}
		if !in.HighlyAvailable {
			renewal.Phase, renewal.Pods = computev1.KubernetesRenewalControlPlane, uidsOf(in.View.ControlPlane, allPods)
		}
		return renewalStep{Renewal: renewal}
	}
	if !in.Enabled {
		return waiting(current, "the Setting %s is false", certificateSettingKey)
	}
	switch current.Phase {
	case computev1.KubernetesRenewalSecrets:
		return renewSecrets(in)
	case computev1.KubernetesRenewalEtcd:
		return rollEtcd(in)
	default:
		return rollControlPlane(in)
	}
}

func renewSecrets(in renewalInput) renewalStep {
	current := in.Current
	var remove, missing []string
	for _, secret := range in.View.Leaf {
		switch {
		case !secret.Exists:
			missing = append(missing, secret.Name)
		case secret.Owned && expiresSoon(secret.NotAfter, in.Now):
			remove = append(remove, secret.Name)
		}
	}
	if len(remove) > 0 {
		if !in.View.K0smotronAvailable {
			return waiting(current, "the k0smotron controller is not available")
		}
		step := waiting(current, "k0smotron signs the Secrets %s again", strings.Join(remove, ", "))
		step.Delete, step.Poke = remove, true
		return step
	}
	if len(missing) > 0 {
		step := waiting(current, "k0smotron has not signed the Secrets %s again", strings.Join(missing, ", "))
		step.Poke = in.View.K0smotronAvailable && in.Now.Sub(in.View.LastPoke) >= renewalPokeInterval
		return step
	}
	renewed := leafCreated(in.View)
	older := uidsOf(in.View.Etcd, func(pod podState) bool { return pod.Created.Before(renewed) })
	return renewalStep{Renewal: withPhase(current, computev1.KubernetesRenewalEtcd, in.Now, older)}
}

// rollEtcd replaces every etcd member that was older than the newest etcd
// Secret when the phase started, one at a time, and only while all members are ready: the eviction
// leaves two of three, a quorum. The disruption budget (minAvailable 2)
// refuses an eviction that would break it.
func rollEtcd(in renewalInput) renewalStep {
	current := in.Current
	old := stale(in.View.Etcd, current.Pods)
	ready := countReady(in.View.Etcd)
	if ready < in.Replicas {
		return waiting(current, "%d of %d etcd members are ready", ready, in.Replicas)
	}
	if rolling := rollingSet(in); rolling != "" {
		return waiting(current, "the StatefulSet of %s rolls out a new revision", rolling)
	}
	if len(old) == 0 {
		return renewalStep{Renewal: withPhase(current, computev1.KubernetesRenewalControlPlane, in.Now, uidsOf(in.View.ControlPlane, allPods))}
	}
	step := waiting(current, "replacing the etcd member %s", old[0])
	step.Evict = old[0]
	return step
}

// rollingSet names the StatefulSet whose pods the StatefulSet controller
// replaces, if any. Both roll phases wait for both sets, so no roll of
// k0smotron overlaps an eviction of Bedrock.
func rollingSet(in renewalInput) string {
	switch {
	case in.HighlyAvailable && in.View.EtcdRolling:
		return "etcd"
	case in.View.ControlPlaneRolling:
		return "the control plane"
	}
	return ""
}

// rollControlPlane replaces every control plane pod that existed when the
// phase started, one at a time. With three replicas all control plane pods
// and etcd members must be ready first.
func rollControlPlane(in renewalInput) renewalStep {
	current := in.Current
	old := stale(in.View.ControlPlane, current.Pods)
	ready := countReady(in.View.ControlPlane)
	if ready < in.Replicas {
		return waiting(current, "%d of %d control plane pods are ready", ready, in.Replicas)
	}
	if in.HighlyAvailable {
		if members := countReady(in.View.Etcd); members < in.Replicas {
			return waiting(current, "%d of %d etcd members are ready", members, in.Replicas)
		}
	}
	if rolling := rollingSet(in); rolling != "" {
		return waiting(current, "the StatefulSet of %s rolls out a new revision", rolling)
	}
	if len(old) == 0 {
		return renewalStep{Finished: true}
	}
	step := waiting(current, "replacing the control plane pod %s", old[0])
	step.Evict = old[0]
	return step
}

// certificateStatuses lists the end dates of the Secrets and of the k0s
// certificates in the control plane pods.
func certificateStatuses(view certificateView) []computev1.KubernetesCertificateStatus {
	var statuses []computev1.KubernetesCertificateStatus
	for _, secret := range slices.Concat(view.Leaf, view.CAs) {
		if secret.Exists && !secret.NotAfter.IsZero() {
			statuses = append(statuses, computev1.KubernetesCertificateStatus{Name: secret.Name, Kind: computev1.KubernetesCertificateSecret, NotAfter: metav1.NewTime(secret.NotAfter.UTC())})
		}
	}
	for _, pod := range view.ControlPlane {
		if pod.Exists && !pod.Started.IsZero() {
			statuses = append(statuses, computev1.KubernetesCertificateStatus{Name: pod.Name, Kind: computev1.KubernetesCertificatePod, NotAfter: metav1.NewTime(pod.k0sNotAfter().UTC())})
		}
	}
	slices.SortFunc(statuses, func(a, b computev1.KubernetesCertificateStatus) int { return strings.Compare(a.Name, b.Name) })
	return statuses
}

// renewalCondition is the condition CertificatesRenewing. A cluster whose
// certificates are not due has none.
func renewalCondition(step renewalStep) *metav1.Condition {
	switch {
	case step.Renewal != nil && !step.Finished:
		message := step.Renewal.Message
		if message == "" {
			message = "phase " + step.Renewal.Phase
		}
		return &metav1.Condition{Type: computev1.ConditionCertificatesRenewing, Status: metav1.ConditionTrue, Reason: step.Renewal.Phase, Message: message}
	case step.Waiting != "":
		return &metav1.Condition{Type: computev1.ConditionCertificatesRenewing, Status: metav1.ConditionFalse, Reason: ReasonRenewalWaiting, Message: step.Waiting}
	}
	return nil
}
