package sandboxruntime

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
)

// The state channel (ADR 0017 §10). The control plane holds no opinion about
// whether a sandbox is running, so this process is the only thing that knows —
// and it says so on its own schedule rather than in reply to anything.
//
// Two deliveries, and both are load-bearing:
//
//   - Deltas, driven by the Docker event stream, so a transition is visible in
//     roughly the time it takes to happen.
//   - A complete sync on startup and on an interval, listing every sandbox this
//     agent hosts. This is what makes the channel correct rather than merely
//     fast: a dropped delta heals at the next sync, where a delta-only channel
//     drifts permanently the first time a post fails. It is also how a sandbox
//     whose container died while the agent was down is ever noticed.
//
// The interval's arrival is enough to serve as pool liveness if the control
// plane wants one; nothing here needs a separate heartbeat.

const (
	// sandboxStateSyncInterval is how often the complete sync runs. It bounds
	// how stale the control plane's view can be when deltas are lost, so it is
	// also the honest upper bound on "this sandbox is running" being wrong.
	sandboxStateSyncInterval = 60 * time.Second
	// sandboxStateWatchBackoff is the pause before re-subscribing to a Docker
	// event stream that ended or errored.
	sandboxStateWatchBackoff = 5 * time.Second
)

// Observed sandbox states. These are the values a runtime can actually see, and
// they are a subset of the control plane's vocabulary: `pending` and
// `awaiting_source` are facts about a sandbox the control plane is still
// building, which this agent has no view of.
const (
	StateStarting = "starting"
	StateRunning  = "running"
	StateStopping = "stopping"
	StateStopped  = "stopped"
	// StateSuspended is a container frozen whole (ADR 26-10-16-420 §1), or a
	// machine the pool froze (ADR 26-11-21-395 §4).
	StateSuspended = "suspended"
)

// SandboxStateObservation is one observation about one sandbox.
type SandboxStateObservation struct {
	SandboxID string
	State     string
	Error     string
	// Transition identifies a change observed during a complete sync.
	Transition bool
	// StartedFrom is what the sandbox's container or machine was made from,
	// nil when this observation did not read it: the control plane keeps
	// what it last heard (ADR 26-11-17-316 §5).
	StartedFrom *StartedFrom
}

// SandboxStateBatch is one delivery on the channel.
type SandboxStateBatch struct {
	// Sequence is the batch's place among this run's state batches, taken
	// from the runtime's stateOrder. The control plane drops what it says of
	// a sandbox it already holds a later place for.
	Sequence int64
	// Complete marks the periodic full sync: States and Unread together are
	// every sandbox this agent hosts. A delta says nothing about sandboxes it
	// does not mention.
	Complete   bool
	ReportedAt time.Time
	States     []SandboxStateObservation
	// Unread names, on a complete sync, the sandboxes this batch states nothing
	// about and does not report gone: ones whose state could not be read (ADR
	// 26-12-05-569 §1), ones that published a state while the pool was being
	// read (stateOrder), which may have been removed since, and ones whose
	// create is still running and read no state (ADR 26-12-23-199 §1).
	Unread []string
}

// stateOrder gives each state batch of a run its place in order, and holds
// what each sandbox published while a pool was being read.
//
// A complete sync built from a listing takes time, and a state published
// meanwhile is newer than what the listing read. endRead takes the sync's
// place, names those sandboxes, and names the creates still running in one
// step (ADR 26-12-23-199 §2): a state published before it is named, and one
// published after it has a later place than the sync, whichever reaches the
// control plane first. A create that succeeds publishes before it stops
// running, so none publishes and ends unseen between the two. The lock is not
// held while anything is listed or sent. A runtime that never calls beginRead
// records no sandbox.
type stateOrder struct {
	mu   sync.Mutex
	last int64
	// published is nil until a first beginRead and after an endRead. It holds
	// the latest state each sandbox published since beginRead.
	published map[string]string
}

// next takes the place of a batch.
func (o *stateOrder) next() int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.last++
	return o.last
}

// publish takes the place of a batch that states one sandbox's state.
func (o *stateOrder) publish(sandboxID, state string) int64 {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.last++
	if o.published != nil {
		o.published[sandboxID] = state
	}
	return o.last
}

// beginRead starts recording what sandboxes publish. One read at a
// time: the state channel's.
func (o *stateOrder) beginRead() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.published = map[string]string{}
}

// endRead takes the place of the batch built from the read, and returns what
// each sandbox published since beginRead and the sandboxes creating names.
// creating is called under the lock, so it must not publish.
func (o *stateOrder) endRead(creating func() []string) (int64, map[string]string, []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.last++
	published := o.published
	o.published = nil
	return o.last, published, creating()
}

// publishSandboxState reports a single transition immediately.
//
// The power operations call this on their way into a start or a stop, which is
// the only way `starting` and `stopping` can be observed at all: by the time
// the Docker event arrives the transition is over, and a state nobody can
// report is a state that does not exist. Everything else is derived from the
// event stream.
//
// from is what the sandbox's current container or machine was made from, as the
// caller read it, or nil from a caller that did not. A caller that has it passes
// it: the control plane shows the state as soon as this report arrives, and
// what the sandbox was made from would otherwise wait for a later report.
func (r *sandboxCore) publishSandboxState(ctx context.Context, sandboxID, state string, from *StartedFrom) {
	if state != StateStopping {
		r.ObserveAgentReachability(sandboxID, time.Now(), AgentStateObserved)
	}
	publish, _ := r.statePublisher.Load().(func(context.Context, SandboxStateBatch) error)
	if publish == nil || sandboxID == "" {
		return
	}
	batch := SandboxStateBatch{
		Sequence:   r.stateOrder.publish(sandboxID, state),
		ReportedAt: time.Now().UTC(),
		States:     []SandboxStateObservation{{SandboxID: sandboxID, State: state, StartedFrom: from}},
	}
	if err := publish(ctx, batch); err != nil {
		slog.DebugContext(ctx, "publish sandbox state", "sandboxID", sandboxID, "state", state, "error", err)
	}
}

// Provisioning phases. These name what this agent is doing to a sandbox that
// has no state transition to announce it, for a client that is waiting to
// attach and wants to know what it is waiting for (ADR 0060).
//
// They are not states and never become any: nothing branches on a phase, and
// the phase a sandbox was last in means nothing once it is up. That is the
// whole reason they ride the progress array rather than the state one.
//
// PhasePullingImage, PhaseFetchingSource and PhaseMaterializingSource measure
// image bytes, pool fetches and sandbox clones; the rest are named work.
// Reporting them anyway is the point — a client that can say "creating the
// container" is not looking at a hang.
const (
	PhasePullingImage        = "pulling_image"
	PhasePreparingVolumes    = "preparing_volumes"
	PhaseFetchingSource      = "fetching_source"
	PhaseMaterializingSource = "materializing_source"
	PhaseCreatingContainer   = "creating_container"
	PhaseStartingContainer   = "starting_container"
	PhaseWaitingForAgent     = "waiting_for_agent"
)

// SandboxProgressObservation is one report of provisioning progress on one
// sandbox: work that is underway and has no state transition to announce it.
//
// It rides the state channel rather than getting one of its own because it is
// the same kind of fact — something only this process can see about a sandbox
// it hosts — and because a waiting client needs it interleaved with the state
// changes it sits between (ADR 0039).
type SandboxProgressObservation struct {
	SandboxID string
	// Phase is what is being done, and is always set: a report that cannot say
	// what it is about is worth less than no report at all.
	Phase string
	// Pull refines PhasePullingImage with how far in it is. No other phase
	// sets it.
	Pull *PullProgress
	// Clone refines PhaseFetchingSource or PhaseMaterializingSource with the
	// source being transferred and how far it has got.
	Clone *CloneProgress
}

// CloneProgress measures a pool fetch or a sandbox clone of a source.
// Only Source is certain: an agent
// that predates reporting a clone's progress, or a clone git has said nothing
// about yet, leaves the rest zero.
type CloneProgress struct {
	// Source names what is being cloned for a person to read: a remote's host
	// and path, or a local checkout's directory name.
	Source string
	// Stage is git's: counting, receiving or resolving, empty for none yet.
	Stage string
	// Objects and ObjectsTotal count within the stage, deltas when resolving;
	// git knows the total before the stage starts.
	Objects      int64
	ObjectsTotal int64
	// Bytes is what has been received.
	Bytes int64
}

// PublishSandboxProgress reports provisioning progress immediately, if a
// watcher is running. It is best-effort in the same way publishSandboxState is:
// progress that nobody is listening for is dropped rather than queued, and the
// complete sync remains the thing that makes the channel correct.
func (r *sandboxCore) PublishSandboxProgress(ctx context.Context, observation SandboxProgressObservation) {
	publish, _ := r.progressPublisher.Load().(func(context.Context, SandboxProgressObservation) error)
	if publish == nil || strings.TrimSpace(observation.SandboxID) == "" || strings.TrimSpace(observation.Phase) == "" {
		return
	}
	if err := publish(ctx, observation); err != nil {
		// Warn rather than Debug, unlike the state channel above. A dropped
		// state observation is repaired by the next complete sync; progress has
		// no sync behind it, so a report that fails is simply lost, and the
		// record a waiting client reads (ADR 0055) is silently wrong. The
		// agent's default handler drops Debug, which made exactly that
		// invisible.
		slog.WarnContext(ctx, "publish sandbox progress", "sandboxId", observation.SandboxID, "phase", observation.Phase, "error", err)
	}
}

// publishSandboxPullProgress reports the image pull, the one phase that can say
// how far in it is.
func (r *sandboxCore) publishSandboxPullProgress(ctx context.Context, sandboxID string, pull PullProgress) {
	r.PublishSandboxProgress(ctx, SandboxProgressObservation{SandboxID: sandboxID, Phase: PhasePullingImage, Pull: &pull})
}

// publishSandboxCloneProgress reports the sandbox cloning a source. It is
// restated on every read of the clone, not only when the counts move: a
// remote that is still packing what it will send says nothing new for
// seconds, and a phase a client sees go unrestated reads as over (ADR 0060).
func (r *sandboxCore) publishSandboxCloneProgress(ctx context.Context, sandboxID string, clone CloneProgress) {
	r.PublishSandboxProgress(ctx, SandboxProgressObservation{SandboxID: sandboxID, Phase: PhaseMaterializingSource, Clone: &clone})
}

// publishSandboxPhase reports a phase with nothing measured. It is the call the
// create path makes at each of its own boundaries.
func (r *sandboxCore) publishSandboxPhase(ctx context.Context, sandboxID, phase string) {
	r.PublishSandboxProgress(ctx, SandboxProgressObservation{SandboxID: sandboxID, Phase: phase})
}

// WatchSandboxProgress installs the progress sink for as long as ctx lives. It
// is separate from WatchSandboxStates because progress is reported by whoever
// is doing the work, not derived from the Docker event stream, so there is
// nothing here to watch — only a sink to hold.
func (r *sandboxCore) WatchSandboxProgress(ctx context.Context, publish func(context.Context, SandboxProgressObservation) error) {
	if publish == nil {
		return
	}
	r.progressPublisher.Store(publish)
	defer r.progressPublisher.Store((func(context.Context, SandboxProgressObservation) error)(nil))
	<-ctx.Done()
}

// WatchSandboxStates runs the state channel until ctx ends.
func (r *DockerSandboxRuntime) WatchSandboxStates(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error) {
	if logger == nil {
		logger = slog.Default()
	}
	if publish == nil {
		return
	}
	r.statePublisher.Store(publish)
	defer r.statePublisher.Store((func(context.Context, SandboxStateBatch) error)(nil))

	for ctx.Err() == nil {
		if err := r.watchSandboxStateEvents(ctx, logger, publish); err != nil && ctx.Err() == nil {
			logger.Warn("watch sandbox state events", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(sandboxStateWatchBackoff):
		}
	}
}

// watchSandboxStateEvents subscribes to this pool's container lifecycle events
// and publishes what it sees, with a complete sync on subscribe and on the
// interval. It returns when the stream ends so the caller can reconnect.
//
// The subscription's Since is captured before it opens and the first sync runs
// after, so a transition landing in that window is replayed by the daemon
// rather than lost between the two.
func (r *DockerSandboxRuntime) watchSandboxStateEvents(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error) error {
	since := time.Now()
	filters := client.Filters{}
	filters = filters.Add("type", string(events.ContainerEventType))
	// Death matters as much as removal, which is the gap this closes: watching
	// only `destroy` meant a container that stopped and stayed put produced no
	// signal at all, and the control plane went on reporting it as running.
	filters = filters.Add("event", string(events.ActionStart))
	filters = filters.Add("event", string(events.ActionDie))
	filters = filters.Add("event", string(events.ActionStop))
	filters = filters.Add("event", string(events.ActionDestroy))
	filters = filters.Add("event", string(events.ActionPause))
	filters = filters.Add("event", string(events.ActionUnPause))
	filters = filters.Add("label", agentcontainers.LabelManaged+"=true")
	filters = filters.Add("label", agentcontainers.LabelProject+"="+r.projectID)
	filters = filters.Add("label", agentcontainers.LabelPool+"="+r.poolID)
	result := r.client.Events(ctx, client.EventsListOptions{
		Since:   fmt.Sprintf("%d.%09d", since.Unix(), since.Nanosecond()),
		Filters: filters,
	})

	r.publishCompleteSync(ctx, logger, publish)

	sync := time.NewTicker(sandboxStateSyncInterval)
	defer sync.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-result.Err:
			return err
		case message := <-result.Messages:
			observation, ok := observationFromEvent(message)
			if !ok {
				continue
			}
			batch := SandboxStateBatch{Sequence: r.stateOrder.next(), ReportedAt: time.Now().UTC(), States: []SandboxStateObservation{observation}}
			if err := publish(ctx, batch); err != nil && ctx.Err() == nil {
				logger.Warn("publish sandbox state delta", "sandboxID", observation.SandboxID, "error", err)
			}
		case <-sync.C:
			r.publishCompleteSync(ctx, logger, publish)
		}
	}
}

func (r *DockerSandboxRuntime) publishCompleteSync(ctx context.Context, logger *slog.Logger, publish func(context.Context, SandboxStateBatch) error) {
	sandboxes, err := r.ListSandboxes(ctx)
	if err != nil {
		// Publishing a sync we could not build would report every sandbox on
		// this pool as gone, so a failed listing must stay silent and wait for
		// the next tick.
		logger.Warn("list sandboxes for state sync", "error", err)
		return
	}
	states := make([]SandboxStateObservation, 0, len(sandboxes))
	for _, sb := range sandboxes {
		if sb.SandboxID == "" {
			continue
		}
		states = append(states, SandboxStateObservation{
			SandboxID:   sb.SandboxID,
			State:       stateFromStatus(sb.Status),
			StartedFrom: sb.StartedFrom,
		})
	}
	batch := SandboxStateBatch{Sequence: r.stateOrder.next(), Complete: true, ReportedAt: time.Now().UTC(), States: states}
	if err := publish(ctx, batch); err != nil && ctx.Err() == nil {
		logger.Warn("publish sandbox state sync", "error", err)
	}
}

func observationFromEvent(message events.Message) (SandboxStateObservation, bool) {
	sandboxID := strings.TrimSpace(message.Actor.Attributes[sandboxLabelSandbox])
	if sandboxID == "" {
		return SandboxStateObservation{}, false
	}
	// An event carries its container's labels, so what the container was
	// made from rides each delta as it rides the complete sync.
	from := startedFromLabels(message.Actor.Attributes)
	switch message.Action {
	case events.ActionStart, events.ActionUnPause:
		return SandboxStateObservation{SandboxID: sandboxID, State: StateRunning, StartedFrom: from}, true
	case events.ActionPause:
		return SandboxStateObservation{SandboxID: sandboxID, State: StateSuspended, StartedFrom: from}, true
	case events.ActionDie, events.ActionStop:
		return SandboxStateObservation{SandboxID: sandboxID, State: StateStopped, StartedFrom: from}, true
	case events.ActionDestroy:
		// A destroyed container is not running, which is all this channel
		// claims. Whether the sandbox should still exist is the control plane's
		// question, and its complete sync answers it by omission. It made
		// nothing, so it says nothing of what the sandbox was made from.
		return SandboxStateObservation{SandboxID: sandboxID, State: StateStopped}, true
	default:
		return SandboxStateObservation{}, false
	}
}

// stateFromStatus reduces a container status to the only distinctions this
// channel can honestly make: running, frozen, or not.
//
// `failed` is deliberately absent. A container that has exited looks identical
// whether it was stopped on purpose or died on its own — a normal stop leaves
// exit code 130 or 143, which is indistinguishable from a crash — so reporting
// failure from an exit code turns every deliberate stop into an error. Whether
// something went wrong is a judgement about an operation, which belongs to the
// component that asked for it, not to the one watching containers.
func stateFromStatus(status Status) string {
	switch status {
	case StatusRunning:
		return StateRunning
	case StatusSuspended, StatusPaused:
		// A machine its provider paused (StatusPaused) is held as a frozen
		// container is, running nothing, and is reported as the same pause,
		// though the pool froze nothing and resumes it.
		return StateSuspended
	}
	return StateStopped
}
