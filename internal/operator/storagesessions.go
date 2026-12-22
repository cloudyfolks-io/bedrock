package operator

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// sessionAutocloseMargin is added to the fencing grace period to give the
// session autoclose of the file system: the time after which the MDS
// evicts and blocklists a client that stopped answering. A host is fenced
// some time after the grace (the Node must first turn NotReady, and the
// BMC or the admin must confirm that it is off), and the fence blocklists
// the host's addresses, which evicts its MDS sessions at once. With the
// Ceph default of 300 s, the MDS evicted the clients of a host whose
// cables were out for longer than that, before the fence could decide,
// and a VM with a CephFS volume on that host froze with an I/O error when
// the host came back. The session of a silent client turns stale after
// session_timeout (60 s) and the MDS takes back its caps then, so the
// other clients do not wait for the autoclose.
const sessionAutocloseMargin = 5 * time.Minute

func sessionAutoclose(values map[string]string) int {
	return int((parseFenceSettings(values).Grace + sessionAutocloseMargin) / time.Second)
}

// advanceStorage runs the adoption steps and keeps the session autoclose
// of the file system in step with the fencing grace period.
func advanceStorage(ctx context.Context, c client.Client, exec execFunc, in AddonInput) []metav1.Condition {
	conditions := advanceAdoption(ctx, c, exec, in)
	// An adoption runs its own commands until the old cluster is Adopted.
	if in.Cluster.Spec.Storage.Adopt != nil && adoptPhase(in.Cluster) != platformv1.ReasonAdopted {
		return conditions
	}
	pod, err := rookOperatorPod(ctx, c)
	if err != nil {
		return conditions
	}
	if err := keepSessionAutoclose(ctx, operatorRun(exec, pod), sessionAutoclose(in.Settings)); err != nil {
		ctrl.LoggerFrom(ctx).Info("cannot set the session autoclose of the file system", "filesystem", filesystemName, "error", err.Error())
	}
	return conditions
}

func keepSessionAutoclose(ctx context.Context, run runFunc, want int) error {
	out, err := run(ctx, cephArgs("fs", "get", filesystemName, "--format", "json"))
	if err != nil {
		return err
	}
	var fs struct {
		MDSMap struct {
			SessionAutoclose float64 `json:"session_autoclose"`
		} `json:"mdsmap"`
	}
	if err := json.Unmarshal(out, &fs); err != nil {
		return err
	}
	if int(fs.MDSMap.SessionAutoclose) == want {
		return nil
	}
	_, err = run(ctx, cephArgs("fs", "set", filesystemName, "session_autoclose", strconv.Itoa(want)))
	return err
}
