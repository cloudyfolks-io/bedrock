package network

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	networkv1 "github.com/cloudyfolks-io/bedrock/api/network/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/network/fabric"
)

type Listener struct {
	Port        int32
	Protocol    string
	TargetPort  int32
	Endpoints   []string
	HealthCheck bool
}

type ListenerInput struct {
	Namespace   string
	Name        string
	EIP         string
	Vpc         string
	Labels      map[string]string
	Annotations map[string]string
	Listeners   []Listener
}

func listenerProtocol(spec networkv1.LoadBalancerListener) string {
	if spec.Protocol == "" {
		return networkv1.LoadBalancerProtocolTCP
	}
	return strings.ToUpper(spec.Protocol)
}

const containerTargetPrefix = "Container/"

func TargetKey(target networkv1.LoadBalancerTarget) string {
	if target.ContainerRef != "" {
		return containerTargetPrefix + target.ContainerRef
	}
	return target.VMRef
}

// ListenerHealthCheck tells whether a listener gets the Fabric health check.
// An explicit healthCheck wins: present means on unless enabled is false.
// Without it a TCP listener follows the default of the cluster, and a UDP
// listener is off: a UDP check takes a backend out on an ICMP port
// unreachable, which some appliances send on purpose.
func ListenerHealthCheck(spec networkv1.LoadBalancerListener, tcpDefault bool) bool {
	if spec.HealthCheck != nil {
		return spec.HealthCheck.Enabled == nil || *spec.HealthCheck.Enabled
	}
	return tcpDefault && listenerProtocol(spec) == networkv1.LoadBalancerProtocolTCP
}

func BuildListeners(spec []networkv1.LoadBalancerListener, addresses map[string][]string, tcpHealthCheck bool) ([]Listener, []string, *Violation) {
	listeners := make([]Listener, 0, len(spec))
	var missing []string
	for _, s := range spec {
		listener := Listener{Port: s.Port, Protocol: listenerProtocol(s), HealthCheck: ListenerHealthCheck(s, tcpHealthCheck)}
		for i, t := range s.Targets {
			if i == 0 {
				listener.TargetPort = t.Port
			}
			if t.Port != listener.TargetPort {
				return nil, nil, &Violation{Reason: ReasonTargetPortsDiffer, Message: fmt.Sprintf("the listener %d/%s needs one port for all targets", s.Port, listener.Protocol)}
			}
			resolved, found := addresses[TargetKey(t)]
			if !found {
				missing = append(missing, TargetKey(t))
				continue
			}
			listener.Endpoints = append(listener.Endpoints, resolved...)
		}
		listeners = append(listeners, listener)
	}
	slices.Sort(missing)
	return listeners, slices.Compact(missing), nil
}

func ListenerRules(in ListenerInput) []*unstructured.Unstructured {
	rules := make([]*unstructured.Unstructured, len(in.Listeners))
	for i, l := range in.Listeners {
		meta := fabric.Meta{Name: ListenerRuleName(in.Namespace, in.Name, l.Port, l.Protocol), Labels: maps.Clone(in.Labels), Annotations: maps.Clone(in.Annotations)}
		ports := []fabric.RouterLBPort{{Name: strings.ToLower(l.Protocol) + "-" + fmt.Sprint(l.Port), Port: l.Port, TargetPort: l.TargetPort, Protocol: l.Protocol}}
		endpoints := slices.Sorted(slices.Values(l.Endpoints))
		rules[i] = routerRule(l, meta, in, endpoints, ports)
	}
	return rules
}

func routerRule(l Listener, meta fabric.Meta, in ListenerInput, endpoints []string, ports []fabric.RouterLBPort) *unstructured.Unstructured {
	if l.HealthCheck {
		return fabric.RouterLBRuleWithHealthCheck(meta, in.EIP, in.Vpc, in.Namespace, endpoints, ports)
	}
	return fabric.RouterLBRuleWithoutHealthCheck(meta, in.EIP, in.Vpc, in.Namespace, endpoints, ports)
}

type InternalInput struct {
	Namespace   string
	Name        string
	Vip         string
	Labels      map[string]string
	Annotations map[string]string
	Listeners   []Listener
}

func InternalRules(in InternalInput) []*unstructured.Unstructured {
	rules := make([]*unstructured.Unstructured, len(in.Listeners))
	for i, l := range in.Listeners {
		meta := fabric.Meta{Name: ListenerRuleName(in.Namespace, in.Name, l.Port, l.Protocol), Labels: maps.Clone(in.Labels), Annotations: maps.Clone(in.Annotations)}
		ports := []fabric.RouterLBPort{{Name: strings.ToLower(l.Protocol) + "-" + fmt.Sprint(l.Port), Port: l.Port, TargetPort: l.TargetPort, Protocol: l.Protocol}}
		endpoints := slices.Sorted(slices.Values(l.Endpoints))
		if l.HealthCheck {
			rules[i] = fabric.SwitchLBRuleWithHealthCheck(meta, in.Vip, in.Namespace, endpoints, ports)
		} else {
			rules[i] = fabric.SwitchLBRuleWithoutHealthCheck(meta, in.Vip, in.Namespace, endpoints, ports)
		}
	}
	return rules
}

func InternalVip(in InternalInput, subnet string) *unstructured.Unstructured {
	return fabric.Vip(fabric.Meta{Name: InternalVipName(in.Namespace, in.Name), Labels: maps.Clone(in.Labels), Annotations: maps.Clone(in.Annotations)}, in.Namespace, subnet)
}
