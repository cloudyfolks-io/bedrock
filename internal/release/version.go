package release

import (
	"k8s.io/apimachinery/pkg/util/version"

	platformv1 "github.com/cloudyfolks-io/bedrock/api/platform/v1alpha1"
)

// Pending reports whether an operator with the embedded release is applying
// it to the cluster or still has to. It compares the versions as well as the
// condition: the controllers of a new operator start together, before the
// Cluster reconciler has written the condition.
func Pending(cluster platformv1.Cluster, embedded string) bool {
	recorded := cluster.Status.Version
	return cluster.ReleaseBeingApplied() || recorded != "" && recorded != embedded && !IsDowngrade(recorded, embedded)
}

// Settled reports whether the cluster runs exactly the embedded release, so
// an operator may apply what it renders from that release. It is false for an
// operator that is older than the cluster.
func Settled(cluster platformv1.Cluster, embedded string) bool {
	return cluster.Status.Version != "" && cluster.Status.Version == embedded && !cluster.ReleaseBeingApplied()
}

func IsDowngrade(running, to string) bool {
	from, err := version.ParseSemantic(running)
	if err != nil {
		return false
	}
	target, err := version.ParseSemantic(to)
	if err != nil {
		return false
	}
	return target.LessThan(from)
}
