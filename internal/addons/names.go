package addons

import "time"

const (
	Kata                    = "kata"
	Loki                    = "loki"
	Clusters                = "clusters"
	CNPG                    = "cnpg"
	Registry                = "registry"
	PerconaPS               = "percona-ps"
	Descheduler             = "descheduler"
	SAxess                  = "saxess"
	Rook                    = "rook-ceph"
	KubeVirt                = "kubevirt"
	Monitoring              = "monitoring"
	ConditionPreflight      = "Preflight"
	ConditionVersionCurrent = "VersionCurrent"
	LabelKVM                = "bedrock.cloudyfolks.io/kvm"
	AnnotationConfigHash    = "bedrock.cloudyfolks.io/config-hash"
	Finalizer               = "bedrock.cloudyfolks.io/addon"
	DefaultInterval         = 30 * time.Second
	DefaultReadyInterval    = 5 * time.Minute
)
