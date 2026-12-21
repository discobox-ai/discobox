// Package autostop powers the sandbox off once nothing has used it for the
// idle timeout (ADR 0108, ADR 0124, ADR 26-10-16-424).
//
// The decision is made here, inside the sandbox, because every fact it needs
// is first-hand here and second-hand everywhere else: the shims hold what each
// exec's terminal shows and who its clients are, this process serves its own
// TCP tunnels, and a keepalive lease is a file only a process in the sandbox can write.
//
// Who carries the decision out depends on the pool. Until it hands the
// sandbox's power to the control plane (SetControlPlanePower), the policy
// stops the sandbox itself with the platform's power-off — systemd's
// poweroff.target on Linux, shutdown(8) on darwin — the one part of the policy
// that is per platform (ADR 0145 §4). After, it only reports: idle, a pending
// sleep request, and the next wake, and the control plane powers the sandbox
// down once the sandbox confirms, fresh, what it reported (Confirm; ADR
// 26-10-16-337). Either way the next sandbox-directed request starts it again
// (ADR 0017 §§10, 12).
//
// The primary terminal's shell exiting is a reason of its own, ahead of sleep
// and idle (ADR 26-11-16-372): the person has left the box, so it goes down at
// once, whatever else is attached or held. Quitting the harness is not an
// exit, because the shell it was typed into is still running (ADR 0027).
//
// An idle sandbox waiting on a person — its primary's program reports
// blocked, or a wait for a credential or trust answer is in flight through its
// credentials relay — is a reason of its own, blocked (ADR 26-12-02-054): the
// pool freezes it where it can, as it does a sleep, and the answer wakes it.
//
// Sleep and wake are files, as leases are: a file in the sleep directory asks
// to sleep after a minimum grace and bounded primary-working deferral
// (ADR 26-11-04-746), and a file in the wake
// directory names, by its mtime, when the control plane should start the
// sandbox again. Names beginning with "." are ignored in both, so a wake can be
// written and dated before it is put in place.
package autostop

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

const (
	// DefaultIdleTimeout is how long a sandbox runs with nothing happening in
	// it when its pool's provider sets no idle timeout of its own
	// (ADR 0108 §3). A sandbox that must outlast it holds a lease.
	DefaultIdleTimeout = 30 * time.Minute
	// DefaultInterval is how often the policy looks. It bounds how late a stop
	// can be, not how early.
	DefaultInterval = 30 * time.Second
	// SleepGrace is the minimum wait from the newest sleep request.
	SleepGrace = 15 * time.Second
	// SleepCeiling bounds deferral for primary OSC 7501 working or read failure.
	SleepCeiling = 2 * time.Minute
	// DefaultLeaseDir holds the keepalive leases: every regular file in it is
	// one, and its mtime counts as activity (ADR 0108 §4). It is on /run, so a
	// lease dies with the boot that took it.
	DefaultLeaseDir = "/run/discobox/keepalive"
	// DefaultSleepDir holds the sleep requests: every regular file in it asks
	// to sleep after the grace (ADR 26-11-04-746). It is on /run, so a
	// request a shutdown never consumed dies with the boot.
	DefaultSleepDir = "/run/discobox/sleep"
	// WakeDoneDir is where a wake goes once a boot has handed it to the
	// harness, inside the wake directory: out of scheduling, its note still
	// readable (ADR 26-10-16-337 §7). Its leading "." keeps it from being read
	// as a wake.
	WakeDoneDir = ".done"
	// WakeNextDir holds the notes for the next start, inside the wake
	// directory: every regular non-dot file in it is a note with no time,
	// set aside into WakeDoneDir with the wakes that are due by whatever next
	// starts or thaws the sandbox (ADR 26-11-17-583). A note asks for no
	// start, and its leading "." keeps it from being read as a wake.
	WakeNextDir = ".next"
	// BlockedNote is the note for the next start a confirmed blocked
	// power-down leaves in WakeNextDir: what the sandbox was waiting on, and
	// how to resume the wait (ADR 26-12-02-054 §4).
	BlockedNote = "blocked"
	// DefaultControlPlaneMarker exists while the control plane holds the
	// sandbox's power, so a process in the sandbox — discobox-power above all
	// — can tell whether a wake will be acted on (ADR 26-10-16-337 §8). It is
	// on /run, so a boot starts without it until the pool says again.
	DefaultControlPlaneMarker = "/run/discobox/control-plane-power"
	// DefaultHandoverMarker records that this boot has handed its due wakes
	// over (TakeDueWakes): the agent restarting within a boot must not take
	// them again for a launch that is not coming. On /run, it ends with the
	// boot.
	DefaultHandoverMarker = "/run/discobox/wakes-handed-over"
)

// ErrNotConfirmed refuses a power-down the sandbox does not see a reason for
// now: it is no longer idle, no sleep request is pending, its primary
// terminal is running again, or it is (or is no longer) waiting on a person.
var ErrNotConfirmed = errors.New("the sandbox does not confirm the power-down")

// Reason is why the control plane is powering the sandbox down.
type Reason string

const (
	ReasonIdle  Reason = "idle"
	ReasonSleep Reason = "sleep"
	// ReasonExit is the primary terminal's shell having exited
	// (ADR 26-11-16-372).
	ReasonExit Reason = "exit"
	// ReasonBlocked is idle while waiting on a person (ADR 26-12-02-054).
	ReasonBlocked Reason = "blocked"
)

// Owner is who the wake directory's handed-over files belong to: the run user,
// who wrote them and whose harness reads them.
type Owner struct {
	UID, GID int
}

// Config wires a Policy to the sandbox it watches.
type Config struct {
	// Execs lists every exec the sandbox has. Its shim-reported fields — when
	// what it shows last changed, who is attached, when a client last acted —
	// are the activity the policy reads.
	Execs func(context.Context) []execs.Exec
	// PrimaryStatus reads the current primary terminal's effective OSC 7501
	// state from its shim. Nil status with no error means no primary/report;
	// an error (or missing reader) defers sleep until SleepCeiling.
	PrimaryStatus func(context.Context) (*programstatus.Status, error)
	// Primary reads the current primary terminal's exec without relaunching
	// it: a live one when there is one, else the latest. Nil, or false, is no
	// primary, which never powers anything down.
	Primary func(context.Context) (execs.Exec, bool)
	// Waits are the waits for a person's answer in flight through the
	// sandbox's credentials relay. Nil is none.
	Waits *approvalwait.Tracker
	// LeaseDir defaults to DefaultLeaseDir.
	LeaseDir string
	// SleepDir defaults to DefaultSleepDir.
	SleepDir string
	// WakeDir is ~/.discobox/wake in the run user's home. Empty reads no
	// wakes: a sandbox whose run user does not resolve still stops.
	WakeDir string
	// WakeOwner owns what a boot moves into WakeDir's WakeDoneDir.
	WakeOwner *Owner
	// ControlPlaneMarker defaults to DefaultControlPlaneMarker.
	ControlPlaneMarker string
	// HandoverMarker defaults to DefaultHandoverMarker.
	HandoverMarker string
	// IdleTimeout defaults to DefaultIdleTimeout.
	IdleTimeout time.Duration
	// Interval defaults to DefaultInterval.
	Interval time.Duration
	// PowerOff stops the sandbox. It defaults to this platform's power-off,
	// and tests replace it: nothing else about the policy needs a real
	// machine.
	PowerOff func(context.Context) error
	// Now defaults to time.Now.
	Now    func() time.Time
	Logger *slog.Logger
}

// Policy decides when the sandbox has been idle long enough to stop.
//
// Exec activity is read from the shims on every evaluation, and leases from the
// directory. Two things are kept as well, because nothing else records them:
// the client connections this process is serving, and the latest activity it
// has ever seen. The second is not a cache. An exec that ends takes its shim's
// record of access with it, so a client that spent forty minutes on a command
// that has just finished would otherwise count for nothing, and the sandbox
// would stop at the next tick. Leases are the exception, and are never
// remembered: removing one has to release it.
type Policy struct {
	execs         func(context.Context) []execs.Exec
	primaryStatus func(context.Context) (*programstatus.Status, error)
	primary       func(context.Context) (execs.Exec, bool)
	waits         *approvalwait.Tracker
	leaseDir      string
	sleepDir      string
	wakeDir       string
	wakeOwner     *Owner
	// controlPlaneMarker and handoverMarker are DefaultControlPlaneMarker and
	// DefaultHandoverMarker unless a test moves them.
	controlPlaneMarker string
	handoverMarker     string
	interval           time.Duration
	powerOff           func(context.Context) error
	now                func() time.Time
	logger             *slog.Logger
	startedAt          time.Time

	// running is set while Run is: the policy's view is only reported while
	// the policy is actually in force.
	running atomic.Bool
	// controlPlane is set once the pool hands the sandbox's power to the
	// control plane: from then on the policy reports rather than powers off.
	controlPlane atomic.Bool

	mu sync.Mutex
	// idleTimeout is the timeout in force. It changes when the pool delivers a
	// new one (SetIdleTimeout), which takes effect at the next evaluation.
	idleTimeout time.Duration
	// holds are the client connections this process is serving, by the order
	// they arrived, each with what it is for the log line a stop leaves.
	holds    map[uint64]string
	nextHold uint64
	// seen is the latest non-lease activity any evaluation has observed,
	// starting from this process's start, and connections' departures are
	// written straight into it.
	seen activity
}

// State is the policy's view of the sandbox at one moment.
type State struct {
	IdleTimeout time.Duration
	// LastActivityAt is the latest activity of any kind, which is never
	// earlier than this process's start. A connected client makes it now; a
	// lease dated in the future makes it that date.
	LastActivityAt time.Time
	// LastActivity says what LastActivityAt was, for the log line a stop
	// leaves behind and for anyone asking why a sandbox is still up.
	LastActivity string
	// StopsAt is LastActivityAt plus the idle timeout: the earliest the
	// sandbox stops if nothing else happens.
	StopsAt time.Time
	// LeaseUntil is the latest lease's mtime when it is in the future, and
	// zero when no lease is.
	LeaseUntil time.Time
	// ControlPlanePower says the pool has handed the sandbox's power to the
	// control plane. Idle, Sleep and NextWake are reported only while it is
	// set (ADR 26-10-16-337 §8).
	ControlPlanePower bool
	// Idle is at or past StopsAt with no sleep pending. Pending sleep owns
	// power-down so idle cannot bypass its grace or working deferral.
	Idle bool
	// Blocked is Idle while waiting on a person (waitingOnPerson): the
	// power-down it asks for is blocked rather than idle (ADR 26-12-02-054 §2).
	// Like Idle it is reported only while ControlPlanePower is set.
	Blocked bool
	// Sleep is the latest pending request, only once eligible to sleep.
	Sleep Request
	// PrimaryExitedAt is when the primary terminal's latest run ended, while
	// it has (primaryExited), and zero otherwise. It is reported, like Idle,
	// only while ControlPlanePower is set.
	PrimaryExitedAt time.Time
	// NextWake is the earliest wake in the future, zero when none is.
	NextWake Request
}

// Request is one sleep or wake file: its mtime and its name.
type Request struct {
	At   time.Time
	Name string
}

// IsZero reports whether there is no such request.
func (r Request) IsZero() bool { return r.At.IsZero() }

// New builds a policy. It does nothing until Run.
func New(cfg Config) *Policy {
	if cfg.LeaseDir == "" {
		cfg.LeaseDir = DefaultLeaseDir
	}
	if cfg.SleepDir == "" {
		cfg.SleepDir = DefaultSleepDir
	}
	if cfg.ControlPlaneMarker == "" {
		cfg.ControlPlaneMarker = DefaultControlPlaneMarker
	}
	if cfg.HandoverMarker == "" {
		cfg.HandoverMarker = DefaultHandoverMarker
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.Interval <= 0 {
		cfg.Interval = DefaultInterval
	}
	if cfg.PowerOff == nil {
		cfg.PowerOff = platformPowerOff
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Execs == nil {
		cfg.Execs = func(context.Context) []execs.Exec { return nil }
	}
	start := cfg.Now().UTC()
	return &Policy{
		execs:              cfg.Execs,
		primaryStatus:      cfg.PrimaryStatus,
		primary:            cfg.Primary,
		waits:              cfg.Waits,
		leaseDir:           cfg.LeaseDir,
		sleepDir:           cfg.SleepDir,
		wakeDir:            cfg.WakeDir,
		wakeOwner:          cfg.WakeOwner,
		controlPlaneMarker: cfg.ControlPlaneMarker,
		handoverMarker:     cfg.HandoverMarker,
		idleTimeout:        cfg.IdleTimeout,
		interval:           cfg.Interval,
		powerOff:           cfg.PowerOff,
		now:                cfg.Now,
		logger:             cfg.Logger,
		startedAt:          start,
		holds:              map[uint64]string{},
		seen:               activity{at: start, what: "sandbox agent start"},
	}
}

// SetIdleTimeout replaces the timeout in force, from the next evaluation on:
// the pool delivers its idle timeout in the sandbox's runtime config, and a
// changed one applies to the running sandbox rather than at its next start
// (ADR 26-10-08-127 §5). Zero or less restores DefaultIdleTimeout. Activity
// already seen is kept, so a shorter timeout can stop a sandbox at the next
// tick when it has already been idle that long.
func (p *Policy) SetIdleTimeout(timeout time.Duration) {
	if p == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultIdleTimeout
	}
	p.mu.Lock()
	p.idleTimeout = timeout
	p.mu.Unlock()
}

// SetControlPlanePower hands the sandbox's power to the control plane, or
// takes it back: the pool says which in the runtime config it delivers
// (ADR 26-10-16-337 §8). While it is handed over the policy reports idle,
// sleep and wake and never powers the sandbox off itself.
//
// The marker file follows it, for a process in the sandbox to read.
func (p *Policy) SetControlPlanePower(on bool) {
	if p == nil {
		return
	}
	p.controlPlane.Store(on)
	var err error
	if on {
		// /run is fresh at every boot, and this runs before anything else
		// may have made the directory.
		if err = os.MkdirAll(filepath.Dir(p.controlPlaneMarker), 0o755); err == nil {
			err = os.WriteFile(p.controlPlaneMarker, nil, 0o600)
		}
	} else {
		err = os.Remove(p.controlPlaneMarker)
		if errors.Is(err, fs.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		p.logger.Warn("autostop control-plane marker", "path", p.controlPlaneMarker, "error", err)
	}
}

// Hold marks a client connection this process serves — an exec attach, a TCP
// tunnel — as open; what says which, for the log line a stop leaves. The
// sandbox is active until release is called, and the release is activity too,
// so the idle clock starts when the client left.
//
// A shim reports its own attachers, but only for as long as its exec lasts:
// holding here is what keeps a client that has just left counting after the
// command it ran has ended.
func (p *Policy) Hold(what string) (release func()) {
	if p == nil {
		return func() {}
	}
	p.mu.Lock()
	p.nextHold++
	id := p.nextHold
	p.holds[id] = what
	p.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			delete(p.holds, id)
			// At least as new as anything seen, since it is happening now,
			// and it replaces an equally recent "connected" so the log says
			// the client left rather than that it is still here.
			if left := p.now().UTC(); !left.Before(p.seen.at) {
				p.seen = activity{at: left, what: "client left: " + what}
			}
			p.mu.Unlock()
		})
	}
}

// Status reports the policy's view while it is running, and nothing when it is
// not — a configure-mode sandbox, which never runs it, does not claim a stop
// time it will never reach.
func (p *Policy) Status(ctx context.Context) (State, bool) {
	if p == nil || !p.running.Load() {
		return State{}, false
	}
	return p.Evaluate(ctx, p.now().UTC()), true
}

// Evaluate computes the policy's view at now from the execs, the open
// connections, and the leases as they are at this moment, and from the latest
// activity it has seen before.
func (p *Policy) Evaluate(ctx context.Context, now time.Time) State {
	var observed activity
	for _, e := range p.execs(ctx) {
		if e.AttacherCount > 0 {
			observed.consider(now, "client attached to exec "+e.ID)
		}
		if e.LastAccessedAt != nil {
			observed.consider(*e.LastAccessedAt, "client on exec "+e.ID)
		}
		if e.ProgramStatus != nil {
			observed.consider(e.ProgramStatus.ReportedAt, "status report on exec "+e.ID)
		}
		switch {
		case e.ProgramStatus != nil && programstatus.Live(e.ProgramStatus.State):
			// A program that says what it is doing replaces guessing it from
			// its screen (ADR 26-10-16-424 §4): working is activity for as
			// long as it lasts, and idle and blocked on a person are idle
			// from the report that said so, however its screen moves.
			if e.ProgramStatus.State == programstatus.Working {
				observed.consider(now, "exec "+e.ID+" reports working")
			}
		case e.ScreenChangedAt != nil:
			// No report, or only a result one (done, error) that outlives
			// the program that reported it: whatever runs in the terminal
			// now says nothing of itself, so its screen does.
			observed.consider(*e.ScreenChangedAt, "screen change on exec "+e.ID)
		}
	}
	p.mu.Lock()
	if what, ok := p.oldestHoldLocked(); ok {
		observed.consider(now, "client connected: "+what)
	}
	p.seen.consider(observed.at, observed.what)
	latest := p.seen
	idleTimeout := p.idleTimeout
	p.mu.Unlock()

	var leaseUntil time.Time
	for _, lease := range p.leases() {
		latest.consider(lease.at, "lease "+lease.what)
		if lease.at.After(now) && lease.at.After(leaseUntil) {
			leaseUntil = lease.at
		}
	}
	state := State{
		IdleTimeout:       idleTimeout,
		LastActivityAt:    latest.at,
		LastActivity:      latest.what,
		StopsAt:           latest.at.Add(idleTimeout),
		LeaseUntil:        leaseUntil,
		ControlPlanePower: p.controlPlane.Load(),
	}
	state.Idle = !now.Before(state.StopsAt)
	pending := ReadRequests(p.sleepDir)
	if len(pending) > 0 {
		state.Idle = false
		if p.sleepEligible(ctx, pending, now) {
			state.Sleep = latestRequest(pending)
		}
	}
	for _, wake := range p.wakes() {
		if wake.At.After(now) && (state.NextWake.IsZero() || wake.At.Before(state.NextWake.At)) {
			state.NextWake = wake
		}
	}
	state.PrimaryExitedAt, _ = p.primaryExited(ctx)
	if state.Idle {
		state.Blocked = p.waitingOnPerson(ctx, now).waiting()
	}
	return state
}

// personWait is what the sandbox is waiting on a person for: the waits in
// flight through its credentials relay, and whether its primary's program
// reports blocked.
type personWait struct {
	waits         []approvalwait.Wait
	primaryReport bool
}

func (w personWait) waiting() bool { return w.primaryReport || len(w.waits) > 0 }

// waitingOnPerson reads, now, whether the sandbox waits on a person's answer
// (ADR 26-12-02-054 §1). A primary status that cannot be read says nothing
// either way, and the relay's waits still count.
func (p *Policy) waitingOnPerson(ctx context.Context, now time.Time) personWait {
	out := personWait{waits: p.waits.InFlight(now)}
	if p.primaryStatus != nil {
		if status, err := p.primaryStatus(ctx); err == nil && status != nil {
			out.primaryReport = status.State == programstatus.Blocked
		}
	}
	return out
}

// primaryExited reports when the primary terminal's latest run ended, if it
// has: the process the shim ran for it, the login shell, is gone (ADR
// 26-11-16-372 §1). The harness ending is not this, since its shell is still
// running. Neither is a launch that never ran a shell: a start that failed
// records no StartedAt, and a record whose process a boot took is lost rather
// than exited.
//
// Nor is a run of an earlier boot (execs.Exec.CurrentBoot): its exit was acted
// on then, and this boot's revive has yet to start the next run. A revive in
// place clears the run's times, so a primary relaunched since is not exited
// again until its new run ends.
func (p *Policy) primaryExited(ctx context.Context) (time.Time, bool) {
	if p.primary == nil {
		return time.Time{}, false
	}
	e, ok := p.primary(ctx)
	if !ok || (e.Status != execs.StatusExited && e.Status != execs.StatusFailed) {
		return time.Time{}, false
	}
	if !e.CurrentBoot || e.StartedAt == nil || e.ExitedAt == nil {
		return time.Time{}, false
	}
	return e.ExitedAt.UTC(), true
}

// sleepEligible is shared by reports and fresh confirmation. Reads of primary
// status are deliberately not cached: working can resume between the two.
func (p *Policy) sleepEligible(ctx context.Context, pending []Request, now time.Time) bool {
	if len(pending) == 0 {
		return false
	}
	age := now.Sub(latestRequest(pending).At)
	if age < SleepGrace {
		return false
	}
	if age >= SleepCeiling {
		return true
	}
	if p.primaryStatus == nil {
		return false
	}
	status, err := p.primaryStatus(ctx)
	return err == nil && (status == nil || status.State != programstatus.Working)
}

func latestRequest(requests []Request) Request {
	var latest Request
	for _, request := range requests {
		if latest.IsZero() || request.At.After(latest.At) {
			latest = request
		}
	}
	return latest
}

// Confirm answers the control plane, under the pool's power lock, about a
// power-down it is about to carry out (ADR 26-10-16-337 §5). Idle is
// confirmed only if the sandbox is idle now — a client who attached since the
// report is not cut off. Sleep is confirmed only if still eligible now,
// and confirming it removes every pending request first, so a sandbox frozen
// rather than shut down does not resume straight into another sleep.
//
// A confirmation carries the sandbox's earliest pending wake: one already due
// that no boot has handed over yet, which asks for a start as soon as the
// sandbox is down, or else the earliest in the future. Zero is none.
//
// The wake's time is rounded up to the whole second: the confirmation reaches
// the control plane as an RFC 3339 date-time without fractions (what every
// generated client on the way encodes, truncating), and a start at a time
// truncated below the file's would find the wake not yet due, leave it
// pending, and have the next power-down's confirmation hand it over again as
// already due, undoing that sleep at once. Rounded up, the start the pool makes
// at the confirmed time is never before the wake on a clock the sandbox
// shares, and the boot or thaw sets it aside. It covers truncation, not skew:
// a sandbox whose clock (on a VM pool, the guest's) runs behind the control
// plane's by more than the start takes is still started before its wake
// (discobox-ai/discobox#2094).
//
// It is rounded here, at the one end that knows the file's time, rather than
// carried at full precision by the contract: the path also crosses a pool
// agent of whatever release the pool runs, which truncates on its own hop,
// and the control plane's store, which keeps microseconds at best on
// PostgreSQL. Whole seconds is what every hop keeps.
func (p *Policy) Confirm(ctx context.Context, reason Reason) (Request, error) {
	if p == nil {
		return Request{}, ErrNotConfirmed
	}
	now := p.now().UTC()
	switch reason {
	case ReasonExit:
		// The primary's run has to have ended now: an attach that revived it
		// since the report started a new one (ADR 26-11-16-372 §3).
		if _, exited := p.primaryExited(ctx); !exited {
			return Request{}, ErrNotConfirmed
		}
	case ReasonIdle:
		// Waiting on a person is blocked's to power down, which the pool
		// freezes: an idle stop asked for on a status from before the wait
		// began would lose it (ADR 26-12-02-054 §2).
		if state := p.Evaluate(ctx, now); !state.Idle || state.Blocked {
			return Request{}, ErrNotConfirmed
		}
	case ReasonBlocked:
		state := p.Evaluate(ctx, now)
		if !state.Blocked {
			return Request{}, ErrNotConfirmed
		}
		// Best effort: a note that cannot be written loses the account of
		// the wait, not the wait, which the answer still wakes.
		if err := p.writeBlockedNote(p.waitingOnPerson(ctx, now)); err != nil {
			p.logger.Warn("autostop blocked note", "error", err)
		}
	case ReasonSleep:
		pending := ReadRequests(p.sleepDir)
		if !p.sleepEligible(ctx, pending, now) {
			return Request{}, ErrNotConfirmed
		}
		for _, request := range pending {
			if err := os.Remove(filepath.Join(p.sleepDir, request.Name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return Request{}, fmt.Errorf("consume sleep request %s: %w", request.Name, err)
			}
		}
	default:
		return Request{}, fmt.Errorf("unknown power-down reason %q", reason)
	}
	p.logger.Info("sandbox confirms power-down", "reason", reason)
	var pending Request
	for _, wake := range p.wakes() {
		if pending.IsZero() || wake.At.Before(pending.At) {
			pending = wake
		}
	}
	if truncated := pending.At.Truncate(time.Second); !truncated.Equal(pending.At) {
		pending.At = truncated.Add(time.Second)
	}
	return pending, nil
}

// writeBlockedNote leaves the note for the next start a blocked power-down
// carries (ADR 26-12-02-054 §4): a boot hands it to the relaunched harness,
// whose wait the stop ended, and a thaw sets it aside unread. It replaces an
// earlier one, which an earlier power-down's start never handed over.
//
// The wake directory is the run user's, and this runs as root: every
// directory it makes there is given to the run user, so discobox-power can
// still write a wake or a note in it, and the note is staged under a dot name
// and renamed into place through an os.Root, as discobox-power writes one, so
// a reader never sees it half written and a link planted below the wake
// directory leads nowhere outside it.
func (p *Policy) writeBlockedNote(wait personWait) error {
	if p.wakeDir == "" {
		return nil
	}
	var note strings.Builder
	note.WriteString("This box powered down while waiting on a person")
	if len(wait.waits) == 0 {
		note.WriteString(": its primary terminal's program reported blocked.\n")
	} else {
		note.WriteString(" to answer:\n")
		for _, w := range wait.waits {
			fmt.Fprintf(&note, "- %s %s; resume the wait with: discobox-access wait %s %s\n", w.Kind, w.ID, w.Kind, w.ID)
		}
	}
	if err := p.makeWakeDir(p.wakeDir); err != nil {
		return err
	}
	root, err := os.OpenRoot(p.wakeDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	if err := root.Mkdir(WakeNextDir, 0o755); err == nil {
		if err := p.chownWake(root, WakeNextDir); err != nil {
			return err
		}
	} else if !errors.Is(err, fs.ErrExist) {
		return err
	}
	staged, err := fsdurable.CreateIn(root, path.Join(WakeNextDir, BlockedNote), 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = staged.Discard() }()
	if _, err := staged.WriteString(note.String()); err != nil {
		return err
	}
	if err := staged.Chmod(0o644); err != nil {
		return err
	}
	if p.wakeOwner != nil {
		if err := staged.Chown(p.wakeOwner.UID, p.wakeOwner.GID); err != nil {
			return err
		}
	}
	return staged.Commit()
}

// makeWakeDir makes dir and any parent it lacks, giving each one it makes to
// the run user: a box that never set a wake has no ~/.discobox/wake.
func (p *Policy) makeWakeDir(dir string) error {
	if _, err := os.Lstat(dir); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := p.makeWakeDir(filepath.Dir(dir)); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	if p.wakeOwner == nil {
		return nil
	}
	return os.Lchown(dir, p.wakeOwner.UID, p.wakeOwner.GID)
}

// chownWake gives name, in the wake directory, to the run user.
func (p *Policy) chownWake(root *os.Root, name string) error {
	if p.wakeOwner == nil {
		return nil
	}
	return root.Lchown(name, p.wakeOwner.UID, p.wakeOwner.GID)
}

// TakeDueWakes moves every wake whose time has come, and every note for the
// next start, into WakeDoneDir and returns the moved files' paths, oldest
// first: what a boot hands the harness it launches (ADR 26-10-16-337 §7,
// ADR 26-11-17-583). A boot is the only place a wake is handed over, so one
// that falls due while the sandbox runs stays where it is until the boot after
// the next power-down — and the agent restarting within a boot takes nothing
// (handoverMarker): it would park the wakes for a primary launch that is not
// coming.
func (p *Policy) TakeDueWakes() ([]string, error) {
	if p == nil || p.wakeDir == "" {
		return nil, nil
	}
	if _, err := os.Stat(p.handoverMarker); err == nil {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(p.handoverMarker), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p.handoverMarker, nil, 0o600); err != nil {
		return nil, err
	}
	return p.setAsideDueWakes()
}

// Resumed is the pool telling the sandbox it was thawed from a suspend
// (ADR 26-10-16-420 §4). Nothing booted, and the harness that froze is the one
// still running, so nothing is handed to a launch: the wakes now due are moved
// into WakeDoneDir as a boot moves them, so the wake that brought the sandbox
// back is not returned by its next power-down's confirmation and does not undo
// its next sleep. The notes for the next start go with them: this thaw is that
// start, and a note left waiting would reach a later boot's harness stale.
// It returns the moved files' paths, oldest first.
//
// wakeAt is the wake the thaw's start was made for, as the control plane
// judged it due, or zero for a thaw no wake made (ADR 26-12-05-903 §2). A
// wake is due by the later of it and the sandbox's own clock: a pool whose
// clock runs behind the control plane's thaws the sandbox for a wake not yet
// due by the sandbox's, and left in place it would undo the next sleep.
//
// A thaw is a start for the idle clock, as the agent's own start is for a
// boot: the freeze stopped every terminal and client from counting, and the
// wall clock ran on through it, so without this a sandbox frozen past its
// idle timeout would be idle the moment it thawed.
func (p *Policy) Resumed(wakeAt time.Time) ([]string, error) {
	if p == nil {
		return nil, nil
	}
	now := p.now().UTC()
	p.mu.Lock()
	p.seen.consider(now, "resumed from a suspend")
	p.mu.Unlock()
	if p.wakeDir == "" {
		return nil, nil
	}
	dueBy := now
	if start := startDueBy(wakeAt); start.After(dueBy) {
		dueBy = start
	}
	paths, err := p.setAside(p.dueWakes(dueBy), true, filepath.Join(p.wakeDir, WakeDoneDir))
	if err != nil {
		return paths, err
	}
	p.logger.Info("sandbox resumed from a suspend", "setAside", len(paths), "wakeAt", wakeAt)
	return paths, nil
}

// Woken is the pool telling the sandbox that the start which booted it was
// made for the wake at wakeAt, as the control plane judged it due (ADR
// 26-12-05-903 §3). The boot set aside only the wakes due by the sandbox's own
// clock (TakeDueWakes); one that clock, running behind the control plane's,
// did not find due is taken now, every wake still pending that is due by
// wakeAt. Left in place, it would be returned by the next power-down's
// confirmation and undo the next sleep.
//
// handOver offers the taken wakes' paths to the boot's handover and reports
// whether the primary's launch will still carry them. When it will, they are
// in WakeDoneDir, as a boot leaves the wakes it hands over. When the primary
// already launched without them, they are moved on into WakeNextDir as notes
// for the next start instead: no longer asking for a start, so the next sleep
// is kept, and handed to the harness by whatever next starts the sandbox —
// late, rather than never (ADR 26-10-16-337 §7). It returns where the wakes
// ended up, oldest first.
func (p *Policy) Woken(wakeAt time.Time, handOver func([]string) bool) ([]string, error) {
	if p == nil || p.wakeDir == "" || wakeAt.IsZero() {
		return nil, nil
	}
	wakes := p.dueWakes(startDueBy(wakeAt))
	if len(wakes) == 0 {
		return nil, nil
	}
	// Oldest first, as setAside orders them, so paths[i] is wakes[i].
	sort.SliceStable(wakes, func(i, j int) bool { return wakes[i].At.Before(wakes[j].At) })
	paths, err := p.setAside(wakes, false, filepath.Join(p.wakeDir, WakeDoneDir))
	if err != nil {
		return paths, err
	}
	if handOver != nil && handOver(paths) {
		p.logger.Info("sandbox woken for a wake its clock had not reached; handed to the primary's launch", "wakes", paths, "wakeAt", wakeAt)
		return paths, nil
	}
	done := filepath.Join(p.wakeDir, WakeDoneDir)
	handed := make([]move, len(paths))
	for i, path := range paths {
		handed[i] = move{Request{At: wakes[i].At, Name: filepath.Base(path)}, done}
	}
	notes, err := p.setAside(handed, false, filepath.Join(p.wakeDir, WakeNextDir))
	if err != nil {
		return notes, err
	}
	p.logger.Info("sandbox woken for a wake its clock had not reached, after its primary launched; kept as notes for the next start", "notes", notes, "wakeAt", wakeAt)
	return notes, nil
}

// setAsideDueWakes moves every wake whose time has come, and every note for
// the next start, into WakeDoneDir and returns the moved files' paths, oldest
// first.
func (p *Policy) setAsideDueWakes() ([]string, error) {
	return p.setAside(p.dueWakes(p.now().UTC()), true, filepath.Join(p.wakeDir, WakeDoneDir))
}

// startDueBy is the latest wake time a start made for the wake at wakeAt was
// made for. The control plane's time crosses the API as RFC 3339 whole seconds
// (the confirmation, its wake_at, the start's wakeAt), while a wake file is
// dated to the nanosecond (discobox-power --in). Confirm rounds up, so a wake
// is at or before the time it confirmed; an older agent's confirmation was
// truncated, and its wake falls inside that second. Either way the line is the
// end of wakeAt's second. Zero for a start no wake made.
func startDueBy(wakeAt time.Time) time.Time {
	if wakeAt.IsZero() {
		return time.Time{}
	}
	return wakeAt.UTC().Truncate(time.Second).Add(time.Second - time.Nanosecond)
}

// move is one file to set aside: its name and mtime, and the directory it is
// in.
type move struct {
	Request
	dir string
}

// dueWakes is every wake in the wake directory due by dueBy.
func (p *Policy) dueWakes(dueBy time.Time) []move {
	var due []move
	for _, wake := range p.wakes() {
		if !wake.At.After(dueBy) {
			due = append(due, move{wake, p.wakeDir})
		}
	}
	return due
}

// setAside moves due, and with notes every note for the next start, into
// target, a directory inside the wake directory, and returns the moved files'
// paths, oldest first. A wake moved from the wake directory keeps its name;
// wakes in one directory never share one, so their names are reserved first.
// Any other file takes the first free "<name>.<n>" when a file moved before it
// in the same pass has its name, or, moved anywhere but WakeDoneDir, when one
// already there has it: a pass never moves two files onto one path, and never
// replaces a note still waiting for the next start, so nothing it hands over
// is lost.
func (p *Policy) setAside(due []move, notes bool, target string) ([]string, error) {
	if notes {
		next := filepath.Join(p.wakeDir, WakeNextDir)
		for _, note := range ReadRequests(next) {
			due = append(due, move{note, next})
		}
	}
	if len(due) == 0 {
		return nil, nil
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].At.Before(due[j].At) })
	if err := os.MkdirAll(target, 0o755); err != nil {
		return nil, err
	}
	if p.wakeOwner != nil {
		if err := os.Lchown(target, p.wakeOwner.UID, p.wakeOwner.GID); err != nil {
			return nil, err
		}
	}
	intoDone := target == filepath.Join(p.wakeDir, WakeDoneDir)
	taken := make(map[string]bool, len(due))
	for _, m := range due {
		if m.dir == p.wakeDir {
			taken[m.Name] = true
		}
	}
	paths := make([]string, 0, len(due))
	for _, m := range due {
		name := m.Name
		if m.dir != p.wakeDir {
			for n := 1; taken[name] || (!intoDone && present(filepath.Join(target, name))); n++ {
				name = fmt.Sprintf("%s.%d", m.Name, n)
			}
			taken[name] = true
		}
		dest := filepath.Join(target, name)
		if err := os.Rename(filepath.Join(m.dir, m.Name), dest); err != nil {
			return paths, fmt.Errorf("hand over wake %s: %w", m.Name, err)
		}
		paths = append(paths, dest)
	}
	return paths, nil
}

// present reports whether something is at path, a link included.
func present(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// wakes reads the wake directory, which holds none when it is not configured.
func (p *Policy) wakes() []Request {
	if p.wakeDir == "" {
		return nil
	}
	return ReadRequests(p.wakeDir)
}

// ReadRequests reads the sleep requests or the wakes in dir: every regular
// file whose name does not begin with "." — its mtime and its name. A symlink
// is not a request and is not followed, and a directory that does not exist
// holds none. It is the one reading of those directories; discobox-power
// shows what it returns.
func ReadRequests(dir string) []Request {
	return readFiles(dir, false)
}

// ReadLeases reads the keepalive leases in dir: every regular file, a
// dot-named one included (ADR 0108 §4) — its mtime and its name.
func ReadLeases(dir string) []Request {
	return readFiles(dir, true)
}

func readFiles(dir string, dotNamed bool) []Request {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := make([]Request, 0, len(entries))
	for _, entry := range entries {
		if (!dotNamed && strings.HasPrefix(entry.Name(), ".")) || !entry.Type().IsRegular() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, Request{At: info.ModTime().UTC(), Name: entry.Name()})
	}
	return out
}

// Run evaluates the policy every interval and, until the pool hands the
// sandbox's power to the control plane, powers the sandbox off once it has
// been idle for the timeout. It returns when ctx ends or the power-off has been
// accepted; one that fails is logged and tried again on the next tick. While
// the control plane holds the power it powers nothing off: the status reports
// what it sees, and Confirm answers for it.
func (p *Policy) Run(ctx context.Context) {
	if p == nil {
		return
	}
	for _, dir := range []string{p.leaseDir, p.sleepDir} {
		if err := prepareSharedDir(dir); err != nil {
			// A sandbox with no lease directory still stops when idle; it just
			// cannot be held, or asked to sleep. Refusing to run would keep it
			// up forever instead.
			p.logger.Warn("autostop directory unavailable", "dir", dir, "error", err)
		}
	}
	p.running.Store(true)
	defer p.running.Store(false)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if p.controlPlane.Load() {
			continue
		}
		now := p.now().UTC()
		state := p.Evaluate(ctx, now)
		if !state.PrimaryExitedAt.IsZero() {
			// Ahead of a pending sleep, which would only be a power-off too:
			// the person has left the box (ADR 26-11-16-372 §4).
			p.logger.Info("primary terminal exited, powering off", "exitedAt", state.PrimaryExitedAt)
		} else if !state.Sleep.IsZero() {
			// Without the control plane a sleep can only be what it always
			// could: a power-off after eligibility. It is consumed first, as a confirmed
			// one is.
			if _, err := p.Confirm(ctx, ReasonSleep); err != nil {
				p.logger.Error("autostop consume sleep request", "error", err)
				continue
			}
			p.logger.Info("sandbox asked to sleep, powering off", "request", state.Sleep.Name)
		} else if !state.Idle {
			continue
		} else if state.Blocked {
			// Without the control plane nothing can freeze it or wake it on
			// the answer: it stops as an idle sandbox does.
			p.logger.Info("sandbox idle while waiting on a person, powering off",
				"idleTimeout", state.IdleTimeout,
				"lastActivityAt", state.LastActivityAt)
		} else {
			p.logger.Info("sandbox idle, powering off",
				"idleTimeout", state.IdleTimeout,
				"lastActivity", state.LastActivity,
				"lastActivityAt", state.LastActivityAt)
		}
		if err := p.powerOff(ctx); err != nil {
			p.logger.Error("autostop power off", "error", err)
			continue
		}
		return
	}
}

// prepareSharedDir makes a lease or sleep directory writable by anyone in the
// sandbox and, being sticky, removable only by whoever wrote each file — so two
// holders can neither shorten nor delete each other's leases (ADR 0108 §4).
func prepareSharedDir(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Chmod after, because MkdirAll's mode is filtered through the umask.
	return os.Chmod(dir, os.ModeSticky|0o777)
}

// leases reads every lease (ReadLeases), as activity.
func (p *Policy) leases() []activity {
	leases := ReadLeases(p.leaseDir)
	out := make([]activity, 0, len(leases))
	for _, lease := range leases {
		out = append(out, activity{at: lease.At, what: filepath.Join(p.leaseDir, lease.Name)})
	}
	return out
}

// oldestHoldLocked names the longest-open connection, if any is open.
func (p *Policy) oldestHoldLocked() (string, bool) {
	var oldest uint64
	for id := range p.holds {
		if oldest == 0 || id < oldest {
			oldest = id
		}
	}
	what, ok := p.holds[oldest]
	return what, ok
}

type activity struct {
	at   time.Time
	what string
}

func (a *activity) consider(at time.Time, what string) {
	if at.After(a.at) {
		a.at, a.what = at, what
	}
}
