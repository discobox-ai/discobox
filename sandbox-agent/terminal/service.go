// Package terminal is the harness-terminal layer built on top of the exec
// primitive. A terminal is an exec whose command is resolved from a harness
// config, whose environment is prepared by an installer before start, and which
// is tagged (harnessId, primary) in exec metadata. The Service owns harness
// resolution, install, and primary-terminal lifecycle; all runtime mechanics
// (systemd unit, shim, PTY, attach, status) belong to execs.Manager.
package terminal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// ErrNotFound is returned when a terminal (exec) is not found. It aliases the
// exec primitive's error so callers can match either.
var ErrNotFound = execs.ErrNotFound

type CreateRequest struct {
	HarnessID string
	// Prompt is the prompt the harness starts on, written to the file
	// PromptFileEnv names (ADR 26-12-01-209): nothing is typed after the
	// harness command. A terminal takes no arguments; a command with arguments
	// is a plain exec.
	Prompt   string
	Workdir  string
	Env      map[string]string
	Metadata map[string]string
	Rows     uint16
	Cols     uint16

	// primary and resume are set only by the sandbox-agent's own primary
	// terminal launch, never from the terminal create API. resume runs the
	// harness's relaunch command, as on a sandbox start after the first.
	primary bool
	resume  bool
}

type Installer interface {
	EnsureInstalled(context.Context, config.Harness, string, map[string]string) error
	// RestoreSecretFiles puts the delivered logins back wherever the box
	// holds something else, and returns the files it changed, which it can do
	// beside an error. See secretfiles.go.
	RestoreSecretFiles(context.Context, config.Harness, map[string]string) ([]string, error)
}

// PrimaryStateStore records, durably across sandbox restarts, whether the
// primary terminal has already been launched. It lets EnsurePrimary decide
// between the initial prompt and the relaunch (resume) command.
type PrimaryStateStore interface {
	PrimaryTerminalLaunched(context.Context) (bool, error)
	MarkPrimaryTerminalLaunched(context.Context) error
}

type ServiceConfig struct {
	// Execs is the shared runtime primitive that backs both plain execs and
	// terminals. The service creates terminal-mode execs on it and never owns a
	// runtime of its own.
	Execs *execs.Manager
	// Harness is the sandbox's one fully-resolved harness (ADR 0012 §2): already
	// merged from the image and project layers by pool-agent's Effective() call.
	// A zero-value Harness (empty ID) means the sandbox has no harness at all,
	// which resolves to the shell fallback.
	Harness     config.Harness
	WorkingRoot string
	RuntimeDir  string
	// SentinelHistoryPath is where the agent keeps the sentinels the box was
	// delivered (SentinelHistory); empty keeps them in memory only.
	SentinelHistoryPath string
	// InstalledFilesPath is where the agent keeps the digest of each harness
	// file it last wrote (InstalledFiles); empty keeps them in memory only.
	InstalledFilesPath    string
	ManagedSkillsStateDir string
	ManagedSkillsOwner    string
	// SecretEnv returns the sandbox's current secret-bound
	// envName->sentinel map, read live from the secrets file (ADR 0012 §3)
	// for rendering harness files. Execution environments are owned by Execs.
	SecretEnv func() map[string]string
	// SecretMetadata returns the per-variable secret metadata beside the
	// secrets file (ADR 26-12-03-730), which the file installer publishes to
	// the harness's launchers with the sentinels. Nil is none.
	SecretMetadata func() map[string]sandboxconfig.SecretMetadata
	ExecDefaults   config.ExecDefaults
	Units          execs.UnitManager
	Installer      Installer
	PrimaryState   PrimaryStateStore
	// Prompt is the sandbox's initial prompt, retained so the primary terminal
	// can be relaunched on demand (it is ignored once the primary has launched
	// once and relaunch uses the harness's relaunch command instead).
	Prompt []string
	// Skills are the skills the sandbox was created with, the last of the
	// three sources installSkills copies from (ADR 26-10-09-395 §3).
	Skills sandboxconfig.Skills
	// SkillsSources are the skills sources' directories, whose skills are
	// linked in after Skills are written (ADR 26-10-14-294 §3).
	SkillsSources []sandboxconfig.SkillsSource
	// AwaitSources blocks until the sandbox's sources are in place, and is
	// cleared for every sandbox that already had them when its container was
	// created (see sourcesready.Gate). Only the primary terminal's very first
	// launch waits on it: by the time anything is revived, the source it was
	// waiting for has been there for the whole life of the record.
	AwaitSources func(context.Context) error
	// AwaitProvision blocks until what a terminal needs is provisioned —
	// core, what the harness requires, every feature's wiring (ADR
	// 26-10-16-423 §5), and the rex feature when the box asked for it, so
	// placement reads its state without waiting (ADR 26-12-08-817) — and
	// is why it failed when it did. Unlike
	// AwaitSources it gates every launch, a revive's too: a box provisions
	// on every boot.
	AwaitProvision func(context.Context) error
	// AwaitProvisionRun blocks until the whole provisioning run is over, async
	// features included. The boot's last try at a primary terminal that never
	// ran waits on it (EnsurePrimary); nil waits for nothing. That it failed
	// does not hold the try back.
	AwaitProvisionRun func(context.Context) error
}

// Service is the harness-terminal layer over execs.Manager.

type Service struct {
	execs          *execs.Manager
	harness        config.Harness
	defaultUser    *execs.User
	hookSocketPath string
	installer      Installer
	primaryState   PrimaryStateStore
	// homeDirectory is the manifest's explicit home, when it carries one. The
	// run user's own home stands in for it everywhere else (resolveHomeDir).
	homeDirectory string
	bootPrompt    []string
	// promptsDir holds each terminal's prompt file (writePrompt), and
	// restartFile the harness's restart declaration. restoreWake is the wake
	// each restored shell was given, for a takeover that fails.
	promptsDir            string
	restartFile           string
	restoreWake           sync.Map
	skills                sandboxconfig.Skills
	skillsSources         []sandboxconfig.SkillsSource
	skillsMu              sync.Mutex
	managedSkills         *sandboxconfig.ManagedSkills
	appliedManagedSkills  atomic.Int64
	installedSkillNames   atomic.Pointer[[]string]
	managedSkillsStateDir string
	managedSkillsOwner    string
	loadBootSkills        func(context.Context) error
	awaitSources          func(context.Context) error
	awaitProvision        func(context.Context) error
	awaitProvisionRun     func(context.Context) error

	// installing tracks exec IDs whose hook and file setup is still running.
	// The record exists (execs status "starting") before its process launches, so
	// the mapper projects these as the "installing" phase to callers. Terminal is
	// an exec plus this layer, so install belongs here rather than in execs.
	installingMu sync.Mutex
	// requestEnv is what each terminal's create request added to its
	// environment, guarded by installingMu.
	requestEnv map[string]map[string]string
	// wake is the DISCOBOX_WAKE value the next launch of the primary carries:
	// the due wakes and notes for the next start boot handed over (HandWake),
	// given to one launch only. wakeTaken is whether a launch of the primary
	// has taken it since this agent started, after which the boot's handover
	// is over and HandWake adds nothing.
	wakeMu    sync.Mutex
	wake      string
	wakeTaken bool
	// wakeRecovered is that an earlier agent's wakes have been taken up
	// (recoverWake).
	wakeRecovered bool
	installing    map[string]struct{}

	// launchMu guards launches, the in-flight terminal launches keyed by what
	// is being launched. See singleFlightLaunch for why bringing a terminal up
	// is single-flighted rather than merely locked (ADR 0039).
	launchMu sync.Mutex
	launches map[string]*terminalLaunch

	// bootLaunched is whether this agent's own launch of the primary, at its
	// start, has ended, however it ended (launchCaller).
	bootLaunched atomic.Bool
}

// terminalLaunch is one in-flight attempt to bring a terminal up — a first
// launch or a revive. Callers that find one already running join it and take
// its result instead of starting a second.
type terminalLaunch struct {
	done chan struct{}
	exec execs.Exec
	err  error
}

func NewService(cfg ServiceConfig) (*Service, error) {
	if strings.TrimSpace(cfg.WorkingRoot) == "" {
		return nil, errors.New("working root is required")
	}
	if cfg.Execs == nil {
		return nil, errors.New("shared exec manager is required")
	}
	// A terminal is an exec, so it runs as the exec primitive's default user,
	// fully resolved -- manifest groups included, ids filled in from passwd.
	// Deriving it here instead would be a second, silently divergent
	// construction of the same identity; that divergence is what dropped every
	// terminal's supplementary groups (e.g. "docker") while plain execs kept
	// them, and what left the shell and HOME resolved against a half-known user.
	defaultUser, err := cfg.Execs.ResolveUser(execs.CreateRequest{})
	if err != nil {
		return nil, fmt.Errorf("resolve sandbox user: %w", err)
	}

	s := &Service{
		execs:                 cfg.Execs,
		harness:               cloneHarness(cfg.Harness),
		defaultUser:           defaultUser,
		installer:             cfg.Installer,
		primaryState:          cfg.PrimaryState,
		homeDirectory:         strings.TrimSpace(cfg.ExecDefaults.HomeDirectory),
		bootPrompt:            append([]string(nil), cfg.Prompt...),
		promptsDir:            promptsDir(cfg.RuntimeDir),
		restartFile:           RestartFile,
		skills:                cfg.Skills,
		managedSkillsStateDir: cfg.ManagedSkillsStateDir,
		managedSkillsOwner:    cfg.ManagedSkillsOwner,
		skillsSources:         append([]sandboxconfig.SkillsSource(nil), cfg.SkillsSources...),
		awaitSources:          cfg.AwaitSources,
		awaitProvision:        cfg.AwaitProvision,
		awaitProvisionRun:     cfg.AwaitProvisionRun,
		installing:            map[string]struct{}{},
		requestEnv:            map[string]map[string]string{},
		launches:              map[string]*terminalLaunch{},
	}
	if s.installer == nil {
		s.installer = CompositeInstaller{Installers: []Installer{
			FileInstaller{
				// The run user as the exec layer resolved it, not the manifest
				// fields it was resolved from: a sandbox whose manifest names
				// nobody still runs as somebody, and the files belong to them.
				User:          defaultUser,
				HomeDirectory: cfg.ExecDefaults.HomeDirectory,
				Secrets:       cfg.SecretEnv,
				Metadata:      cfg.SecretMetadata,
				History:       LoadSentinelHistory(cfg.SentinelHistoryPath),
				Installed:     LoadInstalledFiles(cfg.InstalledFilesPath),
			},
		}}
	}
	return s, nil
}

func (s *Service) SetHookSocketPath(path string) {
	s.hookSocketPath = strings.TrimSpace(path)
}

// Delegations to the underlying exec primitive.

func (s *Service) List(ctx context.Context) []execs.Exec { return s.execs.List(ctx) }
func (s *Service) Get(ctx context.Context, id string) (execs.Exec, bool) {
	return s.execs.Get(ctx, id)
}

// Start runs a prepared terminal for caller (launchCaller).
func (s *Service) Start(ctx context.Context, caller execcaller.Caller, exec execs.Exec) (execs.Exec, error) {
	if s.loadBootSkills != nil {
		if err := s.loadBootSkills(ctx); err != nil && !errors.Is(err, errSkillsRolledBack) {
			return execs.Exec{}, err
		}
	}
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	if err := s.applyManagedSkillsLocked(); err != nil {
		if !errors.Is(err, errSkillsRolledBack) {
			return execs.Exec{}, err
		}
		if s.primaryState != nil {
			launched, stateErr := s.primaryState.PrimaryTerminalLaunched(ctx)
			if stateErr != nil || !launched {
				return execs.Exec{}, errors.Join(err, stateErr)
			}
		}
		slog.WarnContext(ctx, "start terminal with the restored skills revision", "error", err)
	}
	started, err := s.execs.Start(ctx, s.launchCaller(caller, exec), exec.ID)
	// Marked here, where every start of a terminal comes through, a client's
	// own included.
	if err == nil && IsPrimary(started) && (started.HasRun() || started.Status == execs.StatusRunning) {
		s.markPrimaryLaunched(ctx)
	}
	return started, err
}

// launchCaller is who a launch of a terminal is recorded as caused by: caller,
// except that the primary's is the agent's until the launch this agent makes
// of it at its start has ended. That launch and a first attach are concurrent
// by construction (ensurePrimary), so which of them began it says nothing: the
// box was bringing its terminal up. Afterwards a launch is a caller's own, as
// an attach that resumes an ended terminal is (ADR 26-12-21-903 §4).
func (s *Service) launchCaller(caller execcaller.Caller, exec execs.Exec) execcaller.Caller {
	if IsPrimary(exec) {
		return s.primaryLaunchCaller(caller)
	}
	return caller
}

func (s *Service) primaryLaunchCaller(caller execcaller.Caller) execcaller.Caller {
	if s.bootLaunched.Load() {
		return caller
	}
	return primaryLaunch
}

// primaryLaunch is the agent, launching the primary terminal at its start.
var primaryLaunch = execcaller.Agent("primary terminal")

// Delete removes the terminal and the prompt file it started on.
func (s *Service) Delete(ctx context.Context, caller execcaller.Caller, id string) error {
	if err := s.execs.Delete(ctx, caller, id); err != nil {
		return err
	}
	s.installingMu.Lock()
	delete(s.requestEnv, id)
	s.installingMu.Unlock()
	return s.removePrompt(id)
}
func (s *Service) Logs(ctx context.Context, id string) ([]execs.LogEntry, error) {
	return s.execs.Logs(ctx, id)
}

// Create resolves the harness, creates a terminal-mode exec (an always-TTY exec
// running the resolved harness command, tagged harnessId and optionally primary in
// metadata), then prepares its hooks and files. The exec record is created
// before setup so the work is observable: while EnsureInstalled runs, the
// record exists and the mapper projects it as the "installing" phase. The unit
// is only launched later by Start, so the record sits idle during install.
func (s *Service) Create(ctx context.Context, caller execcaller.Caller, req CreateRequest) (execs.Exec, error) {
	if err := s.awaitProvisioned(ctx); err != nil {
		return execs.Exec{}, err
	}
	harness, harnessID, err := s.resolveHarness(req.HarnessID)
	if err != nil {
		return execs.Exec{}, err
	}
	id, err := execs.NewID()
	if err != nil {
		return execs.Exec{}, err
	}
	env := s.execs.Environment(req.Env, s.defaultUser)
	// Resolved after env for the same reason the exec layer does it: `~`
	// expands against the run user's home directory.
	workdir, err := s.execs.ResolveWorkdir(req.Workdir, execs.HomeDir(s.defaultUser, env))
	if err != nil {
		return execs.Exec{}, err
	}
	env["DISCOBOX_TERMINAL_ID"] = id
	if s.hookSocketPath != "" {
		env["DISCOBOX_HOOK_SOCKET"] = s.hookSocketPath
	}
	// The shell fallback harness IS the login shell, so it has no command to
	// type and no prompt to give one.
	if !runsHarness(harness, harnessID) && req.Prompt != "" {
		return execs.Exec{}, errors.New("a shell terminal takes no prompt")
	}
	// The prompt is a file the wrapper reads (ADR 26-12-01-209 §1); the
	// primary's is written again on every launch, relaunch included: a
	// wrapper resuming a session ignores it, and a sandbox whose first launch
	// failed has no session to resume. The typed command carries none of it
	// (§2), so a prompt of any size starts the harness, and running
	// `discobox-harness-run` again at the shell still has it.
	promptEnv, err := s.writePrompt(id, req.Prompt)
	if err != nil {
		return execs.Exec{}, fmt.Errorf("write the terminal's prompt: %w", err)
	}
	maps.Copy(env, promptEnv)
	// A terminal that is not created leaves no prompt file behind.
	created := false
	defer func() {
		if !created {
			_ = s.removePrompt(id)
		}
	}()
	// Every terminal runs as the resolved login shell so its command is the
	// shell's own foreground job rather than the exec's session leader: a
	// session leader's process group is orphaned (Setsid) and the kernel
	// discards SIGTSTP sent to it, so Ctrl-Z typed at a harness would do
	// nothing. A child of the shell is not orphaned, so Ctrl-Z stops it and
	// the shell is left to hand back a prompt, same as any local terminal. The
	// shell fallback harness IS that shell, so it needs no command typed in.
	startup, runnerEnv, err := s.startupCommand(harness, harnessID, req.primary, req.resume)
	if err != nil {
		return execs.Exec{}, err
	}
	maps.Copy(env, runnerEnv)
	metadata := cloneMap(req.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	metadata[MetadataHarnessID] = harnessID
	if req.primary {
		metadata[MetadataPrimary] = "true"
	}
	execReq := execs.CreateRequest{
		ID:      id,
		Shell:   true,
		Workdir: workdir,
		Env:     env,
		// No user: the exec's default is s.defaultUser by construction, and a
		// request restating it whole would name a home, which a sandbox with
		// one account refuses from a request (runuser.resolveOneAccount).
		TTY:      true,
		Rows:     req.Rows,
		Cols:     req.Cols,
		Metadata: metadata,
	}
	execReq.StartupCommand, execReq.HarnessRunner = startup, len(runnerEnv) > 0
	exec, err := s.execs.Create(ctx, caller, execReq)
	if err != nil {
		return execs.Exec{}, err
	}
	// Mark installing so the record surfaces as the "installing" phase while the
	// hook/file setup runs. On failure the record is removed so no partially
	// prepared terminal lingers.
	s.markInstalling(exec.ID)
	defer s.unmarkInstalling(exec.ID)
	if err := s.installer.EnsureInstalled(ctx, harness, workdir, env); err != nil {
		// A removal that failed leaves the record behind, and a later launch
		// under the same id would keep its identity; say so rather than
		// report only the install.
		if deleteErr := s.execs.Delete(context.WithoutCancel(ctx), caller, exec.ID); deleteErr != nil {
			return execs.Exec{}, errors.Join(err, fmt.Errorf("remove the terminal whose install failed: %w", deleteErr))
		}
		return execs.Exec{}, err
	}
	created = true
	// Kept for a first launch that fails, and in memory only: an agent that
	// restarts before the terminal runs relaunches it without. The primary's
	// is its wakes, which a relaunch takes afresh.
	if !req.primary {
		s.keepRequestedEnv(exec.ID, req.Env)
	}
	return exec, nil
}

// Revive relaunches a dead terminal-mode exec in place under its own id: a
// terminal's exec id is its durable identity (ADR 0038), so attaching to or
// starting an ended terminal resumes it rather than addressing a dead record
// (see Relaunches). The harness's relaunch command, or its run command for a
// terminal that has never run (a primary also not marked launched), is typed
// into a fresh login shell (ADR 0027) in a new unit generation, with the
// harness, env and secrets re-resolved exactly as Create resolves them. A live
// terminal is returned untouched; non-terminal execs are never revived.
//
// Concurrent callers collapse onto one revive keyed by the terminal's id.
// Without that they race: both read the same dead record, both derive the next
// unit generation from the same stale unit name and so land on the *same* name,
// and the second one's socket removal (which fences the previous run) deletes
// the socket the first one's shim has just bound, leaving a live run nothing
// can attach to.
//
// The run is recorded as the one caller's whose call began it, those that
// joined it aside (launchCaller).
func (s *Service) Revive(ctx context.Context, caller execcaller.Caller, id string) (execs.Exec, error) {
	// Nothing starts a terminal before rex has restored it.
	if err := s.execs.AwaitRestore(ctx, id); err != nil {
		return execs.Exec{}, err
	}
	// Only a relaunch waits: a terminal still running needs nothing the box
	// provisions, and attaching to it must not wait on, or fail with, a run
	// started under it by an agent restart.
	if exec, ok := s.execs.Get(ctx, id); (!ok || s.Relaunches(exec)) && !s.launching(id) {
		if err := s.awaitProvisioned(ctx); err != nil {
			return execs.Exec{}, err
		}
	}
	return s.singleFlightLaunch(ctx, id, func(ctx context.Context) (execs.Exec, error) {
		return s.revive(ctx, caller, id)
	})
}

// Relaunches reports whether reviving a terminal would run it again: whether
// it has ended in a way that attaching to or starting it resumes.
//
// A harness terminal that exited, failed or was lost relaunches; a live one,
// and any terminal that is not a harness's, does not.
func (s *Service) Relaunches(exec execs.Exec) bool {
	return HarnessID(exec) != "" && exec.Status.Ended()
}

// launching reports whether a launch under key is in flight, which a caller
// joins (singleFlightLaunch).
func (s *Service) launching(key string) bool {
	s.launchMu.Lock()
	defer s.launchMu.Unlock()
	_, ok := s.launches[key]
	return ok
}

// runningPrimary is the primary terminal when one is running.
func (s *Service) runningPrimary(ctx context.Context) (execs.Exec, bool) {
	for _, exec := range s.List(ctx) {
		if IsPrimary(exec) && exec.Status == execs.StatusRunning {
			return exec, true
		}
	}
	return execs.Exec{}, false
}

// awaitProvisioned waits for what a terminal's harness needs to be
// provisioned (ServiceConfig.AwaitProvision). Every launch of a terminal goes
// through it — Create, the primary's launch, and Revive, which an attach by a
// terminal's own id reaches without the primary's — since a box provisions on
// every boot. A terminal still running is not a launch, and does not wait.
// It waits on the caller's context, ahead of the single-flight launch, which
// runs detached from it: a wait the caller's deadline cut short then says the
// box is still provisioning, not only that time ran out.
func (s *Service) awaitProvisioned(ctx context.Context) error {
	if s.awaitProvision == nil {
		return nil
	}
	err := s.awaitProvision(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("the sandbox is still provisioning what its harness needs; try again once it is ready: %w", err)
	}
	return fmt.Errorf("provision the sandbox: %w", err)
}

// reviveEnv is the environment a terminal comes back with, with the harness's
// hooks and files installed for it.
func (s *Service) reviveEnv(ctx context.Context, exec execs.Exec, harness config.Harness) (map[string]string, error) {
	// A terminal that has never run is still making its first launch, so it
	// takes what its create request added to the environment.
	var requested map[string]string
	if !exec.HasRun() {
		requested = s.requestedEnv(exec.ID)
	}
	env := s.execs.Environment(requested, s.defaultUser)
	env["DISCOBOX_TERMINAL_ID"] = exec.ID
	if s.hookSocketPath != "" {
		env["DISCOBOX_HOOK_SOCKET"] = s.hookSocketPath
	}
	// Hook and file setup is idempotent and re-ensured per run — the previous
	// run's environment may predate a reboot or a config change.
	if err := s.installer.EnsureInstalled(ctx, harness, exec.Workdir, env); err != nil {
		return nil, err
	}
	return env, nil
}

// revivePrompt writes, or finds, the prompt file a terminal comes back with.
// Only a harness reads a prompt: the shell types nothing. The primary's is
// rewritten for every launch; any other terminal's is whatever its create
// request left (keptPrompt).
func (s *Service) revivePrompt(id string, primary, runs bool) (map[string]string, error) {
	switch {
	case !runs:
		return nil, nil
	case primary:
		return s.writePrompt(id, strings.Join(s.bootPrompt, " "))
	default:
		return s.keptPrompt(id)
	}
}

func (s *Service) revive(ctx context.Context, caller execcaller.Caller, id string) (execs.Exec, error) {
	exec, ok := s.execs.Get(ctx, id)
	if !ok {
		return execs.Exec{}, ErrNotFound
	}
	if HarnessID(exec) == "" {
		return execs.Exec{}, fmt.Errorf("exec %s is not a terminal", id)
	}
	if !s.Relaunches(exec) {
		return exec, nil
	}
	caller = s.launchCaller(caller, exec)
	// The sandbox's harness, not the one the record names. A sandbox runs one
	// harness, so the record's can only be that one or one it no longer runs:
	// a config ID is local to a server (ADR 0123), and a discobox transferred
	// to another carries its terminal records here with the source server's ID
	// in them. The record's metadata is written once, so it keeps the harness
	// the terminal was created for; this run is the sandbox's.
	harness, harnessID, err := s.resolveHarness("")
	if err != nil {
		return execs.Exec{}, err
	}
	s.markInstalling(id)
	defer s.unmarkInstalling(id)
	env, err := s.reviveEnv(ctx, exec, harness)
	if err != nil {
		return execs.Exec{}, err
	}
	// Taken only now, and given back if the relaunch fails, so a failed
	// launch does not cost the wakes boot handed over.
	var wake string
	primary := IsPrimary(exec)
	if primary {
		s.recoverWake(exec)
		if wake = s.takeWake(); wake != "" {
			env[WakeEnv] = wake
		}
	}
	giveBack := func() {
		if primary {
			s.returnWake(wake)
		}
	}
	// One with no session to resume runs as a first launch does.
	resume := true
	if !exec.HasRun() && runsHarness(harness, harnessID) {
		resume = false
		if primary && s.primaryState != nil {
			if resume, err = s.primaryState.PrimaryTerminalLaunched(ctx); err != nil {
				giveBack()
				return execs.Exec{}, err
			}
		}
	}
	startup, runnerEnv, err := s.startupCommand(harness, harnessID, primary, resume)
	if err != nil {
		giveBack()
		return execs.Exec{}, err
	}
	maps.Copy(env, runnerEnv)
	promptEnv, err := s.revivePrompt(id, primary, runsHarness(harness, harnessID))
	if err != nil {
		giveBack()
		return execs.Exec{}, fmt.Errorf("write the terminal's prompt: %w", err)
	}
	maps.Copy(env, promptEnv)
	revived, err := s.execs.Relaunch(ctx, caller, execs.RelaunchRequest{
		ID:  id,
		Env: env,
		// No user, as for a launch: the default is s.defaultUser.
		StartupCommand: startup,
		HarnessRunner:  len(runnerEnv) > 0,
	})
	if err != nil {
		giveBack()
		return execs.Exec{}, err
	}
	started, err := s.Start(ctx, caller, revived)
	if err != nil || started.NeverRan() {
		giveBack()
	}
	return started, err
}

// resumeStartupCommand is the command a terminal types when it comes back to a
// harness it has already launched: the harness's relaunch command when it has
// one, its bare command otherwise.
//
// Which command that is was decided at registration, where the convention's
// `discobox-harness-run --resume` was resolved against the reserved shell slug
// (ADR 0086 §3). Nothing here re-derives it: the sandbox knows its harness by
// the config's own id, not by that slug, so it cannot tell the login shell from
// an image that declared nothing.
func resumeStartupCommand(harness config.Harness) []string {
	if len(harness.RelaunchCommand) > 0 {
		return append([]string{}, harness.RelaunchCommand...)
	}
	return append([]string{}, harness.Command...)
}

// WakeEnv is the variable the primary a boot launches carries, whatever
// started the sandbox: the paths of the wakes that fell due and of the notes
// left for the next start, oldest first, one per line (ADR 26-10-16-337 §7,
// ADR 26-11-17-583).
// What the harness's wrapper does with them is its own business; an
// environment variable, unlike an argument, is ignored by a program that does
// not know it.
const WakeEnv = "DISCOBOX_WAKE"

// HandWake adds wakes and notes to what the boot's launch of the primary
// terminal carries in WakeEnv, and reports whether it will carry them. Boot
// calls it before it ensures the primary, which is the only place a wake is
// handed over; whichever launches the primary first — boot or an attach that
// beat it — takes them. A wake its pool names after boot, one the sandbox's
// clock had not reached (ADR 26-12-05-903 §3), joins them only while that
// launch has not taken them yet: false once it has, and the caller keeps the
// wakes for the next start instead.
func (s *Service) HandWake(paths []string) bool {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	if s.wakeTaken {
		return false
	}
	if len(paths) > 0 {
		if s.wake != "" {
			s.wake += "\n"
		}
		s.wake += strings.Join(paths, "\n")
	}
	return true
}

// takeWake returns the wakes the primary's launch carries, once, and ends the
// boot's handover.
func (s *Service) takeWake() string {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	wake := s.wake
	s.wake = ""
	s.wakeTaken = true
	return wake
}

// returnWake gives back the wakes a launch took and did not complete, for the
// next launch of the primary to carry: the boot's handover is not over until
// a launch has carried it, even an empty one, which a wake its pool names
// later may still join.
func (s *Service) returnWake(wake string) {
	s.wakeMu.Lock()
	defer s.wakeMu.Unlock()
	switch {
	case wake == "":
	case s.wake == "":
		s.wake = wake
	default:
		s.wake = wake + "\n" + s.wake
	}
	s.wakeTaken = false
}

func (s *Service) keepRequestedEnv(id string, env map[string]string) {
	if len(env) == 0 {
		return
	}
	s.installingMu.Lock()
	defer s.installingMu.Unlock()
	s.requestEnv[id] = maps.Clone(env)
}

func (s *Service) requestedEnv(id string) map[string]string {
	s.installingMu.Lock()
	defer s.installingMu.Unlock()
	return s.requestEnv[id]
}

// markInstalling records that an exec's harness setup is running.
func (s *Service) markInstalling(id string) {
	s.installingMu.Lock()
	s.installing[id] = struct{}{}
	s.installingMu.Unlock()
}

// unmarkInstalling clears an exec's installing marker once install finishes.
func (s *Service) unmarkInstalling(id string) {
	s.installingMu.Lock()
	delete(s.installing, id)
	s.installingMu.Unlock()
}

// IsInstalling reports whether an exec's harness setup is still running.
// The mapper uses it to project the terminal-layer "installing" phase.
func (s *Service) IsInstalling(id string) bool {
	s.installingMu.Lock()
	_, ok := s.installing[id]
	s.installingMu.Unlock()
	return ok
}

// Metadata keys the terminal layer sets on its execs to express terminal-ness.
// No request may set one (the server's agentMetadata).
const (
	MetadataHarnessID = "harnessId"
	MetadataPrimary   = "primary"
)

// HarnessID returns the harness an exec was created for, if it is a terminal-mode
// exec, reading the value the terminal layer stored in metadata.
func HarnessID(e execs.Exec) string { return e.Metadata[MetadataHarnessID] }

// IsPrimary reports whether an exec is the sandbox's primary terminal.
func IsPrimary(e execs.Exec) bool { return e.Metadata[MetadataPrimary] == "true" }

// PrimaryExecID is the virtual exec id that always resolves to the sandbox's
// current primary terminal. Attaching or starting it relaunches a stopped
// primary that Relaunches allows (see ResolvePrimary) rather than addressing a fixed, possibly dead
// exec. The control plane proxies exec ids opaquely, so clients simply use this
// value in place of a real exec id.
const PrimaryExecID = "primary"

// ResolvePrimary ensures the primary terminal is live — relaunching it with the
// harness's relaunch command when it has stopped and Relaunches allows it — and
// returns it.
//
// It returns the terminal the launch actually produced rather than re-scanning,
// so an attach connects to the exec it waited behind. Only when there was
// nothing to launch does it fall back to a scan, which prefers a
// running/starting primary and otherwise takes the most recent one (e.g. one
// that just exited, so a late attacher can still replay it).
//
// A launch it begins is caller's (launchCaller).
func (s *Service) ResolvePrimary(ctx context.Context, caller execcaller.Caller) (execs.Exec, error) {
	exec, err := s.ensurePrimary(ctx, caller, s.bootPrompt)
	if err != nil {
		return execs.Exec{}, err
	}
	if strings.TrimSpace(exec.ID) != "" {
		return exec, nil
	}
	if exec, ok := selectLivePrimary(s.List(ctx)); ok {
		return exec, nil
	}
	return execs.Exec{}, execs.ErrNotFound
}

// CurrentPrimary returns the sandbox's current primary terminal without
// relaunching it. It is the read-only counterpart to ResolvePrimary, used for
// status reads (e.g. a client's attach done-check) that must observe a genuine
// exit rather than trigger a resume.
func (s *Service) CurrentPrimary(ctx context.Context) (execs.Exec, bool) {
	return selectLivePrimary(s.List(ctx))
}

// PrimaryProgramStatus observes the current primary without launching one.
// Errors from its shim are preserved rather than mistaken for an absent report.
func (s *Service) PrimaryProgramStatus(ctx context.Context) (*programstatus.Status, error) {
	e, ok := s.CurrentPrimary(ctx)
	if !ok {
		return nil, nil
	}
	return s.execs.ProgramStatus(ctx, e.ID)
}

// selectLivePrimary picks the primary terminal to attach to: a running/starting
// one if present, else the most recently created primary (e.g. one that just
// exited, so a late attacher can still replay it).
func selectLivePrimary(list []execs.Exec) (execs.Exec, bool) {
	var newest *execs.Exec
	for i := range list {
		e := &list[i]
		if !IsPrimary(*e) {
			continue
		}
		if e.Status == execs.StatusStarting || e.Status == execs.StatusRunning {
			return *e, true
		}
		if newest == nil || e.CreatedAt.After(newest.CreatedAt) {
			newest = e
		}
	}
	if newest != nil {
		return *newest, true
	}
	return execs.Exec{}, false
}

// ShellHarnessID names the fallback harness a terminal runs when no harness config
// resolves: an interactive login shell. Every sandbox gets a default terminal,
// so a harnessless sandbox is a shell session rather than an empty sandbox.
const ShellHarnessID = "shell"

// EnsurePrimary launches the sandbox's primary terminal on sandbox start. Every
// sandbox has one: on the first start it runs the resolved harness with the
// sandbox prompt in the file PromptFileEnv names, and on subsequent starts it
// revives the existing primary record in place (ADR 0038), under the same exec
// id, running the harness's relaunch command, or its run command when the
// primary has never run. When no harness is configured it runs a plain shell.
// It is a no-op when a live primary terminal already exists.
//
// A primary that never ran (its shim died before answering, or its command
// could not be run) is launched again, once after a short pause and once more
// when the whole provisioning run is over: a box is still being set up when its
// primary first starts, and nothing else would start it until a client
// attached.
func (s *Service) EnsurePrimary(ctx context.Context, prompt []string) error {
	err := s.bootPrimary(ctx, prompt)
	for _, wait := range []func(context.Context) error{pausePrimaryRetry, s.awaitProvisionRun} {
		failed, ok := s.primaryThatNeverRan(ctx)
		if !ok {
			return err
		}
		slog.WarnContext(ctx, "the primary terminal never ran; launching it again",
			"exec", failed.ID, "error", failed.Error)
		if wait != nil {
			// A provisioning run that failed is no reason not to try; the
			// agent stopping is.
			if waitErr := wait(ctx); waitErr != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
		// Asked again: an attach may have run it, or a client stopped or
		// deleted it, while this waited.
		if _, ok := s.primaryThatNeverRan(ctx); !ok {
			return nil
		}
		_, err = s.ensurePrimary(ctx, primaryLaunch, prompt)
	}
	if failed, ok := s.primaryThatNeverRan(ctx); ok && err == nil {
		return fmt.Errorf("the primary terminal never ran: %s", failed.Error)
	}
	return err
}

// bootPrimary is the launch of the primary this agent makes at its start.
func (s *Service) bootPrimary(ctx context.Context, prompt []string) error {
	defer s.bootLaunched.Store(true)
	_, err := s.ensurePrimary(ctx, primaryLaunch, prompt)
	return err
}

// primaryRetryPause is how long the boot waits before it first launches a
// primary that never ran again.
const primaryRetryPause = 2 * time.Second

func pausePrimaryRetry(ctx context.Context) error {
	select {
	case <-time.After(primaryRetryPause):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// primaryThatNeverRan is the primary terminal when its last launch failed
// without running anything, and nobody stopped it.
func (s *Service) primaryThatNeverRan(ctx context.Context) (execs.Exec, bool) {
	exec, ok := s.CurrentPrimary(ctx)
	if !ok || !exec.NeverRan() || exec.Stopped {
		return execs.Exec{}, false
	}
	return exec, true
}

// ensurePrimary brings the primary terminal up and returns it, collapsing
// concurrent callers onto a single launch.
//
// Boot launches the primary in a goroutine started just before the HTTP server
// begins serving, so boot and a first attach are concurrent by construction —
// and since clients do not poll for a primary before attaching (ADR 0039),
// the attach arrives squarely inside that window.
//
// The whole decision runs under the latch, not just the launch: the record
// exists in `starting` from the moment execs.Create writes it, long before its
// shim is listening, so a caller that checked liveness outside the latch would
// return a terminal nothing can attach to yet.
func (s *Service) ensurePrimary(ctx context.Context, caller execcaller.Caller, prompt []string) (execs.Exec, error) {
	// A launch in flight is joined, and a primary still running needs no
	// launch: neither waits, since an agent restart provisions again under a
	// harness that never stopped, and attaching to it must not wait on that
	// run or fail with it.
	if _, running := s.runningPrimary(ctx); !running && !s.launching(primaryLaunchKey) {
		if err := s.awaitProvisioned(ctx); err != nil {
			return execs.Exec{}, err
		}
	}
	return s.singleFlightLaunch(ctx, primaryLaunchKey, func(ctx context.Context) (execs.Exec, error) {
		return s.launchPrimary(ctx, caller, prompt)
	})
}

// primaryLaunchKey is the single-flight key for bringing the primary terminal
// up. It is deliberately the virtual primary exec id, which is not a real exec
// id, so it can never collide with a revive keyed by a terminal's own id.
//
// A revive the primary launch decides on is keyed by the record's id, not by
// this, so an attach addressing that terminal directly contends on the same
// key rather than reviving it a second time.
const primaryLaunchKey = PrimaryExecID

// singleFlightLaunch runs fn for key, collapsing concurrent callers onto one
// run and handing them all its result.
//
// Bringing a terminal up is a check-then-act — read the record, decide it needs
// launching, then create or relaunch it — and nothing underneath serializes it:
// execs.Manager locks only each single write to a record, never a
// decision spanning a read and a launch, and List re-reads from disk. Two
// callers therefore both decide to act. For a first launch that means two
// primary terminals and a prompt that runs twice; for a revive it is worse than
// duplicated work, because both compute the next unit generation from the same
// stale record and land on the same unit name, and the second run's
// os.Remove(SocketPath) deletes the socket the first run's shim just bound.
//
// fn runs under a context detached from whichever caller started it: an attach
// that times out, or a client that disconnects, must not abort a launch that
// other joiners — or boot — are waiting on. Each joiner waits under its own
// context instead. The key is released before the result is published, so a
// failed launch is reported to everyone joined to it and the next caller
// retries rather than inheriting the failure.
func (s *Service) singleFlightLaunch(ctx context.Context, key string, fn func(context.Context) (execs.Exec, error)) (execs.Exec, error) {
	s.launchMu.Lock()
	if launch, ok := s.launches[key]; ok {
		// Someone is already launching this terminal. Join them: their result
		// is ours.
		s.launchMu.Unlock()
		return s.awaitLaunch(ctx, launch)
	}
	launch := &terminalLaunch{done: make(chan struct{})}
	s.launches[key] = launch
	s.launchMu.Unlock()
	go func() {
		exec, err := fn(context.WithoutCancel(ctx))
		s.launchMu.Lock()
		if s.launches[key] == launch {
			delete(s.launches, key)
		}
		s.launchMu.Unlock()
		launch.exec, launch.err = exec, err
		close(launch.done)
	}()
	return s.awaitLaunch(ctx, launch)
}

// awaitLaunch waits for a launch to finish under the caller's own context,
// which is what bounds an attach's wait for a slow harness install.
func (s *Service) awaitLaunch(ctx context.Context, launch *terminalLaunch) (execs.Exec, error) {
	select {
	case <-launch.done:
		return launch.exec, launch.err
	case <-ctx.Done():
		return execs.Exec{}, ctx.Err()
	}
}

// livePrimary is the primary terminal that makes a launch unnecessary: one
// already starting or running. It is deliberately narrower than
// selectLivePrimary, which also settles for an exited primary.
func livePrimary(list []execs.Exec) (execs.Exec, bool) {
	for _, existing := range list {
		if IsPrimary(existing) && (existing.Status == execs.StatusStarting || existing.Status == execs.StatusRunning) {
			return existing, true
		}
	}
	return execs.Exec{}, false
}

// launchPrimary brings the primary terminal up and returns it: a dead primary is
// revived under its own id (ADR 0038), and only a sandbox with no primary record
// at all gets a fresh one. It runs under the primary launch key, so it is never
// concurrent with itself.
func (s *Service) launchPrimary(ctx context.Context, caller execcaller.Caller, prompt []string) (execs.Exec, error) {
	caller = s.primaryLaunchCaller(caller)
	var newest *execs.Exec
	for _, existing := range s.List(ctx) {
		if !IsPrimary(existing) {
			continue
		}
		if s.execs.LeftStarting(existing) {
			ended, err := s.endLeftPrimary(ctx, existing)
			if err != nil {
				return execs.Exec{}, err
			}
			existing = ended
		}
		if existing.Status == execs.StatusStarting || existing.Status == execs.StatusRunning {
			return existing, nil
		}
		if newest == nil || existing.CreatedAt.After(newest.CreatedAt) {
			e := existing
			newest = &e
		}
	}
	if newest != nil {
		// A dead primary is revived under its own id, never replaced by a
		// sibling record. Newest wins over records that predate ADR 0038.
		// Revive latches on that id, so an attach addressing this terminal
		// directly joins this revive instead of starting a second one.
		return s.Revive(ctx, caller, newest.ID)
	}
	// Nothing has ever run in this sandbox, so this is the launch that would
	// run against a source that has not arrived. A revive above is past this
	// point by construction: the terminal it revives could not have been
	// created before the source was there.
	if s.awaitSources != nil {
		if err := s.awaitSources(ctx); err != nil {
			return execs.Exec{}, fmt.Errorf("wait for the sandbox's source: %w", err)
		}
	}
	harness, harnessID, err := s.resolveHarness("")
	if err != nil {
		// A genuine misconfiguration (a requested harness that doesn't match the
		// sandbox's resolved harness). The absent-harness case is not an error: it
		// resolves to the shell harness.
		return execs.Exec{}, err
	}
	launched := false
	if s.primaryState != nil {
		if launched, err = s.primaryState.PrimaryTerminalLaunched(ctx); err != nil {
			return execs.Exec{}, err
		}
	}
	if !launched {
		// The image's skills, the repository's own and the ones the sandbox
		// was created with, installed on the sandbox's first launch and never
		// again (see skills.go). It sits here rather than in the installer
		// that runs before every terminal because the copies belong to the
		// harness once they land. A created-with skill the sandbox refuses
		// fails this launch, as an unreadable skills directory does: the
		// control plane refuses the same skills at create, so reaching it
		// here means the two disagree, which is a bug to see, not to skip.
		if err := s.installSkills(); err != nil {
			return execs.Exec{}, err
		}
	}
	request := primaryCreateRequest(harness, harnessID, prompt, launched)
	wake := s.takeWake()
	if wake != "" {
		request.Env = map[string]string{WakeEnv: wake}
	}
	created, err := s.Create(ctx, caller, request)
	if err != nil {
		s.returnWake(wake)
		return execs.Exec{}, err
	}
	started, err := s.Start(ctx, caller, created)
	if err != nil {
		s.returnWake(wake)
		return execs.Exec{}, err
	}
	if started.NeverRan() {
		s.returnWake(wake)
	}
	return started, nil
}

// endLeftPrimary ends a primary terminal an earlier agent left starting, so the
// launch that found it relaunches it. Nothing else would: the start of its
// command was that agent's to ask for, and a primary that is starting is
// otherwise taken for one being launched. A revive of it in flight is left to
// finish, since that is what is launching it now.
func (s *Service) endLeftPrimary(ctx context.Context, exec execs.Exec) (execs.Exec, error) {
	if s.launching(exec.ID) {
		return exec, nil
	}
	return s.execs.EndLeftLaunch(ctx, exec.ID)
}

// recoverWake gives this agent's launch the wakes an earlier agent took into a
// launch of the primary that ran nothing. It reads them off the failed run,
// since the status reconcile may have recorded that failure before any launch
// looked at it.
func (s *Service) recoverWake(exec execs.Exec) {
	if !execs.EndedLeft(exec) {
		return
	}
	s.wakeMu.Lock()
	recovered := s.wakeRecovered
	s.wakeRecovered = true
	s.wakeMu.Unlock()
	if !recovered {
		s.returnWake(exec.Env[WakeEnv])
	}
}

// markPrimaryLaunched records that the primary's harness has run, so a later
// launch resumes its session. It never fails the start: a client starts the
// running primary on every attach, and the record keeps that it ran
// (execs.Exec.HasRun). The mark is written once.
func (s *Service) markPrimaryLaunched(ctx context.Context) {
	if s.primaryState == nil {
		return
	}
	launched, err := s.primaryState.PrimaryTerminalLaunched(ctx)
	if err == nil && !launched {
		err = s.primaryState.MarkPrimaryTerminalLaunched(ctx)
	}
	if err != nil {
		slog.WarnContext(ctx, "record that the primary terminal has launched", "error", err)
	}
}

func primaryCreateRequest(harness config.Harness, harnessID string, prompt []string, launched bool) CreateRequest {
	req := CreateRequest{primary: true}
	switch {
	// A shell takes no prompt (it would try to run it as a command) and no
	// session to resume; it is the same interactive shell on every start.
	case harnessID == ShellHarnessID || len(harness.Command) == 0:
	// A harness that has already launched comes back on its resume command, and
	// still carries the prompt: the launch that was supposed to consume it is
	// exactly the one that may have failed (ADR 0086 §4, ADR 26-12-01-209 §1).
	case launched:
		req.resume = true
		req.Prompt = strings.Join(prompt, " ")
	default:
		req.Prompt = strings.Join(prompt, " ")
	}
	return req
}

// resolveHarness selects the harness for a terminal. The sandbox has exactly
// one resolved harness (ADR 0012 §2, already merged by pool-agent's
// Effective() call before boot) or none at all, in which case the shell
// fallback is used. An explicit request must match the resolved harness (or
// name the shell harness); there is nothing else left to resolve at boot.
func (s *Service) resolveHarness(requested string) (config.Harness, string, error) {
	requested = strings.TrimSpace(requested)
	if strings.TrimSpace(s.harness.ID) == "" {
		if requested != "" && requested != ShellHarnessID {
			return config.Harness{}, "", fmt.Errorf("harness %q is not configured", requested)
		}
		return config.Harness{ID: ShellHarnessID, Name: "Shell"}, ShellHarnessID, nil
	}
	if requested != "" && requested != s.harness.ID {
		return config.Harness{}, "", fmt.Errorf("harness %q is not configured", requested)
	}

	return s.harness, s.harness.ID, nil
}

// --- Installers ---

type CompositeInstaller struct {
	Installers []Installer
}

func (i CompositeInstaller) EnsureInstalled(ctx context.Context, harness config.Harness, workdir string, env map[string]string) error {
	for _, installer := range i.Installers {
		if installer == nil {
			continue
		}
		if err := installer.EnsureInstalled(ctx, harness, workdir, env); err != nil {
			return err
		}
	}
	return nil
}

func (i CompositeInstaller) RestoreSecretFiles(ctx context.Context, harness config.Harness, env map[string]string) ([]string, error) {
	var restored []string
	for _, installer := range i.Installers {
		if installer == nil {
			continue
		}
		paths, err := installer.RestoreSecretFiles(ctx, harness, env)
		// A failed pass can have rewritten files first.
		restored = append(restored, paths...)
		if err != nil {
			return restored, err
		}
	}
	return restored, nil
}

// FileInstaller writes a harness's configured files into its home directory.
type FileInstaller struct {
	// User is the run user, already resolved through every layer the exec
	// path uses. Nil means the manifest named nobody and the harness inherits
	// this process's identity, which is still an identity with a home.
	User *execs.User
	// HomeDirectory is the manifest's explicit home, when it carries one.
	HomeDirectory string
	// Secrets is the fresh sentinel map, including file-only credentials.
	Secrets func() map[string]string
	// Metadata is the fresh secret metadata: which variables are sign-ins
	// and which they displace.
	Metadata func() map[string]sandboxconfig.SecretMetadata
	// History is every sentinel the box was delivered. Nil keeps none, so
	// only the current sentinels count as delivered.
	History *SentinelHistory
	// Installed is the digest of each harness file, not a credential
	// document, that the installer last wrote. Nil keeps none, so every such
	// file is written at each launch.
	Installed *InstalledFiles
}

// EnsureInstalled writes the harness's files into the run user's home, each
// credential document as a restore would keep it, and publishes the
// launchers' sentinel context. It holds the credential lock throughout, so a
// launcher's credential writer never interleaves with it, and waits for that
// lock up to installLockWait.
func (i FileInstaller) EnsureInstalled(ctx context.Context, harness config.Harness, _ string, env map[string]string) error {
	home, err := resolveHomeDir(i.HomeDirectory, i.User, env)
	if err != nil {
		if len(harness.Files) == 0 && !i.publishes() {
			return nil
		}
		return fmt.Errorf("harness %q has files to install but %w", harness.ID, err)
	}
	home = filepath.Clean(home)
	// A harness with nothing to write, and no context to publish or take
	// back, takes no lock: the shell harness of a box with no credential
	// files never opens the box's .config/discobox.
	if len(harness.Files) == 0 && !i.publishes() {
		// A context cannot be there when a directory on its way is missing or
		// is not a directory.
		if _, err := os.Lstat(filepath.Join(home, sentinelContextPath)); errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil
		}
	}
	release, err := lockCredentials(ctx, home, i.User, installLockWait)
	if err != nil {
		return err
	}
	defer release()
	if err := i.publish(home); err != nil {
		return err
	}
	documents, err := i.credentialDocuments(harness)
	if err != nil {
		return err
	}
	for _, document := range documents {
		// What an install puts in a credential document is what a restore
		// keeps there, a login made in the box included (ADR 26-12-23-117
		// §1).
		if _, err := i.restore(harness.Declaration, home, document, true); err != nil {
			// A file the harness is not given, or one a link takes out of
			// the home, is the box's own: it is no reason to fail a launch.
			if document.configured && !errors.Is(err, errLinksOutOfHome) {
				return fmt.Errorf("harness %q file %q: %w", harness.ID, document.path, err)
			}
			slog.Warn("leave a harness credential file alone", "harness", harness.ID, "path", document.path, "error", err)
		}
	}
	for _, file := range harness.Files {
		path, err := homeRelativePath(home, file.Path)
		if err != nil {
			return fmt.Errorf("harness %q file %q: %w", harness.ID, file.Path, err)
		}
		if harness.Credential(file.Path) {
			continue
		}
		content := file.Content
		// Any other file is written when it is missing, or when what is
		// delivered differs from what was last written there, so an edit
		// made in the box lasts until the harness config changes the file.
		if i.Installed.Current(file.Path, content) {
			if _, err := os.Lstat(path); err == nil {
				continue
			} else if !errors.Is(err, fs.ErrNotExist) {
				return fmt.Errorf("harness %q file %q: %w", harness.ID, file.Path, err)
			}
		}
		if err := writeHarnessFile(path, content, file.CreateOnly, nil, i.uid(), i.gid()); err != nil {
			return fmt.Errorf("harness %q file %q: %w", harness.ID, file.Path, err)
		}
		// The file is written, so a record that can't be written down only
		// costs a later launch writing the file again, over any edit made
		// in the box since. That is no reason to fail this launch.
		if err := i.Installed.Record(file.Path, content); err != nil {
			slog.Warn("record the installed harness file; a later launch may write it again", "harness", harness.ID, "path", file.Path, "error", err)
		}
	}
	return nil
}

// publishes reports whether there is a context for the launchers to read:
// a sentinel delivered, or a sign-in.
func (i FileInstaller) publishes() bool {
	return len(i.sentinels()) > 0 || sandboxconfig.HasSignIn(i.metadata())
}

// publish records the sentinels the box is delivered now in the history and
// writes the launchers' context from it, for every harness: a launcher reads
// it for the sentinels it writes and for which variables are sign-ins (ADR
// 26-12-18-506 §5). It writes while there is something to say, and while a
// context is there, so a sign-out reaches the launcher, which then removes
// what it wrote.
func (i FileInstaller) publish(home string) error {
	sentinels := i.sentinels()
	var known map[string][]string
	if i.History != nil {
		var err error
		if known, err = i.History.Record(sentinels); err != nil {
			return fmt.Errorf("record the delivered sentinels: %w", err)
		}
	}
	if !i.publishes() {
		// With no context there is no sign-out to deliver. Any other
		// failure to look is the write's to report.
		if _, err := os.Lstat(filepath.Join(home, sentinelContextPath)); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
	}
	return publishSentinelContext(home, i.User, sentinels, known, i.metadata())
}

func (i FileInstaller) metadata() map[string]sandboxconfig.SecretMetadata {
	if i.Metadata == nil {
		return nil
	}
	return i.Metadata()
}

func (i FileInstaller) sentinels() map[string]string {
	if i.Secrets != nil {
		return i.Secrets()
	}
	return nil
}

// uid and gid are who the installed files belong to: the resolved run user,
// or nobody in particular when the harness inherits this process's identity —
// which is what the files already get by being written by it.
func (i FileInstaller) uid() *int64 {
	if i.User == nil {
		return nil
	}
	return i.User.UID
}

func (i FileInstaller) gid() *int64 {
	if i.User == nil {
		return nil
	}
	return i.User.GID
}

// resolveHomeDir resolves the home directory to install a sandbox's own files
// into — a harness's files, a repository's skills — exactly as the exec layer
// resolves HOME for the process that will read them: an explicit home, then the
// run user execs.HomeDir yields against the harness env, then this process's
// own $HOME.
//
// It asks the exec layer rather than resolving again from the manifest. The
// manifest is one of three layers — the image's own identity is another — and
// resolving from it alone fails wherever the manifest names nobody, which is
// every sandbox the server creates for itself. The retired configure sandbox
// was created with no user at all, and installing a harness's files into it
// died on a home the exec running two lines later had no trouble finding
// (ADR 0025 §5).
func resolveHomeDir(explicit string, user *execs.User, env map[string]string) (string, error) {
	if home := strings.TrimSpace(explicit); home != "" {
		return home, nil
	}
	if home := execs.HomeDir(user, env); home != "" {
		return home, nil
	}
	if home := strings.TrimSpace(os.Getenv("HOME")); home != "" {
		return home, nil
	}
	return "", errors.New("no home directory could be resolved for the run user")
}

func homeRelativePath(home, requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return "", errors.New("path is required")
	}
	if filepath.IsAbs(requested) {
		return "", fmt.Errorf("path %q must be relative to the home directory", requested)
	}
	cleaned := filepath.Clean(filepath.Join(home, requested))
	rel, err := filepath.Rel(home, cleaned)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes home directory", requested)
	}
	return cleaned, nil
}

// writeHarnessFile writes content to path, keeping the permissions of a file
// already there. previous, when not nil, is what the file must still hold for
// it to be replaced (errChangedUnderneath).
func writeHarnessFile(path, content string, createOnly bool, previous []byte, uid, gid *int64) error {
	createdDirs, err := mkdirAllTracked(filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	if createOnly {
		if info, err := os.Stat(path); err == nil {
			if info.IsDir() {
				return fmt.Errorf("%s is a directory", path)
			}
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if uid != nil && gid != nil {
		for _, created := range createdDirs {
			if err := os.Chown(created, int(*uid), int(*gid)); err != nil {
				return err
			}
		}
	}
	// Written beside the file and renamed over it, durably, so whatever reads
	// it sees the old file or the new one and never half of one: a harness
	// reads these as it starts.
	temp, err := fsdurable.Create(path, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = temp.Discard() }()
	if _, err := temp.WriteString(content); err != nil {
		return err
	}
	// Never wider than the file it replaces: it may hold a real token for a
	// provider Discobox delivers nothing for.
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := temp.Chmod(mode); err != nil {
		return err
	}
	if uid != nil && gid != nil {
		if err := temp.Chown(int(*uid), int(*gid)); err != nil {
			return err
		}
	}
	if createOnly {
		// Linked rather than renamed, because a link does not replace: the
		// Stat above and this are two steps, and between them another install
		// — or the harness itself, which rewrites a createOnly file — can have
		// made the file this must not overwrite. Synced, since a file that
		// exists is never written again: one a hard stop left empty would be
		// the harness's for good.
		if err := temp.CommitNew(); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
		return nil
	}
	if previous != nil {
		if err := unchanged(path, previous); err != nil {
			return err
		}
	}
	return temp.Commit()
}

// mkdirAllTracked behaves like os.MkdirAll but returns the directories it
// actually created, so callers can chown only new paths and leave pre-existing
// directory ownership untouched.
func mkdirAllTracked(path string, perm os.FileMode) ([]string, error) {
	path = filepath.Clean(path)
	if info, err := os.Stat(path); err == nil {
		if !info.IsDir() {
			return nil, fmt.Errorf("%s exists and is not a directory", path)
		}
		return nil, nil
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	var created []string
	if parent := filepath.Dir(path); parent != path {
		parentCreated, err := mkdirAllTracked(parent, perm)
		if err != nil {
			return nil, err
		}
		created = append(created, parentCreated...)
	}
	if err := os.Mkdir(path, perm); err != nil && !os.IsExist(err) {
		return nil, err
	}
	return append(created, path), nil
}

// --- shared helpers ---

func cloneHarness(in config.Harness) config.Harness {
	out := in
	out.Command = append([]string{}, in.Command...)
	out.RelaunchCommand = append([]string{}, in.RelaunchCommand...)
	out.Files = append([]config.HarnessFile{}, in.Files...)
	return out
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

// CurrentHarnessID is the sandbox's selected harness, independent of a
// terminal's immutable creation metadata (ADR 26-10-24-650).
func (s *Service) CurrentHarnessID() string {
	if s.harness.ID != "" {
		return s.harness.ID
	}
	return ShellHarnessID
}
