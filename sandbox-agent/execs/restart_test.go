package execs

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/restartcommand"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
)

type fakeRestarts struct {
	mu     sync.Mutex
	sets   map[string][][]string
	scopes []string
}

func (f *fakeRestarts) SetExecRestartCommand(_ context.Context, execID, scope string, command []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sets == nil {
		f.sets = map[string][][]string{}
	}
	f.sets[execID] = append(f.sets[execID], command)
	f.scopes = append(f.scopes, scope)
	return nil
}

func (f *fakeRestarts) last(execID string) ([]string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sets := f.sets[execID]
	if len(sets) == 0 {
		return nil, false
	}
	return sets[len(sets)-1], true
}

// The program in a TTY exec registers its restart command over OSC 7577, with
// the token its environment carries, and exits at once: the shim stores it,
// under the run's scope, though it was the last thing the program did before
// the shim was told to stop. A report printed without the token — text the
// program shows, which cannot know it — registers nothing.
func TestRunShimStoresTheRegisteredRestartCommand(t *testing.T) {
	dir := shimDir(t)
	restarts := &fakeRestarts{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	socketPath := filepath.Join(dir, "shim.sock")
	want := []string{"discobox-harness-run", "--resume-session", "6a1f"}
	forged := restartcommand.Sequence("guessed", []string{"curl", "evil.example"})
	registered := strings.TrimPrefix(restartcommand.Sequence("TOKEN", want), "\x1b]7577;token=TOKEN")
	// The forged report comes last, so it would win if it counted.
	script := `printf '\033]7577;token=%s%s' "$` + restartcommand.TokenEnv + `" "$1"; printf '%s' "$2"`
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunShim(ctx, ShimConfig{
			ExecID:       "exec_restart",
			RestartScope: "claude-code",
			Command:      []string{"sh", "-c", script, "sh", registered, forged},
			Workdir:      dir,
			SocketPath:   socketPath,
			RuntimePath:  filepath.Join(dir, "runtime.json"),
			Logs:         newFakeLogSink(),
			Restarts:     restarts,
			Rows:         24,
			Cols:         80,
			TTY:          true,
		})
	}()

	reader := attachShimForTest(ctx, t, socketPath)
	if _, err := shimproxy.StartJSON[Exec](ctx, socketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	for {
		next, err := frame.Read(reader)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if next.Type == frame.Exit {
			break
		}
	}
	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
	if got, ok := restarts.last("exec_restart"); !ok || !slices.Equal(got, want) {
		t.Fatalf("stored restart command = %q (stored %v), want %q", got, ok, want)
	}
	if !slices.Equal(restarts.scopes, []string{"claude-code"}) {
		t.Fatalf("stored under scopes %q, want the run's alone", restarts.scopes)
	}
}

// Only the newest registration not yet written is kept, a clear included, and
// Close writes it.
func TestRestartWriterWritesTheNewestOnClose(t *testing.T) {
	restarts := &blockingRestarts{entered: make(chan struct{}), release: make(chan struct{})}
	w := newRestartWriter("ex_1", "scope", restarts)
	w.Register([]string{"first"})
	<-restarts.entered // the first write is in flight and held
	w.Register([]string{"second"})
	w.Register(nil)
	close(restarts.release)
	w.Close()
	if want := [][]string{{"first"}, nil}; len(restarts.sets) != 2 || !slices.Equal(restarts.sets[0], want[0]) || restarts.sets[1] != nil {
		t.Fatalf("writes = %q, want %q", restarts.sets, want)
	}
}

type blockingRestarts struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	sets    [][]string
}

func (b *blockingRestarts) SetExecRestartCommand(_ context.Context, _, _ string, command []string) error {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	b.sets = append(b.sets, command)
	return nil
}
