package poolagent

import (
	"maps"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentreport"
)

// Every sandbox is polled every 15 seconds, and a report goes to the control
// plane only when it says something the last accepted one did not
// (ADR 26-12-31-025 §2). Most polls of most sandboxes say nothing new.

const (
	// sandboxAgentAccessSpacing is how far a sandbox's last client access
	// moves before the move alone is worth a report. The control plane shows
	// it in minutes, and a person typing moves it on every poll.
	sandboxAgentAccessSpacing = time.Minute
	// sandboxAgentReportRefresh is how long an accepted report stands before
	// it is sent again unchanged. The control plane answers a batch as a whole
	// and passes over an entry it will not record, such as one for a sandbox
	// that is being moved to this pool, so this agent does not always learn
	// that a report was not kept.
	sandboxAgentReportRefresh = 10 * time.Minute
	// sandboxMetaEditSettle is how long after an edit of a sandbox's name,
	// description or tags its reports are still sent and not held as accepted.
	// A status gives its time in whole seconds, so one from the same second as
	// an edit reads as earlier than the edit, and the control plane passes over
	// its name, description and tags.
	sandboxMetaEditSettle = time.Second
)

// acceptedReport is the last report of a sandbox that the control plane
// accepted. Forgetting one replaces it in the poller's map, so that a report
// which was on its way when it was forgotten is recorded nowhere. Its fields
// are guarded by the poller's mu.
type acceptedReport struct {
	at         time.Time
	key        string
	lastAccess time.Time
}

// sentReport is a report beside what is recorded once it is accepted.
type sentReport struct {
	accepted *acceptedReport
	entry    SandboxAgentStatusEntry
	next     acceptedReport
}

func newSentReport(accepted *acceptedReport, entry SandboxAgentStatusEntry, at time.Time) sentReport {
	// An unreadable report has no key, which due takes as news.
	key, _ := agentreport.Key(entry.Status)
	return sentReport{
		accepted: accepted,
		entry:    entry,
		next:     acceptedReport{at: at, key: key, lastAccess: agentreport.LastAccess(entry.Status, entry.ObservedAt)},
	}
}

// due reports whether a report is to be sent. A report that asks for a
// power-down is always sent: the control plane may put the power-down off, and
// the next report is what has it decide again.
func (p *sandboxAgentStatusPoller) due(report sentReport) bool {
	if agentreport.AsksForPowerDown(report.entry.Status) {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	held, next := report.accepted, report.next
	return next.key == "" || next.key != held.key ||
		next.lastAccess.Sub(held.lastAccess) >= sandboxAgentAccessSpacing ||
		next.at.Sub(held.at) >= sandboxAgentReportRefresh
}

// acceptedReportOf is the record of a sandbox's last accepted report, taken
// before the sandbox is polled. It is empty until one is accepted.
func (p *sandboxAgentStatusPoller) acceptedReportOf(sandboxID string) *acceptedReport {
	p.mu.Lock()
	defer p.mu.Unlock()
	held, ok := p.reports[sandboxID]
	if !ok {
		if p.reports == nil {
			p.reports = map[string]*acceptedReport{}
		}
		held = &acceptedReport{}
		p.reports[sandboxID] = held
	}
	return held
}

// reportsAccepted records the reports of a batch the control plane accepted.
func (p *sandboxAgentStatusPoller) reportsAccepted(sent []sentReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, report := range sent {
		if report.next.at.Before(p.metaSettles[report.entry.SandboxID]) {
			continue
		}
		*report.accepted = report.next
	}
}

// forgetReport has a sandbox's next report sent whatever it says.
func (p *sandboxAgentStatusPoller) forgetReport(sandboxID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.reports, sandboxID)
}

// metaEdited takes that a client's edit of a sandbox's name, description or
// tags went through this pool. The control plane records the edit itself, so
// what it holds is no longer what the last report said. The next report is
// sent even if it repeats that one, as it does when the sandbox puts back what
// the edit changed.
func (p *sandboxAgentStatusPoller) metaEdited(sandboxID string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.reports, sandboxID)
	now := time.Now()
	// A report from that second may still be on its way, so the time is kept for
	// longer than one takes to send.
	maps.DeleteFunc(p.metaSettles, func(_ string, settles time.Time) bool { return now.Sub(settles) > time.Hour })
	if p.metaSettles == nil {
		p.metaSettles = map[string]time.Time{}
	}
	p.metaSettles[sandboxID] = now.Add(sandboxMetaEditSettle)
}

// forgetReportsExcept forgets the sandboxes that are not running, so what is
// held stays the size of what runs.
func (p *sandboxAgentStatusPoller) forgetReportsExcept(running []string) {
	keep := make(map[string]bool, len(running))
	for _, sandboxID := range running {
		keep[sandboxID] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	maps.DeleteFunc(p.reports, func(sandboxID string, _ *acceptedReport) bool { return !keep[sandboxID] })
}

// statesAccepted takes the sandbox states the control plane has accepted. A
// state it did not have makes it take the sandbox's stored status as one of
// an earlier run, or refuse a status observed before it, so the sandbox's next
// report is sent whatever it says. complete is that states is every sandbox on
// the pool.
func (p *sandboxAgentStatusPoller) statesAccepted(states []SandboxState, complete bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	held := p.states
	if complete || p.states == nil {
		p.states = make(map[string]string, len(states))
	}
	for _, state := range states {
		if before, ok := held[state.SandboxID]; !ok || before != state.State {
			delete(p.reports, state.SandboxID)
		}
		p.states[state.SandboxID] = state.State
	}
}
