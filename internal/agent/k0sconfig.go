package agent

import (
	"maps"
	"os"
	"path/filepath"
	"time"

	sigyaml "sigs.k8s.io/yaml"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/authn/apiserver"
	"github.com/cloudyfolks-io/bedrock/internal/host"
	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

var k0sConfigFile = hostpaths.Rel(hostpaths.K0sConfigFile)

type k0sService struct {
	Unit string
}

func k0sServiceOf(own platformv1.Host) k0sService {
	if platformv1.HostHasRole(own, platformv1.RoleControlPlane) {
		return k0sService{Unit: k0sControllerUnit}
	}
	return k0sService{Unit: k0sWorkerUnit}
}

func ensureAuthnArgs(root string, service k0sService) (bool, error) {
	if service.Unit != k0sControllerUnit || !authnFilesPresent(root) {
		return false, nil
	}
	return mergeAPIServerArgs(root, apiserver.Args())
}

func mergeAPIServerArgs(root string, wanted map[string]string) (bool, error) {
	path := filepath.Join(root, k0sConfigFile)
	current, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	next, changed, err := withAPIServerArgs(current, wanted)
	if err != nil || !changed {
		return false, err
	}
	if _, err := host.ReplaceFile(path, string(next), 0o600); err != nil {
		return false, err
	}
	return true, nil
}

func authnFilesPresent(root string) bool {
	for _, name := range apiserver.FileNames() {
		if _, err := os.Stat(filepath.Join(root, authnDir, name)); err != nil {
			return false
		}
	}
	return true
}

func k0sConfigNewerThanAPIServer(root string, service k0sService) bool {
	if service.Unit != k0sControllerUnit || !(authnFilesPresent(root) || auditFilesPresent(root)) {
		return false
	}
	start, ok := apiserverStartTime(root)
	return ok && configNewerThan(root, start)
}

func configNewerThan(root string, apiserverStart time.Time) bool {
	info, err := os.Stat(filepath.Join(root, k0sConfigFile))
	return err == nil && info.ModTime().After(apiserverStart.Add(apiserverStartSlack))
}

func withAPIServerArgs(k0sYAML []byte, wanted map[string]string) ([]byte, bool, error) {
	var decoded map[string]any
	if err := sigyaml.Unmarshal(k0sYAML, &decoded); err != nil {
		return nil, false, err
	}
	doc := map[string]any{}
	maps.Copy(doc, decoded)
	spec := childMap(doc, "spec")
	api := childMap(spec, "api")
	args := childMap(api, "extraArgs")
	changed := false
	for name, value := range wanted {
		if _, ok := args[name]; ok {
			continue
		}
		args[name] = value
		changed = true
	}
	if !changed {
		return k0sYAML, false, nil
	}
	api["extraArgs"] = args
	spec["api"] = api
	doc["spec"] = spec
	out, err := sigyaml.Marshal(doc)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func childMap(parent map[string]any, key string) map[string]any {
	child, ok := parent[key].(map[string]any)
	if !ok {
		return map[string]any{}
	}
	return child
}
