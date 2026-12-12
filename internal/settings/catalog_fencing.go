package settings

import "time"

const (
	FencingAutomatic         = "fencing.automatic"
	FencingGracePeriod       = "fencing.grace-period"
	FencingMaxUnhealthyHosts = "fencing.max-unhealthy-hosts"
)

func fencingDefinitions() []Definition {
	return []Definition{
		{FencingAutomatic, "true", "Power off a dead host through its verified BMC (Host spec.bmc) and restart its VMs on other hosts without asking. A host without a BMC is never fenced automatically; bedrock node fence works in every case.", boolean},
		{FencingGracePeriod, "5m", "How long a host must be dead (Node not Ready, Node lease and agent report stale) before automatic fencing.", duration(time.Minute)},
		{FencingMaxUnhealthyHosts, "1", "Automatic fencing holds while more hosts than this are not Ready, so a network partition does not power off healthy hosts.", intMin(1)},
	}
}
