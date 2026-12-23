package poolagent

import (
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

func TestSandboxAgentStatusPollerReportsSustainedUnreachability(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "sandbox-bad"
		client := &fakeSandboxAgentStatusClient{}
		poller := &sandboxAgentStatusPoller{
			logger:    slog.New(slog.DiscardHandler),
			bootstrap: Bootstrap{ProjectID: "project-1", PoolID: "pool-1"},
			identity:  statusPollTestIdentity(t),
			runtime: &statusPollTestRuntime{
				MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
				failSandboxID:        id,
			},
			client: client,
			tokens: map[string]cachedSandboxAgentToken{},
		}

		poller.pollAndReport(t.Context(), []string{id})
		if len(client.reported) != 0 {
			t.Fatal("a single failed probe was reported before the grace period")
		}

		const missedIntervals = 20
		for range missedIntervals {
			time.Sleep(sandboxAgentStatusPollInterval)
			poller.pollAndReport(t.Context(), []string{id})
		}
		for _, entry := range client.reported {
			if entry.SandboxID == id {
				if entry.Unreachable == "" || entry.Status != nil {
					t.Fatalf("expected an unreachable report without a status payload, got %+v", entry)
				}
				return
			}
		}
		t.Fatalf("after %s of failed probes, no status report for %s",
			missedIntervals*sandboxAgentStatusPollInterval, id)
	})
}

// A sandbox whose guest is recorded lost is reported with the repair it needs,
// and nothing else, so its record and `discobox ls` name the command (#2610).
func TestSandboxAgentStatusPollerReportsTheRepairAGuestNeeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const id = "sbx_lost"
		client := &fakeSandboxAgentStatusClient{}
		poller := &sandboxAgentStatusPoller{
			logger:    slog.New(slog.DiscardHandler),
			bootstrap: Bootstrap{ProjectID: "project-1", PoolID: "pool-1"},
			identity:  statusPollTestIdentity(t),
			runtime: &statusPollTestRuntime{
				MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
				failSandboxID:        id,
				failWith:             &sandboxruntime.GuestRepairError{SandboxID: id},
			},
			client: client,
			tokens: map[string]cachedSandboxAgentToken{},
		}

		for range 20 {
			poller.pollAndReport(t.Context(), []string{id})
			time.Sleep(sandboxAgentStatusPollInterval)
		}
		const want = "sandbox sbx_lost's guest init is unavailable. Run discobox admin box repair sbx_lost"
		for _, entry := range client.reported {
			if entry.SandboxID == id {
				if entry.Unreachable != want {
					t.Fatalf("reported %q, want %q", entry.Unreachable, want)
				}
				return
			}
		}
		t.Fatal("a sandbox whose guest is recorded lost was never reported")
	})
}
