package operator

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/cloudyfolks-io/bedrock/api/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/clusters"
	"github.com/cloudyfolks-io/bedrock/internal/network"
)

const metricsAddress = ":8080"

var (
	conditionDesc   = prometheus.NewDesc("bedrock_condition_status", "Status of a condition: 1 for True, 0 for False.", []string{"kind", "name", "type", "reason"}, nil)
	transitionDesc  = prometheus.NewDesc("bedrock_condition_transition_timestamp_seconds", "Time of the last change of a condition.", []string{"kind", "name", "type"}, nil)
	phaseDesc       = prometheus.NewDesc("bedrock_cluster_phase", "Current phase of the Cluster, 1 for the phase that is active.", []string{"phase"}, nil)
	phaseStartDesc  = prometheus.NewDesc("bedrock_cluster_upgrade_phase_start_timestamp_seconds", "Start time of the current upgrade phase.", []string{"phase"}, nil)
	stepFailedDesc  = prometheus.NewDesc("bedrock_nodeupgrade_step_failed", "1 when a NodeUpgrade step failed.", []string{"node", "step"}, nil)
	stepAttemptDesc = prometheus.NewDesc("bedrock_nodeupgrade_step_attempt", "Attempt of a NodeUpgrade step that has not succeeded.", []string{"node", "step"}, nil)
	controllersDesc = prometheus.NewDesc("bedrock_controller_hosts", "Hosts with the role control-plane.", nil, nil)
	etcdHealthyDesc = prometheus.NewDesc("bedrock_host_etcd_healthy", "1 when the API server of a controller host reaches etcd, as its agent reports.", []string{"name"}, nil)
	fencePhaseDesc  = prometheus.NewDesc("bedrock_host_fencing_phase", "1 for the current fencing phase of a Host: Suspected, AwaitingConfirmation, PoweringOff, Isolating, Fenced, Recovering or Failed.", []string{"name", "phase"}, nil)
	fenceFailDesc   = prometheus.NewDesc("bedrock_host_fencing_failures", "Failed BMC or isolation attempts in a row of the current fence of a Host.", []string{"name"}, nil)
	renewableDesc   = prometheus.NewDesc("bedrock_certificate_renewable_not_after_timestamp_seconds", "Expiry of the earliest k0s certificate of a controller Host that a restart of k0s renews. The operator restarts k0s 60 days before it (Setting certificates.auto-renew).", []string{"name"}, nil)
	childCertDesc   = prometheus.NewDesc("bedrock_cluster_certificate_not_after_timestamp_seconds", "Expiry of a control plane certificate of a KubernetesCluster that k0smotron does not renew: an etcd Secret (kind Secret), a CA Secret (kind CA, 10 years, not renewed), or the k0s certificates of a control plane pod, signed when k0s started (kind Pod). Bedrock renews the etcd Secrets and the pods 60 days before (Setting clusters.certificate-auto-renew).", []string{"namespace", "cluster", "kind", "name"}, nil)
	childRenewDesc  = prometheus.NewDesc("bedrock_cluster_certificate_renewal_phase_start_timestamp_seconds", "Start of the current phase of the certificate renewal of a KubernetesCluster: RenewSecrets, RollEtcd or RollControlPlane.", []string{"namespace", "cluster", "phase"}, nil)
	ovnKeptDesc     = prometheus.NewDesc("bedrock_ovn_tls_ca_key_kept", "1 when Bedrock keeps the key of the OVN CA that signed the certificate in kube-system/fabric-tls, so it renews the certificate. 0 until the CA rotation of an older cluster ends.", nil, nil)
	ovnNotAfterDesc = prometheus.NewDesc("bedrock_ovn_tls_certificate_not_after_timestamp_seconds", "Expiry of the OVN certificate (certificate leaf) and of the earliest OVN CA (certificate ca) in kube-system/fabric-tls. Bedrock renews the certificate 14 months before (Setting network.ovn-tls-auto-renew).", []string{"certificate"}, nil)
	ovnRotationDesc = prometheus.NewDesc("bedrock_ovn_tls_rotation_phase_start_timestamp_seconds", "Start of the current step of the OVN CA rotation: TrustBoth, NewLeaf or NewCAOnly.", []string{"phase"}, nil)
	maintenanceDesc = prometheus.NewDesc("bedrock_host_maintenance_phase_start_timestamp_seconds", "Start of the current maintenance phase of a Host: Entering, InMaintenance or Leaving (status.maintenance). Absent while the host is not in maintenance, also while the maintenance is refused (condition MaintenanceMode, reason MaintenanceRefused).", []string{"name", "phase"}, nil)
	rebootDesc      = prometheus.NewDesc("bedrock_host_reboot_required", "1 while the agent of a managed Host reports /var/run/reboot-required.", []string{"name"}, nil)
	rebootOKDesc    = prometheus.NewDesc("bedrock_host_reboot_precheck_allowed", "Result of the last pre-lock reboot check of a Host that needs a reboot: 1 when kured may take the lock and drain it, 0 while the reboot is held (status.rebootPrecheck.message says why).", []string{"name"}, nil)
	rebootAtDesc    = prometheus.NewDesc("bedrock_host_reboot_precheck_timestamp_seconds", "Time of the last pre-lock reboot check of a Host that needs a reboot.", []string{"name"}, nil)
	uplinkDownDesc  = prometheus.NewDesc("bedrock_fabric_provider_uplink_down", "1 while Fabric marks the provider uplink of a gateway node down (Node label <provider>.provider-network.cloudyfolks.io/uplink_down=true): the interface of the provider network has no carrier. Fabric then moves the external gateways off the node.", []string{"node", "provider"}, nil)
	notAfterDesc    = prometheus.NewDesc("bedrock_certificate_not_after_timestamp_seconds", "Expiry of a certificate that cert-manager does not renew: the earliest k0s and kubelet certificate of a Host (kind Host), or a platform CA Secret (kind Secret).", []string{"kind", "name"}, nil)
)

// platformSecrets hold certificates that Bedrock creates once and nothing
// renews. cert-manager exports the expiry of the Certificates it renews.
var platformSecrets = []struct {
	key  client.ObjectKey
	data []string
}{
	{client.ObjectKey{Namespace: apiserver.CASecretNamespace, Name: apiserver.CASecretName}, []string{corev1.TLSCertKey}},
	{client.ObjectKey{Namespace: network.OVNTLSSecretNamespace, Name: network.OVNTLSSecretName}, []string{"cacert", "cert"}},
}

type sample struct {
	desc   *prometheus.Desc
	value  float64
	labels []string
}

func conditionSamples(kind, name string, conditions []metav1.Condition) []sample {
	samples := make([]sample, 0, 2*len(conditions))
	for _, condition := range conditions {
		value := 0.0
		if condition.Status == metav1.ConditionTrue {
			value = 1
		}
		samples = append(samples,
			sample{conditionDesc, value, []string{kind, name, condition.Type, condition.Reason}},
			sample{transitionDesc, float64(condition.LastTransitionTime.Unix()), []string{kind, name, condition.Type}},
		)
	}
	return samples
}

func clusterSamples(cluster v1alpha1.Cluster) []sample {
	conditions := make([]metav1.Condition, 0, len(cluster.Status.Conditions))
	for _, condition := range cluster.Status.Conditions {
		if condition.Type == v1alpha1.ConditionTenantLegsGuarded && len(cluster.Spec.TenantLegs) == 0 {
			continue
		}
		conditions = append(conditions, condition)
	}
	samples := conditionSamples("Cluster", cluster.Name, conditions)
	if cluster.Status.Phase == "" {
		return samples
	}
	samples = append(samples, sample{phaseDesc, 1, []string{cluster.Status.Phase}})
	if upgrade := cluster.Status.Upgrade; upgrade != nil {
		samples = append(samples, sample{phaseStartDesc, float64(upgrade.PhaseStartedAt.Unix()), []string{cluster.Status.Phase}})
	}
	return samples
}

func nodeUpgradeSamples(upgrade v1alpha1.NodeUpgrade) []sample {
	var samples []sample
	for _, step := range upgrade.Status.Steps {
		if step.State == v1alpha1.StepSucceeded {
			continue
		}
		labels := []string{upgrade.Spec.Node, step.Name}
		failed := 0.0
		if step.State == v1alpha1.StepFailed {
			failed = 1
		}
		samples = append(samples, sample{stepFailedDesc, failed, labels}, sample{stepAttemptDesc, float64(step.Attempt), labels})
	}
	return samples
}

// kubernetesClusterSamples exports the control plane certificates of the
// child clusters and the renewal that runs.
func kubernetesClusterSamples(children []v1alpha1.KubernetesCluster) []sample {
	var samples []sample
	for _, cluster := range children {
		cas := clusters.CASecretNames(cluster.Name, true)
		for _, cert := range cluster.Status.Certificates {
			kind := cert.Kind
			if kind == v1alpha1.KubernetesCertificateSecret && slices.Contains(cas, cert.Name) {
				kind = "CA"
			}
			samples = append(samples, sample{childCertDesc, float64(cert.NotAfter.Unix()), []string{cluster.Namespace, cluster.Name, kind, cert.Name}})
		}
		if renewal := cluster.Status.CertificateRenewal; renewal != nil {
			started := renewal.StartedAt
			if renewal.PhaseStartedAt != nil {
				started = *renewal.PhaseStartedAt
			}
			samples = append(samples, sample{childRenewDesc, float64(started.Unix()), []string{cluster.Namespace, cluster.Name, renewal.Phase}})
		}
	}
	return samples
}

func hostSamples(hosts []v1alpha1.Host) []sample {
	var samples []sample
	controllers := 0
	for _, host := range hosts {
		samples = append(samples, conditionSamples("Host", host.Name, host.Status.Conditions)...)
		if fencing := host.Status.Fencing; fencing != nil {
			samples = append(samples, sample{fencePhaseDesc, 1, []string{host.Name, fencing.Phase}}, sample{fenceFailDesc, float64(fencing.Failures), []string{host.Name}})
		}
		if status := host.Status.Maintenance; status != nil {
			samples = append(samples, sample{maintenanceDesc, float64(maintenancePhaseStart(*status).Unix()), []string{host.Name, status.Phase}})
		}
		if host.Status.RebootRequired {
			samples = append(samples, sample{rebootDesc, 1, []string{host.Name}})
		}
		if check := host.Status.RebootPrecheck; check != nil {
			allowed := 0.0
			if check.Allowed {
				allowed = 1
			}
			samples = append(samples, sample{rebootOKDesc, allowed, []string{host.Name}}, sample{rebootAtDesc, float64(check.CheckedAt.Unix()), []string{host.Name}})
		}
		if host.Status.Checks != nil && host.Status.Checks.CertificatesNotAfter != nil {
			samples = append(samples, sample{notAfterDesc, float64(host.Status.Checks.CertificatesNotAfter.Unix()), []string{"Host", host.Name}})
		}
		if !v1alpha1.HostHasRole(host, v1alpha1.RoleControlPlane) {
			continue
		}
		controllers++
		if host.Status.Checks != nil && host.Status.Checks.RenewableCertificatesNotAfter != nil {
			samples = append(samples, sample{renewableDesc, float64(host.Status.Checks.RenewableCertificatesNotAfter.Unix()), []string{host.Name}})
		}
		if host.Status.Checks != nil {
			healthy := 0.0
			if host.Status.Checks.EtcdHealthy {
				healthy = 1
			}
			samples = append(samples, sample{etcdHealthyDesc, healthy, []string{host.Name}})
		}
	}
	return append(samples, sample{controllersDesc, float64(controllers), nil})
}

// maintenancePhaseStart is when the current maintenance phase began.
func maintenancePhaseStart(status v1alpha1.HostMaintenanceStatus) time.Time {
	switch {
	case status.Phase == v1alpha1.MaintenancePhaseLeaving && status.LeavingAt != nil:
		return status.LeavingAt.Time
	case status.Phase == v1alpha1.MaintenancePhaseInMaintenance && status.EnteredAt != nil:
		return status.EnteredAt.Time
	}
	return status.StartedAt.Time
}

// statusCollector exports the state of the Bedrock objects. Only the
// leader exports it, so two operator replicas do not double every series.
type statusCollector struct {
	reader  client.Reader
	elected <-chan struct{}
}

func (c statusCollector) leading() bool {
	if c.elected == nil {
		return true
	}
	select {
	case <-c.elected:
		return true
	default:
		return false
	}
}

func (statusCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{conditionDesc, transitionDesc, phaseDesc, phaseStartDesc, stepFailedDesc, stepAttemptDesc, controllersDesc, etcdHealthyDesc, fencePhaseDesc, fenceFailDesc, maintenanceDesc, rebootDesc, rebootOKDesc, rebootAtDesc, notAfterDesc, renewableDesc, childCertDesc, childRenewDesc, ovnKeptDesc, ovnNotAfterDesc, ovnRotationDesc, uplinkDownDesc} {
		ch <- desc
	}
}

func (c statusCollector) Collect(ch chan<- prometheus.Metric) {
	if !c.leading() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var samples []sample
	var clusters v1alpha1.ClusterList
	if c.reader.List(ctx, &clusters) == nil {
		for _, cluster := range clusters.Items {
			samples = append(samples, clusterSamples(cluster)...)
		}
	}
	var hosts v1alpha1.HostList
	if c.reader.List(ctx, &hosts) == nil {
		samples = append(samples, hostSamples(hosts.Items)...)
	}
	var nodes corev1.NodeList
	if c.reader.List(ctx, &nodes) == nil {
		samples = append(samples, uplinkSamples(nodes.Items)...)
	}
	var upgrades v1alpha1.NodeUpgradeList
	if c.reader.List(ctx, &upgrades) == nil {
		for _, upgrade := range upgrades.Items {
			samples = append(samples, nodeUpgradeSamples(upgrade)...)
		}
	}
	var children v1alpha1.KubernetesClusterList
	if c.reader.List(ctx, &children) == nil {
		samples = append(samples, kubernetesClusterSamples(children.Items)...)
	}
	samples = append(samples, secretSamples(ctx, c.reader)...)
	if state, found := network.ReadOVNTLSState(ctx, c.reader); found {
		samples = append(samples, ovnTLSSamples(state)...)
	}
	for _, s := range samples {
		ch <- prometheus.MustNewConstMetric(s.desc, prometheus.GaugeValue, s.value, s.labels...)
	}
}

// ovnTLSSamples exports the state of fabric-tls and its CA.
func ovnTLSSamples(state network.OVNTLSState) []sample {
	kept := 0.0
	if state.Kept {
		kept = 1
	}
	samples := []sample{{ovnKeptDesc, kept, nil}}
	if state.Leaf != nil {
		samples = append(samples, sample{ovnNotAfterDesc, float64(state.Leaf.NotAfter.Unix()), []string{"leaf"}})
	}
	var earliest time.Time
	for _, ca := range state.CAs {
		if earliest.IsZero() || ca.NotAfter.Before(earliest) {
			earliest = ca.NotAfter
		}
	}
	if !earliest.IsZero() {
		samples = append(samples, sample{ovnNotAfterDesc, float64(earliest.Unix()), []string{"ca"}})
	}
	if state.Phase != "" && !state.PhaseStarted.IsZero() {
		samples = append(samples, sample{ovnRotationDesc, float64(state.PhaseStarted.Unix()), []string{state.Phase}})
	}
	return samples
}

// secretSamples exports the earliest expiry among the certificates of each
// platform Secret. A Secret that is missing or does not parse has no series.
func secretSamples(ctx context.Context, reader client.Reader) []sample {
	var samples []sample
	for _, platform := range platformSecrets {
		var secret corev1.Secret
		if reader.Get(ctx, platform.key, &secret) != nil {
			continue
		}
		var certs []byte
		for _, name := range platform.data {
			certs = append(append(certs, secret.Data[name]...), '\n')
		}
		if notAfter, ok := earliestNotAfter(certs); ok {
			samples = append(samples, sample{notAfterDesc, float64(notAfter.Unix()), []string{"Secret", platform.key.Namespace + "/" + platform.key.Name}})
		}
	}
	return samples
}

func earliestNotAfter(data []byte) (time.Time, bool) {
	var earliest time.Time
	for {
		var block *pem.Block
		block, data = pem.Decode(data)
		if block == nil {
			return earliest, !earliest.IsZero()
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			continue
		}
		if earliest.IsZero() || cert.NotAfter.Before(earliest) {
			earliest = cert.NotAfter
		}
	}
}

// uplinkDownSuffix ends the Node label that the Fabric daemon sets while
// the provider interface of a provider network has no carrier.
const uplinkDownSuffix = ".provider-network.cloudyfolks.io/uplink_down"

// uplinkSamples exports the provider uplinks that Fabric marks down. The
// label key holds the provider network, so kube-state-metrics, which needs
// fixed label names, cannot export it.
func uplinkSamples(nodes []corev1.Node) []sample {
	var samples []sample
	for _, node := range nodes {
		for key, value := range node.Labels {
			provider, found := strings.CutSuffix(key, uplinkDownSuffix)
			if found && provider != "" && value == "true" {
				samples = append(samples, sample{uplinkDownDesc, 1, []string{node.Name, provider}})
			}
		}
	}
	slices.SortFunc(samples, func(a, b sample) int {
		return strings.Compare(strings.Join(a.labels, "/"), strings.Join(b.labels, "/"))
	})
	return samples
}

func registerStatusMetrics(reader client.Reader, elected <-chan struct{}) error {
	err := ctrlmetrics.Registry.Register(statusCollector{reader: reader, elected: elected})
	if _, already := err.(prometheus.AlreadyRegisteredError); already {
		return nil
	}
	return err
}
