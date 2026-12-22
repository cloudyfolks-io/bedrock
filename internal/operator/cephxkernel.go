package operator

import (
	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/cephx"
)

const cephxCipherKey = "storage.cephx-cipher"

func cephxKernelProblems(cipher string, hosts []platformv1.Host) []string {
	if cipher != cephx.Aes256k {
		return nil
	}
	var problems []string
	for _, host := range hosts {
		if problem := cephx.KernelProblem(host.Name, host.Status.Inventory.Firmware.Kernel); problem != "" {
			problems = append(problems, problem)
		}
	}
	return problems
}
