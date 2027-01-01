package execs

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/execstream/keepalive"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	"github.com/discobox-ai/discobox/sandbox-agent/nestedbridge"
	"github.com/discobox-ai/discobox/sandbox-agent/runuser"
	"github.com/discobox-ai/discobox/sandbox-agent/shimproxy"
	"github.com/discobox-ai/discobox/sandbox-agent/shimruntime"
	"github.com/discobox-ai/discobox/sandbox-agent/workload"
	"github.com/discobox-ai/x/id"
)

type Status string

const (
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusExited   Status = "exited"
	StatusFailed   Status = "failed"
	StatusLost     Status = "lost"
)

// Ended reports whether an exec in this status has finished for good: its
// program exited, failed to start, or was lost with its boot. Only a relaunch
// starts it again.
func (s Status) Ended() bool {
	switch s {
	case StatusExited, StatusFailed, StatusLost:
		return true
	}
	return false
}

const defaultTerm = "xterm-256color"

type Exec struct {
	ID      string   `json:"id"`
	Status  Status   `json:"status"`
	Command []string `json:"command"`
	// StartupCommand, when set, is the command line typed into the shell's PTY
	// immediately after it starts, as if a user had typed it: the actual argv
	// (Command) is the resolved login shell, so the process the caller asked for
	// runs as the shell's foreground job rather than as the exec's own session
	// leader. That is what gives it real job control — Ctrl-Z reaches a child
	// process group with a parent in the same session instead of an orphaned one,
	// so the kernel actually stops it and the shell is left to hand back a
	// prompt. It is reported separately from Command because Command must stay
	// the literal argv actually executed.
	StartupCommand []string `json:"startupCommand,omitempty"`
	// HarnessRunner is a run whose harness a runner starts, which says when it
	// does (the terminal layer's, ADR 26-12-12-338 §5).
	HarnessRunner bool              `json:"harnessRunner,omitempty"`
	Workdir       string            `json:"workdir"`
	Env           map[string]string `json:"env,omitempty"`
	User          *User             `json:"user,omitempty"`
	TTY           bool              `json:"tty"`
	// Unit is the run's unit, by its bare name: a shim run's transient
	// service, or a rex run's scope (unitName).
	Unit string `json:"unit,omitempty"`
	// Runtime is what runs the current run; empty is the shim (ADR
	// 26-12-08-817 §12).
	Runtime Runtime `json:"runtime,omitempty"`
	// BlockID is a rex run's block in the box's rex session, once it has one.
	BlockID string `json:"blockId,omitempty"`
	// Kept is a rex run held by a keeper (ADR 26-12-12-338 §2): every run
	// since keepers. One from before has a launcher as its program's parent.
	Kept bool  `json:"kept,omitempty"`
	PID  int64 `json:"pid,omitempty"`
	// ProcessIdentity is the kernel's own identity for the process PID names,
	// recorded by the shim as the command starts: its start time as the kernel
	// counts it, exact rather than read off a clock. Nothing signals PID's
	// session without finding the same identity there first, because the
	// number alone may by then be some later process's (isCommand). It lives
	// only in the runtime file — a reboot ends every process it could name.
	ProcessIdentity string `json:"processIdentity,omitempty"`
	ExitCode        *int64 `json:"exitCode,omitempty"`
	Error           string `json:"error,omitempty"`
	// Stopped marks a run that ended because somebody asked it to, rather than
	// on its own. It is recorded at the one place a stop is requested, because
	// it cannot be inferred afterwards: a stopped process and a process killed
	// by a signal it did not choose leave the same record behind. Cleared by
	// the next run.
	Stopped   bool      `json:"stopped,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
	// Ran records that an earlier launch ran something (HasRun). Only the
	// agent sets it.
	Ran       bool              `json:"ran,omitempty"`
	StartedAt *time.Time        `json:"startedAt,omitempty"`
	ExitedAt  *time.Time        `json:"exitedAt,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
	// Caller is who created the exec, and never changes: a run somebody else
	// starts is theirs on its events (ADR 26-12-21-903 §4). Zero when none was
	// recorded.
	Caller      execcaller.Caller `json:"caller,omitzero"`
	SocketPath  string            `json:"socketPath,omitempty"`
	RuntimePath string            `json:"runtimePath,omitempty"`
	// CurrentBoot says the read found the exec's tmpfs runtime file, which a
	// reboot takes and an agent restart within the boot keeps; a record
	// answered from the durable store alone is of an earlier boot. One such
	// record that was still starting or running is demoted to lost by the
	// read, which writes its runtime file, so it reads as of this boot from
	// then on, lost. An exited or failed record is settled and never
	// rewritten, so a run that ended in an earlier boot never does: an exited
	// record that is CurrentBoot ended in this boot. Set on every read, never
	// stored.
	CurrentBoot bool `json:"-"`
	// AttacherCount is the number of clients currently attached to this exec's
	// stream, reported live by the shim on every /status query (see
	// shimRuntime.handleStatus) rather than tracked as persisted state.
	AttacherCount int `json:"attacherCount,omitempty"`
	// Title is the window title the program running in the exec last set
	// (OSC 0/2), read live from the shim's screen emulator like AttacherCount.
	// Empty for a program that never set one and for pipe execs, which have
	// no emulator.
	Title string `json:"title,omitempty"`
	// ScreenChangedAt is when what that program shows last changed — the text
	// on its screen or its title — reported live by the shim like Title. A
	// program at work shows it, so the sandbox's idle stop reads this as the
	// program being busy (ADR 0124). Absent for a program that has shown
	// nothing, for pipe execs, and once the shim is gone.
	ScreenChangedAt *time.Time `json:"screenChangedAt,omitempty"`
	// ProgramStatus is what the program in the exec last reported of itself
	// over OSC 7501, reported live by the shim like Title (ADR 26-10-16-424).
	// Where it is present it is the exec's status, and the idle stop reads it
	// in place of ScreenChangedAt. Absent for a program that reported nothing
	// it still stands by, for pipe execs, and once the shim is gone.
	ProgramStatus *programstatus.Status `json:"programStatus,omitempty"`
	// LastAccessedAt is the last time a client acted on this exec — attached,
	// typed, or is attached right now — reported live by the shim like
	// AttacherCount. Absent when no client ever has, or once the shim is gone.
	LastAccessedAt *time.Time `json:"lastAccessedAt,omitempty"`
}

// HasRun reports whether any launch of the exec ran something. NeverRan is only
// about the last one, and a relaunch clears StartedAt.
func (e Exec) HasRun() bool {
	return e.Ran || e.StartedAt != nil
}

// NeverRan reports whether the exec's last launch failed before it ran
// anything: a run that started records when. Nothing of it happened, so
// launching it again repeats nothing.
func (e Exec) NeverRan() bool {
	return e.Status == StatusFailed && e.StartedAt == nil
}

type CreateRequest struct {
	// ID, when set, is used as the exec ID instead of generating a new one. It
	// lets a caller (such as the terminal layer) correlate the exec with state
	// it prepared before creation, e.g. env baked into the systemd unit. When
	// empty a fresh ID is generated.
	ID      string
	Command []string
	// Shell runs the run user's login shell instead of Command, resolved in the
	// sandbox because only the sandbox knows what that user's shell is. It is
	// mutually exclusive with Command.
	Shell bool
	// StartupCommand types this command line into the shell once it starts,
	// as if the caller had typed it themselves. It requires Shell and is
	// mutually exclusive with Command. See Exec.StartupCommand for why.
	StartupCommand []string
	HarnessRunner  bool
	// ShellCommandLine, when set alongside Shell, runs the resolved login
	// shell with `-lc <ShellCommandLine>` instead of an interactive login
	// shell. It exists for callers outside the sandbox — the SSH ingress's
	// `exec "cmd"` channel type carries one opaque command-line string — that
	// cannot resolve the login shell path themselves (ADR 0024 §2).
	ShellCommandLine string
	// Workdir is the working directory for the exec process. An empty value
	// takes the sandbox's configured default (the primary source directory).
	// A leading `~` or `~/` is expanded against the run user's home directory,
	// which is how a caller outside the sandbox asks for "start where a login
	// shell would" without knowing what that path is.
	Workdir  string
	Env      map[string]string
	User     *User
	TTY      bool
	Rows     uint16
	Cols     uint16
	Metadata map[string]string
}

type UnitManager interface {
	Start(context.Context, StartRequest) (StartResult, error)
	Stop(context.Context, string) error
	Status(context.Context, string) (UnitStatus, error)
	// Release lets go of the hold Start took on a unit, once its run has
	// answered or been given up on. Until then Status reports how the run
	// ended, where the unit manager can tell, rather than a unit already
	// collected. A unit it holds nothing on is not an error.
	Release(context.Context, string) error
	List(context.Context) ([]UnitStatus, error)
	// Watch delivers the name of every exec unit whose state changed, until
	// ctx ends or the subscription does, when the channel closes. An empty
	// name means changes were lost and the reader must sweep instead.
	//
	// It is required rather than optional: exec state converges on these
	// notifications (ADR 0115), and a unit manager that cannot report a change
	// would leave every exec that ends without a watcher pinned to its last
	// observed status. An implementation with nothing to report returns a
	// channel it never sends on.
	Watch(context.Context) (<-chan string, error)
	// Adopt puts a running process into a new unit of the exec's own, before
	// it starts anything: a rex run's launcher, which rex started (ADR
	// 26-12-08-817 §4). The unit is the run's scope, which Stop, Status,
	// List and Watch then treat as they treat a unit Start made. A manager
	// that has no rex runs refuses with errors.ErrUnsupported.
	Adopt(context.Context, AdoptRequest) error
	// Keep starts a rex run's keeper as a service of its own, and returns
	// once it says it is ready (ADR 26-12-12-338 §2). A manager that has no
	// rex runs refuses with errors.ErrUnsupported.
	Keep(context.Context, KeepRequest) error
	// Contain puts a process the agent started, which runs the box's code,
	// into a scope of its own in the box's workload (UnitSlice), bound to the
	// agent's unit so that stopping the agent ends it (ADR 26-12-12-200 §2).
	// The caller holds the process from running its program until this
	// returns (workload.Start), so nothing it forks is left outside. A
	// manager with no slices to put it in has nothing to do.
	Contain(context.Context, ContainRequest) error
}

// KeepRequest is a rex run's keeper to start.
type KeepRequest struct {
	ID string
	// Unit is the keeper's service, named in full.
	Unit    string
	Command []string
}

// ContainRequest is a process the agent started to put in the workload.
type ContainRequest struct {
	PID int
	// Name says what the process is, in its scope's name:
	// discobox-<Name>-<PID>.scope.
	Name string
}

// AdoptRequest is a process to adopt into an exec run's unit.
type AdoptRequest struct {
	ID string
	// Unit is the run's unit, bare: the manager names its scope.
	Unit string
	PID  int
	// With are more processes adopted with it: a restored shell's hook
	// helper.
	With []int
}

type StartRequest struct {
	ID             string
	Unit           string
	Command        []string
	StartupCommand []string
	HarnessRunner  bool
	Workdir        string
	User           *User
	TTY            bool
	Metadata       map[string]string
	SocketPath     string
	// RuntimePath is the exec's runtime record, which the Manager writes before
	// every start. The shim reads the exec's environment from it: no argument
	// and no unit property carries the environment (#1076).
	RuntimePath string
	// DatabasePath is the sqlite file the exec-shim process opens its own
	// connection to, to write transcript chunks (see LogSink).
	DatabasePath string
	Rows         uint16
	Cols         uint16
	// RawEnv names the env-delivered raw secrets (ADR 26-10-27-840 §3), each
	// with the file under /run holding its value. The shim reads each into the
	// command's environment as it starts it, and into nothing else: no record,
	// no argument and no unit property carries the value.
	RawEnv map[string]string
}

type StartResult struct {
	Unit string
	PID  int64
}

type UnitStatus struct {
	Unit string
	// Loaded reports whether the unit manager still has a definition for the
	// unit. A unit that never existed, or a transient one lost to a reboot, is
	// reported unloaded rather than as an error, so callers must consult this to
	// tell a vanished exec from an inactive one.
	Loaded    bool
	Active    bool
	Status    Status
	PID       int64
	ExitCode  *int64
	Error     string
	StartedAt *time.Time
	ExitedAt  *time.Time
}

// ExecEventRecorder records one event in an exec's audit trail: the exec's id,
// who caused the event, its type, its message, and its details. The caller is
// zero on an event that reports what happened and not what somebody did. The server process records
// through AuditRecorder; the exec-shim, its own OS process, is given one of its
// own (ShimConfig.Events) for what only the shim sees -- a signal a client sent
// down the attach stream.
type ExecEventRecorder interface {
	RecordExecEvent(ctx context.Context, execID string, caller execcaller.Caller, typ, message string, details map[string]any) error
}

type AuditRecorder interface {
	ExecEventRecorder
	ObserveExec(context.Context, Exec) error
	// SaveExecRecord persists an exec's immutable identity/metadata once at
	// create; LoadExecRecords reads it back (joined with latest status). Together
	// they make the DB the durable source of truth for exec metadata, so a shim
	// runtime write that omits metadata cannot lose harnessId/primary, and execs
	// survive the loss of their tmpfs runtime files across a reboot.
	SaveExecRecord(context.Context, Exec) error
	LoadExecRecords(context.Context) ([]Exec, error)
	// LoadExecRecord is LoadExecRecords for one exec, for a read of that
	// exec alone, and reports whether it has a record.
	LoadExecRecord(context.Context, string) (Exec, bool, error)
	// DeleteExecRecord removes an exec's durable record and its latest
	// observed status, which is what Delete means by teardown. A record left
	// behind is indistinguishable from an exec a reboot stranded, so it would
	// be listed again as lost, and it would keep its identity for a later
	// exec created under the same id: SaveExecRecord never overwrites. The
	// exec's lifecycle events are history and stay until they are old
	// (DeleteExecEventsBefore).
	DeleteExecRecord(context.Context, string) error
	// DeleteExecEventsBefore removes every event recorded before a time,
	// whichever exec it is of.
	DeleteExecEventsBefore(context.Context, time.Time) error
}

// LogChunk is one compressed batch of an exec's stdin/stdout/stderr
// transcript, as persisted by a LogSink. Data is compressed with Codec; the
// caller is what knows how to marshal/unmarshal the entries inside it (see
// AsyncLogger and ReadExecLog) — the sink itself treats it as opaque bytes.
type LogChunk struct {
	BucketStart time.Time
	Codec       string
	Data        []byte
	RawSize     int
}

// LogSink durably persists exec transcript chunks. It is implemented by
// *store.Store; the interface lives here (not in store) so both the main
// sandbox-agent server process and the exec-shim process — which runs as its
// own OS process and cannot share the server's in-memory *store.Store, see
// ShimConfig.Logs — depend on the same narrow contract without execs
// importing store (store already imports execs, so the reverse would cycle).
type LogSink interface {
	AppendExecLogChunk(ctx context.Context, execID string, bucketStart time.Time, codec string, data []byte, rawSize int) error
	ListExecLogChunks(ctx context.Context, execID string) ([]LogChunk, error)
	DeleteExecLog(ctx context.Context, execID string) error
	// DeleteExecLogsBefore removes every chunk that started before a time,
	// whichever exec it is of. An append prunes only its own exec's, so a
	// settled exec's last chunks go here.
	DeleteExecLogsBefore(ctx context.Context, before time.Time) error
}

type Manager struct {
	workingRoot    string
	defaultWorkdir string
	sourceRoot     string
	defaultUser    *User
	runtimeDir     string
	databasePath   string
	env            map[string]string
	secretEnv      func() map[string]string
	fileSecrets    []string
	secretMetadata func() map[string]sandboxconfig.SecretMetadata
	rawSecrets     func() map[string]string
	rawSecretPath  func(string) string
	awaitRaw       func(context.Context) error
	units          UnitManager
	audit          AuditRecorder
	logs           LogSink
	// rex runs terminals in rex blocks once the box's rex feature is ready;
	// nil runs everything on the shim.
	rex RexRuntime
	// rexStore keeps each exec's latest rex run, and agentPath is the agent
	// binary a keeper's unit runs.
	rexStore  RexRunStore
	agentPath func() (string, error)

	// records serializes the writes to each exec's runtime file, and carries
	// whether the exec was deleted (recordLock). Every writer in this process
	// takes it for the write, and a refresh holds it across re-read, compare
	// and write, which is what makes the refresh a compare-and-swap rather
	// than a check followed by a clobber. It holds the record's file lock too
	// (lockRuntime) for a holder that writes or removes the file, which the
	// shim and the rex keeper take from their own processes, so the
	// compare-and-swap holds against them. The exec's observed status row is
	// written under it too, so a deletion removes that
	// row after every write already in flight and before any that follows. It
	// is never held across a systemd or shim call; the store write it does
	// cover is one row.
	recordsMu sync.Mutex
	records   map[string]*recordLock
	// rexRetired holds the rex runs whose scope and block this process has
	// retired (retireRex), by unit; rexSizes the size each terminal waiting
	// to start on rex asked for; rexStarting the starts on rex in flight,
	// by exec, each closed when its start is done. All are guarded by
	// recordsMu.
	rexRetired map[string]bool
	// rexAttached counts each exec's attaches to a run on rex, and rexRuns
	// holds what a run's attaches share, by unit.
	rexAttached map[string]int
	rexRuns     map[string]*rexRun
	rexSizes    map[string][2]uint16
	rexStarting map[string]chan struct{}
	// launched holds the units of the runs this agent wrote as starting or was
	// asked to start or end (LeftStarting).
	launched map[string]bool
	// restorer is the terminal layer's side of a restore, and rexInstance the
	// rex instance new runs are in, restoring or not. Guarded by recordsMu.
	restorer    Restorer
	rexInstance string
	rexRestores bool
}

// recordLock is the lock over one exec's runtime file, and what it guards
// besides the file.
type recordLock struct {
	sync.Mutex
	// deleted marks an exec Delete tore down. An absent runtime file cannot
	// say so — a durable record restored after a reboot has none either — and
	// without it an observation or a lifecycle write already in flight
	// recreates the file of an exec that no longer exists. Create clears it,
	// because exec ids are reused: the primary terminal's is fixed.
	deleted bool
	// unlockFile releases the record's file lock, which only a holder that
	// writes or removes the file takes (lockRecord); nil otherwise.
	unlockFile func()
}

// Unlock releases the record's file lock, if it was taken, and then the mutex.
func (r *recordLock) Unlock() {
	if r.unlockFile != nil {
		r.unlockFile()
		r.unlockFile = nil
	}
	r.Mutex.Unlock()
}

type ManagerConfig struct {
	WorkingRoot    string
	DefaultWorkdir string
	// SourceRoot is the primary source's own directory, where its
	// repository's declarations are; empty is DefaultWorkdir, which it is
	// unless the create named a directory inside the source to start in.
	SourceRoot  string
	DefaultUser *User
	RuntimeDir  string
	// DatabasePath is threaded onto each StartRequest so the systemd runner
	// can pass it to the exec-shim process, which opens its own connection
	// to the same sqlite file to write log chunks (see LogSink).
	DatabasePath string
	Env          map[string]string
	// SecretEnv reads the live env-name to sentinel map for each execution.
	SecretEnv func() map[string]string
	// FileSecrets are delivered through harness files, never automatically exported.
	FileSecrets []string
	// SecretMetadata returns the per-variable secret metadata beside
	// SecretEnv, which says what a sign-in displaces. Nil is none.
	SecretMetadata func() map[string]sandboxconfig.SecretMetadata
	// RawSecrets reads the raw secrets held now, variable to delivery
	// (rawsecrets.Holder.Deliveries), and RawSecretPath the file each is kept
	// in. Nil holds none.
	RawSecrets    func() map[string]string
	RawSecretPath func(name string) string
	// AwaitRawSecrets holds a start until the raw secrets the sandbox was
	// told it holds are in place, within a bound of its own; nil holds none.
	AwaitRawSecrets func(context.Context) error
	Units           UnitManager
	Audit           AuditRecorder
	Logs            LogSink
	// Rex is the box's rex-server, which terminals run in once its feature
	// is ready (ADR 26-12-08-817); nil runs every exec on the shim.
	Rex RexRuntime
	// RexStore keeps what a restore is decided from; nil keeps nothing, and
	// restores nothing.
	RexStore RexRunStore
	// AgentPath is the agent binary a rex run's keeper runs; nil is this
	// process's own.
	AgentPath func() (string, error)
}

func NewManagerWithConfig(cfg ManagerConfig) (*Manager, error) {
	workingRoot := cfg.WorkingRoot
	runtimeDir := cfg.RuntimeDir
	units := cfg.Units
	if strings.TrimSpace(workingRoot) == "" {
		return nil, errors.New("working root is required")
	}
	if strings.TrimSpace(runtimeDir) == "" {
		runtimeDir = "/run/discobox/execs"
	}
	runtimeDir = filepath.Clean(runtimeDir)
	if units == nil {
		units = NewUnitManager(runtimeDir)
	}
	agentPath := cfg.AgentPath
	if agentPath == nil {
		agentPath = os.Executable
	}
	return &Manager{
		// A workdir is a guest path, so it is cleaned and joined with "path"
		// wherever one is handled below; filepath would call "/tmp" relative on
		// a Windows runner and rebase it under the working root.
		workingRoot:    path.Clean(workingRoot),
		defaultWorkdir: strings.TrimSpace(cfg.DefaultWorkdir),
		sourceRoot:     strings.TrimSpace(cfg.SourceRoot),
		defaultUser:    cfg.DefaultUser.Clone(),
		runtimeDir:     runtimeDir,
		databasePath:   strings.TrimSpace(cfg.DatabasePath),
		env:            cloneMap(cfg.Env),
		secretEnv:      cfg.SecretEnv,
		fileSecrets:    append([]string(nil), cfg.FileSecrets...),
		secretMetadata: cfg.SecretMetadata,
		rawSecrets:     cfg.RawSecrets,
		rawSecretPath:  cfg.RawSecretPath,
		awaitRaw:       cfg.AwaitRawSecrets,
		units:          units,
		audit:          cfg.Audit,
		logs:           cfg.Logs,
		rex:            cfg.Rex,
		rexStore:       cfg.RexStore,
		agentPath:      agentPath,
		records:        map[string]*recordLock{},
		rexRetired:     map[string]bool{},
		rexAttached:    map[string]int{},
		rexRuns:        map[string]*rexRun{},
		rexSizes:       map[string][2]uint16{},
		rexStarting:    map[string]chan struct{}{},
		launched:       map[string]bool{},
	}, nil
}

// Environment resolves the common execution environment. Live secret sentinels
// override the base environment; explicit request variables override both.
// File-delivered credentials remain available to file templates only, and a
// variable a sign-in displaces reaches no process, as a sentinel or as a raw
// secret (ADR 26-12-15-359 §3). A
// file-delivered raw secret's variable is the path of its file; an
// env-delivered one's is absent, because its value is put only into the
// started process's environment (rawEnv).
func (m *Manager) Environment(override map[string]string, user *User) map[string]string {
	base := m.env
	if m.secretEnv != nil {
		secrets := m.secretEnv()
		displaced := m.displaced()
		exported := make(map[string]string, len(secrets))
		for name, sentinel := range secrets {
			if !slices.Contains(m.fileSecrets, name) && !slices.Contains(displaced, name) {
				exported[name] = sentinel
			}
		}
		base = MergeEnv(base, exported)
	}
	if files := m.rawSecretsDelivered(sandboxconfig.RawDeliveryFile); len(files) > 0 {
		paths := make(map[string]string, len(files))
		for _, name := range files {
			paths[name] = m.rawSecretPath(name)
		}
		base = MergeEnv(base, paths)
	}
	return EnvWithRuntimeDefaults(MergeEnv(base, override), user)
}

// awaitRawSecrets waits, within its own bound, for the raw secrets the
// sandbox was told it holds, so a process does not start without one its
// document names (ADR 26-10-27-840 §3).
func (m *Manager) awaitRawSecrets(ctx context.Context) error {
	if m.awaitRaw == nil {
		return nil
	}
	return m.awaitRaw(ctx)
}

// displaced is the variables the sign-ins that apply now displace.
func (m *Manager) displaced() []string {
	if m.secretMetadata == nil {
		return nil
	}
	return sandboxconfig.DisplacedVariables(m.secretMetadata())
}

// rawSecretsDelivered is the variables of the raw secrets held now with
// delivery, but for one a sign-in displaces: a raw value there would be
// preferred over the sign-in by the CLI that reads both.
func (m *Manager) rawSecretsDelivered(delivery string) []string {
	if m.rawSecrets == nil || m.rawSecretPath == nil {
		return nil
	}
	displaced := m.displaced()
	var out []string
	for name, held := range m.rawSecrets() {
		if held == delivery && !slices.Contains(displaced, name) {
			out = append(out, name)
		}
	}
	return out
}

// rawEnv is the env-delivered raw secrets a process started with env is
// given, each with the file its value is read from: those env does not set
// otherwise, since a variable a caller named outright is the caller's.
func (m *Manager) rawEnv(env map[string]string) map[string]string {
	names := m.rawSecretsDelivered(sandboxconfig.RawDeliveryEnv)
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]string, len(names))
	for _, name := range names {
		if _, set := env[name]; !set {
			out[name] = m.rawSecretPath(name)
		}
	}
	return out
}

// MergeEnv overlays override on base, returning nil when both are empty. It is
// exported for callers overlaying explicit environment variables.
func MergeEnv(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	out := make(map[string]string, len(base)+len(override))
	for key, value := range base {
		out[key] = value
	}
	for key, value := range override {
		out[key] = value
	}
	return out
}

// EnvWithRuntimeDefaults fills TERM and USER/LOGNAME/HOME into env without
// overriding existing entries, and resolves sandboxconfig.LocalSubnetsToken
// (pool-agent cannot know the sandbox's own directly-connected networks, so it
// leaves this placeholder in NO_PROXY for the sandbox side to fill in). Image
// env defaults are not applied here: pool-agent's Effective() call
// already merges them into the sandbox's effective Env (ADR 0012 §2), so env
// already carries them. Exported for the terminal layer.
//
// The token is resolved here, at exec time, rather than once when sandbox.json
// is loaded: this is the same reasoning runcca.proxyEnv uses for a nested
// container's env, and it holds just as well for an exec's — the nested-Docker
// bridge and any user-created networks appear only after boot, so an exec
// started later must see them too.
//
// It returns a new map and never writes to the one it was given: callers pass
// the manager's and the terminal service's own base environment, which
// concurrent execs read at the same time.
func EnvWithRuntimeDefaults(base map[string]string, user *User) map[string]string {
	env := make(map[string]string, len(base)+8)
	for key, value := range base {
		env[key] = value
	}
	// The image's env may still carry %HOME%: the pool agent expands it only
	// when the request stated a home outright, because the account otherwise
	// lives in the image and only the sandbox can look it up. Expanding it there
	// against a blank would turn "$HOME/.config" into "/.config" -- a real path
	// pointing at the wrong place. It is deferred here for the same reason
	// %LOCAL_SUBNETS% is (ADR 0033 §5).
	home := ""
	if user != nil {
		home = strings.TrimSpace(user.HomeDirectory)
	}
	if home == "" {
		home = strings.TrimSpace(env["HOME"])
	}
	if home == "" {
		// Nobody was named, so the exec inherits this process's identity (ADR
		// 0025 §5) — which is still an identity, and its account still has a
		// home. Saying nothing about *who* to run as does not mean knowing
		// nothing about where home is, and a sandbox the server creates for
		// itself names no user: a configure sandbox reached here with %HOME%
		// unexpanded in PATH and no HOME to install a harness's files into.
		if resolved, err := runuser.Resolve(runuser.Layers{Image: runuser.Current()}, sandboxuser.FieldHome); err == nil {
			home = strings.TrimSpace(resolved.HomeDirectory)
		}
	}
	for key, value := range env {
		value = sandboxconfig.ResolveLocalSubnetsToken(value, nestedbridge.LocalSubnets())
		if home != "" {
			value = strings.ReplaceAll(value, harness.HomeToken, home)
		}
		env[key] = value
	}
	if _, ok := env["TERM"]; !ok {
		env["TERM"] = defaultTerm
	}
	// Point the credential CLI at the sandbox's loopback endpoint. It is
	// advertised unconditionally: the value is a well-known default rather than
	// a capability, and a sandbox with no proxy material simply refuses the
	// connection, which is a clearer failure than an unset variable.
	if _, ok := env[agentcreds.URLEnv]; !ok {
		env[agentcreds.URLEnv] = agentcreds.DefaultBaseURL
	}
	if user != nil {
		if name := strings.TrimSpace(user.Name); name != "" {
			if _, ok := env["USER"]; !ok {
				env["USER"] = name
			}
			if _, ok := env["LOGNAME"]; !ok {
				env["LOGNAME"] = name
			}
		}
	}
	// Whatever home resolved to, from any layer: an exec that knows where home
	// is must say so, or every client that reads HOME rather than passwd —
	// which is most of them — disagrees with the workdir this same value
	// expanded `~` against.
	if home != "" {
		if _, ok := env["HOME"]; !ok {
			env["HOME"] = home
		}
	}
	return env
}

// Create makes an exec for caller, who is recorded as having created it. Its
// command runs once the exec is started.
func (m *Manager) Create(ctx context.Context, caller execcaller.Caller, req CreateRequest) (Exec, error) {
	// Resolve before anything reads the identity, so the shell, the env
	// defaults, and the persisted record all describe one fully-known user.
	user, err := m.ResolveUser(req)
	if err != nil {
		return Exec{}, err
	}
	if err := m.awaitRawSecrets(ctx); err != nil {
		return Exec{}, err
	}
	env := m.Environment(req.Env, user)
	// The workdir is resolved after the run user and env, because `~` expands
	// against the home directory of the identity the exec actually runs as.
	workdir, err := m.resolveWorkdir(req.Workdir, HomeDir(user, env))
	if err != nil {
		return Exec{}, err
	}
	// The shell is resolved against the run user and env the exec will actually
	// have, so it is the shell of the identity the process runs as.
	command, err := resolveCommand(req, user, env)
	if err != nil {
		return Exec{}, err
	}
	id := strings.TrimSpace(req.ID)
	if id == "" {
		var err error
		if id, err = NewID(); err != nil {
			return Exec{}, err
		}
	}
	unit := "discobox-exec-" + id
	socketPath := m.socketPath(id)
	runtimePath := m.runtimePath(id)
	runtime := m.placeRun(ctx, req.TTY, user)
	now := time.Now().UTC()
	exec := Exec{
		ID:             id,
		Status:         StatusStarting,
		Command:        command,
		StartupCommand: append([]string{}, req.StartupCommand...),
		HarnessRunner:  req.HarnessRunner,
		Workdir:        workdir,
		Env:            cloneMap(env),
		User:           user.Clone(),
		TTY:            req.TTY,
		Unit:           unit,
		Runtime:        runtime,
		Kept:           runtime == RuntimeRex,
		CreatedAt:      now,
		Metadata:       cloneMap(req.Metadata),
		Caller:         caller,
		SocketPath:     socketPath,
		RuntimePath:    runtimePath,
	}
	// The first write of a new exec is the one write a deletion does not
	// refuse: the id may be one a deleted exec had, and this is a new exec.
	m.claimLaunch(exec)
	record := m.lockRecord(id)
	record.deleted = false
	err = writeRuntime(runtimePath, exec)
	record.Unlock()
	if err != nil {
		return Exec{}, err
	}
	// Persist the immutable identity/metadata durably before the shim starts, so
	// it is never lost to a metadata-less shim runtime write or a reboot.
	_ = m.saveRecord(ctx, exec)
	_ = m.recordEvent(ctx, exec, caller, "exec.created", "created", map[string]any{
		"unit":    unit,
		"workdir": workdir,
		"command": exec.Command,
		"tty":     req.TTY,
		"user":    user,
		"runtime": runtime,
	})
	if runtime == RuntimeRex {
		// Nothing runs on rex before Start: the block, its launcher and the
		// program all start there.
		m.holdLaunchSize(id, req.Rows, req.Cols)
		_ = m.recordEvent(ctx, exec, noCaller, "exec.prepared", "prepared", map[string]any{"unit": unit, "runtime": runtime})
		return exec, nil
	}
	result, err := m.units.Start(ctx, StartRequest{
		ID:             id,
		Unit:           unit,
		Command:        exec.Command,
		StartupCommand: exec.StartupCommand,
		Workdir:        workdir,
		User:           user.Clone(),
		TTY:            req.TTY,
		Metadata:       cloneMap(req.Metadata),
		SocketPath:     socketPath,
		RuntimePath:    runtimePath,
		DatabasePath:   m.databasePath,
		Rows:           req.Rows,
		Cols:           req.Cols,
		RawEnv:         m.rawEnv(env),
	})
	current := exec
	if err != nil {
		current.Status = StatusFailed
		current.Error = err.Error()
		exitedAt := time.Now().UTC()
		current.ExitedAt = &exitedAt
		_ = m.writeRecord(ctx, current)
		_ = m.recordEvent(ctx, current, noCaller, "exec.start.failed", "start failed ("+err.Error()+")", map[string]any{"error": err.Error()})
		return current, err
	}
	if result.Unit != "" {
		current.Unit = result.Unit
	}
	// The unit can fail before Start returns, and the reconcile records it and
	// releases the unit. That end is not written back to starting.
	record = m.lockRecord(id)
	if latest, ok := m.readRuntime(id); ok && latest.Status.Ended() {
		record.Unlock()
		return cloneExec(latest), nil
	}
	if !record.deleted {
		if err := writeRuntime(current.RuntimePath, current); err == nil {
			_ = m.observe(ctx, current)
		}
	}
	record.Unlock()
	_ = m.recordEvent(ctx, current, noCaller, "exec.prepared", "prepared", map[string]any{"unit": current.Unit})
	return current, nil
}

// List returns every exec the sandbox knows: those of this boot, from their
// runtime files, each refreshed against its unit and shim, and those a reboot
// left only a durable record of. ctx bounds the questions it asks of systemd
// and the shims, so a caller that gives up stops them.
//
// What it costs grows with what is running, not with the box's history: a
// durable record that is settled is the last word on its run (settled), so it
// is listed as it is, and observing an exec that has not changed writes
// nothing.
func (m *Manager) List(ctx context.Context) []Exec {
	records := m.loadRecords(ctx)
	execs := m.runtimeExecs()
	seen := make(map[string]bool, len(execs))
	byUnit := m.unitsByName(ctx)
	for i := range execs {
		execs[i] = m.refreshExecWithUnit(ctx, execs[i], true, lookupUnit(byUnit, observedUnit(execs[i])))
		execs[i].CurrentBoot = true
	}
	for i := range execs {
		seen[execs[i].ID] = true
		if record, ok := records[execs[i].ID]; ok {
			execs[i] = hydrateMetadata(execs[i], record)
		}
	}
	// Surface execs whose tmpfs runtime files are gone (e.g. after a reboot)
	// from their durable records, so history is not lost.
	for id, record := range records {
		switch {
		case seen[id]:
		case settled(record):
			execs = append(execs, m.withRuntimePaths(record))
		default:
			execs = append(execs, m.refreshExecWithUnit(ctx, m.withRuntimePaths(record), false, lookupUnit(byUnit, observedUnit(record))))
		}
	}
	sort.Slice(execs, func(i, j int) bool {
		return execs[i].CreatedAt.Before(execs[j].CreatedAt)
	})
	return execs
}

// Live returns the execs with what each one's program shows now — its title,
// when its screen last changed, and the status it reports — read from where
// that lives while the exec runs: its shim, asked over the shim's socket, or
// the agent's own state of a rex run. An exec that is not running, or whose
// shim does not answer, is returned as given.
//
// It is List's live half alone: it records nothing, asks systemd nothing and
// starts no process, so a watcher may call it on a short tick to see what no
// notification announces. A shim pushes none of these, and a rex run's
// change is signaled on every write of output.
func (m *Manager) Live(ctx context.Context, list []Exec) []Exec {
	out := make([]Exec, len(list))
	for i, exec := range list {
		out[i] = exec
		if exec.Status != StatusStarting && exec.Status != StatusRunning {
			continue
		}
		var live Exec
		if exec.onRex() {
			live = m.rexLive(exec)
		} else if _, err := os.Stat(exec.SocketPath); err != nil {
			// No socket file is no shim to ask, as refreshExecWithUnit has it.
			continue
		} else if status, err := shimproxy.StatusJSON[Exec](ctx, exec.SocketPath); err == nil {
			live = status
		} else {
			continue
		}
		out[i].Title = live.Title
		out[i].ScreenChangedAt = live.ScreenChangedAt
		out[i].ProgramStatus = live.ProgramStatus
	}
	return out
}

// Sweep reconciles every known exec against systemd in one pass. It runs once
// at startup, to take in whatever happened while no watcher was listening, and
// again on each tick of the degraded fallback when no subscription could be
// established (ADR 0115 §3).
//
// It sweeps the durable records as well as the runtime files, because the case
// it exists for is the one the runtime files cannot show: the runtime directory
// is tmpfs, so a reboot does not leave files behind for units that no longer
// exist — it wipes them, and the durable record is all that is left of an exec
// that was running when the sandbox went down. Reconciling only what the tmpfs
// still holds would sweep every exec except the ones a reboot stranded.
//
// It is not a poll. Nothing schedules it while notifications are arriving.
func (m *Manager) Sweep(ctx context.Context) {
	// The records are read before the runtime files are listed, as List reads
	// them. A new exec writes its runtime file before its record, so one
	// created during the sweep is never taken for one a reboot left with a
	// record only, and judged lost before its unit has started.
	records := m.loadRecords(ctx)
	byUnit := m.unitsByName(ctx)
	seen := make(map[string]bool)
	for _, exec := range m.runtimeExecs() {
		seen[exec.ID] = true
		_ = m.refreshExecWithUnit(ctx, exec, true, lookupUnit(byUnit, observedUnit(exec)))
	}
	for id, record := range records {
		if seen[id] || settled(record) {
			continue
		}
		_ = m.refreshExecWithUnit(ctx, m.withRuntimePaths(record), false, lookupUnit(byUnit, observedUnit(record)))
	}
}

// WatchUnits subscribes to unit changes through the unit manager. It is how
// the watcher reaches the notification seam without holding the unit manager
// itself.
func (m *Manager) WatchUnits(ctx context.Context) (<-chan string, error) {
	return m.units.Watch(ctx)
}

// ObserveRuntime reconciles the one exec whose runtime file just changed. The
// shim writes that file when its command exits (see shimRuntime.wait), so this
// is the notification that carries an ordinary exit — and the exit status it
// carries is the shim's, which is the only accurate one: systemd collects a
// transient unit as it dies, so the unit's own ExecMainStatus is gone by the
// time anything can read it.
func (m *Manager) ObserveRuntime(ctx context.Context, id string) {
	exec, ok := m.readRuntime(id)
	if !ok {
		return
	}
	_ = m.refreshExec(ctx, m.withRuntimePaths(exec), true)
}

// ObserveUnit reconciles the exec behind a unit systemd reported a change for.
// It is what catches an end the shim could not write — killed, out of memory,
// or a unit stopped from outside — and demotes the exec to lost.
func (m *Manager) ObserveUnit(ctx context.Context, unit string) {
	id := ExecIDFromUnit(unit)
	if id == "" {
		return
	}
	if exec, ok := m.readRuntime(id); ok {
		_ = m.refreshExec(ctx, m.withRuntimePaths(exec), true)
		return
	}
	// A caller-supplied exec id can be spelled in ways the unit name cannot be
	// taken apart again. Finding the exec by its recorded unit is exact, and
	// only a name that did not resolve pays for it.
	want := unitBaseName(unit)
	for _, exec := range m.runtimeExecs() {
		if unitBaseName(exec.Unit) == want {
			_ = m.refreshExec(ctx, exec, true)
			return
		}
	}
}

// IsExecUnit reports whether a unit name, with or without its ".service", is
// an exec's: every generation of every exec's unit is named
// "discobox-exec-<id>[-gN]".
func IsExecUnit(name string) bool {
	return strings.HasPrefix(name, "discobox-exec-")
}

// UnitSlice is the control group slice an exec's unit runs in, relative to
// the box's cgroup root: systemd's own for a system unit, since no Slice= is
// set (unitProperties), which is the box's capped workload (ADR 26-12-12-200
// §1). An exec's unit never names another slice.
const UnitSlice = workload.Slice

// ExecIDFromUnit recovers an exec id from its unit name, including the "-gN"
// suffix a relaunched exec's unit carries (ADR 0038 §2).
func ExecIDFromUnit(unit string) string {
	id, ok := strings.CutPrefix(unitBaseName(unit), "discobox-exec-")
	if !ok {
		return ""
	}
	if base, generation, found := strings.Cut(id, "-g"); found {
		if _, err := strconv.Atoi(generation); err == nil && base != "" {
			return base
		}
	}
	return id
}

// unitsByName reads every exec unit systemd knows about in one call, keyed by
// bare unit name. A failure reports nothing rather than an error: each exec is
// then refreshed against its own unit, which is the slower path, not a wrong
// one.
func (m *Manager) unitsByName(ctx context.Context) map[string]UnitStatus {
	units, err := m.units.List(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]UnitStatus, len(units))
	for _, unit := range units {
		out[unitBaseName(unit.Unit)] = unit
	}
	return out
}

func lookupUnit(byName map[string]UnitStatus, unit string) *UnitStatus {
	if byName == nil {
		return nil
	}
	if status, ok := byName[unitBaseName(unit)]; ok {
		return &status
	}
	return nil
}

// Get returns one exec, refreshed against its unit and shim as List refreshes
// each. ctx bounds those questions.
func (m *Manager) Get(ctx context.Context, id string) (Exec, bool) {
	record, hasRecord := m.loadRecord(ctx, id)
	exec, ok := m.readRuntime(id)
	if !ok {
		// The tmpfs runtime file is gone (e.g. after a reboot); fall back to the
		// durable record so metadata and history survive. Reconcile it against
		// the unit manager before returning it: the last durable observation may
		// still say starting/running even though its runtime and unit are gone.
		if hasRecord {
			return cloneExec(m.refreshExec(ctx, m.withRuntimePaths(record), false)), true
		}
		return Exec{}, false
	}
	exec = m.refreshExec(ctx, exec, true)
	exec.CurrentBoot = true
	if hasRecord {
		exec = hydrateMetadata(exec, record)
	}
	return cloneExec(exec), true
}

// ProgramStatus reads the shim's effective OSC 7501 report without falling back
// to persisted observations on failure. Callers deciding whether it is safe to
// sleep must distinguish no report from a shim that could not be read.
func (m *Manager) ProgramStatus(ctx context.Context, id string) (*programstatus.Status, error) {
	e, ok := m.Get(ctx, id)
	if !ok {
		return nil, ErrNotFound
	}
	if e.Status != StatusRunning && e.Status != StatusStarting {
		return nil, nil
	}
	if e.onRex() {
		// Read live, as the shim's is: Get overlays it.
		return e.ProgramStatus, nil
	}
	status, err := shimproxy.StatusJSON[Exec](ctx, e.SocketPath)
	if err != nil {
		return nil, err
	}
	return status.ProgramStatus, nil
}

func (m *Manager) Logs(ctx context.Context, id string) ([]LogEntry, error) {
	if _, ok := m.Get(ctx, id); !ok {
		return nil, ErrNotFound
	}
	return ReadExecLog(ctx, m.logs, id)
}

// Delete stops the exec's unit, removes its runtime and socket files, and
// deletes its durable record and transcript. It is used for long-lived execs
// (such as harness terminals) that outlive a single command and must be
// explicitly torn down. Its lifecycle events are kept: they are history, and go
// when they are old (Prune).
//
// The durable record is the one removal that can fail and must be reported,
// so it is removed before anything that would make the exec look gone: a
// failure leaves an exec whose unit was stopped and whose record is whole,
// which reads as ended, relaunches like any ended exec, and deletes on retry.
// It is removed under the record lock, together with marking the deletion and
// removing the runtime file, so no status write in flight lands after it.
func (m *Manager) Delete(ctx context.Context, caller execcaller.Caller, id string) error {
	exec, ok := m.Get(ctx, id)
	if !ok {
		return ErrNotFound
	}
	if err := m.release(ctx, exec); err != nil {
		return err
	}
	_ = m.recordEvent(ctx, exec, caller, "exec.stop.requested", "stop requested", map[string]any{"unit": exec.Unit})
	record := m.lockRecord(id)
	err := m.discard(ctx, record, exec)
	record.Unlock()
	if err != nil {
		return fmt.Errorf("delete exec %s record: %w", id, err)
	}
	if m.logs != nil {
		_ = m.logs.DeleteExecLog(ctx, id)
	}
	_ = m.recordEvent(ctx, exec, caller, "exec.deleted", "deleted", map[string]any{"unit": exec.Unit})
	return nil
}

// Stop ends an exec's current run and keeps its record: the unit is stopped,
// the shim's socket is removed so an attach reports the session gone rather
// than dialing a dead one, and the record is marked stopped.
//
// It is the counterpart of Relaunch and the opposite of Delete: Delete also
// discards the record and the transcript, which is teardown, while this leaves
// an exec that can be started again under the same id (ADR 0038).
//
// The status is written here rather than left to a sweep, which would find the
// unit unloaded and call the exec lost — true of a unit that vanished
// underneath a live exec, and wrong for one that was asked to stop.
func (m *Manager) Stop(ctx context.Context, caller execcaller.Caller, id string) (Exec, error) {
	exec, ok := m.Get(ctx, id)
	if !ok {
		return Exec{}, ErrNotFound
	}
	var (
		record  *recordLock
		current Exec
	)
	for {
		if err := m.units.Stop(ctx, unitName(exec)); err != nil {
			return Exec{}, err
		}
		_ = m.recordEvent(ctx, exec, caller, "exec.stop.requested", "stop requested", map[string]any{"unit": exec.Unit})
		// The stop is written over the record as it is now, not as it was
		// read: a rex start in flight may have recorded its run, and its
		// block, while the scope was being stopped, and that block is the
		// stop's to close.
		record = m.lockRecord(id)
		if record.deleted {
			record.Unlock()
			return Exec{}, ErrNotFound
		}
		current, ok = m.readRuntime(id)
		if !ok {
			current = exec
		}
		if current.Unit == exec.Unit {
			break
		}
		// A relaunch put the exec in another unit while the old one was
		// being stopped. Marking it stopped now would leave that unit's
		// command running under a stopped record, so it is stopped too.
		record.Unlock()
		exec = current
	}
	current = m.withRuntimePaths(current)
	_ = os.Remove(current.SocketPath)
	current.Status = StatusExited
	current.Stopped = true
	current.PID = 0
	current.Error = ""
	if current.ExitedAt == nil {
		exitedAt := time.Now().UTC()
		current.ExitedAt = &exitedAt
	}
	current.AttacherCount = 0
	current.ScreenChangedAt = nil
	current.ProgramStatus = nil
	current.LastAccessedAt = nil
	if err := writeRuntime(current.RuntimePath, current); err != nil {
		record.Unlock()
		return Exec{}, err
	}
	_ = m.observe(ctx, current)
	record.Unlock()
	m.endRexRun(ctx, current, RexStopped)
	m.retireRex(ctx, current, 0)
	_ = m.recordEvent(ctx, current, caller, "exec.stopped", "stopped", map[string]any{"unit": current.Unit})
	return cloneExec(current), nil
}

// Start runs a prepared exec's command for caller. A run already started is
// answered as it is, and stays the caller's that started it.
func (m *Manager) Start(ctx context.Context, caller execcaller.Caller, id string) (Exec, error) {
	if err := m.AwaitRestore(ctx, id); err != nil {
		return Exec{}, err
	}
	exec, ok := m.readRuntime(id)
	if !ok {
		return Exec{}, ErrNotFound
	}
	if exec.Status != StatusStarting {
		// Nothing will ask how this unit ended, so it need not be held.
		_ = m.units.Release(context.WithoutCancel(ctx), unitName(exec))
		return cloneExec(exec), nil
	}
	// From here the run is this agent's, whoever wrote its record: it must not
	// be ended as one left behind while it is being started.
	m.claimLaunch(exec)
	if exec.onRex() {
		if m.rex == nil {
			return m.rexStartFailed(ctx, exec, errors.New("rex-server is not available to this agent"))
		}
		return m.startRexOnce(ctx, caller, exec)
	}
	started, err := m.startShim(ctx, exec)
	if err != nil {
		// The answer can be lost after the shim has started the command. Its
		// own record says so, and must not be replaced by a failure that reads
		// as a run that never was (Exec.NeverRan).
		if latest, ok := m.readRuntime(exec.ID); ok && latest.Unit == exec.Unit && latest.StartedAt != nil {
			_ = m.units.Release(context.WithoutCancel(ctx), unitName(exec))
			slog.WarnContext(ctx, "exec started, but its shim's answer was lost", "exec", exec.ID, "unit", exec.Unit, "error", err)
			_ = m.observe(ctx, latest)
			_ = m.recordEvent(ctx, latest, caller, "exec.started", "started", map[string]any{"unit": latest.Unit, "pid": latest.PID})
			return cloneExec(latest), nil
		}
		err = m.startFailure(context.WithoutCancel(ctx), exec, err)
	}
	// Answered or given up on, so the unit may be collected. A release that
	// fails leaves it loaded until the agent's connection ends, and changes
	// nothing about the run.
	_ = m.units.Release(context.WithoutCancel(ctx), unitName(exec))
	if err != nil {
		exec.Status = StatusFailed
		exec.Error = err.Error()
		exitedAt := time.Now().UTC()
		exec.ExitedAt = &exitedAt
		recorded := m.writeStartAnswer(ctx, exec)
		// The reconcile logs and records a dead shim it finds first. Every
		// other failure, a shim's own included, is recorded only here.
		if recorded.Error == exec.Error || !strings.HasPrefix(recorded.Error, shimEndedText) {
			slog.ErrorContext(ctx, "start exec", "exec", exec.ID, "unit", exec.Unit, "error", err)
			_ = m.recordEvent(ctx, exec, noCaller, "exec.start.failed", "start failed ("+err.Error()+")", map[string]any{"error": err.Error()})
		}
		return cloneExec(recorded), err
	}
	current := mergeExecStatus(exec, started)
	recorded := m.writeStartAnswer(ctx, current)
	if current.StartedAt == nil && current.ExitedAt != nil {
		// The shim ended it without running anything: its command could not
		// be run, which the exec reports as that command's exit (#1542).
		slog.WarnContext(ctx, "exec could not be run", "exec", current.ID, "unit", current.Unit, "error", current.Error)
		details := map[string]any{"unit": current.Unit, "error": current.Error}
		if current.ExitCode != nil {
			details["exitCode"] = *current.ExitCode
		}
		_ = m.recordEvent(ctx, current, noCaller, "exec.start.failed", "start failed ("+current.Error+")", details)
		return cloneExec(recorded), nil
	}
	_ = m.recordEvent(ctx, current, caller, "exec.started", "started", map[string]any{"unit": current.Unit, "pid": current.PID})
	return cloneExec(recorded), nil
}

// shimListenLimit is how long a start waits for a shim whose unit is alive to
// listen. A loaded box can take longer than one dial's timeout.
const shimListenLimit = 30 * time.Second

// startShim asks the exec's shim to start, dialing again while the shim is not
// listening yet and its unit is still alive.
func (m *Manager) startShim(ctx context.Context, exec Exec) (Exec, error) {
	deadline := time.Now().Add(shimListenLimit)
	for {
		started, err := shimproxy.StartJSON[Exec](ctx, exec.SocketPath)
		var unreached *shimproxy.UnreachedError
		if !errors.As(err, &unreached) || ctx.Err() != nil || !time.Now().Before(deadline) {
			return started, err
		}
		if unit, statusErr := m.units.Status(ctx, unitName(exec)); statusErr != nil || !unit.Active {
			return started, err
		}
	}
}

// startFailure says why a shim did not answer a start: what became of its unit,
// when the unit has ended, ahead of err, which is only that its socket could
// not be reached. A shim that dies before it listens (in the dynamic loader,
// say) can record nothing itself.
func (m *Manager) startFailure(ctx context.Context, exec Exec, err error) error {
	// An end already on record is the shim's own or the reconcile's, which
	// released the unit: there is nothing left to ask it. The shim's own is
	// what err already says.
	if latest, ok := m.readRuntime(exec.ID); ok && latest.Unit == exec.Unit && latest.Status.Ended() {
		if strings.HasPrefix(latest.Error, shimEndedText) {
			return fmt.Errorf("%s: %w", latest.Error, err)
		}
		return err
	}
	unit, statusErr := m.units.Status(ctx, unitName(exec))
	if statusErr != nil || !unit.Loaded {
		return err
	}
	if unit.Active {
		// A shim given up on before it listened is stopped: one that came up
		// later would write starting over the failure recorded here.
		var unreached *shimproxy.UnreachedError
		if !errors.As(err, &unreached) {
			return err
		}
		if stopErr := m.units.Stop(ctx, unitName(exec)); stopErr != nil {
			return errors.Join(err, fmt.Errorf("stop the shim that did not listen: %w", stopErr))
		}
		return fmt.Errorf("the exec's shim did not listen in time and was stopped: %w", err)
	}
	return fmt.Errorf("%s: %w", shimEnded(unit), err)
}

// shimEndedText opens what is recorded of a shim that never answered.
const shimEndedText = "the exec's shim ended before it answered"

// shimEnded says what became of the unit of a shim that never answered.
func shimEnded(unit UnitStatus) string {
	var code int64
	if unit.ExitCode != nil {
		code = *unit.ExitCode
	}
	return fmt.Sprintf("%s (result %s, status %d)", shimEndedText, cmp.Or(unit.Error, "success"), code)
}

// writeStartAnswer records what a shim's answer to a start says became of the
// run, and returns the record as it then stands. The shim writes the record
// itself while it answers, and a stop can land meanwhile, so a run the record
// already says has ended, or has moved to another unit, is left as it is:
// writing the answer back over it would lose the exit.
func (m *Manager) writeStartAnswer(ctx context.Context, answer Exec) Exec {
	record := m.lockRecord(answer.ID)
	defer record.Unlock()
	if record.deleted {
		return answer
	}
	if latest, ok := m.readRuntime(answer.ID); ok && (latest.Unit != answer.Unit || latest.Status.Ended()) {
		_ = m.observe(ctx, latest)
		return latest
	}
	if err := writeRuntime(answer.RuntimePath, answer); err == nil {
		_ = m.observe(ctx, answer)
	}
	return answer
}

// RelaunchRequest carries the per-run inputs for reviving an existing exec
// record under a new transient-unit generation (ADR 0038). Identity fields —
// id, command, workdir, TTY, metadata — come from the record; env and user are
// supplied fresh by the caller because they are not persisted durably and are
// deliberately re-resolved per run (e.g. live secret sentinels, ADR 0012 §3).
type RelaunchRequest struct {
	ID             string
	Env            map[string]string
	User           *User
	StartupCommand []string
	HarnessRunner  bool
	Rows           uint16
	Cols           uint16
}

// Relaunch revives an ended exec record in place: same exec id, socket, and
// runtime paths, a fresh transient unit generation. The exec id is the durable
// identity a terminal keeps across runs (ADR 0038); Relaunch itself stays a
// generic exec primitive — what command a revived terminal resumes with is the
// terminal layer's business, carried here as StartupCommand like any other.
// A record that is still starting or running is returned untouched.
// The run is caller's; the record keeps the caller that created the exec.
func (m *Manager) Relaunch(ctx context.Context, caller execcaller.Caller, req RelaunchRequest) (Exec, error) {
	if err := m.AwaitRestore(ctx, req.ID); err != nil {
		return Exec{}, err
	}
	exec, ok := m.Get(ctx, req.ID)
	if !ok {
		return Exec{}, ErrNotFound
	}
	if !exec.Status.Ended() {
		return cloneExec(exec), nil
	}
	if len(exec.Command) == 0 {
		return Exec{}, fmt.Errorf("exec %s has no recorded command to relaunch", req.ID)
	}
	user, err := m.ResolveUser(CreateRequest{User: req.User})
	if err != nil {
		return Exec{}, err
	}
	if err := m.awaitRawSecrets(ctx); err != nil {
		return Exec{}, err
	}
	env := m.Environment(req.Env, user)
	// Fence the previous run: the shim outlives its command to serve replay,
	// and it holds the socket path the new generation must bind. Only an ended
	// run is ever fenced — the status switch above returns live ones untouched.
	if err := m.stopRun(ctx, exec); err != nil {
		return Exec{}, err
	}
	if exec.onRex() && m.rex != nil {
		m.rex.CloseBlock(unitName(exec), exec.BlockID, 0)
		m.forgetRexRun(exec)
	}
	_ = os.Remove(exec.SocketPath)
	runtime := m.placeRun(ctx, exec.TTY, user)
	current := m.nextRun(exec, env, user, runtime)
	current.StartupCommand = append([]string{}, req.StartupCommand...)
	current.HarnessRunner = req.HarnessRunner
	m.claimLaunch(current)
	if err := m.writeRecord(ctx, current); err != nil {
		return Exec{}, err
	}
	_ = m.recordEvent(ctx, current, caller, "exec.relaunched", "relaunched", map[string]any{
		"unit":    current.Unit,
		"command": current.Command,
		"runtime": runtime,
	})
	if runtime == RuntimeRex {
		m.holdLaunchSize(current.ID, req.Rows, req.Cols)
		_ = m.recordEvent(ctx, current, noCaller, "exec.prepared", "prepared", map[string]any{"unit": current.Unit, "runtime": runtime})
		return cloneExec(current), nil
	}
	result, err := m.units.Start(ctx, StartRequest{
		ID:             current.ID,
		Unit:           current.Unit,
		Command:        current.Command,
		StartupCommand: current.StartupCommand,
		Workdir:        current.Workdir,
		User:           user.Clone(),
		TTY:            current.TTY,
		Metadata:       cloneMap(current.Metadata),
		SocketPath:     current.SocketPath,
		RuntimePath:    current.RuntimePath,
		DatabasePath:   m.databasePath,
		Rows:           req.Rows,
		Cols:           req.Cols,
		RawEnv:         m.rawEnv(env),
	})
	// The record may have moved on while the unit was starting, and what
	// moved it stands. A delete, a stop, or another relaunch leaves the unit
	// this relaunch started no run's, so it is stopped too; a start that
	// already ran the program in it is the run's.
	record := m.lockRecord(current.ID)
	latest, ok := m.readRuntime(current.ID)
	switch {
	case record.deleted || !ok:
		record.Unlock()
		if err == nil {
			_ = m.units.Stop(context.WithoutCancel(ctx), unitName(current))
		}
		return Exec{}, ErrNotFound
	case latest.Unit != current.Unit || latest.Stopped:
		record.Unlock()
		if err == nil {
			_ = m.units.Stop(context.WithoutCancel(ctx), unitName(current))
		}
		return cloneExec(latest), nil
	case latest.Status != StatusStarting:
		record.Unlock()
		return cloneExec(latest), nil
	}
	if err != nil {
		current.Status = StatusFailed
		current.Error = err.Error()
		exitedAt := time.Now().UTC()
		current.ExitedAt = &exitedAt
		_ = writeRuntime(current.RuntimePath, current)
		_ = m.observe(ctx, current)
		record.Unlock()
		_ = m.recordEvent(ctx, current, noCaller, "exec.start.failed", "start failed ("+err.Error()+")", map[string]any{"error": err.Error()})
		return current, err
	}
	if result.Unit != "" {
		current.Unit = result.Unit
	}
	_ = writeRuntime(current.RuntimePath, current)
	_ = m.observe(ctx, current)
	record.Unlock()
	_ = m.recordEvent(ctx, current, noCaller, "exec.prepared", "prepared", map[string]any{"unit": current.Unit})
	return cloneExec(current), nil
}

// nextUnitGeneration names the transient unit for an exec's next run. Every
// run gets its own unit (ADR 0038 §2): systemd retains transient-unit state
// after exit, so reusing a name would need a reset-failed dance and would make
// the audit trail's unit references ambiguous across runs. The first run is
// the bare "discobox-exec-<id>" (see Create); revives append -g2, -g3, …,
// which the "discobox-exec-*" listing glob still matches.
func nextUnitGeneration(id, current string) string {
	base := "discobox-exec-" + id
	generation := 2
	// Records written before unit names were stored bare carry the ".service"
	// suffix, and so does any exec whose last refresh went through the unloaded
	// branch, which never reaches applyUnitStatus. Parsing the bare name is what
	// keeps those from reusing generation 2's unit name on every relaunch.
	if suffix, ok := strings.CutPrefix(unitBaseName(current), base+"-g"); ok {
		if n, err := strconv.Atoi(suffix); err == nil && n >= generation {
			generation = n + 1
		}
	}
	return base + "-g" + strconv.Itoa(generation)
}

// release ends an exec's run and lets go of what it holds outside its record
// and files: its unit and a kept run's keeper, its rex run, and its block.
// Delete and the prune both remove an exec through it, then through discard,
// so neither leaves behind what the other cleans up.
func (m *Manager) release(ctx context.Context, exec Exec) error {
	if err := m.stopRun(ctx, exec); err != nil {
		return err
	}
	if err := m.deleteRexRun(ctx, exec); err != nil {
		return err
	}
	if exec.onRex() && m.rex != nil {
		m.rex.CloseBlock(unitName(exec), exec.BlockID, 0)
		m.forgetRexRun(exec)
	}
	return nil
}

// deleteRexRun removes an exec's rex run, which restore would otherwise list
// at every start of the agent.
func (m *Manager) deleteRexRun(ctx context.Context, exec Exec) error {
	if m.rexStore == nil || !exec.onRex() {
		return nil
	}
	if err := m.rexStore.DeleteRexRun(ctx, exec.ID); err != nil {
		return fmt.Errorf("delete exec %s rex run: %w", exec.ID, err)
	}
	return nil
}

// forgetRexRun drops what the attaches to a run share, for a run that will
// not be attached to again.
func (m *Manager) forgetRexRun(exec Exec) {
	m.recordsMu.Lock()
	delete(m.rexRuns, unitBaseName(exec.Unit))
	m.recordsMu.Unlock()
}

// nextRun is exec's record as its next run starts: a fresh unit generation,
// with nothing of the last run's.
func (m *Manager) nextRun(exec Exec, env map[string]string, user *User, runtime Runtime) Exec {
	current := m.withRuntimePaths(exec)
	if exec.HasRun() {
		current.Ran = true
	}
	current.Status = StatusStarting
	current.Runtime = runtime
	current.Kept = runtime == RuntimeRex
	current.BlockID = ""
	current.Stopped = false
	current.Env = cloneMap(env)
	current.User = user.Clone()
	current.Unit = nextUnitGeneration(exec.ID, exec.Unit)
	current.PID = 0
	current.ProcessIdentity = ""
	current.ExitCode = nil
	current.Error = ""
	current.StartedAt = nil
	current.ExitedAt = nil
	current.AttacherCount = 0
	current.Title = ""
	current.ScreenChangedAt = nil
	current.ProgramStatus = nil
	current.LastAccessedAt = nil
	return current
}

// Attach serves caller's websocket attach to an exec. left is called once, when the
// client has gone, and releases what was held for it. That can be well before
// Attach returns: input typed into a program that is not reading it is waited
// for after its client has left.
func (m *Manager) Attach(ctx context.Context, caller execcaller.Caller, w http.ResponseWriter, r *http.Request, id string, replay bool, left func()) error {
	left = sync.OnceFunc(left)
	defer left()
	exec, ok := m.Get(ctx, id)
	if !ok {
		return ErrNotFound
	}
	// A terminal rex is restoring is attached to as what the restore left.
	if exec.onRex() {
		if err := m.AwaitRestore(ctx, id); err != nil {
			return err
		}
		if exec, ok = m.Get(ctx, id); !ok {
			return ErrNotFound
		}
	}
	if err := checkAttachable(exec); err != nil {
		return err
	}
	if exec.onRex() && m.rex == nil {
		return ErrNotUp
	}
	opened := time.Now()
	_ = m.recordEvent(ctx, exec, caller, "exec.attach.opened", "attach opened", map[string]any{"unit": exec.Unit, "replay": replay})
	closed := sync.OnceFunc(func() {
		// Described as it is now: the title a program sets is often what the
		// session was doing, and it has usually changed since the attach.
		if current, ok := m.Get(ctx, id); ok {
			exec = current
		}
		held := time.Since(opened)
		_ = m.recordEvent(context.Background(), exec, caller, "exec.attach.closed", "attach closed after "+held.Round(time.Second).String(),
			map[string]any{"unit": exec.Unit, "durationMs": held.Milliseconds()})
	})
	defer closed()
	if !exec.onRex() {
		return shimproxy.AttachWebSocket(ctx, w, r, exec.SocketPath, "discobox-sandbox-exec", replay, attachKeepalive)
	}
	// Made before the client is told it is connected, so that one which
	// then starts the exec misses nothing.
	attach := m.newRexAttach(ctx, caller, exec)
	defer attach.close()
	attach.left = func() {
		closed()
		left()
	}
	frames, conn, err := shimproxy.AcceptWebSocket(ctx, w, r, attachKeepalive)
	if err != nil {
		return err
	}
	if frames != nil {
		// After the exit the client closes (ADR 26-11-24-684 §7): the host
		// stream's close of frames leaves the connection open, draining the
		// client (keepalive.Conn.Close), and its Attach returns only once its
		// reader's read of the client has failed. Returning sooner would end
		// the request context frames lives on, and so close it under a paused
		// client.
		defer func() { _ = frames.Close() }()
		return attach.serve(frames, replay)
	}
	defer func() { _ = conn.Close() }()
	return attach.serve(shimruntime.FrameConn(conn, bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))), replay)
}

// attachKeepalive is a websocket exec attach's keepalive: the in-band one's
// fixed timing, and for a client that did not agree it, websocket pings every
// 30s, each waiting 10s, with the attach idle, before the client is taken for
// gone (shimproxy.AttachWebSocket).
var attachKeepalive = shimproxy.Keepalive{
	InBand:       keepalive.DefaultTiming,
	PingInterval: 30 * time.Second,
	PingTimeout:  10 * time.Second,
}

// ConnectOneShot opens a one-shot attach to an exec, for callers that want plain
// request/response rather than a duplex stream (a `cat` in, a `cat` out). The
// caller must connect before starting the exec — a fast command's output is
// broadcast at exit and an unconnected attach misses it — then call Run, and
// Close when done. The exit status is left to the exec record, which is
// authoritative.
func (m *Manager) ConnectOneShot(ctx context.Context, caller execcaller.Caller, id string) (*shimproxy.OneShot, error) {
	exec, ok := m.Get(ctx, id)
	if !ok {
		return nil, ErrNotFound
	}
	if err := checkAttachable(exec); err != nil {
		return nil, err
	}
	var oneShot *shimproxy.OneShot
	switch {
	case !exec.onRex():
		var err error
		if oneShot, err = shimproxy.ConnectOneShot(ctx, exec.SocketPath, "discobox-sandbox-exec"); err != nil {
			return nil, err
		}
	case m.rex == nil:
		return nil, ErrNotUp
	default:
		oneShot = shimproxy.NewOneShot(m.pipeAttach(ctx, caller, exec))
	}
	_ = m.recordEvent(ctx, exec, caller, "exec.attach.opened", "one-shot attach opened", map[string]any{"unit": exec.Unit, "oneShot": true})
	return oneShot, nil
}

var ErrNotFound = errors.New("sandbox exec not found")

// ErrSessionGone reports an attach to an exec that has ended and whose shim is
// no longer listening, so there is neither a live command to talk to nor
// buffered output to replay. It is distinct from ErrNotFound: the exec record
// exists, it is just unattachable, and callers render it as a terminal
// condition rather than a transient failure to retry.
var ErrSessionGone = errors.New("sandbox exec session is gone")

// ErrExecLost reports a terminal call to a lost exec whose shim is gone: its
// boot or its unit ended under it, so whether its program exited is not known.
// It is an ErrSessionGone, and refused as one; but a wait does not take it for
// an exit, because a primary terminal lost with an earlier boot is the one a
// restarted box revives in place, under the same exec id, and a wait made
// before the revival is a wait on the new run.
var ErrExecLost = fmt.Errorf("%w: lost with its boot or unit", ErrSessionGone)

// ErrNotUp reports a terminal call to an exec that has no terminal yet: it is
// being created or relaunched, including a primary ended as left that is still
// to be relaunched. Unlike ErrSessionGone it
// is transient, and a caller may ask again.
var ErrNotUp = errors.New("sandbox exec terminal is not up yet")

// ExecEndedMessage is the refusal of a terminal call to an exec whose program
// has exited: from its shim during the post-exit linger, and from the agent
// once the shim is gone, so a caller reads the same answer either side of it.
const ExecEndedMessage = "sandbox exec has ended"

// checkAttachable rejects an attach that cannot possibly connect. The shim
// outlives its command so late attachers can replay output, so a finished exec
// is still attachable while its socket is there; once the socket is gone the
// dial would only burn its retry timeout and surface a bare ENOENT. A run on
// rex has its screen while its block lingers (retireLinger), and none once it
// is lost or was stopped.
func checkAttachable(exec Exec) error {
	if relaunchPending(exec) {
		return ErrNotUp
	}
	if !exec.Status.Ended() {
		// A created-but-unstarted exec has no socket yet; the dial waits for it.
		return nil
	}
	if exec.onRex() {
		switch {
		case exec.Status == StatusLost:
			return ErrExecLost
		case exec.Stopped || exec.BlockID == "" || exec.ExitedAt == nil || time.Since(*exec.ExitedAt) >= retireLinger:
			return ErrSessionGone
		}
		return nil
	}
	if _, err := os.Stat(exec.SocketPath); err == nil {
		return nil
	}
	return ErrSessionGone
}

// WaitForExit polls an exec until it reaches a terminal status (exited or
// failed) or the timeout elapses. It is used to run ephemeral execs, such as
// terminal setup operations, to completion.
func (m *Manager) WaitForExit(ctx context.Context, id string, timeout, poll time.Duration) (Exec, error) {
	if poll <= 0 {
		poll = 100 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	for {
		exec, ok := m.Get(ctx, id)
		if !ok {
			return Exec{}, ErrNotFound
		}
		if exec.Status == StatusExited || exec.Status == StatusFailed {
			return exec, nil
		}
		if !time.Now().Before(deadline) {
			return exec, errors.New("timed out waiting for exec exit")
		}
		select {
		case <-ctx.Done():
			return Exec{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// DefaultWorkdir is where an exec that names no workdir starts: the sandbox's
// configured default (its primary source directory), resolved against the run
// user's home exactly as a create would resolve it.
//
// It is asked of the manager rather than read off the config, because the
// answer is a resolution — a relative default joins the working root, a `~`
// expands against a home only the resolved user knows — and a second copy of
// that resolution drifts from the one execs actually start in.
func (m *Manager) DefaultWorkdir() (string, error) {
	user, err := m.ResolveUser(CreateRequest{})
	if err != nil {
		return "", err
	}
	env := m.Environment(nil, user)
	return m.resolveWorkdir("", HomeDir(user, env))
}

// SourceRoot is the primary source's own directory, resolved as
// DefaultWorkdir is: where the repository's `.discobox` declarations —
// services, tools, skills — are read from. It is DefaultWorkdir unless the
// create named a directory inside the source for execs to start in (ADR
// 26-10-15-664 §3), which moves where they start and not what the
// repository declares.
func (m *Manager) SourceRoot() (string, error) {
	if m.sourceRoot == "" {
		return m.DefaultWorkdir()
	}
	user, err := m.ResolveUser(CreateRequest{})
	if err != nil {
		return "", err
	}
	env := m.Environment(nil, user)
	return m.resolveWorkdir(m.sourceRoot, HomeDir(user, env))
}

// ResolveWorkdir resolves a requested workdir against the manager's working
// root and default, expanding a leading `~` against home. It is exported so
// the terminal layer resolves workdirs identically before harness resolution
// and install; home comes from HomeDir.
func (m *Manager) ResolveWorkdir(requested, home string) (string, error) {
	return m.resolveWorkdir(requested, home)
}

func (m *Manager) resolveWorkdir(requested, home string) (string, error) {
	if strings.TrimSpace(requested) == "" {
		requested = m.defaultWorkdir
		// A start directory named inside the source (ADR 26-10-15-664 §3)
		// is only as present as the checkout makes it: never committed,
		// ignored, or removed since. An exec that named no workdir then
		// starts at the source root, which the checkout always has, rather
		// than every terminal and shell failing to start.
		if m.sourceRoot != "" && requested != m.sourceRoot && !isDirectory(requested) {
			requested = m.sourceRoot
		}
	}
	if strings.TrimSpace(requested) == "" {
		return m.workingRoot, nil
	}
	requested, err := expandHome(requested, home)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(requested, "/") {
		requested = path.Join(m.workingRoot, requested)
	}
	return path.Clean(requested), nil
}

// isDirectory reports whether path is a directory in this sandbox.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// expandHome expands a leading `~` or `~/` against home, leaving every other
// path untouched. A `~` that cannot be expanded is an error rather than a
// silent fallback: the caller asked for the home directory specifically, and
// quietly running somewhere else instead is the kind of difference that only
// shows up later as files written to the wrong place.
func expandHome(workdir, home string) (string, error) {
	if workdir != "~" && !strings.HasPrefix(workdir, "~/") {
		return workdir, nil
	}
	if strings.TrimSpace(home) == "" {
		return "", errors.New("cannot expand ~ in workdir: the exec user has no home directory")
	}
	if workdir == "~" {
		return home, nil
	}
	return path.Join(home, strings.TrimPrefix(workdir, "~/")), nil
}

// HomeDir resolves the run user's home directory: the explicit or passwd value
// runuser.Resolve completed into the User, falling back to env HOME for a user
// that has no passwd entry (a bare UID) but whose environment still names a home. It is the input
// to ResolveWorkdir's `~` expansion, shared so the exec and terminal layers
// cannot disagree about where home is.
func HomeDir(user *User, env map[string]string) string {
	if user != nil && strings.TrimSpace(user.HomeDirectory) != "" {
		return strings.TrimSpace(user.HomeDirectory)
	}
	return strings.TrimSpace(env["HOME"])
}

// resolveCommand yields the argv the exec runs: the requested command, or the
// run user's login shell when the request asks for a shell rather than naming
// one — by way of the image's shell launcher when the client named a preferred
// shell (PreferredShellCommand). The resolved argv is what the exec record
// reports, so a shell exec is self-describing after the fact. StartupCommand never changes this: it rides
// along with the shell and is typed into it after start, not exec'd itself.
func resolveCommand(req CreateRequest, user *User, env map[string]string) ([]string, error) {
	if len(req.StartupCommand) > 0 && !req.Shell {
		return nil, errors.New("exec startup command requires shell")
	}
	if req.Shell {
		if len(req.Command) > 0 {
			return nil, errors.New("exec shell and command are mutually exclusive")
		}
		if req.ShellCommandLine != "" {
			shell, err := ResolveShell(user, env)
			if err != nil {
				return nil, err
			}
			return []string{shell, "-lc", req.ShellCommandLine}, nil
		}
		// A command typed into the shell is quoted for a POSIX shell (see
		// QuoteShellCommand), so only a shell nothing is typed into may be one
		// the client chose.
		if len(req.StartupCommand) > 0 {
			return ShellCommand(user, env)
		}
		return PreferredShellCommand(user, req.Env, env)
	}
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return nil, errors.New("exec command is required")
	}
	return append([]string{}, req.Command...), nil
}

// ResolveUser answers "who would an exec created from this request run as," and
// is the only way to ask. The layers are the sandbox's own image identity, the
// manifest's declared user, and this request's override; precedence and
// completion both belong to runuser, so this method supplies inputs and does no
// merging of its own (ADR 0033 §1).
//
// The manager owns this because it owns the exec primitive. Layers built on top
// (terminal) ask rather than reconstruct: a second construction of the same
// identity drifts, which is how terminals came to run without the manifest's
// supplementary groups while plain execs kept them. Pass the zero CreateRequest
// for the sandbox's default identity.
//
// An exec needs the whole identity, not just a credential: its environment
// carries USER, LOGNAME and HOME, and `~` in a workdir expands against the home
// of whoever it actually runs as. What the whole identity is, is the
// platform's (runuser.Identity): on Linux ids, groups, name and home; where a
// sandbox has one account, that account's name and home, and a request naming
// another user, a uid or a group set is refused here with that reason rather
// than run as the account anyway (ADR 0145 §5).
func (m *Manager) ResolveUser(req CreateRequest) (*User, error) {
	layers := m.layers(req.User)
	if !sandboxuser.Named(layers.Manifest) && !sandboxuser.Named(layers.Request) {
		// Nobody asked for anybody. The exec inherits this process's identity
		// wholesale, which a nil user is how we express: the launch path sets no
		// Credential at all and the child simply keeps what it was given (ADR
		// 0025 §5). Resolving the image layer here instead would produce a
		// Credential that says the same thing, but only if the image's account
		// happens to have a passwd entry -- and saying nothing cannot fail.
		return nil, nil
	}
	resolved, err := runuser.Resolve(layers, runuser.Identity)
	if err != nil {
		return nil, err
	}
	return &resolved, nil
}

// layers assembles what this sandbox knows about who to run as. The image layer
// is this process's own identity: the agent's unit sets no User=, so the ids it
// runs under are the ones the image's USER directive selected.
func (m *Manager) layers(request *User) runuser.Layers {
	return runuser.Layers{
		Image:    runuser.Current(),
		Manifest: m.defaultUser,
		Request:  request,
	}
}

// DefaultUser returns the sandbox's resolved default user — the identity
// execs and terminals run as when a CreateRequest doesn't specify its own.
// Callers outside this package that need to act as the same identity (e.g.
// sandbox-agent's status endpoint reading sources that identity owns) should
// use this instead of re-deriving it from raw config.
func (m *Manager) DefaultUser() *User {
	return m.defaultUser.Clone()
}

func (m *Manager) runtimePath(id string) string {
	return filepath.Join(m.runtimeDir, safeName(id)+".json")
}

func (m *Manager) socketPath(id string) string {
	return filepath.Join(m.runtimeDir, safeName(id)+".sock")
}

// runtimeExecs reads the known execs off disk, as written. It deliberately does
// not refresh them: every caller joins them with unit status and shim status
// itself, and refreshing here as well cost a second systemd query per exec on
// every listing.
func (m *Manager) runtimeExecs() []Exec {
	matches, err := filepath.Glob(filepath.Join(m.runtimeDir, "*.json"))
	if err != nil {
		return nil
	}
	out := make([]Exec, 0, len(matches))
	for _, path := range matches {
		exec, err := readRuntime(path)
		if err != nil || exec.ID == "" {
			continue
		}
		out = append(out, m.withRuntimePaths(exec))
	}
	return out
}

func (m *Manager) readRuntime(id string) (Exec, bool) {
	exec, err := readRuntime(m.runtimePath(id))
	if err != nil || exec.ID == "" {
		return Exec{}, false
	}
	return m.withRuntimePaths(exec), true
}

// withRuntimePaths restores manager-owned runtime locations that are not kept
// in the durable exec record. Any Exec returned by Manager must carry these
// paths because start, attach, delete, and status refresh all depend on them.
func (m *Manager) withRuntimePaths(exec Exec) Exec {
	if exec.ID == "" {
		return exec
	}
	if exec.RuntimePath == "" {
		exec.RuntimePath = m.runtimePath(exec.ID)
	}
	if exec.SocketPath == "" {
		exec.SocketPath = m.socketPath(exec.ID)
	}
	return exec
}

func (m *Manager) refreshExec(ctx context.Context, exec Exec, runtimePresent bool) Exec {
	return m.refreshExecWithUnit(ctx, exec, runtimePresent, nil)
}

// refreshExecWithUnit joins an exec's runtime record with its unit status and
// its shim's status, and records what it finds.
//
// unit, when non-nil, is that exec's status as the caller already read it —
// from the one call that lists every exec unit — so a listing or a sweep does
// not query systemd a second time per exec. A nil unit means ask.
func (m *Manager) refreshExecWithUnit(ctx context.Context, exec Exec, runtimePresent bool, unit *UnitStatus) Exec {
	// A caller that has gone gets the exec as given: nothing is asked of
	// systemd or the shim for it, so a listing it abandoned stops here for
	// every exec it had left to visit.
	if ctx.Err() != nil {
		return exec
	}
	if settled(exec) {
		// The file is not touched, so its lock is not taken: an ended run
		// costs a listing no lock file.
		record := m.lockExec(exec.ID)
		if !record.deleted {
			_ = m.observe(ctx, exec)
		}
		record.Unlock()
		m.retireRexInBackground(ctx, exec, retireLinger)
		return exec
	}
	// The record this observation is about, kept because the checks below
	// rewrite exec in place and the question "has the record moved on" has to
	// be asked against what was actually observed.
	observed := exec
	// A created-but-not-yet-started exec (e.g. a terminal whose harness install
	// command is still running before Start) legitimately has no live unit yet, so
	// keep it starting rather than declaring it lost while it waits to launch.
	notYetLaunched := runtimePresent && exec.Status == StatusStarting && exec.StartedAt == nil
	// One an earlier agent left has nobody launching it: without its unit
	// nothing can run it. A rex run has no unit before its start, so it can
	// still be started.
	left := runtimePresent && !exec.onRex() && m.LeftStarting(exec)
	var (
		status       UnitStatus
		statusErr    error
		launchFailed bool
	)
	if unit != nil {
		status = *unit
	} else {
		status, statusErr = m.units.Status(ctx, observedUnit(exec))
	}
	// A failure to *ask* is not an answer, so an error leaves the exec's status
	// alone. Only Loaded reports a unit as gone — the rule DESIGN.md states:
	// "Loaded — not a status error — is what demotes a vanished exec to lost".
	// Treating an unreachable unit manager as a vanished unit would demote every
	// running exec at once the moment the bus hiccups, and the terminal layer
	// would then revive each one, stopping a live unit that was never in
	// trouble. Stale is recoverable; that is not.
	if unit := status; statusErr == nil {
		// The unit is gone, so the shim that owned this exec cannot come back and
		// neither can the exec — an exec whose transient unit did not survive a
		// reboot lands here. Say so rather than letting applyUnitStatus report the
		// unknown unit's "inactive" as an ordinary exit, or pin a never-started
		// exec at starting forever: a phantom starting primary terminal makes
		// EnsurePrimary skip the relaunch and every attach dial a socket that will
		// never exist.
		// A unit that failed under a start nothing recorded is a shim that
		// died before it could say so. Only the unit knows how, and nothing
		// may ask it to start: an attach that cannot reach the shim never
		// does.
		shimDied := notYetLaunched && !exec.onRex() && unit.Loaded && !unit.Active && unit.Status == StatusFailed
		launchFailed = shimDied || (left && !unit.Loaded)
		if launchFailed {
			exec.Status = StatusFailed
			if shimDied {
				exec.Error = shimEnded(unit)
			} else {
				exec.Error = leftError
			}
			exitedAt := time.Now().UTC()
			exec.ExitedAt = &exitedAt
		} else if !unit.Loaded && !notYetLaunched {
			exec.Status = StatusLost
			exec.Error = "exec unit is no longer loaded"
			if exec.ExitedAt == nil {
				exitedAt := time.Now().UTC()
				exec.ExitedAt = &exitedAt
			}
		} else if !exec.onRex() || !exec.Kept {
			// A kept run's state is its keeper's, which writes the record.
			exec = applyUnitStatus(exec, unit)
		}
	}
	// The unit's main process is the shim, which deliberately outlives the
	// command (it lingers so a late attacher can replay output and read the exit
	// code). A live unit therefore does not mean a running command, and writing
	// the unit-derived "running" below would stomp the exit status the shim
	// records in this same file. While the shim is reachable it is the authority:
	// overlay its status so a finished command reads exited here and the
	// early-return above then pins it.
	if (exec.Status == StatusStarting || exec.Status == StatusRunning) && exec.onRex() {
		// A rex run's live state is the agent's own, from rex's events and its
		// keeper; its exit is the keeper's write to this file.
		exec = m.rexLive(exec)
	} else if exec.Status == StatusStarting || exec.Status == StatusRunning {
		// The stat gate keeps refresh cheap on hot paths: no socket file means no
		// shim to ask (not yet listening, or already torn down), and the probe's
		// dial retry would otherwise charge its full timeout to every list/get.
		if _, err := os.Stat(exec.SocketPath); err == nil {
			if status, err := shimproxy.StatusJSON[Exec](ctx, exec.SocketPath); err == nil {
				exec = mergeExecStatus(exec, status)
			}
		}
	}
	// A caller that left while the unit or the shim was being asked may have
	// left half an answer: applyUnitStatus has put the unit's PID and start
	// time in place of the command's, and the shim's status that restores
	// them never came. Recording that would put the shim's PID in the runtime
	// file, where endOrphanedCommand looks for the command's.
	if ctx.Err() != nil {
		return observed
	}
	if exec.Status.Ended() && exec.ExitedAt == nil {
		// Nothing said when it ended, so it ended when this found it. A record
		// needs an end for its age to be told (endedBefore).
		exitedAt := time.Now().UTC()
		exec.ExitedAt = &exitedAt
	}
	// An observation is a read-modify-write over a record other callers write
	// too, and the question it answers — what became of the unit — costs a
	// D-Bus round trip. So the write is a compare-and-swap: under the record
	// lock, re-read, and drop the conclusion if the record moved on while the
	// question was in flight, because it is then a statement about a run that
	// is already over.
	//
	// Stop, Relaunch and Delete are what this guards, and not by coincidence:
	// each stops a unit, which is itself what makes systemd report the change
	// this observation came from, so the answer ("no longer loaded") routinely
	// lands after the record already says stopped, starting a new generation,
	// or is gone. Writing it anyway pins the exec at lost — a stopped service
	// reading `failed` for the life of the sandbox — or resurrects a deleted
	// exec as a lost one.
	record := m.lockRecord(exec.ID)
	if record.deleted {
		// Deleted underneath the observation. Neither the file nor the
		// observed status is written back: both would resurrect it.
		record.Unlock()
		return exec
	}
	if current, ok := m.readRuntime(exec.ID); ok && supersedes(current, observed) {
		_ = m.observe(ctx, current)
		record.Unlock()
		return current
	}
	// Written only when it actually changed. The runtime directory is watched
	// for the shim's writes (ADR 0115 §1), and rewriting an unchanged file here
	// would wake that watcher with this process's own echo.
	_ = writeRuntimeIfChanged(exec.RuntimePath, exec)
	_ = m.observe(ctx, exec)
	record.Unlock()
	if launchFailed {
		slog.ErrorContext(ctx, "exec failed to start", "exec", exec.ID, "unit", exec.Unit, "error", exec.Error)
		_ = m.recordEvent(ctx, exec, noCaller, "exec.start.failed", "start failed ("+exec.Error+")", map[string]any{"error": exec.Error})
		_ = m.units.Release(context.WithoutCancel(ctx), unitName(exec))
	}
	if exec.Status.Ended() {
		m.retireRexInBackground(ctx, exec, retireLinger)
	}
	return exec
}

// settled reports whether a record already says the run is over. Nothing
// systemd reports brings one back — only a relaunch starts another — so a
// settled record is the last word on that run, and an observation neither
// refreshes it nor overwrites it. Lost is one: a rex run's keeper writes it
// while still in the run's scope, which systemd then reports as live.
func settled(exec Exec) bool {
	return exec.Status.Ended()
}

// lockRecord takes the lock over the exec's runtime file, for a holder that
// writes or removes it: the per-exec mutex (lockExec) and the file's own lock
// (lockRuntime).
func (m *Manager) lockRecord(id string) *recordLock {
	record := m.lockExec(id)
	record.unlockFile = lockRuntime(m.runtimePath(id))
	return record
}

// lockExec takes the per-exec mutex alone, for a holder that leaves the
// runtime file as it is, and returns it held. Locks are kept for the life of the process rather than removed on
// Delete: the lock is where the deletion is recorded, and removing one another
// goroutine holds would hand the next caller a different lock for the same
// record. An exec costs one mutex.
func (m *Manager) lockExec(id string) *recordLock {
	m.recordsMu.Lock()
	record, ok := m.records[id]
	if !ok {
		record = &recordLock{}
		m.records[id] = record
	}
	m.recordsMu.Unlock()
	record.Lock()
	return record
}

// writeRecord is how a lifecycle operation — Create, Start, Stop, Relaunch —
// records the state it just brought about, in the runtime file and as the
// exec's observed status. It is authoritative over a live exec, so it
// overwrites whatever an observation left; taking the record lock is what
// keeps a concurrent refresh from landing between that refresh's re-read and
// its own write. It is not authoritative over a deleted one: a lifecycle
// operation that began before the deletion finds the exec gone, and writes
// neither the file nor the status row Delete removed.
func (m *Manager) writeRecord(ctx context.Context, exec Exec) error {
	record := m.lockRecord(exec.ID)
	defer record.Unlock()
	if record.deleted {
		return ErrNotFound
	}
	if err := writeRuntime(exec.RuntimePath, exec); err != nil {
		return err
	}
	_ = m.observe(ctx, exec)
	return nil
}

// supersedes reports whether the record now on disk replaces the one an
// observation was drawn from, rather than being the same record to update.
func supersedes(current, observed Exec) bool {
	// A relaunch ran while the observation was in flight, so the unit it asked
	// about belongs to the generation before this one (ADR 0038 §2).
	if current.Unit != observed.Unit {
		return true
	}
	// The run started after the observation read it as not yet launched: a
	// rex run's start is recorded by the agent while the scope its launcher
	// was adopted into is what woke the observation.
	if current.StartedAt != nil && observed.StartedAt == nil {
		return true
	}
	// The run ended — stopped, or its exit read from the shim — after the
	// observation read it as live.
	return settled(current) && !settled(observed)
}

func applyUnitStatus(exec Exec, unit UnitStatus) Exec {
	if unit.Unit != "" {
		exec.Unit = unit.Unit
	}
	if exec.Status == StatusStarting && exec.StartedAt == nil {
		if unit.Error != "" {
			exec.Error = unit.Error
		}
		return exec
	}
	if unit.PID != 0 {
		exec.PID = unit.PID
	}
	if unit.StartedAt != nil {
		exec.StartedAt = unit.StartedAt
	}
	if unit.ExitedAt != nil {
		exec.ExitedAt = unit.ExitedAt
	}
	if unit.ExitCode != nil {
		exec.ExitCode = unit.ExitCode
	}
	if unit.Error != "" {
		exec.Error = unit.Error
	}
	if unit.Status != "" {
		exec.Status = unit.Status
	}
	return exec
}

func mergeExecStatus(base, status Exec) Exec {
	if status.ID != "" {
		base.ID = status.ID
	}
	if status.Status != "" {
		base.Status = status.Status
	}
	if status.PID != 0 {
		base.PID = status.PID
	}
	if status.ProcessIdentity != "" {
		base.ProcessIdentity = status.ProcessIdentity
	}
	if status.ExitCode != nil {
		base.ExitCode = status.ExitCode
	}
	if status.Error != "" {
		base.Error = status.Error
	}
	if status.StartedAt != nil {
		base.StartedAt = status.StartedAt
	}
	if status.ExitedAt != nil {
		base.ExitedAt = status.ExitedAt
	}
	base.AttacherCount = status.AttacherCount
	base.Title = status.Title
	base.ScreenChangedAt = status.ScreenChangedAt
	base.ProgramStatus = status.ProgramStatus
	base.LastAccessedAt = status.LastAccessedAt
	return base
}

// recordEvent records one event in an exec's audit trail. The message names the
// exec as well as what happened to it: a trail read as a timeline shows the
// message and the exec's ID, and an ID alone does not say which exec it was.
// caller is who caused the event, and noCaller for one that reports what
// happened, or that belongs to an operation whose own event names its caller.
func (m *Manager) recordEvent(ctx context.Context, exec Exec, caller execcaller.Caller, typ, message string, details map[string]any) error {
	if m.audit == nil {
		return nil
	}
	if what := describeExec(exec); what != "" {
		message += ": " + what
	}
	return m.audit.RecordExecEvent(ctx, exec.ID, caller, typ, message, details)
}

// noCaller is the caller of an event nobody is named on (recordEvent).
var noCaller execcaller.Caller

// describeExecMaxCommand and describeExecMaxTitle bound what an event message
// quotes. The whole argv is in the exec's record; the message only has to tell
// execs apart. The title is whatever the program set, and every event row
// keeps its copy.
const (
	describeExecMaxCommand = 80
	describeExecMaxTitle   = 60
)

// describeExec names an exec the way a person would recognize it: the command
// that was asked for, and the window title its program last set. A terminal's
// argv is the login shell, so the command asked for is the one typed into it
// (StartupCommand) when there is one.
func describeExec(exec Exec) string {
	argv := exec.StartupCommand
	if len(argv) == 0 {
		argv = exec.Command
	}
	words := make([]string, 0, len(argv))
	for _, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, " \t\n'\"\\$`;&|<>()*?[]{}#~") {
			arg = QuoteShellArg(arg)
		}
		words = append(words, arg)
	}
	what := truncateRunes(strings.Join(words, " "), describeExecMaxCommand)
	if title := strings.TrimSpace(exec.Title); title != "" {
		what = strings.TrimSpace(what + " " + strconv.Quote(truncateRunes(title, describeExecMaxTitle)))
	}
	return what
}

// truncateRunes cuts s to at most limit runes, marking the cut with an ellipsis.
func truncateRunes(s string, limit int) string {
	if runes := []rune(s); len(runes) > limit {
		return string(runes[:limit-1]) + "…"
	}
	return s
}

func (m *Manager) observe(ctx context.Context, exec Exec) error {
	if m.audit == nil {
		return nil
	}
	return m.audit.ObserveExec(ctx, exec)
}

func (m *Manager) saveRecord(ctx context.Context, exec Exec) error {
	if m.audit == nil {
		return nil
	}
	return m.audit.SaveExecRecord(ctx, exec)
}

// loadRecords returns the durable exec records keyed by ID, best-effort. It is
// the authoritative source for exec metadata on read.
func (m *Manager) loadRecords(ctx context.Context) map[string]Exec {
	if m.audit == nil {
		return nil
	}
	records, err := m.audit.LoadExecRecords(ctx)
	if err != nil {
		return nil
	}
	out := make(map[string]Exec, len(records))
	for _, record := range records {
		out[record.ID] = record
	}
	return out
}

// loadRecord is loadRecords for one exec, best-effort.
func (m *Manager) loadRecord(ctx context.Context, id string) (Exec, bool) {
	if m.audit == nil {
		return Exec{}, false
	}
	record, ok, err := m.audit.LoadExecRecord(ctx, id)
	if err != nil {
		return Exec{}, false
	}
	return record, ok
}

// hydrateMetadata restores an exec's metadata from its durable record when a
// shim runtime write dropped it, and takes its caller from there always: a
// shim from before callers were recorded writes none. The record is immutable,
// so it is safe to treat as authoritative.
func hydrateMetadata(exec, record Exec) Exec {
	exec.Caller = record.Caller
	// The shim rewrites the runtime file without it.
	exec.Ran = exec.Ran || record.Ran
	if len(exec.Metadata) == 0 && len(record.Metadata) > 0 {
		exec.Metadata = cloneMap(record.Metadata)
	}
	return exec
}

// writeRuntimeIfChanged writes the runtime file only when its contents would
// differ, comparing against the file rather than against an in-memory guess so
// that "unchanged" means exactly what a watcher would see.
func writeRuntimeIfChanged(path string, exec Exec) error {
	data, err := marshalRuntime(exec)
	if err != nil {
		return err
	}
	if current, err := readRuntimeFile(path); err == nil && bytes.Equal(current, data) {
		return nil
	}
	return writeRuntimeData(path, data)
}

func writeRuntime(path string, exec Exec) error {
	data, err := marshalRuntime(exec)
	if err != nil {
		return err
	}
	return writeRuntimeData(path, data)
}

// runtimeFileState is the durable projection of an exec: every field the shim
// reports live on each /status query is dropped before the exec is persisted.
//
// Those fields change by construction — LastAccessedAt is time.Now() for as
// long as any client is attached (shimRuntime.handleStatus), and a harness
// at work moves ScreenChangedAt and ProgramStatus — so persisting them would make the
// runtime file differ on every single refresh. The directory is watched for the
// shim's writes, so a file that always differs is a feedback loop: write,
// inotify, refresh, write, forever, for as long as a terminal is open. They are
// live facts and the Exec fields that carry them say so; the file keeps what
// outlives the shim.
func runtimeFileState(exec Exec) Exec {
	exec.AttacherCount = 0
	exec.Title = ""
	exec.ScreenChangedAt = nil
	exec.ProgramStatus = nil
	exec.LastAccessedAt = nil
	return exec
}

func marshalRuntime(exec Exec) ([]byte, error) {
	data, err := json.MarshalIndent(runtimeFileState(exec), "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// writeRuntimeData replaces the runtime file whole: it stages the record in a
// temporary file beside it and renames that over the target. Readers take no
// lock, so a write in place (truncate, then write) lets one catch it empty,
// and two writers racing without one leave one record followed by the tail of
// the other. Nothing parses that, so the watcher
// would drop the shim's exit and the exec would read running (#203). The staged
// name does not end in ".json", so neither the watcher nor a listing takes it
// for an exec; the rename reaches the watcher as a Create, which it handles.
func writeRuntimeData(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	staged, err := fsdurable.Create(path, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = staged.Discard() }()
	if _, err := staged.Write(data); err != nil {
		return err
	}
	return replaceRuntimeFile(staged)
}

func readRuntime(path string) (Exec, error) {
	data, err := readRuntimeFile(path)
	if err != nil {
		return Exec{}, err
	}
	var exec Exec
	if err := json.Unmarshal(data, &exec); err != nil {
		return Exec{}, err
	}
	return exec, nil
}

// NewID mints an exec ID. Exported so the terminal layer can pre-generate an ID
// and correlate installed state with the exec before creating it.
func NewID() (string, error) {
	return id.New(id.PrefixExec)
}

func cloneMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func cloneExec(in Exec) Exec {
	out := in
	out.Command = append([]string{}, in.Command...)
	out.StartupCommand = append([]string{}, in.StartupCommand...)
	out.Env = cloneMap(in.Env)
	out.Metadata = cloneMap(in.Metadata)
	out.SocketPath = in.SocketPath
	out.User = in.User.Clone()
	return out
}

// User is the run identity an exec launches under. It is runuser.User: one
// type, so the exec record, the boot flow, and anything new resolve identity
// through the same rules rather than each keeping their own.
type User = runuser.User

func safeName(value string) string {
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" {
		return "exec"
	}
	return out
}
