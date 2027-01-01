package poolagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/agentreport"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/vm/pkg/machine"
)

const (
	// sandboxAgentStatusPollInterval is how often the standing poller checks
	// every hosted sandbox's status and pushes a batch to the control plane.
	// Distinct from sandboxruntime's 100ms poll interval, which is a one-shot
	// readiness wait, not a standing loop.
	sandboxAgentStatusPollInterval = 15 * time.Second
	sandboxAgentStatusCallTimeout  = 5 * time.Second
	sandboxAgentUnreachableGrace   = 30 * time.Second
	// sandboxAgentStatusTokenRefreshMargin mints a fresh token once less than
	// this much of its TTL remains, well inside the 15-minute TTL the control
	// plane issues.
	sandboxAgentStatusTokenRefreshMargin = 5 * time.Minute
)

// startSandboxAgentStatusPoller runs the standing loop that polls every
// hosted sandbox's sandbox-agent status endpoint and pushes a batch of
// results to the control plane (ADR 0030). It never affects sandbox
// lifecycle on its own. Sustained transport failures are reported separately
// from successful samples, and are the pool's evidence for carrying out a
// power-down the agent can no longer confirm (ADR 26-12-09-943).
//
// It returns the poller so the resource reporter can read the counters it
// collects, or nil when there is nothing to poll.
func startSandboxAgentStatusPoller(ctx context.Context, logger *slog.Logger, bootstrap Bootstrap, identity *Identity, runtime sandboxruntime.Runtime, client SandboxAgentStatusClient) *sandboxAgentStatusPoller {
	if runtime == nil || client == nil || identity == nil {
		return nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	poller := &sandboxAgentStatusPoller{
		logger:    logger,
		bootstrap: bootstrap,
		identity:  identity,
		runtime:   runtime,
		client:    client,
		tokens:    map[string]cachedSandboxAgentToken{},
		samples:   map[string]sandboxResourceSample{},
		wake:      make(chan string, sandboxAgentStatusWakeQueue),
		waiters:   map[string]context.CancelFunc{},
	}
	// One loop, so each sandbox's reports come in the order they were observed
	// (the control plane keeps the last status written, not the newest). A
	// sandbox whose status wait answered a change is checked in on it too,
	// between ticks, for the same reason (ADR 26-11-03-815 §3).
	go func() {
		ticker := time.NewTicker(sandboxAgentStatusPollInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				poller.tick(ctx)
			case sandboxID := <-poller.wake:
				poller.pollAndReport(ctx, poller.drainWakes(sandboxID))
			}
		}
	}()
	return poller
}

var errStatusTransport = errors.New("sandbox agent transport failed")

type statusFailures struct {
	first time.Time
	count int
}

type cachedSandboxAgentToken struct {
	token     string
	expiresAt time.Time
}

type sandboxAgentStatusPoller struct {
	logger    *slog.Logger
	bootstrap Bootstrap
	identity  *Identity
	runtime   sandboxruntime.Runtime
	client    SandboxAgentStatusClient

	// tokenMu serializes cache fills from ticks and port waiters without
	// holding mu across the control-plane request. Acquire it before mu.
	tokenMu  sync.Mutex
	mu       sync.Mutex
	tokens   map[string]cachedSandboxAgentToken
	failures map[string]statusFailures
	// samples is the newest resource counters seen for each sandbox, handed to
	// the resource reporter so the two loops share one poll of each sandbox
	// rather than each making its own (ADR 0071 resource accounting §2).
	samples map[string]sandboxResourceSample
	// sampledRuns counts the runs that samples were taken of, and names each
	// (sandboxResourceSample.run).
	sampledRuns uint64
	// processes is each running sandbox's processes as the resource reporter
	// last ranked them, which reads of them are answered from (ADR
	// 27-01-01-163 §2). A sandbox's entry goes with its sample (forgetSampleLocked).
	processes map[string]workerapimodel.SandboxProcesses
	// reports is what the control plane last accepted about each sandbox, so
	// that a status which says the same is not sent again (statusreport.go).
	reports map[string]*acceptedReport
	// metaSettles is when a report of a sandbox can first be held as accepted
	// after an edit (metaEdited). It is kept beside reports because a state
	// change in that time forgets the report and must not forget the edit.
	metaSettles map[string]time.Time
	// states is the state the control plane last accepted for each sandbox.
	states map[string]string
	// converging holds the sandboxes a runtime-config delivery is under way
	// for (convergeRuntimeConfig).
	converging sync.Map
	// wake carries a sandbox whose status wait answered a change to the loop,
	// which checks it in at once (statuswait.go).
	wake chan string
	// waiters cancels the status wait held on each running sandbox, by
	// sandbox ID; guarded by mu.
	waiters map[string]context.CancelFunc
	// stateChanges counts the starts and stops the runtime has reported, and
	// stateChangedAt is the count at each sandbox's latest, so a tick's older
	// list does not undo it (waitOn). Both guarded by mu.
	stateChanges   uint64
	stateChangedAt map[string]uint64
}

// ResourceSamples is the newest counters this poller has seen, by sandbox ID.
// The map is a copy, so the caller can hold it across ticks.
func (p *sandboxAgentStatusPoller) ResourceSamples() map[string]sandboxResourceSample {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]sandboxResourceSample, len(p.samples))
	for id, sample := range p.samples {
		out[id] = sample
	}
	return out
}

// keepSampleLocked keeps a sandbox's newest counters. The first since the
// sandbox started is of a run of its own.
func (p *sandboxAgentStatusPoller) keepSampleLocked(sandboxID string, usage sandboxapi.SandboxAgentResourceUsage) {
	held, ok := p.samples[sandboxID]
	if !ok {
		p.sampledRuns++
		held.run = p.sampledRuns
	}
	held.Usage = usage
	p.samples[sandboxID] = held
}

// KeepProcesses keeps what the resource reporter ranked of a sandbox from a
// sample of run. One whose run has ended since the reporter read the sample is
// not kept: its processes ended with it.
func (p *sandboxAgentStatusPoller) KeepProcesses(run uint64, processes workerapimodel.SandboxProcesses) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if held, ok := p.samples[processes.SandboxId]; !ok || held.run != run {
		return
	}
	if p.processes == nil {
		p.processes = map[string]workerapimodel.SandboxProcesses{}
	}
	p.processes[processes.SandboxId] = processes
}

// rankedProcesses is a sandbox's processes as they were last ranked, and
// whether they have been since it started.
func (p *sandboxAgentStatusPoller) rankedProcesses(sandboxID string) (workerapimodel.SandboxProcesses, bool) {
	if p == nil {
		return workerapimodel.SandboxProcesses{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	processes, ok := p.processes[sandboxID]
	return processes, ok
}

// forgetSampleLocked drops what is held of a sandbox's run that has ended, so
// that its next run is not shown with its processes. The next sample is of a new
// run, which the resource reporter does not measure against this one.
func (p *sandboxAgentStatusPoller) forgetSampleLocked(sandboxID string) {
	delete(p.samples, sandboxID)
	delete(p.processes, sandboxID)
}

// tick polls every currently-running hosted sandbox, each independently, so
// one unreachable or erroring sandbox never blocks or fails the batch, then
// pushes the reports that say something new.
func (p *sandboxAgentStatusPoller) tick(ctx context.Context) {
	listedAfter := p.stateChangesSoFar()
	sandboxes, err := p.runtime.ListSandboxes(ctx)
	if err != nil {
		p.logger.Warn("list sandboxes for status poll", "error", err)
		return
	}
	var running []string
	for _, sb := range sandboxes {
		if sb != nil && sb.Status == sandboxruntime.StatusRunning && strings.TrimSpace(sb.SandboxID) != "" {
			running = append(running, sb.SandboxID)
		}
	}
	p.waitOn(ctx, running, listedAfter)
	p.forgetReportsExcept(running)
	p.pollAndReport(ctx, running)
}

// pollAndReport polls each of running and pushes the reports that are due
// (sandboxAgentStatusPoller.due) as one batch.
func (p *sandboxAgentStatusPoller) pollAndReport(ctx context.Context, running []string) {
	if len(running) == 0 {
		return
	}
	// Read before probeAt, which the control plane orders the reports by. It
	// passes over a report whose probe is older than the sandbox's last state
	// change, without saying so. A change that is accepted from here on leaves
	// that report unrecorded, so the next poll sends it again.
	stateChanges := p.stateChangesSoFar()
	accepted := make(map[string]*acceptedReport, len(running))
	for _, sandboxID := range running {
		accepted[sandboxID] = p.acceptedReportOf(sandboxID)
	}
	probeAt := time.Now().UTC()
	tokens := p.ensureTokens(ctx, running)

	var mu sync.Mutex
	var wg sync.WaitGroup
	var entries []SandboxAgentStatusEntry
	var sent []sentReport
	var unreachableEntries []SandboxAgentStatusEntry
	for _, sandboxID := range running {
		token, ok := tokens[sandboxID]
		if !ok {
			continue
		}
		wg.Add(1)
		go func(sandboxID, token string) {
			defer wg.Done()
			started := time.Now()
			entry, err := p.pollOne(ctx, sandboxID, token)
			p.mu.Lock()
			if p.stateChangedAt[sandboxID] > stateChanges {
				p.mu.Unlock()
				return
			}
			if p.failures == nil {
				p.failures = make(map[string]statusFailures)
			}
			failure := p.failures[sandboxID]
			if errors.Is(err, errStatusTransport) && ctx.Err() == nil {
				if failure.count == 0 {
					failure.first = started
				}
				failure.count++
				p.failures[sandboxID] = failure
			} else {
				delete(p.failures, sandboxID)
				failure = statusFailures{}
			}
			p.mu.Unlock()
			unreachable := failure.count >= 3 && started.Sub(failure.first) >= sandboxAgentUnreachableGrace
			// Only an answer counts as one: an error that is no transport
			// failure ends the streak without saying the agent answered.
			observation := sandboxruntime.AgentAnswered
			switch {
			case unreachable:
				observation = sandboxruntime.AgentUnreachable
			case err != nil:
				observation = sandboxruntime.AgentNotAnswering
			}
			p.runtime.ObserveAgentReachability(sandboxID, started, observation)
			if err != nil {
				p.logger.Warn("poll sandbox-agent status", "sandboxId", sandboxID, "error", err)
				if !unreachable {
					return
				}
				message := err.Error()
				var repair *sandboxruntime.GuestRepairError
				switch {
				case errors.As(err, &repair):
					// Recorded on the sandbox as it stands: the transport
					// wrapping would bury the command it names.
					message = repair.Error()
				case errors.Is(err, machine.ErrGuestNotRunning):
					message = fmt.Sprintf("guest init is down: %v; run discobox admin box repair %s", err, sandboxID)
				}
				entry = SandboxAgentStatusEntry{
					SandboxID: sandboxID, ObservedAt: time.Now().UTC(),
					Unreachable: strings.ToValidUTF8(message, "�"),
				}
			}
			if entry.Unreachable != "" {
				// The next answer is news, whatever it says.
				p.forgetReport(sandboxID)
				mu.Lock()
				unreachableEntries = append(unreachableEntries, entry)
				mu.Unlock()
			} else if report := newSentReport(accepted[sandboxID], entry, probeAt); p.due(report) {
				mu.Lock()
				entries = append(entries, entry)
				sent = append(sent, report)
				mu.Unlock()
			}
			if entry.Resources != nil {
				p.mu.Lock()
				// Checked again with the write: a stop since the check above
				// has dropped the sandbox's sample, and this one is of the
				// run that stopped.
				if p.stateChangedAt[sandboxID] <= stateChanges {
					p.keepSampleLocked(sandboxID, *entry.Resources)
				}
				p.mu.Unlock()
			}
		}(sandboxID, token)
	}
	wg.Wait()

	// A server rolled back to the old schema still accepts healthy samples.
	for _, batch := range []struct {
		entries []SandboxAgentStatusEntry
		sent    []sentReport
	}{{entries: entries, sent: sent}, {entries: unreachableEntries}} {
		if len(batch.entries) == 0 {
			continue
		}
		if err := p.client.ReportSandboxAgentStatus(ctx, SandboxAgentStatusReportRequest{
			ControlPlaneURL: p.bootstrap.ControlPlaneURL,
			ProjectID:       p.bootstrap.ProjectID,
			PoolID:          p.bootstrap.PoolID,
			PrivateKey:      p.identity.PrivateKey,
			ProbeAt:         probeAt,
			Sandboxes:       batch.entries,
		}); err != nil {
			p.logger.Warn("push sandbox-agent status batch", "error", err)
			continue
		}
		p.reportsAccepted(batch.sent)
	}
}

func (p *sandboxAgentStatusPoller) pollOne(ctx context.Context, sandboxID, token string) (SandboxAgentStatusEntry, error) {
	callCtx, cancel := context.WithTimeout(ctx, sandboxAgentStatusCallTimeout)
	defer cancel()
	dial, err := p.runtime.SandboxDialer(callCtx, sandboxID, sandboxruntime.SandboxAgentPort)
	if err != nil {
		if sandboxruntime.AgentTransportFailure(err) {
			err = fmt.Errorf("%w: %w", errStatusTransport, err)
		}
		return SandboxAgentStatusEntry{}, err
	}
	statusURL := sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, fmt.Sprintf("/api/projects/%s/sandboxes/%s/status", p.bootstrap.ProjectID, sandboxID))
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, statusURL.String(), nil)
	if err != nil {
		return SandboxAgentStatusEntry{}, err
	}
	// The connection is no credential: the sandbox agent decides on this
	// status:read token alone, whatever carried it (ADR 0126 §5).
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: dial.Transport()}).Do(req)
	if err != nil {
		if sandboxruntime.AgentTransportFailure(err) {
			err = fmt.Errorf("%w: %w", errStatusTransport, err)
		}
		return SandboxAgentStatusEntry{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return SandboxAgentStatusEntry{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return SandboxAgentStatusEntry{}, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	// What the pool itself reads of the status. What the control plane keeps
	// of it is the report below (ADR 26-12-31-025 §2). observedAt orders the
	// report, resources carries the cumulative counters the resource reporter
	// differences, and runtimeConfigRevision is what the sandbox has applied
	// of the pool's runtime-config document.
	//
	// autostop.controlPlanePower, rawSecrets, secretMetadata and signIns are read too:
	// a sandbox that advertises one is handed it through the document
	// converged below (ADR 26-10-16-337 §8, ADR 26-10-27-840, ADR
	// 26-12-03-730).
	var decoded struct {
		ObservedAt            time.Time                             `json:"observedAt"`
		Resources             *sandboxapi.SandboxAgentResourceUsage `json:"resources"`
		RuntimeConfigRevision int64                                 `json:"runtimeConfigRevision"`
		Autostop              struct {
			ControlPlanePower bool `json:"controlPlanePower"`
		} `json:"autostop"`
		RawSecrets            bool   `json:"rawSecrets"`
		SSHIdentities         bool   `json:"sshIdentities"`
		SecretMetadata        bool   `json:"secretMetadata"`
		SignIns               bool   `json:"signIns"`
		ManagedSkillsRevision *int64 `json:"managedSkillsRevision"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return SandboxAgentStatusEntry{}, err
	}
	// The pool converges on what the sandbox says it applied, never on having
	// sent it (ADR 0126 §3): a delivery that did not land, a changed idle
	// timeout, renewed material — each is delivered here, at the next poll.
	// It runs beside the report rather than in it, so a slow delivery never
	// holds the batch.
	go p.convergeRuntimeConfig(context.WithoutCancel(ctx), sandboxID, decoded.RuntimeConfigRevision, sandboxruntime.Advertised{
		ControlPlanePower:     decoded.Autostop.ControlPlanePower,
		RawSecrets:            decoded.RawSecrets,
		SSHIdentities:         decoded.SSHIdentities,
		SecretMetadata:        decoded.SecretMetadata,
		SignIns:               decoded.SignIns,
		ManagedSkillsRevision: decoded.ManagedSkillsRevision,
	})
	observedAt := decoded.ObservedAt
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	// A sandbox-agent old enough to send no resources, or new enough to run on
	// a platform where neither its cgroup nor procfs could be read, reports
	// none: the rest of its status is unaffected.
	if decoded.Resources != nil && decoded.Resources.ObservedAt.IsZero() {
		decoded.Resources.ObservedAt = observedAt
	}
	report, err := agentreport.Reduce(data)
	if err != nil {
		return SandboxAgentStatusEntry{}, err
	}
	return SandboxAgentStatusEntry{
		SandboxID:  sandboxID,
		Status:     report,
		ObservedAt: observedAt,
		Resources:  decoded.Resources,
	}, nil
}

// convergeRuntimeConfig delivers a sandbox's runtime-config document when the
// revision it reported is behind the pool's, one delivery per sandbox at a time:
// a poll that comes round while the last one is still going skips it.
func (p *sandboxAgentStatusPoller) convergeRuntimeConfig(ctx context.Context, sandboxID string, applied int64, advertised sandboxruntime.Advertised) {
	if _, busy := p.converging.LoadOrStore(sandboxID, struct{}{}); busy {
		return
	}
	defer p.converging.Delete(sandboxID)
	if err := p.runtime.ConvergeRuntimeConfig(ctx, sandboxID, applied, advertised); err != nil {
		p.logger.Warn("converge sandbox runtime config", "sandboxId", sandboxID, "applied", applied, "error", err)
	}
}

// ensureTokens mints tokens for any sandboxID missing from the cache or
// within sandboxAgentStatusTokenRefreshMargin of expiry, and returns the
// current token for every sandboxID it has one for. A mint failure this tick
// just means those sandboxes are skipped this tick — the next tick tries
// again, since the ticker itself is the retry.
func (p *sandboxAgentStatusPoller) ensureTokens(ctx context.Context, sandboxIDs []string) map[string]string {
	p.tokenMu.Lock()
	defer p.tokenMu.Unlock()
	now := time.Now()
	p.mu.Lock()
	var need []string
	for _, id := range sandboxIDs {
		cached, ok := p.tokens[id]
		if !ok || now.Add(sandboxAgentStatusTokenRefreshMargin).After(cached.expiresAt) {
			need = append(need, id)
		}
	}
	p.mu.Unlock()

	if len(need) > 0 {
		resp, err := p.client.MintSandboxAgentStatusTokens(ctx, MintSandboxAgentStatusTokensRequest{
			ControlPlaneURL: p.bootstrap.ControlPlaneURL,
			ProjectID:       p.bootstrap.ProjectID,
			PoolID:          p.bootstrap.PoolID,
			PrivateKey:      p.identity.PrivateKey,
			SandboxIDs:      need,
		})
		if err != nil {
			p.logger.Warn("mint sandbox-agent status tokens", "error", err)
		} else {
			p.mu.Lock()
			for _, tok := range resp.Tokens {
				p.tokens[tok.SandboxID] = cachedSandboxAgentToken{token: tok.Token, expiresAt: tok.ExpiresAt}
			}
			p.mu.Unlock()
		}
	}

	out := make(map[string]string, len(sandboxIDs))
	p.mu.Lock()
	for _, id := range sandboxIDs {
		if cached, ok := p.tokens[id]; ok {
			out[id] = cached.token
		}
	}
	p.mu.Unlock()
	return out
}
