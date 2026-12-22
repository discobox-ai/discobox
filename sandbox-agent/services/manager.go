package services

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/desktop"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/ports"
)

// Metadata keys tagging the exec that runs a service. The id is the join —
// everything addressing a service resolves through it (ADR 0070 §2) — and the
// name rides along so a client reading only the exec listing can title a
// session without a second request.
const (
	MetadataServiceID   = "serviceId"
	MetadataServiceName = "serviceName"
)

// Status is a service's state, derived from the exec running it. It is not
// execs.Status: a service that has never run and one that was stopped are both
// simply stopped here, and "lost" is a fact about a systemd unit that a
// service's reader has no use for.
type Status string

const (
	// StatusStopped is a service that is not running and was not left that way
	// by failing: never started, or stopped on request.
	StatusStopped Status = "stopped"
	// StatusStarting is an exec created but whose process has not launched yet.
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	// StatusExited is a service whose process ended by itself, successfully.
	// Nothing restarts it (ADR 0070 §4).
	StatusExited Status = "exited"
	// StatusFailed is a service whose process ended with a non-zero status, or
	// that could not be started at all.
	StatusFailed Status = "failed"
)

// Service is a declaration together with the run of it, which is what every
// caller of this package actually wants.
type Service struct {
	Definition

	Status Status
	// ExecID is the exec running this service, empty when none ever has. It is
	// durable across restarts (ADR 0038), so a client keyed on it — the
	// workspace's tabs — keeps its place when a service is restarted.
	ExecID    string
	PID       int64
	ExitCode  *int64
	StartedAt *time.Time
	ExitedAt  *time.Time
	// Error is why the last run failed, empty when it did not.
	Error string
	// AccessToken is the secret the page this service serves requires, for an
	// image declaration ManagerConfig.AccessTokens names; empty otherwise.
	AccessToken string
}

// ManagerConfig wires the service layer to the exec primitive it runs on.
type ManagerConfig struct {
	Execs *execs.Manager
	// AwaitFeatures waits for provisioning dependencies; nil means no provisioning.
	AwaitFeatures func(context.Context, []string) error
	// Root is the repository root services are declared in and run in: the
	// sandbox's primary source directory, which DirName is resolved under and
	// which is also where an exec that names no workdir starts.
	Root string
	// BuiltinDir is where the image's own declarations live. Empty uses
	// BuiltinDir, which is where the image installs them.
	BuiltinDir string
	// FeatureOff reports whether the box turned a feature off, which drops
	// the image's declarations that belong to it; nil turns nothing off.
	FeatureOff func(feature string) bool
	// AccessTokens names, by service id, the file holding the access token a
	// client opening that service's page has to carry: the desktop's
	// (desktop.TokenPath). Only the image's declarations get one, so a
	// repository declaring the same id is never handed it.
	AccessTokens map[string]string
}

// Manager runs the sandbox's declared services.
//
// It holds no service state of its own. Declarations are re-read from disk on
// every listing, so a file added or edited while the sandbox is up is seen
// immediately (ADR 0070 §5), and run state is the exec record — which means
// two clients, or a client and the boot flow, cannot hold different ideas of
// what is running.
type Manager struct {
	execs         *execs.Manager
	awaitFeatures func(context.Context, []string) error
	root          string
	// builtinDir is where the image's own declarations live. A field rather
	// than the constant directly so a test can point it somewhere real.
	builtinDir string
	featureOff func(feature string) bool
	// accessTokens is ManagerConfig.AccessTokens.
	accessTokens map[string]string

	// lifecycle serializes start/stop/restart per service id. Deciding whether
	// to create an exec or relaunch the existing one is a check-then-act over
	// records nothing else serializes (execs.Manager locks single record writes,
	// not a decision spanning a read and a launch),
	// and boot's autostart overlaps a client's first `service start` by
	// construction. Two unserialized starts give one service two execs, only
	// one of which any later stop can find.
	mu        sync.Mutex
	lifecycle map[string]*sync.Mutex
	// booted is the declarations EnsureStarted launched this boot, and
	// refused is those of them provisioning refused this boot, because a
	// feature they need failed: what a reprovision may start
	// (StartReprovisioned). Guarded by mu. An exec record cannot say this:
	// it outlives the boot, so a service that ran before may have been
	// refused this time.
	booted  map[string]bool
	refused map[string]bool
}

var ErrNotFound = errors.New("service not found")

func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Execs == nil {
		return nil, errors.New("shared exec manager is required")
	}
	if strings.TrimSpace(cfg.Root) == "" {
		return nil, errors.New("service root is required")
	}
	builtinDir := cfg.BuiltinDir
	if strings.TrimSpace(builtinDir) == "" {
		builtinDir = BuiltinDir
	}
	return &Manager{
		execs:         cfg.Execs,
		awaitFeatures: cfg.AwaitFeatures,
		root:          cfg.Root,
		builtinDir:    builtinDir,
		featureOff:    cfg.FeatureOff,
		accessTokens:  cfg.AccessTokens,
		lifecycle:     map[string]*sync.Mutex{},
		booted:        map[string]bool{},
		refused:       map[string]bool{},
	}, nil
}

// discover is every declaration, less the image's for a feature the box
// turned off: the desktop's port is not served when the desktop is off.
func (m *Manager) discover() ([]Definition, error) {
	defs, err := Discover(m.builtinDir, m.root)
	if err != nil || m.featureOff == nil {
		return defs, err
	}
	return slices.DeleteFunc(defs, func(def Definition) bool {
		return def.Builtin && def.Feature != "" && m.featureOff(def.Feature)
	}), nil
}

// List is every declared service with the state of its run, in declaration
// order. ctx bounds the exec listing that run state is read from.
func (m *Manager) List(ctx context.Context) ([]Service, error) {
	defs, err := m.discover()
	if err != nil {
		return nil, err
	}
	byService := m.execsByService(ctx)
	out := make([]Service, 0, len(defs))
	for _, def := range defs {
		out = append(out, m.project(def, byService[def.ID]))
	}
	return out, nil
}

// declaredProtocol maps a declared port's stated protocol onto the vocabulary
// the probe produces. Anything not stated — which parsePorts has already
// restricted to the empty string — is ProtocolUnknown, the value that queues a
// probe.
func declaredProtocol(declared string) ports.Protocol {
	switch declared {
	case "http":
		return ports.ProtocolHTTP
	case "https":
		return ports.ProtocolHTTPS
	case "tcp":
		return ports.ProtocolTCP
	case "udp":
		return ports.ProtocolUDP
	default:
		return ports.ProtocolUnknown
	}
}

// Declarations is every port the repository's declarations name, deduplicated
// and in declaration order, each carrying the service that named it. It is what
// the listening-port watcher folds into its snapshot so a declared port is
// reported whatever procfs shows (ADR 0076), and it reads the declarations
// rather than the exec records deliberately: a port is declared by a file, not
// by a run, and the script that published it has usually exited by the time the
// port matters.
//
// A port with a stated protocol is believed rather than measured, and is never
// connected to (ADR 26-09-05-409, image-declared services). Each port carries
// its own transport and stated protocol (ADR 26-11-24-806). One that states
// none is probed, as every port was before. That is the whole difference, and it matters most for
// a socket-activated service, where connecting to the port is what starts it.
//
// A declaration that cannot run still contributes its ports. The file says the
// port exists; a missing executable bit says nothing about that either way.
func (m *Manager) Declarations() ([]ports.Declaration, error) {
	defs, err := m.discover()
	if err != nil {
		return nil, err
	}
	var out []ports.Declaration
	// A UDP port and a TCP port of the same number are two ports (ADR 0109),
	// so a declaration of one does not shadow the other.
	type declaredPort struct {
		port int
		udp  bool
	}
	seen := map[declaredPort]struct{}{}
	for _, def := range defs {
		for _, port := range def.Ports {
			key := declaredPort{port: port.Number, udp: port.UDP()}
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, ports.Declaration{
				Port:        port.Number,
				ServiceID:   def.ID,
				ServiceName: def.Name,
				Protocol:    declaredProtocol(port.Protocol),
			})
		}
	}
	return out, nil
}

// Get is one declared service by id.
func (m *Manager) Get(ctx context.Context, id string) (Service, error) {
	def, err := m.definition(id)
	if err != nil {
		return Service{}, err
	}
	return m.project(def, m.execsByService(ctx)[def.ID]), nil
}

// Start brings a service up, and is a no-op on one that is already running.
//
// A service that has run before is relaunched under its existing exec id
// rather than given a new one, so its identity — and the transcript and the
// tab keyed on it — survives being stopped and started again. The run is
// recorded as caller's.
func (m *Manager) Start(ctx context.Context, caller execcaller.Caller, id string) (Service, error) {
	def, err := m.definition(id)
	if err != nil {
		return Service{}, err
	}
	if !def.Runnable() {
		return Service{}, fmt.Errorf("service %s cannot run: %s", def.ID, def.Problem)
	}
	// Check live state under the lifecycle lock, but never hold it while
	// provisioning waits: Stop must still be able to end a running service.
	unlock := m.lock(def.ID)
	if existing, ok := m.execFor(ctx, def.ID); ok && live(existing) {
		unlock()
		return m.project(def, &existing), nil
	}
	unlock()
	if m.awaitFeatures != nil {
		if err := m.awaitFeatures(ctx, def.Features); err != nil {
			if ctx.Err() == nil {
				m.setRefused(def.ID, true)
			}
			return Service{}, err
		}
	}
	m.setRefused(def.ID, false)
	// Discovery can precede the provisioning plan deciding this owner off.
	if def.Builtin && def.Feature != "" && m.featureOff != nil && m.featureOff(def.Feature) {
		return Service{}, ErrNotFound
	}
	unlock = m.lock(def.ID)
	defer unlock()
	// Another caller may have launched it while we waited; startLocked
	// checks the live state again before creating or relaunching anything.
	exec, err := m.startLocked(ctx, caller, def)
	if err != nil {
		return Service{}, err
	}
	return m.project(def, &exec), nil
}

// Stop ends a service's run and keeps its record, so what it printed is still
// readable and starting it again resumes the same identity.
func (m *Manager) Stop(ctx context.Context, caller execcaller.Caller, id string) (Service, error) {
	def, err := m.definition(id)
	if err != nil {
		return Service{}, err
	}
	unlock := m.lock(def.ID)
	defer unlock()
	exec, ok := m.execFor(ctx, def.ID)
	if !ok {
		// Nothing has ever run it, which is the state stopping asks for.
		return m.project(def, nil), nil
	}
	stopped, err := m.execs.Stop(ctx, caller, exec.ID)
	if err != nil {
		return Service{}, err
	}
	return m.project(def, &stopped), nil
}

// Restart stops a running service and starts it again under the same exec id.
// A service that is not running is simply started, so restart is the verb that
// always ends with it up.
func (m *Manager) Restart(ctx context.Context, caller execcaller.Caller, id string) (Service, error) {
	def, err := m.definition(id)
	if err != nil {
		return Service{}, err
	}
	if !def.Runnable() {
		return Service{}, fmt.Errorf("service %s cannot run: %s", def.ID, def.Problem)
	}
	if m.awaitFeatures != nil {
		if err := m.awaitFeatures(ctx, def.Features); err != nil {
			return Service{}, err
		}
	}
	if def.Builtin && def.Feature != "" && m.featureOff != nil && m.featureOff(def.Feature) {
		return Service{}, ErrNotFound
	}
	unlock := m.lock(def.ID)
	defer unlock()
	if exec, ok := m.execFor(ctx, def.ID); ok && live(exec) {
		if _, err := m.execs.Stop(ctx, caller, exec.ID); err != nil {
			return Service{}, err
		}
	}
	exec, err := m.startLocked(ctx, caller, def)
	if err != nil {
		return Service{}, err
	}
	return m.project(def, &exec), nil
}

// Logs is the transcript of a service's current or last run. A service that has
// never run has no transcript, which is not an error: it is an empty one.
func (m *Manager) Logs(ctx context.Context, id string) ([]execs.LogEntry, error) {
	def, err := m.definition(id)
	if err != nil {
		return nil, err
	}
	exec, ok := m.execFor(ctx, def.ID)
	if !ok {
		return nil, nil
	}
	return m.execs.Logs(ctx, exec.ID)
}

// EnsureStarted starts every runnable declared service, once, and is what the
// sandbox calls at boot.
//
// The launches wait independently for their provisioning dependencies: each is started
// without waiting for the one before it to be ready, so a declaration order is
// a listing order and never a dependency (ADR 0070 §1). A service that fails to
// start is logged and the rest still come up — one broken script must not cost
// you the others.
func (m *Manager) EnsureStarted(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	defs, err := m.discover()
	if err != nil {
		return err
	}
	// A repository that declares none is the ordinary case, so finding nothing
	// is not a warning — but it is also what a boot that ran before the working
	// tree existed looks like, and that was invisible until somebody read the
	// exec table. Say what was looked at and what was found.
	logger.Debug("discovered sandbox service declarations", "root", m.root, "count", len(defs))
	var launches sync.WaitGroup
	seen := make(map[string]bool, len(defs))
	launch := func(def Definition) {
		// Metadata-only and broken declarations have nothing to launch.
		if def.Start == StartNever {
			return
		}
		if !def.Runnable() {
			logger.Warn("skipping sandbox service declaration", "service", def.ID, "file", def.FileName, "problem", def.Problem)
			return
		}
		m.mu.Lock()
		m.booted[def.ID] = true
		m.mu.Unlock()
		launches.Go(func() {
			if _, err := m.Start(ctx, autostart(def), def.ID); err != nil && ctx.Err() == nil {
				logger.Error("start sandbox service", "service", def.ID, "error", err)
			}
		})
	}
	for _, def := range defs {
		seen[def.ID] = true
		launch(def)
	}
	// Provisioning can install image declarations after this boot's initial
	// discovery. Revisit only those: a project declaration added mid-session
	// is deliberately not autostarted. Existing declarations are tried once.
	if m.awaitFeatures != nil {
		// Failure still ends provisioning; each discovered service checks its own
		// dependencies, so an unrelated failure must not suppress this discovery.
		_ = m.awaitFeatures(ctx, nil)
		if ctx.Err() == nil {
			defs, err = m.discover()
			if err == nil {
				for _, def := range defs {
					if def.Builtin && !seen[def.ID] {
						launch(def)
					}
				}
			}
		}
	}

	launches.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	return err
}

// StartReprovisioned starts what a reprovision may have made startable
// (ADR 26-11-11-560): every autostart declaration provisioning refused this
// boot, because a feature it needs failed, and every image declaration this
// boot has not launched, which the run may have installed. A service that
// ran this boot, and one a person stopped, is left as it is, and a
// repository declaration added mid-session is still not autostarted.
func (m *Manager) StartReprovisioned(ctx context.Context, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	defs, err := m.discover()
	if err != nil {
		return err
	}
	var launches sync.WaitGroup
	for _, def := range defs {
		if def.Start == StartNever || !def.Runnable() {
			continue
		}
		m.mu.Lock()
		start := m.refused[def.ID] || def.Builtin && !m.booted[def.ID]
		if start {
			m.booted[def.ID] = true
		}
		m.mu.Unlock()
		if !start {
			continue
		}
		launches.Go(func() {
			if _, err := m.Start(ctx, autostart(def), def.ID); err != nil && ctx.Err() == nil {
				logger.Error("start sandbox service after reprovisioning", "service", def.ID, "error", err)
			}
		})
	}
	launches.Wait()
	return ctx.Err()
}

// autostart is the agent, starting a declared service on its own account: at
// boot, or once a reprovision made it startable. The second is the agent's
// even when somebody asked for the reprovision, since one run can answer
// several requests and starts whatever it finds startable (ADR 26-12-21-903
// §4).
func autostart(def Definition) execcaller.Caller {
	name := def.Name
	if name == "" {
		name = def.ID
	}
	return execcaller.Agent("service " + name)
}

// setRefused records whether provisioning refused a service this boot.
func (m *Manager) setRefused(id string, refused bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if refused {
		m.refused[id] = true
	} else {
		delete(m.refused, id)
	}
}

// startLocked creates or relaunches the service's exec. The caller holds the
// service's lifecycle lock.
func (m *Manager) startLocked(ctx context.Context, caller execcaller.Caller, def Definition) (execs.Exec, error) {
	existing, exists := m.execFor(ctx, def.ID)
	if exists && live(existing) {
		return existing, nil
	}
	if exists {
		// Relaunch re-runs the record's own command under a fresh unit
		// generation, keeping the exec id. Env and user are deliberately left
		// to the manager to re-resolve, so a service picks up the sandbox's
		// current secrets rather than the ones its first run was given.
		//
		// Relaunch prepares the run; Start is what tells the new shim to run
		// it. A relaunch that is never started leaves a service sitting in
		// `starting` with a process that never began.
		relaunched, err := m.execs.Relaunch(ctx, caller, execs.RelaunchRequest{ID: existing.ID})
		if err != nil {
			return relaunched, err
		}
		return m.execs.Start(ctx, caller, relaunched.ID)
	}
	// The script runs through the run user's login shell, so it gets the PATH,
	// the profile and the direnv a person typing the same command would get —
	// and so a script with a shebang is executed by it rather than by us
	// deciding what interpreter it meant.
	created, err := m.execs.Create(ctx, caller, execs.CreateRequest{
		Shell:            true,
		ShellCommandLine: execs.QuoteShellArg(def.Path),
		// A service runs in the repository root it was declared in, named
		// rather than left to the exec default. The two resolve to the same
		// directory today — discovery is rooted at that default — but a
		// service script reads its own repository through relative paths, and
		// which directory those are relative to must be a property of the
		// declaration rather than a coincidence of two derivations agreeing.
		// It is recorded on the exec, so a restart resumes in the same place.
		Workdir: m.root,
		// Pipes, not a PTY: a service's output is read after the fact, and
		// stdout and stderr are worth keeping apart (ADR 0070 §3).
		TTY: false,
		Metadata: map[string]string{
			MetadataServiceID:   def.ID,
			MetadataServiceName: def.Name,
		},
	})
	if err != nil {
		return created, err
	}
	return m.execs.Start(ctx, caller, created.ID)
}

func (m *Manager) definition(id string) (Definition, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return Definition{}, ErrNotFound
	}
	defs, err := m.discover()
	if err != nil {
		return Definition{}, err
	}
	for _, def := range defs {
		if def.ID == id {
			return def, nil
		}
	}
	return Definition{}, ErrNotFound
}

// execsByService indexes the exec listing by the service each exec runs. A
// service has at most one exec — relaunch reuses the id — but a listing is
// taken from disk and a stale record could still double up, so the newest
// wins rather than whichever was read first.
func (m *Manager) execsByService(ctx context.Context) map[string]*execs.Exec {
	list := m.execs.List(ctx)
	out := map[string]*execs.Exec{}
	for i := range list {
		id := strings.TrimSpace(list[i].Metadata[MetadataServiceID])
		if id == "" {
			continue
		}
		if current, ok := out[id]; ok && current.CreatedAt.After(list[i].CreatedAt) {
			continue
		}
		out[id] = &list[i]
	}
	return out
}

func (m *Manager) execFor(ctx context.Context, id string) (execs.Exec, bool) {
	exec, ok := m.execsByService(ctx)[id]
	if !ok {
		return execs.Exec{}, false
	}
	return *exec, true
}

func (m *Manager) lock(id string) func() {
	m.mu.Lock()
	mu, ok := m.lifecycle[id]
	if !ok {
		mu = &sync.Mutex{}
		m.lifecycle[id] = mu
	}
	m.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// live reports whether an exec is running or on its way there.
func live(exec execs.Exec) bool {
	switch exec.Status {
	case execs.StatusStarting, execs.StatusRunning:
		return true
	default:
		return false
	}
}

// project joins a declaration to the exec running it. A declaration with no
// exec is stopped, which is also what a service nobody has started reads as:
// the two are the same state and the listing does not distinguish them.
func (m *Manager) project(def Definition, exec *execs.Exec) Service {
	svc := Service{Definition: def, Status: StatusStopped}
	if path := m.accessTokens[def.ID]; path != "" && def.Builtin {
		// A missing token reports none: the page refuses everyone, and the
		// listing still answers for every other service.
		if token, err := desktop.ReadToken(path); err == nil {
			svc.AccessToken = token
		}
	}
	if exec == nil {
		return svc
	}
	svc.ExecID = exec.ID
	svc.PID = exec.PID
	svc.ExitCode = exec.ExitCode
	svc.StartedAt = exec.StartedAt
	svc.ExitedAt = exec.ExitedAt
	svc.Error = exec.Error
	switch exec.Status {
	case execs.StatusStarting:
		svc.Status = StatusStarting
	case execs.StatusRunning:
		svc.Status = StatusRunning
	default:
		svc.Status = endedStatus(*exec)
	}
	if svc.Status == StatusStopped {
		// Stopping is not a failure, so the reason the last run gave for
		// ending is not one either.
		svc.Error = ""
	}
	return svc
}

// endedStatus reads a run that is over. Stopped is asked first and is the exec
// record's own answer rather than a guess from the exit status: a stopped
// process is killed by a signal, and a signal is indistinguishable after the
// fact from one the service did not ask for.
func endedStatus(exec execs.Exec) Status {
	switch {
	case exec.Stopped:
		return StatusStopped
	case exec.Error != "":
		return StatusFailed
	case exec.ExitCode != nil && *exec.ExitCode != 0:
		return StatusFailed
	case exec.ExitCode != nil:
		return StatusExited
	default:
		// Ended with nothing recorded about how. That is not success, and
		// calling it exited would report a service that vanished as one that
		// finished its work.
		return StatusFailed
	}
}
