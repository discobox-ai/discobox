package rexexec

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
)

// The launch socket protocol (ADR 26-12-08-817 §4). A block's launcher
// connects to the agent's launch socket and says which exec it is; the agent
// checks who it is, adopts it into the run's scope and sends the run's spec;
// the launcher starts the program and reports it, then the line editor. One
// JSON value per line each way.

// LaunchSocket is where the agent listens for launchers. Only root can open
// it.
const LaunchSocket = "/run/discobox/rex-launch.sock"

// LauncherCommand is the subcommand of the agent binary a block runs.
const LauncherCommand = "rex-launch"

// LaunchHello is a launcher's first line: the exec it was started for, as its
// command line names it.
type LaunchHello struct {
	ExecID string `json:"execId"`
}

// LaunchSpec is the run a launcher starts, sent once and never written to
// disk or argv: it carries the exec's environment and its raw secrets'
// paths (#1076).
type LaunchSpec struct {
	ExecID string `json:"execId"`
	// Unit is the scope the launcher was adopted into.
	Unit string `json:"unit"`
	// Command is the program and its arguments, looked up on the
	// environment's PATH.
	Command []string `json:"command"`
	Workdir string   `json:"workdir"`
	// Env is the program's whole environment beyond what the launcher keeps
	// of its own, as KEY=value.
	Env []string `json:"env"`
	// RawEnv names each env-delivered raw secret and the file its value is
	// read from as the program starts (ADR 26-10-27-840 §3).
	RawEnv map[string]string `json:"rawEnv,omitempty"`
	// UID, GID and Groups are who the program runs as; absent, the
	// launcher's own identity (root).
	UID    *uint32  `json:"uid,omitempty"`
	GID    *uint32  `json:"gid,omitempty"`
	Groups []uint32 `json:"groups,omitempty"`
	// RuntimePath is the exec's runtime record, which the launcher writes the
	// program's exit to, and DatabasePath the database its transcript goes to.
	RuntimePath  string `json:"runtimePath"`
	DatabasePath string `json:"databasePath"`
	// SocketPath is where the launcher serves the run's live state (Watch).
	SocketPath string `json:"socketPath"`
	// LogPath is where the launcher writes what goes wrong, its terminal
	// being the program's.
	LogPath string `json:"logPath"`
	// RexSocket, RexSession and RexBlock are where the launcher opens the
	// data stream to its own block that its transcript is written from, on a
	// client of its own (OpenRunData).
	RexSocket  string `json:"rexSocket"`
	RexSession string `json:"rexSession"`
	RexBlock   string `json:"rexBlock"`
	// WaitLineEditor asks for the line editor's report: a startup command is
	// to be typed once the program reads its terminal (ADR 0027).
	WaitLineEditor bool `json:"waitLineEditor,omitempty"`
}

// LaunchReport is what a launcher reports on the launch connection: the
// program started, could not be run, or the launch failed; then, when asked,
// that the line editor is ready.
type LaunchReport struct {
	Started *LaunchStarted `json:"started,omitempty"`
	// NotRunnable is a program that could not be run, ended with the code a
	// shell gives it (procio.NotRunnableError); Error says why.
	NotRunnable *int64 `json:"notRunnable,omitempty"`
	Error       string `json:"error,omitempty"`
	// LineEditor is reported after Started when the spec asked: whether the
	// program took its terminal for a line editor in time.
	LineEditor *bool `json:"lineEditor,omitempty"`
}

// LaunchStarted is the program, as it started.
type LaunchStarted struct {
	PID int64 `json:"pid"`
	// Identity is the kernel's identity for the pid (execs.Exec.ProcessIdentity).
	Identity  string    `json:"identity,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

// WatchUpdate is one line of a launcher's watch stream: the run's live state
// as it changes. The first line is the state when the watch began; the stream
// ends when the program has exited and its output is all recorded.
type WatchUpdate struct {
	OutputAt *time.Time `json:"outputAt,omitempty"`
	Exited   bool       `json:"exited,omitempty"`
	// Signaled answers the connection's RunRequest to signal the program.
	Signaled *Signaled `json:"signaled,omitempty"`
}

// RunRequest is what the agent asks of a running launcher, on a connection to
// its watch socket: one JSON value per line. A launcher from an agent that
// served none reads nothing, and does not answer.
type RunRequest struct {
	// Signal is a signal to send the program, by the name an attach's signal
	// frame carries.
	Signal string `json:"signal,omitempty"`
}

// Signaled is what became of a signal: how the platform carried it, and Error,
// why it was not delivered.
type Signaled struct {
	Delivery procio.Delivery `json:"delivery"`
	Error    string          `json:"error,omitempty"`
}

// maxLaunchLine bounds one line of the launch protocol: a spec carries an
// environment, which a caller sets.
const maxLaunchLine = 8 << 20

// LineReader reads one JSON value per line.
type LineReader struct{ scanner *bufio.Scanner }

// NewLineReader reads lines from r.
func NewLineReader(r io.Reader) *LineReader {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLaunchLine)
	return &LineReader{scanner: scanner}
}

// Read decodes the next line into v.
func (l *LineReader) Read(v any) error {
	if !l.scanner.Scan() {
		if err := l.scanner.Err(); err != nil {
			return err
		}
		return io.EOF
	}
	if err := json.Unmarshal(l.scanner.Bytes(), v); err != nil {
		return fmt.Errorf("decode launch line: %w", err)
	}
	return nil
}

// WriteLine writes v as one line.
func WriteLine(w io.Writer, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(data, '\n'))
	return err
}
