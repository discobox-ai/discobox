package discovm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// hostAgent hosts a pool as a pool agent process on this machine, under
// <root>/pools/<pool ID>.
type hostAgent struct {
	root string
}

func (h *hostAgent) poolDir(poolID string) string {
	return filepath.Join(h.root, "pools", poolID)
}

var errHostAgentNotStaged = errors.New("a local driver's host pool agent is not staged yet (#64)")

func (h *hostAgent) ensurePoolHost(context.Context, *model.Pool, poolruntime.PoolMaker, func(context.Context) error) error {
	return errHostAgentNotStaged
}

func (h *hostAgent) repairPoolHost(context.Context, *model.Pool, poolruntime.PoolMaker, func(context.Context) error) error {
	return errHostAgentNotStaged
}

func (h *hostAgent) acquireAgentClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	return nil, errHostAgentNotStaged
}

func (h *hostAgent) acquireChannelClient(context.Context, *model.Pool) (*transport.HTTPClientLease, error) {
	return nil, errHostAgentNotStaged
}

func (h *hostAgent) removePoolHost(_ context.Context, pool *model.Pool) error {
	return os.RemoveAll(h.poolDir(pool.ID))
}

// openConsole is refused: the pool's host is the user's own machine, and
// running a command on it as root is not the server's to hand out. The pool
// agent's log is what says why it will not come up.
func (h *hostAgent) openConsole(context.Context, *model.Pool, sandbox.ConsoleOptions) (sandbox.Stream, error) {
	return nil, fmt.Errorf("this pool's agent runs on the server's own machine, which is not a pool host to run a command on; read its log instead: %w", sandbox.ErrPoolConsoleUnsupported)
}

// openLogs reads the log the supervised pool agent writes.
func (h *hostAgent) openLogs(ctx context.Context, pool *model.Pool, opts sandbox.PoolLogOptions) (*sandbox.PoolLogStream, error) {
	reader, err := dockerworker.TailFile(ctx, filepath.Join(h.poolDir(pool.ID), "pool-agent.log"), opts)
	if err != nil {
		return nil, err
	}
	return &sandbox.PoolLogStream{Source: "host pool agent log", ReadCloser: reader}, nil
}

// checkKeys is nil: a host pool agent runs the local driver as this host, so
// there is no key it could lack.
func (h *hostAgent) checkKeys() error { return nil }

// resolveDriverKey refuses: a host pool agent's engine is this host's, and
// calls no service with a key (ADR 26-11-11-080 §9).
func (h *hostAgent) resolveDriverKey(context.Context, *model.Pool, string, string) (string, error) {
	return "", fmt.Errorf("%w: a pool agent on this host holds no sentinel for a key", sandbox.ErrDriverKeyRefused)
}
