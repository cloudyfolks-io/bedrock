package database

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	commonv1 "github.com/cloudyfolks-io/bedrock/api/common/v1alpha1"
	databasev1 "github.com/cloudyfolks-io/bedrock/api/database/v1alpha1"
	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

const SuffixEndpoint = "endpoint"

var ErrEndpointAddressTaken = errors.New("the pinned endpoint address is in use")

func PinnedAddress(db databasev1.Database) string {
	if db.Spec.Endpoint == nil || hasLegacyEndpoint(db) {
		return ""
	}
	return db.Spec.Endpoint.Address
}

func hasLegacyEndpoint(db databasev1.Database) bool {
	return db.Spec.Endpoint != nil && db.Spec.Endpoint.LoadBalancerRef != ""
}

func customerEndpoint(db databasev1.Database, address string, port int32) (string, int32) {
	if hasLegacyEndpoint(db) {
		return db.Spec.Endpoint.Address, db.Spec.Endpoint.Port
	}
	return address, port
}

func proxyAddressOf(db databasev1.Database, subnet string) (string, bool) {
	if hasLegacyEndpoint(db) {
		_, belongs := AddressOf(db, subnet)
		return db.Status.ProxyAddress, belongs && db.Status.ProxyAddress != ""
	}
	return AddressOf(db, subnet)
}

func PinnedAddressProblem(db databasev1.Database, subnet networkv1.Subnet) string {
	pinned := PinnedAddress(db)
	if pinned == "" {
		return ""
	}
	if violation := network.CheckNICAddress(subnet, pinned); violation != nil {
		return violation.Message
	}
	return ""
}

const managedProxyPrefix = "bedrock-db-proxy-"
const managedProxyLabel = "bedrock.cloudyfolks.io/database-gate-client"

func EndpointName(db databasev1.Database) string {
	if hasLegacyEndpoint(db) {
		return managedProxyPrefix + string(db.UID)
	}
	return db.Name + "-" + SuffixEndpoint
}

func SecurityGroupName(uid types.UID) string {
	name := string(uid)
	if len(name) > 8 {
		name = name[:8]
	}
	return "database-" + name
}

func ownerRefOf(db databasev1.Database) metav1.OwnerReference {
	return *metav1.NewControllerRef(&db, databasev1.GroupVersion.WithKind(Kind))
}

func projectLabels(db databasev1.Database, project Project) map[string]string {
	labels := commonv1.TenantLabels(Kind, db.Name, project.Tenant, project.Name)
	labels[LabelInstance] = Name(db.UID)
	labels[LabelManagedBy] = ManagedBy
	return labels
}

type ProxyInput struct {
	Database     databasev1.Database
	Project      Project
	Image        string
	Subnet       networkv1.Subnet
	Address      string
	VIP          string
	Port         int
	RuntimeClass string
	DNSServers   []string
	Revision     int64
	NIC          network.NIC
	Suspended    bool
}

func proxySelector(db databasev1.Database) map[string]string {
	return map[string]string{LabelInstance: Name(db.UID), LabelComponent: ComponentProxy}
}

func ProxyObjects(in ProxyInput) ([]*unstructured.Unstructured, error) {
	db := in.Database
	listen := ""
	if hasLegacyEndpoint(db) {
		listen = in.Address
		if !parseAddr(listen).Is4() {
			return nil, fmt.Errorf("the managed proxy needs a private IPv4 address")
		}
	}
	config, err := proxyConfig(in.VIP, listen, in.Port, ServerName(string(db.UID)))
	if err != nil {
		return nil, err
	}
	if len(in.DNSServers) == 0 {
		return nil, fmt.Errorf("the endpoint needs DNS servers")
	}
	labels, owners := projectLabels(db, in.Project), []metav1.OwnerReference{ownerRefOf(db)}
	configMap, err := toUnstructured(&corev1.ConfigMap{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
		ObjectMeta: metav1.ObjectMeta{Name: EndpointName(db), Namespace: db.Namespace, Labels: labels, OwnerReferences: owners},
		Data:       map[string]string{ConfigFile: config},
	})
	if err != nil {
		return nil, err
	}
	certificate := CertificateObject(CertSpec{
		Name: EndpointName(db), Namespace: db.Namespace, SecretName: EndpointName(db), CommonName: string(db.UID),
		Usages: ClientCertUsages(), Labels: labels, OwnerRefs: owners, SecretLabels: labels,
	})
	nic := in.NIC
	nic.Namespace, nic.Subnet, nic.Address = db.Namespace, in.Subnet.Name, in.Address
	nic.SecurityGroups = []string{SecurityGroupName(db.UID)}
	attachment := network.PodAttachment(nic)
	podLabels := map[string]string{LabelComponent: ComponentProxy}
	for key, value := range labels {
		podLabels[key] = value
	}
	for key, value := range attachment.Labels {
		podLabels[key] = value
	}
	if hasLegacyEndpoint(db) {
		podLabels[managedProxyLabel] = string(db.UID)
	}
	annotations := map[string]string{annotationConfigHash: configHash(config, strconv.FormatInt(in.Revision, 10))}
	for key, value := range attachment.Annotations {
		annotations[key] = value
	}
	deployment, err := deploymentOf(proxyDeployment{
		Name: EndpointName(db), Namespace: db.Namespace, Labels: labels, PodLabels: podLabels, Selector: proxySelector(db),
		PodAnnotations: annotations, OwnerRefs: owners, Image: in.Image, Port: in.Port,
		Volume:       projectedCerts(EndpointName(db), CombinedPEMKey, TenantPEMFile, EndpointName(db)),
		RuntimeClass: in.RuntimeClass, DNSServers: in.DNSServers, Suspended: in.Suspended,
	})
	if err != nil {
		return nil, err
	}
	return []*unstructured.Unstructured{configMap, certificate, deployment}, nil
}

func AllowedCIDRs(db databasev1.Database, subnet networkv1.Subnet) []string {
	if len(db.Spec.AllowedCIDRs) > 0 {
		return slices.Clone(db.Spec.AllowedCIDRs)
	}
	return []string{subnet.Spec.CIDR}
}

func SecurityGroupObject(db databasev1.Database, project Project, subnet networkv1.Subnet, vip string, port int) *networkv1.SecurityGroup {
	cidrs := AllowedCIDRs(db, subnet)
	ingress := make([]networkv1.SecurityGroupRule, 0, len(cidrs)+1)
	for _, cidr := range cidrs {
		ingress = append(ingress, databaseIngressRule(cidr, int32(port)))
	}
	if vip != "" {
		ingress = append(ingress, databaseIngressRule(vip+"/32", int32(port)))
	}
	return &networkv1.SecurityGroup{
		TypeMeta: metav1.TypeMeta{APIVersion: networkv1.GroupVersion.String(), Kind: "SecurityGroup"},
		ObjectMeta: metav1.ObjectMeta{
			Name: SecurityGroupName(db.UID), Namespace: db.Namespace,
			Labels: projectLabels(db, project), OwnerReferences: []metav1.OwnerReference{ownerRefOf(db)},
		},
		Spec: networkv1.SecurityGroupSpec{
			Ingress: ingress,
			Egress:  []networkv1.SecurityGroupRule{{Protocol: "all", CIDR: "0.0.0.0/0"}},
		},
	}
}

func databaseIngressRule(cidr string, port int32) networkv1.SecurityGroupRule {
	return networkv1.SecurityGroupRule{Protocol: networkv1.SecurityGroupProtocolTCP, Port: port, CIDR: cidr}
}

func AddressOf(db databasev1.Database, subnet string) (string, bool) {
	for _, address := range db.Status.Addresses {
		if address.Subnet == subnet && address.IP != "" {
			return address.IP, true
		}
	}
	return "", false
}

func pinnedByProxy(deployment *unstructured.Unstructured) string {
	annotations, _, _ := unstructured.NestedStringMap(deployment.Object, "spec", "template", "metadata", "annotations")
	for key, value := range annotations {
		if network.IsAddressAnnotation(key) {
			return value
		}
	}
	return ""
}

// EnsureAddress returns the refused address with ErrEndpointAddressTaken.
func (a *Allocator) EnsureAddress(ctx context.Context, c client.Client, live client.Reader, db *databasev1.Database, subnet networkv1.Subnet, port int32) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if address, found := proxyAddressOf(*db, subnet.Name); found {
		// shortcut: a suspended proxy has no pod, so Fabric can give the recorded address away; this only refuses then, a Fabric Vip would reserve it.
		held, err := heldByAnotherPod(ctx, live, *db, subnet, address)
		if err != nil {
			return "", err
		}
		if held {
			return address, ErrEndpointAddressTaken
		}
		return address, nil
	}
	if address := a.proxyAddress(ctx, live, *db); address != "" {
		return address, a.record(ctx, c, db, subnet.Name, address, port)
	}
	reserved, err := a.reservedByDatabases(ctx, live, *db, subnet.Name)
	if err != nil {
		return "", err
	}
	address, err := a.choose(ctx, live, *db, subnet, reserved)
	if err != nil {
		return address, err
	}
	return address, a.record(ctx, c, db, subnet.Name, address, port)
}

func heldByAnotherPod(ctx context.Context, live client.Reader, db databasev1.Database, subnet networkv1.Subnet, address string) (bool, error) {
	ips, err := network.LiveIPsOfAddress(ctx, live, network.FabricName(subnet.Namespace, subnet.Name), address)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(ips, func(ip *unstructured.Unstructured) bool {
		namespace, pod, _ := fabric.IPOwner(ip)
		return namespace != db.Namespace || !strings.HasPrefix(pod, EndpointName(db)+"-")
	}), nil
}

func (a *Allocator) choose(ctx context.Context, live client.Reader, db databasev1.Database, subnet networkv1.Subnet, reserved []string) (string, error) {
	pinned := PinnedAddress(db)
	if pinned == "" {
		return network.AllocateAddress(ctx, live, subnet, reserved)
	}
	taken, err := network.TakenAddresses(ctx, live, subnet, reserved)
	if err != nil {
		return "", err
	}
	if taken[parseAddr(pinned)] {
		return pinned, ErrEndpointAddressTaken
	}
	return pinned, nil
}

func (a *Allocator) proxyAddress(ctx context.Context, live client.Reader, db databasev1.Database) string {
	deployment := &unstructured.Unstructured{}
	deployment.SetGroupVersionKind(DeploymentGVK)
	if err := live.Get(ctx, client.ObjectKey{Namespace: db.Namespace, Name: EndpointName(db)}, deployment); err != nil {
		return ""
	}
	if !metav1.IsControlledBy(deployment, &db) {
		return ""
	}
	if address := pinnedByProxy(deployment); parseAddr(address).IsValid() {
		return address
	}
	return ""
}

func parseAddr(address string) netip.Addr {
	addr, _ := netip.ParseAddr(address)
	return addr
}

func (a *Allocator) reservedByDatabases(ctx context.Context, live client.Reader, db databasev1.Database, subnet string) ([]string, error) {
	var databases databasev1.DatabaseList
	if err := live.List(ctx, &databases, client.InNamespace(db.Namespace)); err != nil {
		return nil, err
	}
	var reserved []string
	for _, other := range databases.Items {
		if other.UID == db.UID {
			continue
		}
		if address, found := proxyAddressOf(other, subnet); found {
			reserved = append(reserved, address)
		}
	}
	return reserved, nil
}

func (a *Allocator) record(ctx context.Context, c client.Client, db *databasev1.Database, subnet, address string, port int32) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current databasev1.Database
		if err := c.Get(ctx, client.ObjectKeyFromObject(db), &current); err != nil {
			return err
		}
		if existing, found := proxyAddressOf(current, subnet); found && existing != address {
			return errors.New("another address was recorded first")
		}
		customerAddress, customerPort := customerEndpoint(current, address, port)
		current.Status.Addresses = []databasev1.DatabaseAddress{{Subnet: subnet, IP: customerAddress, Port: customerPort}}
		if hasLegacyEndpoint(current) {
			current.Status.ProxyAddress = address
		}
		if err := c.Status().Update(ctx, &current, client.FieldOwner(databasev1.DatabaseFieldManager)); err != nil {
			return err
		}
		*db = current
		return nil
	})
}
