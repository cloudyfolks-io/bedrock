package agent

const (
	backupDir         = "var/lib/bedrock/backups"
	hostRuntimeRecord = "var/lib/bedrock/host-runtime"
	ovnDir            = "etc/origin/ovn"
	containerdSocket  = "run/k0s/containerd.sock"
	k0sImagesDir      = "var/lib/k0s/images"
	importStateFile   = "var/lib/bedrock/image-sync.json"
	unnamedRecordFile = "var/lib/bedrock/image-unnamed"
	linkRecordFile    = "var/lib/bedrock/image-links"
	containerdStore   = "var/lib/k0s/containerd"
	archiveDir        = "var/lib/bedrock/images"
	airgapFile        = "k0s-airgap.tar"
	bundleImagesDir   = "images"
	adminKubeconfig   = "var/lib/k0s/pki/admin.conf"
	authnDir          = "etc/bedrock/authn"

	k0sDataDir        = "var/lib/k0s"
	k0sControllerUnit = "k0scontroller.service"
	k0sWorkerUnit     = "k0sworker.service"
)
