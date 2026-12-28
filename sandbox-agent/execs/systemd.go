//go:build linux

package execs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/discobox/sandbox-agent/workload"
)

// unitPattern matches every generation of every exec unit, for the one call
// that lists them all (ADR 0115 §3).
const unitPattern = "discobox-exec-*" + unitType

// scopePattern matches every rex run's scope.
const scopePattern = "discobox-exec-*" + scopeType

// keeperPattern matches every rex run's keeper.
const keeperPattern = keeperPrefix + "*" + unitType

// connectTimeout is how long connection waits for a dial to produce a usable
// connection before giving up on it.
const connectTimeout = 10 * time.Second

// connectionCheckInterval is how often a subscription checks that its
// connection is still up. It is a liveness check on one socket, not a query
// about any exec.
const connectionCheckInterval = 30 * time.Second

// unitChangeBuffer is how many unit-change notifications may queue before
// systemd's dispatcher starts dropping them. Drops are reported on the error
// channel and answered with a sweep, so the buffer only has to absorb a burst
// — a sandbox's units all transitioning at once during shutdown.
const unitChangeBuffer = 256

// SystemdRunner drives the sandbox's systemd over a persistent D-Bus
// connection (ADR 0115 §4). It replaced a runner that forked `systemd-run` and
// `systemctl` per call, which cost a process per exec per poll.
//
// The connection is dialed on first use rather than at construction, so a
// Manager can be built — in a test, or before systemd is reachable — without
// requiring a bus.
type SystemdRunner struct {
	mu   sync.Mutex
	conn *sddbus.Conn
	// bus is the D-Bus connection conn makes its calls on, for the one call
	// go-systemd has no method for (Release): a unit reference belongs to the
	// connection that took it.
	bus  *godbus.Conn
	dial func(context.Context) (*sddbus.Conn, *godbus.Conn, error)
	// life bounds every connection this runner dials, and is canceled only by
	// Close. It is deliberately not any caller's context: godbus closes a
	// connection when the context it was dialed with is done (newConn spawns a
	// goroutine on conn.ctx.Done, and Connected reports that context's error),
	// so a connection dialed inside an HTTP handler would die when that handler
	// returned — taking the watcher's subscription down with it, because the
	// connection is shared.
	life   context.Context
	cancel context.CancelFunc
	// connCancel releases the context the current connection was dialed with.
	// Kept beside the connection rather than discarded on a successful dial,
	// so a run of reconnects cannot accumulate context children on life.
	connCancel context.CancelFunc
	// stops is each unit's stop in flight, which a concurrent Stop of the
	// same unit joins. systemd merges a second stop into the job already
	// queued and answers with that job's path, and go-systemd keeps one
	// listener per job path: a second StopUnit would take the job's result
	// from the first caller, which would then wait out its whole context.
	stopMu sync.Mutex
	stops  map[string]*unitStop
	// holds is each unit Start holds a reference to, by the connection the
	// reference was taken on, until Release.
	holdMu sync.Mutex
	holds  map[string]*godbus.Conn
}

// unitStop is one stop of a unit in flight: done is closed once it ends, and
// err is how it ended. abandoned is a stop whose caller gave up before
// systemd answered, which a joiner takes over rather than reports.
type unitStop struct {
	done      chan struct{}
	err       error
	abandoned bool
}

// NewSystemdRunner returns a runner that talks to the system bus.
//
// It must be the system bus rather than systemd's private socket at
// /run/systemd/private: the private socket needs no dbus-daemon and would
// serve every method call here, but Subscribe registers through AddMatch on
// the bus object, which only a dbus-daemon answers. Watch is required (ADR
// 0115 §2), so the connection that serves it is the one to have.
func NewSystemdRunner() *SystemdRunner {
	life, cancel := context.WithCancel(context.Background())
	return &SystemdRunner{life: life, cancel: cancel, dial: dialSystemd}
}

// dialSystemd is sddbus.NewSystemConnectionContext, keeping the connection its
// calls are made on. ctx owns both connections.
func dialSystemd(ctx context.Context) (*sddbus.Conn, *godbus.Conn, error) {
	var calls *godbus.Conn
	conn, err := sddbus.NewConnection(func() (*godbus.Conn, error) {
		bus, err := godbus.SystemBusPrivate(godbus.WithContext(ctx))
		if err != nil {
			return nil, err
		}
		if err := bus.Auth([]godbus.Auth{godbus.AuthExternal(strconv.Itoa(os.Getuid()))}); err != nil {
			_ = bus.Close()
			return nil, err
		}
		if err := bus.Hello(); err != nil {
			_ = bus.Close()
			return nil, err
		}
		// NewConnection dials the one it calls on first.
		if calls == nil {
			calls = bus
		}
		return bus, nil
	})
	return conn, calls, err
}

// connection returns a live connection, dialing one if this is the first call
// or if the last one was dropped.
//
// The caller's context is not passed to the dial: it bounds the *call*, while
// the connection outlives every call made on it. See SystemdRunner.life.
func (r *SystemdRunner) connection(_ context.Context) (*sddbus.Conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != nil && r.conn.Connected() {
		return r.conn, nil
	}
	r.dropConnection()
	// A zero-value runner still needs one lifetime that Close can end. Assigning
	// it here rather than substituting a local keeps Close's promise true: a
	// local would leave Close canceling nothing and the next call dialing again.
	if r.life == nil {
		r.life, r.cancel = context.WithCancel(context.Background())
	}
	if r.dial == nil {
		r.dial = dialSystemd
	}
	if err := r.life.Err(); err != nil {
		return nil, fmt.Errorf("connect to systemd: %w", err)
	}
	// The context handed to the dial *owns the connection*: godbus stores it on
	// the Conn and closes the connection when it is done. So it cannot also be
	// the deadline — a context canceled when this function returns would close
	// the connection on the way out, handing every caller a conn already dead.
	//
	// It does still have to be cancelable, because the dial is not always
	// interruptible on its own: dbusAuthConnection calls Conn.Auth after the
	// transport is up, and Auth reads with no deadline, so a bus that accepts
	// and never finishes authenticating would block this goroutine forever.
	// Canceling closes the transport and unwedges it.
	//
	// Both properties together: cancel on the timeout path, never on success.
	// A successful dial's cancel is kept beside its connection and called when
	// that connection is dropped, so retries cannot pile up context children.
	dialCtx, cancelDial := context.WithCancel(r.life)
	type dialed struct {
		conn *sddbus.Conn
		bus  *godbus.Conn
		err  error
	}
	// Buffered, so the dial goroutine always completes its send and never
	// blocks on a reader that has given up.
	results := make(chan dialed, 1)
	// Captured under the lock rather than read from r inside the goroutine:
	// the goroutine outlives this critical section, so reading the field there
	// would be a race the moment anything assigns it twice.
	dial := r.dial
	go func() {
		conn, bus, err := dial(dialCtx)
		results <- dialed{conn: conn, bus: bus, err: err}
	}()
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	select {
	case result := <-results:
		if result.err != nil {
			cancelDial()
			return nil, fmt.Errorf("connect to systemd: %w", result.err)
		}
		r.conn, r.bus, r.connCancel = result.conn, result.bus, cancelDial
		return result.conn, nil
	case <-timer.C:
		cancelDial()
		go func() {
			if late := <-results; late.conn != nil {
				late.conn.Close()
			}
		}()
		return nil, fmt.Errorf("connect to systemd: %w", context.DeadlineExceeded)
	}
}

// dropConnection closes the current connection and releases the context that
// owned it. The caller holds r.mu.
func (r *SystemdRunner) dropConnection() {
	if r.conn != nil {
		r.conn.Close()
		r.conn, r.bus = nil, nil
	}
	if r.connCancel != nil {
		r.connCancel()
		r.connCancel = nil
	}
}

// Close ends the runner: the connection is dropped and no further one is
// dialed.
func (r *SystemdRunner) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		r.cancel()
	}
	r.dropConnection()
}

func (r *SystemdRunner) Start(ctx context.Context, req StartRequest) (StartResult, error) {
	if len(req.Command) == 0 || strings.TrimSpace(req.Command[0]) == "" {
		return StartResult{}, fmt.Errorf("exec command is required")
	}
	exe, err := os.Executable()
	if err != nil {
		return StartResult{}, err
	}
	argv, err := shimArgv(exe, req)
	if err != nil {
		return StartResult{}, err
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return StartResult{}, err
	}
	name := unitFullName(req.Unit)
	bus := r.busOf(conn)
	job := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, name, "replace", unitProperties(req, argv), job); err != nil {
		return StartResult{}, fmt.Errorf("start %s: %w", name, err)
	}
	r.hold(name, bus)
	select {
	case result := <-job:
		// "done" is the only result that means the unit was started; the job
		// being canceled or having failed is a start failure, and reporting it
		// here is what records exec.start.failed with a reason.
		if result != "done" {
			_ = r.Release(context.WithoutCancel(ctx), name)
			return StartResult{}, fmt.Errorf("start %s: job %s", name, result)
		}
	case <-ctx.Done():
		_ = r.Release(context.WithoutCancel(ctx), name)
		return StartResult{}, ctx.Err()
	}
	return StartResult{Unit: req.Unit}, nil
}

// unitProperties are what `systemd-run --collect --property=...` used to spell
// on a command line. CollectMode is --collect: a transient unit that failed is
// unloaded rather than kept for a reset-failed, which is what lets every run
// take a fresh unit generation (ADR 0038 §2). No Environment: any user in the
// sandbox can read a unit's properties, so the shim reads the exec's
// environment from its runtime record and gives it to the command (shimArgv).
func unitProperties(req StartRequest, argv []string) []sddbus.Property {
	props := append(runUnitProperties(req.ID), sddbus.PropExecStart(argv, false),
		// Held until Release, so CollectMode does not unload a shim that died
		// before anything asked how.
		sddbus.Property{Name: "AddRef", Value: godbus.MakeVariant(true)})
	if workdir := strings.TrimSpace(req.Workdir); workdir != "" {
		props = append(props, sddbus.Property{
			Name:  "WorkingDirectory",
			Value: godbus.MakeVariant(workdir),
		})
	}
	return props
}

// busOf is the connection conn makes its calls on, or nil when conn has been
// replaced since it was taken.
func (r *SystemdRunner) busOf(conn *sddbus.Conn) *godbus.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.conn != conn {
		return nil
	}
	return r.bus
}

func (r *SystemdRunner) hold(name string, bus *godbus.Conn) {
	r.holdMu.Lock()
	defer r.holdMu.Unlock()
	if r.holds == nil {
		r.holds = map[string]*godbus.Conn{}
	}
	r.holds[name] = bus
}

// Release drops the reference Start took on a unit. A reference ends with its
// connection, so one whose connection has dropped is already gone.
func (r *SystemdRunner) Release(ctx context.Context, unit string) error {
	name := unitFullName(unit)
	r.holdMu.Lock()
	bus := r.holds[name]
	delete(r.holds, name)
	r.holdMu.Unlock()
	if bus == nil || !bus.Connected() {
		return nil
	}
	manager := bus.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	err := manager.CallWithContext(ctx, "org.freedesktop.systemd1.Manager.UnrefUnit", 0, name).Err
	if err != nil && !isMissingUnitError(err) {
		return fmt.Errorf("release %s: %w", name, err)
	}
	return nil
}

// runUnitProperties are what every exec run's unit has, a shim's service or
// a rex run's scope.
func runUnitProperties(id string) []sddbus.Property {
	return []sddbus.Property{
		sddbus.PropDescription("Discobox exec " + id),
		{Name: "KillMode", Value: godbus.MakeVariant("control-group")},
		{Name: "CollectMode", Value: godbus.MakeVariant("inactive-or-failed")},
		// The kernel's out-of-memory kill takes the process it chose and
		// nothing else: systemd's default, stop, would stop the whole unit
		// for it, and with it the shell, the shim and the harness (ADR
		// 26-12-01-242 §1). The terminal ends only when the process killed
		// was its shell, which is then an ordinary exit.
		{Name: "OOMPolicy", Value: godbus.MakeVariant("continue")},
	}
}

// beforeRex orders a rex run's units before the rex unit, so that at a box's
// stop rex goes first, saving what each program reported while the program
// still runs (ADR 26-12-12-338 §6).
func beforeRex() sddbus.Property {
	return sddbus.Property{Name: "Before", Value: godbus.MakeVariant([]string{rexexec.Unit})}
}

// Keep starts a rex run's keeper in the terminals' slice, outside the box's
// memory cap, and returns once it says it is ready.
func (r *SystemdRunner) Keep(ctx context.Context, req KeepRequest) error {
	if req.Unit == "" || len(req.Command) == 0 {
		return fmt.Errorf("keep: a unit and a command are required")
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return err
	}
	props := []sddbus.Property{
		sddbus.PropDescription("Discobox exec " + req.ID + " keeper"),
		sddbus.PropSlice(workload.TerminalsSlice),
		sddbus.PropType("notify"),
		sddbus.PropExecStart(req.Command, false),
		beforeRex(),
		{Name: "CollectMode", Value: godbus.MakeVariant("inactive-or-failed")},
		{Name: "TimeoutStopUSec", Value: godbus.MakeVariant(uint64(scopeStopGrace / time.Microsecond))},
	}
	job := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, req.Unit, "replace", props, job); err != nil {
		return fmt.Errorf("start %s: %w", req.Unit, err)
	}
	select {
	case result := <-job:
		if result != "done" {
			return fmt.Errorf("start %s: job %s", req.Unit, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// scopeStopGrace is how long a stopped scope's processes have to end before
// systemd kills them, as a shim gives its command's session.
const scopeStopGrace = 5 * time.Second

// Adopt starts the run's scope around pid. A stop is a terminal going away,
// and an interactive shell exits on SIGHUP, not SIGTERM: the scope sends
// both, and kills what is left after scopeStopGrace.
func (r *SystemdRunner) Adopt(ctx context.Context, req AdoptRequest) error {
	if req.PID <= 0 || strings.TrimSpace(req.Unit) == "" {
		return fmt.Errorf("adopt: a pid and a unit are required")
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return err
	}
	name := unitBaseName(req.Unit) + scopeType
	pids := []uint32{uint32(req.PID)}
	for _, pid := range req.With {
		if pid > 0 {
			pids = append(pids, uint32(pid))
		}
	}
	props := append(runUnitProperties(req.ID),
		sddbus.PropPids(pids...),
		beforeRex(),
		sddbus.Property{Name: "SendSIGHUP", Value: godbus.MakeVariant(true)},
		sddbus.Property{Name: "TimeoutStopUSec", Value: godbus.MakeVariant(uint64(scopeStopGrace / time.Microsecond))},
	)
	job := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, name, "fail", props, job); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	select {
	case result := <-job:
		if result != "done" {
			return fmt.Errorf("start %s: job %s", name, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Contain starts a scope of its own around a process the agent started, in
// the workload: named for what it is and its pid, bound to the agent's unit,
// with an exec unit's out-of-memory policy (ADR 26-12-12-200 §2).
func (r *SystemdRunner) Contain(ctx context.Context, req ContainRequest) error {
	if req.PID <= 0 || strings.TrimSpace(req.Name) == "" {
		return fmt.Errorf("contain: a pid and a name are required")
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return err
	}
	pid := strconv.Itoa(req.PID)
	name := "discobox-" + req.Name + "-" + pid + scopeType
	props := []sddbus.Property{
		sddbus.PropDescription("Discobox " + req.Name + " " + pid),
		sddbus.PropSlice(UnitSlice),
		sddbus.PropPids(uint32(req.PID)),
		sddbus.PropBindsTo(agentlayer.AgentServiceUnit),
		{Name: "CollectMode", Value: godbus.MakeVariant("inactive-or-failed")},
		{Name: "OOMPolicy", Value: godbus.MakeVariant("continue")},
	}
	job := make(chan string, 1)
	if _, err := conn.StartTransientUnitContext(ctx, name, "fail", props, job); err != nil {
		return fmt.Errorf("start %s: %w", name, err)
	}
	select {
	case result := <-job:
		if result != "done" {
			return fmt.Errorf("start %s: job %s", name, result)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stop stops a unit and waits for systemd to finish the job. A stop of a
// unit another Stop is already stopping waits for that one (SystemdRunner.stops):
// a run's end and a caller's stop routinely meet on one scope.
func (r *SystemdRunner) Stop(ctx context.Context, unit string) error {
	if strings.TrimSpace(unit) == "" {
		return nil
	}
	name := unitFullName(unit)
	// A run being stopped is nobody's to ask after.
	defer func() { _ = r.Release(context.WithoutCancel(ctx), name) }()
	for {
		r.stopMu.Lock()
		if current := r.stops[name]; current != nil {
			r.stopMu.Unlock()
			select {
			case <-current.done:
				if !current.abandoned {
					return current.err
				}
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		stop := &unitStop{done: make(chan struct{})}
		if r.stops == nil {
			r.stops = map[string]*unitStop{}
		}
		r.stops[name] = stop
		r.stopMu.Unlock()
		stop.err = r.stopUnit(ctx, name)
		stop.abandoned = stop.err != nil && ctx.Err() != nil
		r.stopMu.Lock()
		delete(r.stops, name)
		r.stopMu.Unlock()
		close(stop.done)
		return stop.err
	}
}

func (r *SystemdRunner) stopUnit(ctx context.Context, name string) error {
	conn, err := r.connection(ctx)
	if err != nil {
		return err
	}
	job := make(chan string, 1)
	if _, err := conn.StopUnitContext(ctx, name, "replace", job); err != nil {
		if isAlreadyStoppedError(err) {
			return nil
		}
		return fmt.Errorf("stop %s: %w", name, err)
	}
	select {
	case <-job:
		// Any job result ends the run as far as the caller is concerned: the
		// unit is not running once the job is off the queue, and a canceled
		// stop job means something else already stopped it.
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// isMissingUnitError reports whether systemd said, in as many words, that the
// unit does not exist. Only the typed D-Bus error counts: this answer decides
// that an exec is gone, and an exec declared gone is relaunched over the top of
// whatever is really running, so guessing from error text is not good enough.
func isMissingUnitError(err error) bool {
	if err == nil {
		return false
	}
	var dbusErr godbus.Error
	return errors.As(err, &dbusErr) && dbusErr.Name == "org.freedesktop.systemd1.NoSuchUnit"
}

// isAlreadyStoppedError is the laxer test Stop may use: the worst outcome of a
// false positive there is reporting a stop that was already a no-op.
func isAlreadyStoppedError(err error) bool {
	if err == nil {
		return false
	}
	if isMissingUnitError(err) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "not loaded") ||
		strings.Contains(text, "could not be found") ||
		strings.Contains(text, "not found")
}

func (r *SystemdRunner) Status(ctx context.Context, unit string) (UnitStatus, error) {
	if strings.TrimSpace(unit) == "" {
		return UnitStatus{}, fmt.Errorf("unit is required")
	}
	conn, err := r.connection(ctx)
	if err != nil {
		return UnitStatus{}, err
	}
	return unitStatus(ctx, conn, unitFullName(unit))
}

// unitStatus reads one unit's properties. GetAll answers for a unit systemd
// has never heard of the same way `systemctl show` did — a full property set
// reporting LoadState "not-found" — so a vanished unit is a status, not an
// error, and Loaded is what separates it from one that merely stopped.
func unitStatus(ctx context.Context, conn *sddbus.Conn, name string) (UnitStatus, error) {
	props, err := conn.GetAllPropertiesContext(ctx, name)
	if err != nil {
		if isMissingUnitError(err) {
			return UnitStatus{Unit: unitBaseName(name), Status: StatusLost}, nil
		}
		return UnitStatus{}, err
	}
	return unitStatusFromProperties(props), nil
}

func (r *SystemdRunner) List(ctx context.Context) ([]UnitStatus, error) {
	conn, err := r.connection(ctx)
	if err != nil {
		return nil, err
	}
	units, err := conn.ListUnitsByPatternsContext(ctx, nil, []string{unitPattern, scopePattern, keeperPattern})
	if err != nil {
		return nil, err
	}
	out := make([]UnitStatus, 0, len(units))
	for _, unit := range units {
		// ListUnitsByPatterns carries only load/active/sub state; the exit
		// status, PID, and timestamps need the unit's own properties. These are
		// round trips on an open connection, not processes.
		status, err := unitStatus(ctx, conn, unit.Name)
		if err != nil {
			continue
		}
		out = append(out, status)
	}
	return out, nil
}

// Watch delivers the bare name of every exec unit whose properties changed,
// for as long as ctx lives (ADR 0115 §2). The returned channel is closed when
// the subscription ends, which is the caller's signal to fall back to sweeping.
//
// An error means no subscription was established at all — no dbus-daemon, or
// systemd refused it — and the caller runs degraded rather than blind.
func (r *SystemdRunner) Watch(ctx context.Context) (<-chan string, error) {
	conn, err := r.connection(ctx)
	if err != nil {
		return nil, err
	}
	if err := conn.Subscribe(); err != nil {
		return nil, fmt.Errorf("subscribe to systemd: %w", err)
	}
	updates := make(chan *sddbus.PropertiesUpdate, unitChangeBuffer)
	dropped := make(chan error, 8)
	conn.SetPropertiesSubscriber(updates, dropped)
	names := make(chan string, unitChangeBuffer)
	// A connection that drops takes the signals with it silently — systemd is
	// not going to tell us it stopped talking. Without this check the watcher
	// would wait forever on a channel nothing can write to; closing names is
	// what sends it back to sweeping.
	health := time.NewTicker(connectionCheckInterval)
	go func() {
		defer close(names)
		defer health.Stop()
		defer conn.SetPropertiesSubscriber(nil, nil)
		for {
			select {
			case <-ctx.Done():
				return
			case <-health.C:
				if !conn.Connected() {
					return
				}
			case update := <-updates:
				if update == nil {
					continue
				}
				// A keeper's change is its exec's run's.
				name := update.UnitName
				if rest, ok := strings.CutPrefix(name, keeperPrefix); ok {
					name = "discobox-exec-" + rest
				}
				if !IsExecUnit(name) {
					continue
				}
				select {
				case names <- unitBaseName(name):
				case <-ctx.Done():
					return
				}
			case <-dropped: //nolint:errcheck // Any dropped update triggers the same recovery sweep.
				// systemd's dispatcher drops updates rather than blocking when
				// the buffer fills. The names are lost, so the only honest
				// answer is to make the reader sweep: an empty name says
				// "something changed, but not which".
				select {
				case names <- "":
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	return names, nil
}

// unitFullName is the unit name systemd answers to: names are stored bare, and
// a name that already carries a unit-type suffix is left alone.
func unitFullName(unit string) string {
	unit = strings.TrimSpace(unit)
	if unit == "" || strings.HasSuffix(unit, unitType) || strings.HasSuffix(unit, scopeType) {
		return unit
	}
	return unit + unitType
}

func unitStatusFromProperties(props map[string]any) UnitStatus {
	// systemd answers for a unit it has never heard of with a full property set
	// reporting it inactive, so LoadState is the only signal that separates
	// "this unit ran and is gone" from "this unit does not exist"; a transient
	// unit lost to a reboot reads not-found here.
	status := UnitStatus{
		Unit:   unitBaseName(propString(props, "Id")),
		Loaded: loadedState(propString(props, "LoadState")),
	}
	active := propString(props, "ActiveState")
	sub := propString(props, "SubState")
	switch active {
	case "active", "activating", "reloading":
		status.Active = true
		status.Status = StatusRunning
	case "failed":
		status.Status = StatusFailed
	case "inactive":
		status.Status = StatusExited
	default:
		status.Status = StatusLost
	}
	if sub == "dead" && status.Status == StatusRunning {
		status.Status = StatusExited
	}
	pid := propInt64(props, "MainPID")
	if pid == 0 {
		pid = propInt64(props, "ExecMainPID")
	}
	status.PID = pid
	if code := propInt64(props, "ExecMainStatus"); code != 0 || status.Status == StatusFailed {
		status.ExitCode = &code
	}
	if result := strings.TrimSpace(propString(props, "Result")); result != "" && result != "success" {
		status.Error = result
	}
	if started := propTime(props, "ActiveEnterTimestamp"); started != nil {
		status.StartedAt = started
	}
	if exited := propTime(props, "InactiveEnterTimestamp"); exited != nil {
		status.ExitedAt = exited
	}
	return status
}

// loadedState reports whether systemd still has a unit definition for the unit.
// An unreported LoadState counts as loaded: the property is missing only if the
// property set is unexpected, and treating that as a vanished unit would
// declare live execs lost.
func loadedState(value string) bool {
	switch strings.TrimSpace(value) {
	case "not-found", "error", "bad-setting":
		return false
	default:
		return true
	}
}

func propString(props map[string]any, name string) string {
	value, _ := props[name].(string)
	return value
}

// propInt64 reads a numeric property. systemd types these narrowly and
// differently — PIDs are uint32, an exit status is int32 — so every integer
// shape a property may arrive in is accepted rather than assuming one.
func propInt64(props map[string]any, name string) int64 {
	switch value := props[name].(type) {
	case int32:
		return int64(value)
	case int64:
		return value
	case uint32:
		return int64(value)
	case uint64:
		return int64(value)
	case int:
		return int64(value)
	default:
		return 0
	}
}

// propTime reads one of systemd's timestamps, which are microseconds since the
// epoch. Zero means the transition never happened.
func propTime(props map[string]any, name string) *time.Time {
	micros := propInt64(props, name)
	if micros <= 0 {
		return nil
	}
	at := time.UnixMicro(micros).UTC()
	return &at
}
