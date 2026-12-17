//go:build !linux

package execs

import (
	"context"
	"fmt"
	"os"
)

// RunRexLauncher refuses: rex runs exist only on Linux.
func RunRexLauncher(_, execID string) int {
	fmt.Fprintf(os.Stderr, "exec %s: rex runs need Linux\n", execID)
	return 1
}

// RunRexKeeper refuses as RunRexLauncher does.
func RunRexKeeper(specPath string, _ func(context.Context, string) (RexKeeperStore, error)) int {
	fmt.Fprintf(os.Stderr, "keep %s: rex runs need Linux\n", specPath)
	return 1
}
