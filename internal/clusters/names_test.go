package clusters

import (
	"math/rand/v2"
	"strings"
	"testing"

	computev1 "github.com/cloudyfolks-io/bedrock/api/compute/v1alpha1"
	"github.com/cloudyfolks-io/bedrock/internal/compute"
)

// namePairs are cluster and worker names that the API accepts, with the
// shapes that make suffix collisions: workers that end in the suffixes of
// other names, clusters that end in a worker name, and the longest pair.
func namePairs() [][2]string {
	clusters := []string{"c", "prod", "c-a", "prod-a-join", "a-cloudinit", strings.Repeat("c", 40)}
	workers := []string{"a", "join", "a-join", "cloudinit", "a-cloudinit", "root", "cdrom-0", "kubeconfig", strings.Repeat("w", 11)}
	random := rand.New(rand.NewPCG(1, 2))
	const letters = "abc-"
	word := func(size int) string {
		var b strings.Builder
		b.WriteByte('a')
		for range size {
			b.WriteByte(letters[random.IntN(len(letters))])
		}
		b.WriteByte('z')
		return b.String()
	}
	for range 200 {
		clusters, workers = append(clusters, word(random.IntN(8))), append(workers, word(random.IntN(8)))
	}
	var pairs [][2]string
	for _, cluster := range clusters {
		for _, worker := range workers {
			if len(cluster) <= 40 && len(cluster)+1+len(worker) <= 52 {
				pairs = append(pairs, [2]string{cluster, worker})
			}
		}
	}
	return pairs
}

// TestTheJoinSecretNeverHasTheNameOfASecretOfAVM is the regression test of
// the name collision that kept every worker VM in NameConflict: the cluster
// named its join Secret <cluster>-<worker>-cloudinit, the Secret that the
// VirtualMachine controller owns for the worker VM <cluster>-<worker>.
func TestTheJoinSecretNeverHasTheNameOfASecretOfAVM(t *testing.T) {
	pairs := namePairs()
	vmSecrets := make(map[string][2]string, len(pairs))
	for _, pair := range pairs {
		vmSecrets[compute.CloudInitSecretName(WorkerName(pair[0], pair[1]))] = pair
	}
	for _, pair := range pairs {
		join := JoinSecretName(pair[0], pair[1])
		if owner, found := vmSecrets[join]; found {
			t.Fatalf("the join Secret %q of %v is the Secret of the VM of %v", join, pair, owner)
		}
		if strings.HasSuffix(join, "-cloudinit") {
			t.Fatalf("the join Secret %q ends with the VM suffix", join)
		}
	}
}

func TestTheLegacyJoinSecretIsTheSecretOfTheWorkerVM(t *testing.T) {
	if LegacyJoinSecretName("prod", "a") != compute.CloudInitSecretName(WorkerName("prod", "a")) {
		t.Fatal("the legacy name is the one that the migration deletes: it must be the name of the VM Secret")
	}
	if JoinSecretName("prod", "a") != "prod-a-join" {
		t.Fatalf("join secret %q", JoinSecretName("prod", "a"))
	}
}

func TestValidateClusterRefusesWorkerNamesWhoseSecretsCollide(t *testing.T) {
	cluster := testCluster()
	base := cluster.Spec.Workers[0]
	named := func(name string) computev1.KubernetesWorker {
		worker := base
		worker.Name = name
		return worker
	}
	cluster.Spec.Workers = []computev1.KubernetesWorker{named("a"), named("a-join"), named("ca"), named("b-join")}
	issues := ValidateCluster(cluster)
	if len(issues) != 2 || issues[0].Field != "spec.workers[1].name" || issues[1].Field != "spec.workers[2].name" {
		t.Fatalf("issues %+v", issues)
	}
	for _, reserved := range append(EtcdLeafSecretNames("prod"), append(CASecretNames("prod", true), KubeconfigSecretName("prod"))...) {
		worker := strings.TrimPrefix(reserved, "prod-")
		cluster.Spec.Workers = []computev1.KubernetesWorker{named(worker)}
		if len(ValidateCluster(cluster)) != 1 {
			t.Errorf("the worker %q has the token Secret %q of the control plane", worker, reserved)
		}
	}
}
