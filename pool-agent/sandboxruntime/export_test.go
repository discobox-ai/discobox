package sandboxruntime

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pool-agent/vmtest"
)

// withTestRoot is a pool container's filesystem relocated under a temporary
// directory, for one test.
func withTestRoot(t *testing.T) layout.Root {
	t.Helper()
	root := layout.ContainerAt(t.TempDir())
	// Run before the directory is removed: a diagnostic snapshot of an
	// operation the test failed is still written after the operation returns.
	t.Cleanup(func() {
		testRuntimesMu.Lock()
		runtimes := testRuntimes[root]
		delete(testRuntimes, root)
		testRuntimesMu.Unlock()
		for _, r := range runtimes {
			awaitBackground(r)
		}
	})
	return root
}

// testRuntimes are the runtimes made over each test root (testDockerRuntime).
var (
	testRuntimesMu sync.Mutex
	testRuntimes   = map[layout.Root][]*DockerSandboxRuntime{}
)

// awaitBackground waits a while for what r still has under way: a test may
// leave a boot that never ends.
func awaitBackground(r interface {
	AwaitBackground(context.Context) error
}) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.AwaitBackground(ctx)
}

// TestMain lets this binary be the processes disco-vm's fake driver starts
// for a machine: its guest's agent and its shim.
func TestMain(m *testing.M) {
	vmtest.RunFakeGuestIfInvoked()
	os.Exit(m.Run())
}
