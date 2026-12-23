package agent

import "github.com/cloudyfolks-io/bedrock/internal/hostpaths"

const (
	airgapFile      = "k0s-airgap.tar"
	bundleImagesDir = "images"

	k0sControllerUnit = hostpaths.ControllerUnit
	k0sWorkerUnit     = hostpaths.WorkerUnit
)

var (
	backupDir         = hostpaths.Rel(hostpaths.BackupsDir)
	hostRuntimeRecord = hostpaths.Rel(hostpaths.HostRuntimeRecord)
	ovnDir            = hostpaths.Rel(hostpaths.OVNDir)
	containerdSocket  = hostpaths.Rel(hostpaths.ContainerdSocket)
	k0sImagesDir      = hostpaths.Rel(hostpaths.K0sImagesDir(hostpaths.K0sDataDir))
	importStateFile   = hostpaths.Rel(hostpaths.ImageSyncState)
	unnamedRecordFile = hostpaths.Rel(hostpaths.ImageUnnamedRecord)
	linkRecordFile    = hostpaths.Rel(hostpaths.ImageLinksRecord)
	containerdStore   = hostpaths.Rel(hostpaths.ContainerdDir(hostpaths.K0sDataDir))
	archiveDir        = hostpaths.Rel(hostpaths.ImageArchiveDir)
	adminKubeconfig   = hostpaths.Rel(hostpaths.AdminKubeconfig(hostpaths.K0sDataDir))
	authnDir          = hostpaths.Rel(hostpaths.AuthnDir)
	k0sDataDir        = hostpaths.Rel(hostpaths.K0sDataDir)
)
