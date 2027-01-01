package poolagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

func statusWaitTestPoller(t *testing.T, servers map[string]*httptest.Server) *sandboxAgentStatusPoller {
	t.Helper()
	return &sandboxAgentStatusPoller{
		logger:    slog.New(slog.DiscardHandler),
		bootstrap: Bootstrap{ProjectID: "project-1", PoolID: "pool-1"},
		identity:  statusPollTestIdentity(t),
		runtime: &statusPollTestRuntime{
			MemorySandboxRuntime: sandboxruntime.NewMemorySandboxRuntime(),
			servers:              servers,
		},
		client:  &fakeSandboxAgentStatusClient{},
		tokens:  map[string]cachedSandboxAgentToken{},
		wake:    make(chan string, sandboxAgentStatusWakeQueue),
		waiters: map[string]context.CancelFunc{},
	}
}

func receiveWake(t *testing.T, wake <-chan string, what string) {
	t.Helper()
	select {
	case sandboxID := <-wake:
		if sandboxID != "sandbox-1" {
			t.Fatalf("woke for %q, want sandbox-1", sandboxID)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no wake for %s", what)
	}
}

// The first wait names no version and is answered at once; each after names
// the last one seen and is held. A changed version wakes the loop, and so does
// the first answer, since a port may have been bound before the waiter was up.
func TestTheWaiterWakesTheLoopWhenThePortsChange(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	var afters []string
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the wait is this test's: another test's leftover dial can land
		// on a port this server reused.
		if r.URL.Path != "/api/projects/project-1/sandboxes/sandbox-1/status/wait" {
			http.NotFound(w, r)
			return
		}
		after := r.URL.Query().Get("after")
		mu.Lock()
		afters = append(afters, after)
		mu.Unlock()
		version := "v1"
		switch after {
		case "v1":
			select {
			case <-release:
				version = "v2"
			case <-r.Context().Done():
				return
			}
		case "v2":
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"portsVersion":"` + version + `"}`))
	}))
	defer agent.Close()

	poller := statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go poller.waitForChanges(ctx, "sandbox-1")

	receiveWake(t, poller.wake, "the first answer")
	select {
	case id := <-poller.wake:
		t.Fatalf("woke for %s with nothing changed", id)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	receiveWake(t, poller.wake, "the changed ports")

	mu.Lock()
	defer mu.Unlock()
	if len(afters) < 2 || afters[0] != "" || afters[1] != "v1" {
		t.Fatalf("afters = %q, want the first wait to name nothing and the second v1", afters)
	}
}

// An agent older than the route answers 404, which the waiter takes as the
// route being absent rather than as a failure to retry at once.
func TestAnAgentWithoutTheWaitIsToldApart(t *testing.T) {
	agent := httptest.NewServer(http.NotFoundHandler())
	defer agent.Close()
	poller := statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
	if _, err := poller.waitOne(t.Context(), "sandbox-1", "token", ""); !errors.Is(err, errStatusWaitUnsupported) {
		t.Fatalf("err = %v, want errStatusWaitUnsupported", err)
	}
}

// A sandbox seen running is waited on from then; one seen leaving running, or
// missing from a tick's running set, is not. A nil poller — a pool with no
// status client — ignores state changes.
func TestWaitersFollowTheSandboxesThatAreRunning(t *testing.T) {
	poller := statusWaitTestPoller(t, nil)
	ctx := t.Context()
	count := func() int {
		poller.mu.Lock()
		defer poller.mu.Unlock()
		return len(poller.waiters)
	}

	poller.sandboxStateChanged(ctx, "sandbox-1", sandboxruntime.StateRunning)
	poller.sandboxStateChanged(ctx, "sandbox-1", sandboxruntime.StateRunning)
	if got := count(); got != 1 {
		t.Fatalf("waiters = %d after sandbox-1 started twice, want 1", got)
	}
	poller.sandboxStateChanged(ctx, "sandbox-1", sandboxruntime.StateStopping)
	if got := count(); got != 0 {
		t.Fatalf("waiters = %d after sandbox-1 stopped, want 0", got)
	}

	poller.waitOn(ctx, []string{"sandbox-1", "sandbox-2"}, poller.stateChangesSoFar())
	poller.waitOn(ctx, []string{"sandbox-2"}, poller.stateChangesSoFar())
	poller.mu.Lock()
	_, one := poller.waiters["sandbox-1"]
	_, two := poller.waiters["sandbox-2"]
	poller.mu.Unlock()
	if one || !two {
		t.Fatalf("waiters on sandbox-1 %v and sandbox-2 %v, want only sandbox-2", one, two)
	}

	var none *sandboxAgentStatusPoller
	none.sandboxStateChanged(ctx, "sandbox-1", sandboxruntime.StateRunning)
}

// A burst of changes is checked in as one batch, each sandbox once.
func TestQueuedWakesAreCheckedInTogether(t *testing.T) {
	poller := statusWaitTestPoller(t, nil)
	for _, id := range []string{"sandbox-2", "sandbox-1", "sandbox-2"} {
		poller.wake <- id
	}
	got := poller.drainWakes("sandbox-1")
	if len(got) != 2 || got[0] != "sandbox-1" || got[1] != "sandbox-2" {
		t.Fatalf("drained %q, want sandbox-1 then sandbox-2", got)
	}
}

// An agent that answers with no version has nothing to wait on, and is told
// apart the same way: the waiter must not ask it again at once.
func TestAnAgentWithNoVersionIsToldApart(t *testing.T) {
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"portsVersion":""}`))
	}))
	defer agent.Close()
	poller := statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
	if _, err := poller.waitOne(t.Context(), "sandbox-1", "token", ""); !errors.Is(err, errStatusWaitUnsupported) {
		t.Fatalf("err = %v, want errStatusWaitUnsupported", err)
	}
}

// An agent that answers a wait naming its version at once, with that same
// version, is not holding; the waiter backs off rather than asking again in a
// loop.
func TestTheWaiterDoesNotSpinOnAnAgentThatDoesNotHold(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"portsVersion":"v1"}`))
	}))
	defer agent.Close()
	poller := statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()
	poller.waitForChanges(ctx, "sandbox-1")
	mu.Lock()
	defer mu.Unlock()
	if calls > 3 {
		t.Fatalf("asked %d times in half a second, want a back-off", calls)
	}
}

// A tick's list is read before it is acted on, and a sandbox can start or stop
// in between. The list is older than that change and does not undo it: a box
// that started while the tick was listing keeps the waiter its start gave it,
// and one that stopped is not given one back.
func TestATicksOlderListDoesNotUndoAStartOrStop(t *testing.T) {
	poller := statusWaitTestPoller(t, nil)
	ctx := t.Context()
	poller.sandboxStateChanged(ctx, "sandbox-2", sandboxruntime.StateRunning)
	listedAfter := poller.stateChangesSoFar()
	poller.sandboxStateChanged(ctx, "sandbox-1", sandboxruntime.StateRunning)
	poller.sandboxStateChanged(ctx, "sandbox-2", sandboxruntime.StateStopping)

	// Listed before sandbox-1 started and before sandbox-2 stopped.
	poller.waitOn(ctx, []string{"sandbox-2"}, listedAfter)
	poller.mu.Lock()
	_, one := poller.waiters["sandbox-1"]
	_, two := poller.waiters["sandbox-2"]
	poller.mu.Unlock()
	if !one || two {
		t.Fatalf("waiters on sandbox-1 %v and sandbox-2 %v, want sandbox-1's kept and none on the stopped sandbox-2", one, two)
	}

	// A list taken after both changes is the truth again.
	poller.waitOn(ctx, []string{"sandbox-2"}, poller.stateChangesSoFar())
	poller.mu.Lock()
	_, one = poller.waiters["sandbox-1"]
	_, two = poller.waiters["sandbox-2"]
	poller.mu.Unlock()
	if one || !two {
		t.Fatalf("waiters on sandbox-1 %v and sandbox-2 %v, want the newer list followed", one, two)
	}
}

// What moves the version is the box's, and a box that moves it on every
// answer — a hostile agent, or a test run starting servers — does not get a
// check-in per answer: wakes for one sandbox are spaced by the pool.
func TestWakesForOneSandboxAreSpaced(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/status/wait") {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		_, _ = fmt.Fprintf(w, `{"portsVersion":"v%d"}`, n)
	}))
	defer agent.Close()
	poller := statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
	ctx, cancel := context.WithTimeout(t.Context(), sandboxAgentStatusWakeSpacing/2)
	defer cancel()
	poller.waitForChanges(ctx, "sandbox-1")
	mu.Lock()
	defer mu.Unlock()
	if wakes := len(poller.wake); wakes != 1 || calls != 1 {
		t.Fatalf("%d wakes from %d answers inside one spacing, want one of each", wakes, calls)
	}
}

// A sandbox's sample and ranking go when it stops, whether the stop is seen as
// it happens or found by a tick, so its next run is not shown with the last
// one's processes (ADR 27-01-01-163 §2). A ranking made from a sample read
// before the stop comes too late to be kept.
func TestAStoppedSandboxsProcessesAreForgotten(t *testing.T) {
	ranked := func(sandboxID string) poolapimodel.SandboxProcesses {
		return poolapimodel.SandboxProcesses{SandboxId: sandboxID, Processes: []poolapimodel.ProcessUsage{{Pid: 7, Command: "go"}}}
	}
	for name, stop := range map[string]func(*sandboxAgentStatusPoller){
		"seen as it stops": func(p *sandboxAgentStatusPoller) {
			p.sandboxStateChanged(t.Context(), "sandbox-1", sandboxruntime.StateStopping)
		},
		"found by a tick": func(p *sandboxAgentStatusPoller) {
			p.waitOn(t.Context(), []string{"sandbox-2"}, p.stateChangesSoFar())
		},
	} {
		t.Run(name, func(t *testing.T) {
			poller := statusWaitTestPoller(t, nil)
			poller.samples = map[string]sandboxResourceSample{"sandbox-1": {run: 1}, "sandbox-2": {run: 2}}
			poller.KeepProcesses(1, ranked("sandbox-1"))
			poller.KeepProcesses(2, ranked("sandbox-2"))
			if _, ok := poller.rankedProcesses("sandbox-1"); !ok {
				t.Fatal("a running sandbox's ranking was not kept")
			}
			stop(poller)
			poller.KeepProcesses(1, ranked("sandbox-1"))
			if got, ok := poller.rankedProcesses("sandbox-1"); ok {
				t.Errorf("the stopped sandbox still has processes: %+v", got)
			}
			if _, ok := poller.ResourceSamples()["sandbox-1"]; ok {
				t.Error("the stopped sandbox still has a sample")
			}
			if _, ok := poller.rankedProcesses("sandbox-2"); !ok {
				t.Error("the running sandbox lost its processes")
			}
		})
	}
}

// A sandbox that stops and starts between two resource reports is measured from
// its new run alone. Its counters can already be past the last run's, and after
// a guest's reboot its processes can have the same IDs and start times, so only
// the run tells the two samples apart.
func TestASandboxStartedAgainIsNotMeasuredAgainstItsLastRun(t *testing.T) {
	poller := statusWaitTestPoller(t, nil)
	poller.samples = map[string]sandboxResourceSample{}
	reporter := &poolResourceReporter{samples: poller, previous: map[string]sandboxResourceSample{}}
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	keep := func(seconds, cpuUsec int64) {
		poller.mu.Lock()
		defer poller.mu.Unlock()
		usage := sample(base.Add(time.Duration(seconds)*time.Second), cpuUsec, proc(1, 5, cpuUsec, "init", 1<<20)).Usage
		poller.keepSampleLocked("sandbox-1", usage)
	}
	report := func() (SandboxResourceUsage, poolapimodel.SandboxProcesses) {
		usage := reporter.sandboxUsage([]string{"sandbox-1"}, nil)[0]
		ranked, _ := poller.rankedProcesses("sandbox-1")
		return usage, ranked
	}
	keep(0, 1_000_000)
	report()
	poller.sandboxStateChanged(t.Context(), "sandbox-1", sandboxruntime.StateStopping)
	keep(30, 31_000_000)
	usage, ranked := report()
	if usage.CPU.VCPUs != nil || usage.CPU.WindowSeconds != 0 {
		t.Errorf("cpu = %+v, want no rate across the restart", usage.CPU)
	}
	if len(ranked.Processes) != 1 || ranked.WindowSeconds.Set || ranked.Processes[0].Vcpus.Set {
		t.Errorf("processes = %+v, want the new run's with no rate", ranked)
	}
	keep(60, 61_000_000)
	if usage, ranked := report(); usage.CPU.VCPUs == nil || *usage.CPU.VCPUs != 1 || ranked.Processes[0].Vcpus.Or(0) != 1 {
		t.Errorf("cpu = %+v, processes = %+v, want 1 vCPU from the new run's two samples", usage.CPU, ranked)
	}

	// A ranking made from the last run's sample comes too late, though the
	// new run has a sample of its own.
	late := reporter.previous["sandbox-1"].run
	poller.sandboxStateChanged(t.Context(), "sandbox-1", sandboxruntime.StateStopping)
	keep(90, 1)
	poller.KeepProcesses(late, ranked)
	if got, ok := poller.rankedProcesses("sandbox-1"); ok {
		t.Errorf("the last run's ranking was kept: %+v", got)
	}
}

// A poll that was under way when its sandbox stopped does not put back the
// sample of the run that ended, and the same poll of a sandbox that kept
// running keeps its sample.
func TestAPollThatOutlastsItsSandboxKeepsNoSample(t *testing.T) {
	for name, stops := range map[string]bool{"stopped meanwhile": true, "still running": false} {
		t.Run(name, func(t *testing.T) {
			usage := sample(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), 1, proc(7, 1, 1, "go", 1)).Usage
			resources, err := usage.MarshalJSON()
			if err != nil {
				t.Fatal(err)
			}
			var poller *sandboxAgentStatusPoller
			agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if stops {
					poller.sandboxStateChanged(t.Context(), "sandbox-1", sandboxruntime.StateStopping)
				}
				_, _ = fmt.Fprintf(w, `{"resources":%s}`, resources)
			}))
			defer agent.Close()
			poller = statusWaitTestPoller(t, map[string]*httptest.Server{"sandbox-1": agent})
			poller.samples = map[string]sandboxResourceSample{}
			poller.pollAndReport(t.Context(), []string{"sandbox-1"})
			if _, kept := poller.ResourceSamples()["sandbox-1"]; kept == stops {
				t.Errorf("sample kept = %v, want %v", kept, !stops)
			}
		})
	}
}
