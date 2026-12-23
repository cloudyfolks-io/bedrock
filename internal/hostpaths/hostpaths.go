// Package hostpaths names the files, directories and systemd units that
// Bedrock uses on a host.
package hostpaths

import (
	"path/filepath"
	"strings"
)

// Binaries that Bedrock installs on every host.
const (
	BinDir          = "/usr/local/bin"
	BedrockBinary   = BinDir + "/bedrock"
	K0sBinary       = BinDir + "/k0s"
	KubectlKoBinary = BinDir + "/kubectl-ko"
)

// k0s, its containerd and the kubelet. K0sDataDir is the default of the
// --data-dir flag, what is below it comes from the functions further down.
const (
	K0sDataDir    = "/var/lib/k0s"
	K0sConfigDir  = "/etc/k0s"
	K0sConfigFile = K0sConfigDir + "/k0s.yaml"
	JoinTokenFile = K0sConfigDir + "/join-token"
	// ContainerdDropInDir holds the configuration drop-ins that k0s gives
	// its containerd.
	ContainerdDropInDir = K0sConfigDir + "/containerd.d"
	// K0s chooses its run directory itself, whatever the data directory is.
	K0sRunDir        = "/run/k0s"
	ContainerdSocket = K0sRunDir + "/containerd.sock"
	// KubeletRootDir is what bedrock init and join give k0s, outside the
	// data directory.
	KubeletRootDir  = "/var/lib/kubelet"
	KubeletPKIDir   = KubeletRootDir + "/pki"
	CPUManagerState = KubeletRootDir + "/cpu_manager_state"
)

// Keys and configuration of Bedrock.
const (
	ConfigDir           = "/etc/bedrock"
	AuditDir            = ConfigDir + "/audit"
	AuthnDir            = ConfigDir + "/authn"
	BackupKeyDir        = ConfigDir + "/backup"
	ClusterIdentityFile = ConfigDir + "/cluster-identity.json"
	EncryptionDir       = ConfigDir + "/encryption"
	// KubeletConfigDir holds the kubelet configuration drop-ins of Bedrock.
	KubeletConfigDir  = ConfigDir + "/kubelet.conf.d"
	TenantLegsApplied = ConfigDir + "/tenant-legs.applied"
	TenantLegsRuleset = ConfigDir + "/tenant-legs.nft"
)

// State and logs of Bedrock.
const (
	StateDir           = "/var/lib/bedrock"
	AuditForwardDir    = StateDir + "/audit-forward"
	AuthnBootstrapDir  = StateDir + "/authn"
	BackupsDir         = StateDir + "/backups"
	BundleUnpackDir    = StateDir + "/bundle"
	CABackupDir        = StateDir + "/ca-backup"
	CertRenewMarker    = StateDir + "/certificate-renew"
	DepotDir           = StateDir + "/depot"
	EtcdDefragState    = StateDir + "/etcd-defrag"
	EtcdShipState      = StateDir + "/etcd-ship.json"
	HostRuntimeRecord  = StateDir + "/host-runtime"
	ImageArchiveDir    = StateDir + "/images"
	ImageLinksRecord   = StateDir + "/image-links"
	ImageSyncState     = StateDir + "/image-sync.json"
	ImageUnnamedRecord = StateDir + "/image-unnamed"
	JoinImagesFile     = StateDir + "/join-images.json"
	OVNBackupState     = StateDir + "/ovn-backup-ok"
	ReleaseDir         = StateDir + "/release"
	ResetBackupDir     = StateDir + "/reset-backup"

	LogDir      = "/var/log/bedrock"
	AuditLogDir = LogDir + "/audit"
)

// What Fabric, multus and Rook keep on a host.
const (
	OVNDir             = "/etc/origin/ovn"
	OVSDir             = "/etc/origin/openvswitch"
	OVSRunDir          = "/run/openvswitch"
	FabricDaemonSocket = OVSRunDir + "/fabric-daemon.sock"
	CNIConfigDir       = "/etc/cni"
	CNINetworkDir      = CNIConfigDir + "/net.d"
	RookDataDir        = "/var/lib/rook"
)

// Directories of the operating system that Bedrock writes its files into.
const (
	AppArmorDir     = "/etc/apparmor.d"
	LogindDropInDir = "/etc/systemd/logind.conf.d"
	ModulesLoadDir  = "/etc/modules-load.d"
	SysctlDir       = "/etc/sysctl.d"
	SystemDropInDir = "/etc/systemd/system.conf.d"
	SystemdUnitDir  = "/etc/systemd/system"
	TextfileDir     = "/var/lib/node_exporter/textfile_collector"
)

// The systemd units. k0s names its unit after the role it is installed with.
const (
	ControllerUnitName = "k0scontroller"
	WorkerUnitName     = "k0sworker"
	AgentUnitName      = "bedrock-agent"

	ControllerUnit = ControllerUnitName + ".service"
	WorkerUnit     = WorkerUnitName + ".service"
	AgentUnit      = AgentUnitName + ".service"
	TenantLegsUnit = "bedrock-tenant-legs.service"
	VIPUnit        = "bedrock-vip.service"
	VolumesUnit    = "bedrock-volumes.service"
)

// K0sUnits are the units of a k0s controller and worker.
func K0sUnits() []string {
	return []string{ControllerUnit, WorkerUnit}
}

// Rel is path relative to the root of the host, for the code that joins it
// to another root or reports it that way.
func Rel(path string) string {
	return strings.TrimPrefix(path, "/")
}

func PKIDir(dataDir string) string {
	return filepath.Join(dataDir, "pki")
}

func CACertFile(dataDir string) string {
	return filepath.Join(PKIDir(dataDir), "ca.crt")
}

func AdminKubeconfig(dataDir string) string {
	return filepath.Join(PKIDir(dataDir), "admin.conf")
}

func EtcdPKIDir(dataDir string) string {
	return filepath.Join(PKIDir(dataDir), "etcd")
}

func KubeletKubeconfig(dataDir string) string {
	return filepath.Join(dataDir, "kubelet.conf")
}

func EtcdDataDir(dataDir string) string {
	return filepath.Join(dataDir, "etcd")
}

// K0sImagesDir holds the image tarballs that k0s imports when it starts.
func K0sImagesDir(dataDir string) string {
	return filepath.Join(dataDir, "images")
}

func ContainerdDir(dataDir string) string {
	return filepath.Join(dataDir, "containerd")
}

// K0sStagedBinDir holds the binaries that k0s unpacks and runs.
func K0sStagedBinDir(dataDir string) string {
	return filepath.Join(dataDir, "bin")
}
