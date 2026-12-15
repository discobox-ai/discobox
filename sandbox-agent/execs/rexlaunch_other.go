//go:build !linux

package execs

import (
	"context"
	"fmt"
	"io"
	"os"
)

// RexLauncherStore is what a launcher writes its run's transcript to.
type RexLauncherStore interface {
	LogSink
	io.Closer
}

// RunRexLauncher refuses: rex runs exist only on Linux.
func RunRexLauncher(_, execID string, _ func(context.Context, string) (RexLauncherStore, error)) int {
	fmt.Fprintf(os.Stderr, "exec %s: rex runs need Linux\n", execID)
	return 1
}
