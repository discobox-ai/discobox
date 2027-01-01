package poolagent

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// reportTestPoller polls the one running sandbox, sandbox-1, at srv.
func reportTestPoller(t *testing.T, srv *httptest.Server) (*sandboxAgentStatusPoller, *fakeSandboxAgentStatusClient) {
	t.Helper()
	runtime := &statusPollTestRuntime{
		MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
		servers:              map[string]*httptest.Server{"sandbox-1": srv},
	}
	if _, err := runtime.CreateSandbox(t.Context(), &workerapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatal(err)
	}
	client := &fakeSandboxAgentStatusClient{}
	return &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ControlPlaneURL: "http://control-plane.invalid", ProjectID: "project-1", PoolID: "pool-1"},
		identity:  statusPollTestIdentity(t),
		runtime:   runtime,
		client:    client,
		tokens:    map[string]cachedSandboxAgentToken{},
		samples:   map[string]sandboxResourceSample{},
	}, client
}

func TestAReportIsSentOnlyWhenItSaysSomethingNew(t *testing.T) {
	var status atomic.Value
	status.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(status.Load().(string)))
	}))
	defer srv.Close()
	poller, client := reportTestPoller(t, srv)
	poll := func(what, document string, want int) {
		t.Helper()
		status.Store(document)
		before := len(client.reported)
		poller.pollAndReport(t.Context(), []string{"sandbox-1"})
		if got := len(client.reported) - before; got != want {
			t.Errorf("%s: sent %d reports, want %d", what, got, want)
		}
	}
	first := `{"observedAt":"2027-01-01T10:00:00Z","ports":[],"sessions":[{"title":"a","lastAccessedAt":"2027-01-01T09:00:00Z"}]}`
	poll("the first report", first, 1)
	poll("the same again", first, 0)
	poll("a port, which is not reported", `{"observedAt":"2027-01-01T10:00:15Z","ports":[{"port":80}],"sessions":[{"title":"a","lastAccessedAt":"2027-01-01T09:00:00Z"}]}`, 0)
	poll("a recent access", `{"observedAt":"2027-01-01T10:00:30Z","sessions":[{"title":"a","lastAccessedAt":"2027-01-01T09:00:59Z"}]}`, 0)
	poll("an access a minute on", `{"observedAt":"2027-01-01T10:00:45Z","sessions":[{"title":"a","lastAccessedAt":"2027-01-01T09:01:00Z"}]}`, 1)
	changed := `{"observedAt":"2027-01-01T10:01:00Z","sessions":[{"title":"b","lastAccessedAt":"2027-01-01T09:01:00Z"}]}`
	poll("a title", changed, 1)

	client.statusErr = errors.New("the control plane is away")
	retitled := `{"observedAt":"2027-01-01T10:01:15Z","sessions":[{"title":"c","lastAccessedAt":"2027-01-01T09:01:00Z"}]}`
	poll("a report that was not accepted", retitled, 0)
	client.statusErr = nil
	poll("the same report once it can be", retitled, 1)
	poll("the same again", retitled, 0)

	poller.reports["sandbox-1"].at = time.Now().Add(-sandboxAgentReportRefresh)
	poll("a report that has stood for long", retitled, 1)

	idle := `{"observedAt":"2027-01-01T10:02:00Z","autostop":{"idle":true}}`
	poll("a request for a power-down", idle, 1)
	poll("the same request", idle, 1)
}

// The control plane takes a stored status as one of an earlier run once it has
// accepted a new state, so what was sent before is sent again.
func TestAReportIsSentAgainOnceTheSandboxsStateChanged(t *testing.T) {
	srv := httptest.NewServer(statusOKHandler("2027-01-01T10:00:00Z"))
	defer srv.Close()
	poller, client := reportTestPoller(t, srv)
	poll := func(what string, want int) {
		t.Helper()
		before := len(client.reported)
		poller.pollAndReport(t.Context(), []string{"sandbox-1"})
		if got := len(client.reported) - before; got != want {
			t.Errorf("%s: sent %d reports, want %d", what, got, want)
		}
	}
	running := []SandboxState{{SandboxID: "sandbox-1", State: sandboxruntime.StateRunning}}
	poll("the first report", 1)
	poller.statesAccepted(running, false)
	poll("after the control plane learned it runs", 1)
	poller.statesAccepted(running, true)
	poll("after a complete sync that says the same", 0)
	poller.sandboxStateChanged(t.Context(), "sandbox-1", "stopped")
	poll("after the runtime saw it stop and start", 1)
	poller.statesAccepted([]SandboxState{{SandboxID: "sandbox-1", State: "stopped"}}, false)
	poller.statesAccepted(running, false)
	poll("after the control plane took both", 1)
	poller.forgetReportsExcept(nil)
	poll("after it was not among the running", 1)

	// A report on its way when the state changed is not recorded.
	sent := newSentReport(poller.acceptedReportOf("sandbox-1"), client.reported[0], time.Now())
	poller.statesAccepted([]SandboxState{{SandboxID: "sandbox-1", State: "stopped"}}, false)
	poller.reportsAccepted([]sentReport{sent})
	poll("after a state was accepted during a report", 1)
}

// mintingClient runs during each mint, as the state loop can while the poller
// waits for the control plane's tokens.
type mintingClient struct {
	*fakeSandboxAgentStatusClient
	during func()
}

func (c *mintingClient) MintSandboxAgentStatusTokens(ctx context.Context, req MintSandboxAgentStatusTokensRequest) (*MintSandboxAgentStatusTokensResponse, error) {
	c.during()
	return c.fakeSandboxAgentStatusClient.MintSandboxAgentStatusTokens(ctx, req)
}

// A report is stamped with when its poll began. The control plane passes over
// one that began before the sandbox's last state change, and answers as if it
// took it. So a state that is accepted while the poll waits for its tokens has
// the next poll send the same report again.
func TestAStateAcceptedDuringTheMintHasTheReportSentAgain(t *testing.T) {
	srv := httptest.NewServer(statusOKHandler("2027-01-01T10:00:00Z"))
	defer srv.Close()
	poller, client := reportTestPoller(t, srv)
	running := []SandboxState{{SandboxID: "sandbox-1", State: sandboxruntime.StateRunning}}
	poller.client = &mintingClient{fakeSandboxAgentStatusClient: client, during: func() {
		poller.statesAccepted(running, false)
	}}
	for i, want := range []int{1, 2, 2} {
		poller.pollAndReport(t.Context(), []string{"sandbox-1"})
		if got := len(client.reported); got != want {
			t.Fatalf("after poll %d: %d reports were sent, want %d", i+1, got, want)
		}
	}
}

// The control plane records an edit itself, so a sandbox that puts back what the
// edit changed says the same as its last report and is still sent.
func TestAReportIsSentAgainOnceAClientEditedTheSandboxsMeta(t *testing.T) {
	tagged := func(tag string) string {
		return `{"observedAt":"2027-01-01T10:00:00Z","meta":{"tags":{"state":"` + tag + `"}}}`
	}
	var status atomic.Value
	status.Store(tagged("a"))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(status.Load().(string)))
	}))
	defer srv.Close()
	poller, client := reportTestPoller(t, srv)
	poll := func(what string, want int) {
		t.Helper()
		before := len(client.reported)
		poller.pollAndReport(t.Context(), []string{"sandbox-1"})
		if got := len(client.reported) - before; got != want {
			t.Errorf("%s: sent %d reports, want %d", what, got, want)
		}
	}
	poll("the first report", 1)
	poll("the same again", 0)

	// A client sets b, and the sandbox sets a again before the next poll.
	underway := newSentReport(poller.acceptedReportOf("sandbox-1"), client.reported[0], time.Now())
	poller.metaEdited("sandbox-1")
	// The second after the edit lasts as long as the test needs it to.
	settle := func(at time.Time) {
		poller.mu.Lock()
		defer poller.mu.Unlock()
		if _, ok := poller.metaSettles["sandbox-1"]; !ok {
			t.Fatal("the edit has no time to settle")
		}
		poller.metaSettles["sandbox-1"] = at
	}
	settle(time.Now().Add(time.Hour))
	poller.reportsAccepted([]sentReport{underway})
	poll("the tag put back after an edit", 1)
	// The control plane passes over the tags of a status it cannot tell is
	// later than the edit, so that report does not count.
	poll("the same within a second of the edit", 1)
	poller.statesAccepted([]SandboxState{{SandboxID: "sandbox-1", State: sandboxruntime.StateRunning}}, false)
	poll("the same after the edit started the sandbox", 1)
	poll("the same again within that second", 1)

	settle(time.Now())
	poll("the first report after that second", 1)
	poll("the same again", 0)

	var none *sandboxAgentStatusPoller
	none.metaEdited("sandbox-1") // A pool agent that reports to nobody relays edits too.
}
