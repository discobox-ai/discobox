package execs

import (
	"bytes"
	"context"
	"encoding/base64"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/x/shorttmp"
)

// The keeper sends a watch the run's end before it returns: its exit takes
// the watch socket with it, and a watch that heard only that reads the end
// late, or never when the agent retires the run first. So the end is in the
// watch's connection by the time finishWatches returns, not a watchSpacing
// after it.
func TestTheKeeperSendsAWatchTheEndBeforeItExits(t *testing.T) {
	dir := shorttmp.Dir(t)
	listener, err := listenRunSocket(filepath.Join(dir, "run.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	// No record at RuntimePath reads as the end recorded (exitRecorded).
	l := &rexKeeper{
		spec:     rexexec.KeeperSpec{RuntimePath: filepath.Join(dir, "missing.json")},
		watchers: map[chan struct{}]struct{}{},
	}
	go l.serveWatch(listener)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(dir, "run.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	reader := rexexec.NewLineReader(conn)
	var first rexexec.WatchUpdate
	if err := reader.Read(&first); err != nil || first.Exited {
		t.Fatalf("first watch line = %+v, %v", first, err)
	}

	l.mu.Lock()
	l.programDone = true
	l.mu.Unlock()
	l.finishWatches()

	// Already sent: a read that finds nothing at once means it was not.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
	var last rexexec.WatchUpdate
	if err := reader.Read(&last); err != nil || !last.Exited {
		t.Fatalf("after finishWatches the watch read %+v, %v: the end was not sent before the keeper went on to exit", last, err)
	}
}

// fakeRexData serves one data connection as rex does, sending what arrives on
// output, and returns the keeper's end of it.
func fakeRexData(t *testing.T, output <-chan []byte) *rexexec.DataStream {
	t.Helper()
	socket := filepath.Join(shorttmp.Dir(t), "rex.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"rex.data.terminal.v1"}})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if _, _, err := conn.Read(r.Context()); err != nil {
			return
		}
		welcome := make([]byte, 32)
		welcome[0] = 0x81
		message := welcome
		for {
			if err := conn.Write(r.Context(), websocket.MessageBinary, message); err != nil {
				return
			}
			var open bool
			select {
			case message, open = <-output:
				if !open {
					return
				}
			case <-t.Context().Done():
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	stream, err := rexexec.DialData(t.Context(), socket, base64.RawURLEncoding.EncodeToString([]byte("ticket")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The program's last output reaches the keeper through rex some time after
// the program exits, and a quiet stream says nothing of whether it has: after
// a command line is typed and then Enter, the last thing seen is old by the
// time the program is gone. The drain waits for what was written before it,
// however late rex brings it round.
func TestDrainOutputWaitsForWhatRexBringsRoundLate(t *testing.T) {
	sink := newFakeLogSink()
	logger, err := NewAsyncLogger(sink, "exec_1", func(err error) { t.Error(err) })
	if err != nil {
		t.Fatal(err)
	}
	output := make(chan []byte, 3)
	l := &rexKeeper{logger: logger, outputDone: make(chan struct{}), marked: make(chan struct{}), watchers: map[chan struct{}]struct{}{}}
	// The echo of the typed command line, well before the exit.
	l.outputAt = time.Now().Add(-time.Second)
	go l.copyOutput(fakeRexData(t, output))

	// What the keeper writes to the terminal comes round after what the
	// program wrote there, both late.
	l.drainOutput(writerFunc(func(p []byte) (int, error) {
		mark := bytes.Clone(p)
		go func() {
			time.Sleep(500 * time.Millisecond)
			output <- []byte("last words")
			// Split, as two of rex's messages may carry it.
			output <- mark[:len(mark)/2]
			output <- mark[len(mark)/2:]
		}()
		return len(p), nil
	}))
	logger.Close()

	chunks, err := ReadExecLog(context.Background(), sink, "exec_1")
	if err != nil {
		t.Fatal(err)
	}
	var transcript []byte
	for _, chunk := range chunks {
		transcript = append(transcript, chunk.Data...)
	}
	if string(transcript) != "last words" {
		t.Fatalf("the transcript when the drain returned = %q, want %q", transcript, "last words")
	}
}

// The keeper writes a run's record from a process of its own: an agent's
// observation in flight must not write the run back over its exit, which
// would then read as lost once its scope had gone.
func TestTheKeepersExitOutlastsAnObservationInFlight(t *testing.T) {
	got := recordDuringObservation(t, func(path string, end Exec) {
		k := &rexKeeper{spec: rexexec.KeeperSpec{RuntimePath: path, Unit: end.Unit + ".scope"}}
		k.recordExit(t.Context(), discardRexEnd{}, end, false)
	})
	if got.Status != StatusExited || got.ExitCode == nil || *got.ExitCode != 3 {
		t.Fatalf("record = %s, code %v", got.Status, got.ExitCode)
	}
}

// A restored shell that exited as a failed takeover was a failed start, even
// when it had been confirmed running: recorded failed with its start kept, it
// would read as the primary exiting.
func TestAFailedTakeoverIsAFailedStart(t *testing.T) {
	started := time.Now().UTC()
	dir := t.TempDir()
	path := filepath.Join(dir, "exec_1.json")
	running := Exec{ID: "exec_1", Unit: "discobox-exec-exec_1", Status: StatusRunning, PID: 42, ProcessIdentity: "boot:1", StartedAt: &started}
	if err := writeRuntime(path, running); err != nil {
		t.Fatal(err)
	}
	k := &rexKeeper{spec: rexexec.KeeperSpec{RuntimePath: path, Unit: running.Unit + ".scope"}}
	now := time.Now().UTC()
	k.recordExit(t.Context(), discardRexEnd{}, Exec{Status: StatusFailed, Error: "the restored shell was not taken back", ExitedAt: &now}, true)
	got, err := readRuntime(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != StatusFailed || got.StartedAt != nil || got.PID != 0 || got.ProcessIdentity != "" {
		t.Fatalf("record = %s, started %v, pid %d, identity %q", got.Status, got.StartedAt, got.PID, got.ProcessIdentity)
	}
}

// A mark that never comes round, from a rex that has stopped sending, holds
// the run's exit no longer than outputDrain.
func TestDrainOutputGivesUpOnAMarkThatNeverComes(t *testing.T) {
	l := &rexKeeper{outputDone: make(chan struct{}), marked: make(chan struct{}), watchers: map[chan struct{}]struct{}{}}
	go l.copyOutput(fakeRexData(t, make(chan []byte)))
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		l.drainOutput(writerFunc(func(p []byte) (int, error) { return len(p), nil }))
	}()
	select {
	case <-drained:
	case <-time.After(outputDrain + 5*time.Second):
		t.Fatalf("still draining %v after its bound of %v", 5*time.Second, outputDrain)
	}
}

// discardRexEnd is a keeper's store that keeps nothing.
type discardRexEnd struct{ RexKeeperStore }

func (discardRexEnd) RecordRexEnd(context.Context, string, string, string) error { return nil }

// The keeper writes only to a terminal, whatever the program put on its
// standard input.
func TestTheKeeperOpensOnlyATerminal(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "not-a-terminal"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	cmd.Stdin = file
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	if tty, err := openProgramTerminal(cmd.Process.Pid); err == nil {
		_ = tty.Close()
		t.Fatal("a file on standard input was opened for writing")
	}
}
