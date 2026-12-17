package rexexec

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/procio"
)

// The launch socket protocol (ADR 26-12-08-817 §4, ADR 26-12-12-338 §§2-3).
// A process connects to the agent's launch socket and says what it is and
// which exec it is for; the agent checks who it is against /proc before it
// answers. One JSON value per line each way.
//
//   - A block's launcher is answered with the run's spec. It reports the
//     program it is about to become, then execs it: the connection closing
//     with nothing more on it is the exec having succeeded.
//   - A restored shell's hook asks to be taken back (HelloTakeover), and says
//     how its preparation went (HelloConfirm).
//   - A harness runner says that it started its harness (HelloStarted).

// LaunchSocket is where the agent listens. Root and the box's run user can
// open it.
const LaunchSocket = "/run/discobox/rex-launch.sock"

// LauncherCommand is the subcommand of the agent binary a block runs.
const LauncherCommand = "rex-launch"

// The roles of a LaunchHello. A launcher names none.
const (
	HelloTakeover = "takeover"
	HelloConfirm  = "confirm"
	HelloStarted  = "started"
)

// LaunchHello is a connection's first line: what is calling, and the exec it
// is for.
type LaunchHello struct {
	Role   string `json:"role,omitempty"`
	ExecID string `json:"execId"`
	// OK is HelloConfirm's: whether the shell's preparation succeeded.
	OK bool `json:"ok,omitempty"`
}

// TakeoverAnswer is what a restored shell's hook is answered with.
type TakeoverAnswer struct {
	// Env is the environment the shell exports, as KEY=value.
	Env []string `json:"env,omitempty"`
	// Prepare is the command the shell runs before rex's (ADR 26-12-12-338
	// §4); empty runs none.
	Prepare []string `json:"prepare,omitempty"`
	// Error refuses the shell: the hook ends it.
	Error string `json:"error,omitempty"`
}

// Ack answers a HelloConfirm or HelloStarted: an empty Error says it is
// recorded.
type Ack struct {
	Error string `json:"error,omitempty"`
}

// LaunchSpec is the run a launcher starts, sent once and never written to
// disk or argv: it carries the exec's environment and its raw secrets'
// values (#1076).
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
	// UID, GID and Groups are who the program runs as. A launcher that runs
	// as root, under a root rex, drops to them; one that runs as the run
	// user is them already.
	UID    *uint32  `json:"uid,omitempty"`
	GID    *uint32  `json:"gid,omitempty"`
	Groups []uint32 `json:"groups,omitempty"`
	// RuntimePath is the exec's runtime record, which the keeper writes the
	// program's exit to, and DatabasePath the database its transcript goes to.
	RuntimePath  string `json:"runtimePath"`
	DatabasePath string `json:"databasePath"`
	// SocketPath is where the keeper serves the run's live state (Watch).
	SocketPath string `json:"socketPath"`
	// LogPath is where the keeper writes what goes wrong.
	LogPath string `json:"logPath"`
	// RexSocket, RexSession and RexBlock are where the keeper opens the
	// data stream to the run's block that its transcript is written from, on a
	// client of its own (OpenRunData).
	RexSocket  string `json:"rexSocket"`
	RexSession string `json:"rexSession"`
	RexBlock   string `json:"rexBlock"`
	// WaitLineEditor asks for the line editor's report: a startup command is
	// to be typed once the program reads its terminal (ADR 0027).
	WaitLineEditor bool `json:"waitLineEditor,omitempty"`
}

// LaunchReport is what a launcher reports on the launch connection: the
// program it is about to exec, that it could not be run, or that the launch
// failed. A report after Started says the exec failed; the connection closing
// says it did not.
type LaunchReport struct {
	Started *LaunchStarted `json:"started,omitempty"`
	// NotRunnable is a program that could not be run, ended with the code a
	// shell gives it (procio.NotRunnableError); Error says why.
	NotRunnable *int64 `json:"notRunnable,omitempty"`
	Error       string `json:"error,omitempty"`
}

// LaunchStarted is the program, as it started.
type LaunchStarted struct {
	PID int64 `json:"pid"`
	// Identity is the kernel's identity for the pid (execs.Exec.ProcessIdentity).
	Identity  string    `json:"identity,omitempty"`
	StartedAt time.Time `json:"startedAt"`
}

// KeeperSpec is what a run's keeper holds the run by (ADR 26-12-12-338 §2): no
// environment and no secret, so it may be kept in a root-only file.
type KeeperSpec struct {
	ExecID string `json:"execId"`
	// Unit is the run's scope.
	Unit string `json:"unit"`
	// PID is the program the run is of: the launcher about to exec it, or a
	// restored shell.
	PID int `json:"pid"`
	// RuntimePath, DatabasePath, SocketPath and LogPath are as in LaunchSpec.
	RuntimePath  string `json:"runtimePath"`
	DatabasePath string `json:"databasePath"`
	SocketPath   string `json:"socketPath"`
	LogPath      string `json:"logPath"`
	RexSocket    string `json:"rexSocket"`
	RexSession   string `json:"rexSession"`
	RexBlock     string `json:"rexBlock"`
	// Takeover marks a restored shell, whose exit with TakeoverFailedExit is
	// a failed takeover rather than the shell's own end.
	Takeover bool `json:"takeover,omitempty"`
}

// TakeoverFailedExit is the status a restored shell's hook ends its shell
// with when the agent did not acknowledge its takeover (ADR 26-12-12-338 §3).
const TakeoverFailedExit = 119

// WatchUpdate is one line of a keeper's watch stream: the run's live state
// as it changes. The first line is the state when the watch began; the stream
// ends when the program has exited and its output is all recorded.
type WatchUpdate struct {
	OutputAt *time.Time `json:"outputAt,omitempty"`
	// LineEditor answers a RunRequest that asked: whether the program took
	// its terminal for a line editor in time.
	LineEditor *bool `json:"lineEditor,omitempty"`
	Exited     bool  `json:"exited,omitempty"`
	// TakeoverFailed is set with Exited on a restored shell that exited as a
	// failed takeover: the agent revives its terminal.
	TakeoverFailed bool `json:"takeoverFailed,omitempty"`
	// Signaled answers the connection's RunRequest to signal the program.
	Signaled *Signaled `json:"signaled,omitempty"`
}

// RunRequest is what the agent asks on a run's watch socket: one JSON value
// per line. A launcher from before keepers (ADR 26-12-12-338 §7) is asked to
// signal; the agent signals a keeper's run itself.
type RunRequest struct {
	// Signal is a signal to send the program, by the name an attach's signal
	// frame carries.
	Signal string `json:"signal,omitempty"`
	// LineEditor asks a keeper to wait for the program's line editor and say
	// whether it came.
	LineEditor bool `json:"lineEditor,omitempty"`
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
