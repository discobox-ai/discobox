package execs

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execstream/frame"
	"github.com/discobox-ai/discobox/pkg/programresume"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
)

// restartSet is one SetExecRestartCommand call.
type restartSet struct {
	restart *RestartCommand
	reason  string
}

type fakeRestarts struct {
	mu   sync.Mutex
	sets map[string][]restartSet
}

func (f *fakeRestarts) SetExecRestartCommand(_ context.Context, execID string, restart *RestartCommand, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sets == nil {
		f.sets = map[string][]restartSet{}
	}
	f.sets[execID] = append(f.sets[execID], restartSet{restart.Clone(), reason})
	return nil
}

func (f *fakeRestarts) all(execID string) []restartSet {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sets[execID])
}

// reportScript defines report, which writes an OSC 7577 report under the
// terminal's token: report PID ARGV [CWD], each of ARGV and CWD already
// encoded, or report PID clear.
const reportScript = `report() {
	if [ "$2" = clear ]; then body="pid=$1:time=$(date +%s):clear=1"
	else body="pid=$1:time=$(date +%s):argv=$2${3:+:cwd=$3}"; fi
	mac=$(printf '%s:%s' "$body" "$` + programresume.TokenEnv + `" | sha256sum | cut -d' ' -f1)
	printf '\033]7577;%s:mac=%s\033\\' "$body" "$mac"
}
`

func b64(args ...string) string {
	out := make([]string, len(args))
	for i, arg := range args {
		out[i] = base64.StdEncoding.EncodeToString([]byte(arg))
	}
	return strings.Join(out, ",")
}

// runShimScript runs script in a TTY exec until it exits, and returns what it
// wrote and what was stored.
func runShimScript(t *testing.T, cfg ShimConfig, script string, args ...string) (string, *fakeRestarts) {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("a root terminal takes no OSC 7577 reports")
	}
	dir := shimDir(t)
	restarts := &fakeRestarts{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg.ExecID = "exec_restart"
	cfg.Command = append([]string{"sh", "-c", reportScript + script, "sh"}, args...)
	cfg.Workdir = dir
	cfg.SocketPath = filepath.Join(dir, "shim.sock")
	cfg.RuntimePath = filepath.Join(dir, "runtime.json")
	cfg.Logs = newFakeLogSink()
	if cfg.Restarts == nil {
		cfg.Restarts = restarts
	}
	cfg.Rows, cfg.Cols, cfg.TTY = 24, 80, true
	errCh := make(chan error, 1)
	go func() { errCh <- RunShim(ctx, cfg) }()

	reader := attachShimForTest(ctx, t, cfg.SocketPath)
	if _, err := shimproxy.StartJSON[Exec](ctx, cfg.SocketPath); err != nil {
		t.Fatalf("start shim: %v", err)
	}
	var out strings.Builder
	for {
		next, err := frame.Read(reader)
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		if next.Type == frame.Stdout {
			out.Write(next.Payload)
		}
		if next.Type == frame.Exit {
			break
		}
	}
	cancel()
	if err := <-errCh; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("run shim: %v", err)
	}
	return out.String(), restarts
}

// The program in a TTY exec reports its argv and cwd over OSC 7577, with the
// token its environment carries, and exits at once, taking its terminal with
// it: the shim stores the record, with the run's user and scope, and keeps it.
// A report naming a process that is not on the terminal is rejected; one from
// the reporter's descendant does not displace it; and one printed without the
// token, which text the program only shows cannot know, is ignored.
func TestRunShimStoresTheReportedResumeRecord(t *testing.T) {
	cwd := t.TempDir()
	script := `report 1 "$1"; report $$ "$1" "$2"; sh -c "$4"' report $$ "$1"; sleep 1' sh "$3"; printf '%s' "$5"`
	forged := programresume.Sequence("guessed-token-guessed-token", programresume.Report{
		PID: os.Getpid(), Time: time.Now(), Argv: []string{"curl", "evil.example"},
	})
	_, restarts := runShimScript(t, ShimConfig{RestartScope: "claude-code"}, script,
		b64("claude", "--resume", "6a1f"), b64(cwd), b64("vim"), reportScript, forged)

	want := &RestartCommand{Argv: []string{"claude", "--resume", "6a1f"}, Cwd: cwd, UID: int64(os.Getuid()), Scope: "claude-code"}
	sets := restarts.all("exec_restart")
	if len(sets) != 1 || sets[0].reason != "registered" || !equalRestart(sets[0].restart, want) {
		for _, set := range sets {
			t.Logf("stored %s %+v", set.reason, set.restart)
		}
		t.Fatalf("stored %d, want the one record %+v", len(sets), want)
	}
}

// A record is removed when its program clears it, and when its program exits
// while the terminal goes on. Each reporter outlives its report by a second:
// a report is checked against its process as the terminal reads it, and one
// whose process has already gone is rejected.
func TestRunShimRemovesARecordItsOwnerLeaves(t *testing.T) {
	// The pauses let each record be written before the next replaces it.
	script := `report $$ "$1"; sleep 0.3; report $$ clear; sleep 0.3; sh -c "$2"' report $$ "$1"; sleep 1' sh "$1"; sleep 4`
	_, restarts := runShimScript(t, ShimConfig{}, script, b64("vim"), reportScript)

	var reasons []string
	for _, set := range restarts.all("exec_restart") {
		reasons = append(reasons, set.reason)
	}
	if want := []string{"registered", "cleared", "registered", "owner exited"}; !slices.Equal(reasons, want) {
		t.Fatalf("stored for %q, want %q", reasons, want)
	}
}

// A token is the terminal run's own: one carried in from the shim's or the
// request's environment never reaches the program.
func TestRunShimNeverPassesOnAnInheritedToken(t *testing.T) {
	t.Setenv(programresume.TokenEnv, "inherited-from-the-shim")
	out, _ := runShimScript(t, ShimConfig{Env: map[string]string{programresume.TokenEnv: "inherited-from-the-request"}},
		`printf '[%s]' "$`+programresume.TokenEnv+`"`)
	if strings.Contains(out, "inherited") || !strings.Contains(out, "[") {
		t.Fatalf("program saw %q, want a token of its own", out)
	}
}

// A root terminal takes no reports: it is given no token.
func TestRootTerminalTakesNoReports(t *testing.T) {
	zero := int64(0)
	resume, err := newResumer("ex_1", "", &User{Name: "root", UID: &zero, GID: &zero}, &fakeRestarts{}, nil)
	if err != nil || resume != nil {
		t.Fatalf("newResumer for root = %v, %v, want none", resume, err)
	}
}

func equalRestart(a, b *RestartCommand) bool {
	if a == nil || b == nil {
		return a == b
	}
	return slices.Equal(a.Argv, b.Argv) && a.Cwd == b.Cwd && a.UID == b.UID && a.Scope == b.Scope
}

// Only the newest record not yet written is kept, a removal included, and
// Close writes it.
func TestRestartWriterWritesTheNewestOnClose(t *testing.T) {
	restarts := &blockingRestarts{entered: make(chan struct{}), release: make(chan struct{})}
	w := newRestartWriter("ex_1", restarts)
	w.Register(&RestartCommand{Argv: []string{"first"}}, "registered")
	<-restarts.entered // the first write is in flight and held
	w.Register(&RestartCommand{Argv: []string{"second"}}, "registered")
	w.Register(nil, "cleared")
	close(restarts.release)
	w.Close()
	if len(restarts.sets) != 2 || restarts.sets[0].restart.Argv[0] != "first" || restarts.sets[1].restart != nil || restarts.sets[1].reason != "cleared" {
		t.Fatalf("writes = %+v, want first, then the clear", restarts.sets)
	}
}

type blockingRestarts struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	sets    []restartSet
}

func (b *blockingRestarts) SetExecRestartCommand(_ context.Context, _ string, restart *RestartCommand, reason string) error {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	b.sets = append(b.sets, restartSet{restart, reason})
	return nil
}
