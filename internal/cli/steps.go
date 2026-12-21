package cli

import (
	"fmt"
	"io"

	"github.com/cloudyfolks-io/bedrock/internal/host"
)

func step(w io.Writer, format string, args ...any) {
	fmt.Fprintf(w, "==> "+format+"\n", args...)
}

func fail(w io.Writer, err error) int {
	fmt.Fprintln(w, err)
	return 1
}

// ensureLVMFilter keeps the LVM of the host off the RBD and NBD devices of
// guest volumes on every host, also when host management is off. A host
// without lvm2 or with a filter of the operator keeps its configuration, and
// the output says why.
func ensureLVMFilter(w io.Writer, root string) error {
	step(w, "lvm filter for guest volumes")
	skipped, err := host.EnsureLVMFilter(root)
	if err != nil {
		return fmt.Errorf("lvm filter: %w", err)
	}
	if skipped != "" {
		fmt.Fprintf(w, "    skipped: %s\n", skipped)
	}
	return nil
}
