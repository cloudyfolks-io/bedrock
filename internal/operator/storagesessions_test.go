package operator

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/cloudyfolks-io/bedrock/internal/settings"
)

// A host whose cables are out for longer than the session autoclose of
// the file system loses its CephFS sessions: the MDS evicts and
// blocklists them, and a VM with a CephFS volume freezes with an I/O
// error when the host comes back. Only the fence may cut off a host, so
// the autoclose must outlast the fencing grace period.
func TestStorageKeepsTheSessionAutocloseLongerThanTheFencingGrace(t *testing.T) {
	for _, tc := range []struct {
		grace string
		live  int
		want  string
	}{
		{"", 300, "600"},
		{"10m", 300, "900"},
		{"10m", 900, ""},
	} {
		t.Run(fmt.Sprintf("grace %q autoclose %d", tc.grace, tc.live), func(t *testing.T) {
			c := fake.NewClientBuilder().WithObjects(operatorPod(corev1.PodRunning)).Build()
			in := storageInput(nil, "3")
			if tc.grace != "" {
				in.Settings[settings.FencingGracePeriod] = tc.grace
			}
			var set []string
			exec := func(_ context.Context, namespace, pod, container string, command []string) ([]byte, error) {
				line := strings.Join(command, " ")
				switch {
				case strings.HasPrefix(line, "ceph fs get bedrock-fs --format json"):
					return fmt.Appendf(nil, `{"mdsmap":{"session_timeout":60,"session_autoclose":%d}}`, tc.live), nil
				case strings.HasPrefix(line, "ceph fs set bedrock-fs session_autoclose "):
					set = append(set, command[5])
					return nil, nil
				}
				return nil, fmt.Errorf("unexpected command %q", line)
			}
			storageAddon.Advance(context.Background(), c, exec, in)
			if tc.want == "" && len(set) != 0 || tc.want != "" && (len(set) != 1 || set[0] != tc.want) {
				t.Fatalf("set session_autoclose %v, want %q", set, tc.want)
			}
		})
	}
}
