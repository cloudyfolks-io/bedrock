package container

import (
	"path"

	corev1 "k8s.io/api/core/v1"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
)

const (
	cnbPlatformAPI  = "0.7"
	cnbLifecycleDir = "/cnb/lifecycle/"
	cnbAnalyzedFile = layersDir + "/analyzed.toml"
	cnbGroupFile    = layersDir + "/group.toml"
	cnbPlanFile     = layersDir + "/plan.toml"
	cnbExporterName = "exporter"
	cnbAnalyzerName = "analyzer"
	cnbDetectorName = "detector"
	cnbRestorerName = "restorer"
	cnbBuilderName  = "builder"
	cnbCacheFlag    = "-cache-image="
	cnbReportFile   = layersDir + "/report.toml"
)

// cnbExporterScript runs the exporter and, only after a successful export,
// writes the image digest of its report to the termination message.
const cnbExporterScript = `set -eu
` + cnbLifecycleDir + cnbExporterName + ` "$@"
digest=$(sed -n 's/^[[:space:]]*digest[[:space:]]*=[[:space:]]*"\(sha256:[0-9a-f]\{64\}\)".*/\1/p' "${CNB_REPORT_FILE:-` + cnbReportFile + `}" | head -n 1) || digest=
if [ -n "$digest" ]; then
  printf '%s' "$digest" > "${TERMINATION_LOG:-` + terminationLog + `}" || true
fi
`

type cnbPhase struct {
	name string
	auth func(computev1.BuildSpec) bool
	args func(in BuildInput) []string
}

func always(computev1.BuildSpec) bool { return true }
func never(computev1.BuildSpec) bool  { return false }

func whenCached(spec computev1.BuildSpec) bool { return spec.Cache.Enabled }

func cnbPhases() (inits []cnbPhase, exporter cnbPhase) {
	return []cnbPhase{
			{cnbAnalyzerName, always, analyzerArgs},
			{cnbDetectorName, never, detectorArgs},
			{cnbRestorerName, whenCached, restorerArgs},
			{cnbBuilderName, never, detectorArgs},
		},
		cnbPhase{cnbExporterName, always, exporterArgs}
}

func appDir(spec computev1.BuildSpec) string {
	return path.Join(workspaceDir, valueOrDefault(spec.ContextPath, "."))
}

func cacheArg(spec computev1.BuildSpec) []string {
	if !spec.Cache.Enabled {
		return nil
	}
	return []string{cnbCacheFlag + CacheImage(spec.Output.Image)}
}

func analyzerArgs(in BuildInput) []string {
	args := []string{"-layers=" + layersDir, "-analyzed=" + cnbAnalyzedFile}
	if in.RunImage != "" {
		args = append(args, "-run-image="+in.RunImage)
	}
	return append(args, in.Build.Spec.Output.Image)
}

func detectorArgs(in BuildInput) []string {
	return []string{"-layers=" + layersDir, "-app=" + appDir(in.Build.Spec), "-group=" + cnbGroupFile, "-plan=" + cnbPlanFile}
}

func restorerArgs(in BuildInput) []string {
	return append([]string{"-layers=" + layersDir}, cacheArg(in.Build.Spec)...)
}

func exporterArgs(in BuildInput) []string {
	args := []string{"-layers=" + layersDir, "-app=" + appDir(in.Build.Spec), "-analyzed=" + cnbAnalyzedFile, in.Build.Spec.Output.Image}
	return append(args, cacheArg(in.Build.Spec)...)
}

func cnbContainer(in BuildInput, phase cnbPhase) corev1.Container {
	mounts := []corev1.VolumeMount{workspaceMount(), {Name: layersVolume, MountPath: layersDir}}
	env := []corev1.EnvVar{{Name: "CNB_PLATFORM_API", Value: cnbPlatformAPI}}
	if phase.auth(in.Build.Spec) {
		mounts = append(mounts, corev1.VolumeMount{Name: pushSecretVolume, MountPath: dockerConfigDir, ReadOnly: true})
		env = append(env, corev1.EnvVar{Name: "DOCKER_CONFIG", Value: dockerConfigDir})
		if in.RegistryCA != "" {
			mounts = append(mounts, corev1.VolumeMount{Name: mirrorConfigVolume, MountPath: cnbCADir, ReadOnly: true})
			env = append(env, corev1.EnvVar{Name: "SSL_CERT_DIR", Value: "/etc/ssl/certs:" + cnbCADir})
		}
	}
	return corev1.Container{
		Name:            phase.name,
		Image:           in.BuilderImage,
		Command:         cnbCommand(phase),
		Args:            phase.args(in),
		WorkingDir:      workspaceDir,
		Env:             env,
		VolumeMounts:    mounts,
		Resources:       tierOf(in.Build.Spec.Size).resources(),
		SecurityContext: nonRootContext(),

		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
	}
}

func cnbCommand(phase cnbPhase) []string {
	if phase.name == cnbExporterName {
		return []string{"sh", "-c", cnbExporterScript, cnbExporterName}
	}
	return []string{cnbLifecycleDir + phase.name}
}

func buildpacksVolumes(in BuildInput) []corev1.Volume {
	tier := tierOf(in.Build.Spec.Size)
	volumes := []corev1.Volume{
		scratchVolume(workspaceVolume, tier),
		scratchVolume(layersVolume, tier),
		pushSecretVolumeOf(in),
	}
	if in.RegistryCA != "" {
		volumes = append(volumes, buildConfigVolume(in))
	}
	return append(volumes, gitCAVolumes(in)...)
}

func renderBuildpacksBuild(in BuildInput) (Rendered, error) {
	phases, exporter := cnbPhases()
	inits := []corev1.Container{gitCloneContainer(in)}
	for _, phase := range phases {
		inits = append(inits, cnbContainer(in, phase))
	}
	job, err := renderJob(in, inits, cnbContainer(in, exporter), buildpacksVolumes(in))
	if err != nil {
		return Rendered{}, err
	}
	var data map[string]string
	if in.RegistryCA != "" {
		data = map[string]string{registryCAKey: in.RegistryCA}
	}
	configMap, err := renderConfigMap(in, data)
	if err != nil {
		return Rendered{}, err
	}
	return Rendered{Job: job, ConfigMap: configMap}, nil
}
