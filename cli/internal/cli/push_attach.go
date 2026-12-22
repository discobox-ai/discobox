package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/internal/hostid"
)

// Delivering on attach (ADR 26-09-24-005): a discobox whose create failed after it
// parked in awaiting_source waits for a push nobody is making, and attaching to
// it is a person asking for it by name. So an attach performs the delivery
// `discobox push` would — the same code, with no overrides — before it dials,
// rather than joining a wait that can only end in a timeout.
//
// Before, not beside: the attach wait gives up after a stall budget, and
// nothing it watches moves while this client pushes, so a large first push run
// alongside it would fail the very attach it was rescuing.

// deliverableHere reports that the discobox is owed a delivery this machine
// can make: it has push-delivered sources, nobody has reported them delivered,
// it is parked for them or has failed waiting (ADR 26-11-03-618 §3), and this
// machine is the one it was created on.
//
// Parked is not enough on its own. A discobox stays in awaiting_source after
// its delivery is reported, until the reconciler acts on the report — which is
// exactly the discobox `discobox run --raw` attaches to the moment its own
// delivery returns. Nor is it required: the source-await timeout fails a
// discobox nobody delivered, and the delivery repairs it first
// (deliverParkedSource). One still being created is its create's to deliver.
// A discobox created elsewhere is left to its own machine,
// which may be delivering it right now and is the only one its recorded
// directories describe.
//
// Two things changed that with ADR 26-10-10-545. A source that is a remote
// is on no machine, so a discobox waiting only for remotes is delivered by
// whichever client attaches (§1). And a discobox that a discobox created is
// never delivered by an attach: its origin is the creating sandbox's own
// claim, a delivery from here is made with this person's reach — their
// directories, their Git credentials, everything a project member may pin —
// and what lands in it can be read by the sandbox that created it. That
// sandbox delivers it, held to what it can reach itself (§7).
func deliverableHere(sb apimodel.Sandbox, hostID string) bool {
	if !sandboxOwedSource(sb) || (!sandboxAwaitingSource(sb) && !sandboxFailed(sb)) {
		return false
	}
	if sb.CreatedBySandboxId.Or("") != "" {
		return false
	}
	pending := sandboxcreate.PendingSourcePushes(&sb)
	if len(pending) == 0 {
		return false
	}
	remotesOnly := true
	for _, source := range pending {
		remotesOnly = remotesOnly && source.Remote != ""
	}
	if remotesOnly {
		return true
	}
	// A source from a directory is this machine's to deliver only when this
	// machine is known to be the one that holds it.
	origin, ok := sb.Origin.Get()
	return hostID != "" && ok && origin.HostId == hostID
}

// delivery is one delivery to a parked discobox in flight: done closes when it
// has finished, and err is its answer from then on.
type delivery struct {
	done chan struct{}
	deliveryOutcome
	err error
}

// deliveryOutcome is what a delivery did to the discobox's power revision, the
// value a start carries so that a newer stop wins over it (ADR 26-12-22-301
// §3). Only a repair moves it: read is the value the delivery read before it
// did anything, and repaired is the one its repair answered with.
type deliveryOutcome struct {
	didRepair      bool
	read, repaired apiclientgen.OptString
}

// startRevision is the power revision a start carries after this delivery,
// given the one the start read before it. The delivery's own repair does not
// supersede the start, so a value read before that repair gives way to the
// repair's. A start can join a delivery that repaired the discobox earlier, and
// the value it read since then already counts the repair, so it stands.
func (o deliveryOutcome) startRevision(before apiclientgen.OptString) apiclientgen.OptString {
	if o.didRepair && before == o.read {
		return o.repaired
	}
	return before
}

// deliverBeforeAttach delivers the source a discobox is still waiting for, when
// this machine can (deliverableHere), and does nothing otherwise. report is
// told each step as it begins.
//
// Within this process there is one attach's delivery per discobox: a second
// attach — a launcher row opened again while the first delivery is still
// pushing — waits for that one rather than pushing the same refs beside it. The
// delivery runs on the context of the attach that started it. A create's own
// delivery is not joined here; one overlapping it is DeliverSource's to
// tolerate.
func (a *App) deliverBeforeAttach(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, report func(string), options sandboxcreate.DeliveryOptions) (deliveryOutcome, error) {
	a.pushMu.Lock()
	if running := a.deliveries[sandboxID]; running != nil {
		a.pushMu.Unlock()
		if report != nil {
			report(string(sandboxcreate.StepPushingSource))
		}
		select {
		case <-running.done:
			return running.deliveryOutcome, running.err
		case <-ctx.Done():
			return deliveryOutcome{}, ctx.Err()
		}
	}
	running := &delivery{done: make(chan struct{})}
	if a.deliveries == nil {
		a.deliveries = map[string]*delivery{}
	}
	a.deliveries[sandboxID] = running
	a.pushMu.Unlock()

	running.deliveryOutcome, running.err = a.deliverOwedSource(ctx, client, projectID, sandboxID, report, options)
	a.pushMu.Lock()
	delete(a.deliveries, sandboxID)
	a.pushMu.Unlock()
	close(running.done)
	return running.deliveryOutcome, running.err
}

// deliverAndStart starts a discobox that is owed its delivery and is this
// machine's to deliver, and reports whether it did. The caller sends an
// ordinary start for any other discobox. One owed its delivery that this
// machine cannot deliver is among those: the server refuses that start and
// says how to deliver the source.
//
// The source is delivered first, since the server refuses to start a discobox
// that is owed it (ADR 26-11-03-618 §2). That delivery brings up a discobox
// that has never run. One that is down, whatever put it down, stays down, so
// it is then sent a start (ADR 26-12-22-301).
//
// ctx is the one the caller observes the requests' progress on.
func (a *App) deliverAndStart(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, report func(string), options sandboxcreate.DeliveryOptions) (bool, error) {
	sandbox, err := getSandbox(ctx, client, projectID, sandboxID)
	if err != nil {
		return false, err
	}
	hostID, _ := hostid.Get()
	if !sandboxOwedSource(*sandbox) || !deliverableHere(*sandbox, hostID) {
		return false, nil
	}
	outcome, err := a.deliverBeforeAttach(ctx, client, projectID, sandboxID, report, options)
	if err != nil {
		return true, err
	}
	revision := outcome.startRevision(sandbox.Runtime.PowerRevision)
	// Read after the delivery, not before: a delivery can take minutes, and
	// the discobox can power itself down during it.
	sandbox, err = getSandbox(ctx, client, projectID, sandboxID)
	if err != nil {
		return true, fmt.Errorf("the discobox has its source, but whether it is running could not be read: %w", err)
	}
	if !sandboxDown(*sandbox) {
		return true, nil
	}
	if err := a.startDelivered(ctx, client, projectID, sandboxID, revision, report); err != nil {
		return true, fmt.Errorf("the discobox has its source, but was not started: %w", err)
	}
	return true, nil
}

// startDelivered starts a discobox that was down when its source arrived. The
// start waits for the create that the delivery caused, because the pool runs
// one operation on a discobox at a time and the server gives a start less time
// than a create can take (ADR 26-12-22-301 §2).
func (a *App) startDelivered(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, revision apiclientgen.OptString, report func(string)) error {
	step := func(step sandboxcreate.Step) {
		if report != nil {
			report(string(step))
		}
	}
	if err := sandboxcreate.AwaitCreateFinished(ctx, client, projectID, sandboxID, step); err != nil {
		return err
	}
	step(sandboxcreate.StepStarting)
	// A server from before powerRevision gives none, and the start then goes
	// without the condition.
	res, err := client.StartSandbox(ctx, &apimodel.StartSandboxBody{IfPowerRevision: revision}, apiclientgen.StartSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Sandbox](res)
	var problem *sandboxcreate.ProblemError
	if !errors.As(err, &problem) || problem.Status != http.StatusConflict {
		return err
	}
	// Somebody else's newer instruction may have been a start, which is what
	// this one was for. Its pool reports the discobox up a moment after that
	// start, so one read would come too early. Otherwise the server's refusal
	// says what replaced this start.
	for deadline := time.Now().Add(otherStartWait); ; {
		current, readErr := getSandbox(ctx, client, projectID, sandboxID)
		if readErr != nil {
			return err
		}
		if sandboxUp(*current) {
			return nil
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(time.Second):
		}
	}
}

// otherStartWait is how long a start that lost to a newer instruction waits to
// see the discobox come up. A variable, so that a test can shorten it.
var otherStartWait = 10 * time.Second

// sandboxDown reports whether the discobox's pool last saw it stopped, frozen,
// or on its way there.
func sandboxDown(sandbox apimodel.Sandbox) bool {
	switch sandbox.Runtime.RuntimeState.Or("") {
	case apiclientgen.SandboxRuntimeRuntimeStateStopping, apiclientgen.SandboxRuntimeRuntimeStateStopped, apiclientgen.SandboxRuntimeRuntimeStateSuspended:
		return true
	}
	return false
}

// sandboxUp reports whether the discobox's pool last saw it running or
// starting. It is not the opposite of sandboxDown: a discobox no pool has
// reported is neither.
func sandboxUp(sandbox apimodel.Sandbox) bool {
	switch sandbox.Runtime.RuntimeState.Or("") {
	case apiclientgen.SandboxRuntimeRuntimeStateStarting, apiclientgen.SandboxRuntimeRuntimeStateRunning:
		return true
	}
	return false
}

// deliverOwedSource is one attach's delivery, once it is this attach's to make.
// Another client delivering the same discobox at the same moment is
// DeliverSource's to tolerate (ADR 26-09-24-005 §3), for this delivery and the create's
// alike.
func (a *App) deliverOwedSource(ctx context.Context, client *apiclientgen.Client, projectID, sandboxID string, report func(string), options sandboxcreate.DeliveryOptions) (deliveryOutcome, error) {
	sandbox, err := getSandbox(ctx, client, projectID, sandboxID)
	if err != nil {
		return deliveryOutcome{}, err
	}
	outcome := deliveryOutcome{read: sandbox.Runtime.PowerRevision}
	if err := sandboxcreate.CleanupConfirmedSources(ctx, a.serverURL, sandbox); err != nil {
		return outcome, err
	}
	// A machine with no resolvable identity delivers nothing, which is the
	// answer it gives for a discobox created somewhere else; see pushable.
	hostID, _ := hostid.Get()
	if !deliverableHere(*sandbox, hostID) {
		return outcome, nil
	}
	gitServerURL, releaseGitServerURL, err := a.gitServerURL(ctx)
	if err != nil {
		return outcome, err
	}
	defer releaseGitServerURL()
	step := func(step sandboxcreate.Step) {
		if report != nil {
			report(string(step))
		}
	}
	_, repaired, err := a.deliverParkedSource(ctx, client, projectID, sandbox, sandboxcreate.PendingSourcePushes(sandbox), hostID, gitServerURL, nil, step, options)
	if repaired != nil {
		outcome.didRepair, outcome.repaired = true, repaired.Runtime.PowerRevision
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return outcome, err
	}
	for _, entry := range sandboxcreate.PendingSourcePushes(sandbox) {
		if entry.Source.NoLocalRepository.Or(false) {
			return outcome, fmt.Errorf("the discobox is still waiting for its source: %w", err)
		}
	}
	return outcome, fmt.Errorf("the discobox is still waiting for its source, and it could not be delivered from here: %w; `discobox push --dir SLUG=PATH` delivers it from another directory", err)
}
