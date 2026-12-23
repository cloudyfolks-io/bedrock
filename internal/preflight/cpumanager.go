package preflight

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/cloudyfolks-io/bedrock/internal/hostpaths"
)

var cpuManagerState = hostpaths.Rel(hostpaths.CPUManagerState)

const (
	cpuManagerNone   = "none"
	cpuManagerStatic = "static"
)

// CPUManagerChecks checks a host against the CPU manager policy that the
// kubelet gets. reserved are the CPU reservations of the kubelet. The state
// file counts only before k0s runs: the kubelet does not start over the state
// of another policy.
func CPUManagerChecks(root string, cpus int, policy string, reserved []string, k0sRunning bool) []Result {
	var results []Result
	if policy == cpuManagerStatic {
		kept := reservedCPUs(reserved)
		results = append(results, check("cpu-manager-cpus", true, cpus > kept, fmt.Sprintf("the kubelet reserves %d of %d CPUs, so none is left for dedicated CPUs: lower kubelet.system-reserved-cpu or kubelet.kube-reserved-cpu, or remove kubelet.cpu-manager-policy", kept, cpus)))
	}
	if k0sRunning {
		return results
	}
	wanted := policy
	if wanted == "" {
		wanted = cpuManagerNone
	}
	found := statePolicy(filepath.Join(root, cpuManagerState))
	return append(results, check("cpu-manager-state", true, found == "" || found == wanted, fmt.Sprintf("/%s holds the CPU manager policy %s and the kubelet gets %s: remove the file", cpuManagerState, found, wanted)))
}

// reservedCPUs is the number of whole CPUs that the static policy keeps out of
// dedicated placement: the sum of the reservations, rounded up.
func reservedCPUs(reserved []string) int {
	var milli int64
	for _, value := range reserved {
		if quantity, err := resource.ParseQuantity(value); err == nil {
			milli += quantity.MilliValue()
		}
	}
	return int(math.Ceil(float64(milli) / 1000))
}

func statePolicy(path string) string {
	body, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var state struct {
		PolicyName string `json:"policyName"`
	}
	if err := json.Unmarshal(body, &state); err != nil {
		return ""
	}
	return state.PolicyName
}
