package poolruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	sandboxruntime "github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

func poolStatusError(status int, errorType string) error {
	response := poolapimodel.ErrorModel{
		Status: poolclient.NewOptInt64(int64(status)),
		Title:  poolclient.NewOptString(http.StatusText(status)),
	}
	if errorType != "" {
		parsed, err := url.Parse(errorType)
		if err != nil {
			panic(err)
		}
		response.Type = poolclient.NewOptURI(*parsed)
	}
	return &poolclient.ErrorModelStatusCode{StatusCode: status, Response: response}
}

// A conflict is several different conditions on this API, and only the type tells
// them apart. Reporting archived as already-exists let the reconciler swallow a
// create the pool agent had refused, settling a sandbox with no container as
// converged and `ready`.
func TestMapPoolClientErrorSeparatesTheTwoConflicts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		errorType string
		want      error
	}{
		{"archived carries its type", http.StatusConflict, poolapimodel.ErrorTypeSandboxArchived, sandbox.ErrArchived},
		{"no container carries its type", http.StatusConflict, poolapimodel.ErrorTypeSandboxNoContainer, sandbox.ErrNoContainer},
		{"start authorization carries its type", http.StatusConflict, poolapimodel.ErrorTypeSandboxStartNotAuthorized, sandbox.ErrStartNotAuthorized},
		{"not running carries its type", http.StatusConflict, poolapimodel.ErrorTypeSandboxNotRunning, sandbox.ErrNotRunning},
		{"a create waiting for its snapshot", http.StatusTooEarly, poolapimodel.ErrorTypeSandboxSnapshotPending, sandbox.ErrSnapshotPending},
		{"a bare conflict is already-exists", http.StatusConflict, "", sandbox.ErrAlreadyExists},
		{"an unrelated type is already-exists", http.StatusConflict, "https://discobox.ai/errors/other", sandbox.ErrAlreadyExists},
		{"agent startup is pool unavailability", http.StatusServiceUnavailable, "", sandbox.ErrPoolNotReachable},
		{"not found is unchanged", http.StatusNotFound, "", sandbox.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mapPoolClientError(poolStatusError(tc.status, tc.errorType)); !errors.Is(got, tc.want) {
				t.Fatalf("mapped = %v, want %v", got, tc.want)
			}
		})
	}
}

// A stall is the pool answering that it does not know how a power operation
// ended. It is its own sentinel, read before any other 503, and never the pool
// unreachable: nothing that waits for a pool to come back runs on it, and the
// pool's account of where it was lost is kept (ADR 26-12-12-853 §3).
func TestMapPoolClientErrorKeepsAStallApartFromAnUnreachablePool(t *testing.T) {
	statusErr := poolStatusError(http.StatusServiceUnavailable, poolapimodel.ErrorTypeOperationStalled)
	var typed *poolclient.ErrorModelStatusCode
	if errors.As(statusErr, &typed) {
		typed.Response.Detail = poolclient.NewOptString("apply wrote nothing for 5m0s after its heartbeat")
	}
	got := mapPoolClientError(statusErr)
	if !errors.Is(got, sandbox.ErrPoolOperationStalled) {
		t.Fatalf("mapped = %v, want ErrPoolOperationStalled", got)
	}
	if errors.Is(got, sandbox.ErrPoolNotReachable) {
		t.Fatalf("mapped = %v, a stall read as the pool unreachable", got)
	}
	if !strings.Contains(got.Error(), "apply wrote nothing for 5m0s after its heartbeat") {
		t.Fatalf("message = %q, want the pool's account", got.Error())
	}
}

// Archived must not read as already-exists anywhere, because that is the one
// error the create path treats as success.
func TestArchivedIsNotAlreadyExists(t *testing.T) {
	if errors.Is(sandbox.ErrArchived, sandbox.ErrAlreadyExists) {
		t.Fatal("ErrArchived matches ErrAlreadyExists; the create path would swallow a refused create")
	}
	if errors.Is(sandbox.ErrNoContainer, sandbox.ErrAlreadyExists) {
		t.Fatal("ErrNoContainer matches ErrAlreadyExists; the create path would swallow a refused create")
	}
}

// An image the pool cannot obtain reaches the reconciler as its own error,
// carrying the agent's account of which image, so the failure it records says
// why and names the reason a client offers the upgrade on.
func TestMapPoolClientErrorKeepsImageUnavailable(t *testing.T) {
	statusErr := poolStatusError(http.StatusUnprocessableEntity, poolapimodel.ErrorTypeSandboxImageUnavailable)
	var typed *poolclient.ErrorModelStatusCode
	if errors.As(statusErr, &typed) {
		typed.Response.Detail = poolclient.NewOptString(`sandbox image is not available: "harness:local" is not on this pool`)
	}
	got := mapPoolClientError(statusErr)
	if !errors.Is(got, sandbox.ErrImageUnavailable) {
		t.Fatalf("mapped = %v, want ErrImageUnavailable", got)
	}
	if got.Error() != `sandbox image is not available: "harness:local" is not on this pool` {
		t.Fatalf("message = %q, want the agent's detail", got.Error())
	}
	if errors.Is(mapPoolClientError(poolStatusError(http.StatusUnprocessableEntity, "")), sandbox.ErrImageUnavailable) {
		t.Fatal("an untyped 422 was read as an unavailable image")
	}
}

// A lost root is a failed start, a 500, that the server keeps apart by its type,
// so nothing above it adds the advice to run a repair, which cannot help.
func TestMapPoolClientErrorKeepsARootLost(t *testing.T) {
	statusErr := poolStatusError(http.StatusInternalServerError, poolapimodel.ErrorTypeSandboxRootLost)
	var typed *poolclient.ErrorModelStatusCode
	if errors.As(statusErr, &typed) {
		typed.Response.Detail = poolclient.NewOptString("sandbox sbx_1's machine boots without the service that runs its init")
	}
	got := mapPoolClientError(statusErr)
	if !errors.Is(got, sandbox.ErrRootLost) || !strings.Contains(got.Error(), "boots without the service that runs its init") {
		t.Fatalf("mapped = %v, want ErrRootLost with the agent's detail", got)
	}
	if errors.Is(mapPoolClientError(poolStatusError(http.StatusInternalServerError, "")), sandbox.ErrRootLost) {
		t.Fatal("an untyped 500 was read as a lost root")
	}
}

// A pool agent older than the control plane answers an operation added since
// with its router's plain-text 404. That is a statement about the agent, and
// it must not read as the sandbox or pool not being found.
func TestPoolAgentWithoutTheRouteIsUnsupported(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(old.Close)
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	runtimeProvider.baseURL = old.URL
	runtimeProvider.client = old.Client()
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, err := provider.ClearCache(context.Background(), activePool("pool-1"))
	if !errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Fatalf("clear cache against an agent without the route = %v, want ErrPoolAgentUnsupported", err)
	}
	if errors.Is(err, sandbox.ErrNotFound) {
		t.Fatal("an agent without the route read as a missing sandbox")
	}
}

// A pool agent older than the control plane cannot decode a request carrying a
// field added since: every request schema is closed, and its generated server
// answers 400 in its own error body, not a problem. That is the window of
// every upgrade, where the server restarts first and the pool's agent is
// replaced after it (#523), and it is the same statement about the agent as a
// missing route, so a reconcile can wait it out rather than settle a failure.
//
// The agent here is the real one, behind a proxy that adds a field to every
// request body, so the test pins what its generated server actually answers.
func TestPoolAgentThatCannotDecodeTheRequestIsUnsupported(t *testing.T) {
	ctx := context.Background()
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	agent, err := url.Parse(runtimeProvider.baseURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(agent)
	proxy.Transport = runtimeProvider.client.Transport
	newer := newCreateProtocolTestServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err == nil {
			body["fieldFromANewerServer"] = true
			data, _ := json.Marshal(body)
			r.Body = io.NopCloser(bytes.NewReader(data))
			r.ContentLength = int64(len(data))
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(newer.Close)
	runtimeProvider.baseURL = newer.URL
	runtimeProvider.client = newer.Client()
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)

	_, _, err = provider.Create(ctx, sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1", PoolID: "pool-1"}, nil, sandbox.CreateOptions{})
	if !errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Fatalf("create against an agent that does not know a field = %v, want ErrPoolAgentUnsupported", err)
	}
	if !strings.Contains(err.Error(), "fieldFromANewerServer") {
		t.Fatalf("create error = %v, want the agent's account of the field it could not read", err)
	}
}

// The agent's other 400s stay ordinary failures, because a current agent gives
// them too: its own refusals, which are problems, and a value its generated
// validators refuse, which is in the generator's body like an unknown field.
func TestPoolAgentBadRequestOtherThanAnUnknownFieldIsNotUnsupported(t *testing.T) {
	for name, err := range map[string]error{
		"a problem": poolStatusError(http.StatusBadRequest, ""),
		"a value the validators refuse": &unexpectedPoolAgentResponse{StatusCode: http.StatusBadRequest,
			Body: `{"error_message":"operation PoolCreateSandbox: decode request: validate: invalid: sandboxId (string: len 0 less than minimum 1)"}`},
		"a 400 from something in front of the agent": &unexpectedPoolAgentResponse{StatusCode: http.StatusBadRequest, Body: "400 Bad Request: unexpected field"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := mapPoolClientError(err); errors.Is(got, sandbox.ErrPoolAgentUnsupported) {
				t.Fatalf("mapped to %v, want an ordinary failure", got)
			}
		})
	}
}

// The ensure an action makes before it is forwarded (ADR 26-10-12-711 §2)
// starts a stopped sandbox on the pool agent, and its two refusals reach the
// service as what it acts on: a pool that holds no such sandbox is not found,
// and an agent from before the operation is unsupported, which the service
// reads as "that agent starts sandboxes itself" rather than as a failure.
func TestEnsureRunningStartsTheSandboxAndMapsItsRefusals(t *testing.T) {
	ctx := context.Background()
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	ref := sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1"}
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})

	if err := provider.EnsureRunning(ctx, ref, state); !errors.Is(err, sandbox.ErrNotFound) || errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Fatalf("ensure of a sandbox the pool does not hold = %v, want ErrNotFound", err)
	}

	if _, err := runtimeProvider.runtime.CreateSandbox(ctx, &poolapimodel.PoolSandboxCreateRequest{SandboxId: "sandbox-1"}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if err := runtimeProvider.runtime.StopSandbox(ctx, "sandbox-1", &poolapimodel.PoolSandboxOperationRequest{}); err != nil {
		t.Fatalf("stop sandbox: %v", err)
	}
	if err := provider.EnsureRunning(ctx, ref, state); err != nil {
		t.Fatalf("ensure of a stopped sandbox: %v", err)
	}
	if sb, err := runtimeProvider.runtime.GetSandbox(ctx, "sandbox-1"); err != nil || sb.Status != sandboxruntime.StatusRunning {
		t.Fatalf("after the ensure the sandbox is %v, %v; want it running", sb, err)
	}

	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	t.Cleanup(old.Close)
	runtimeProvider.baseURL = old.URL
	runtimeProvider.client = old.Client()
	if err := provider.EnsureRunning(ctx, ref, state); !errors.Is(err, sandbox.ErrPoolAgentUnsupported) || errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("ensure against an agent without the route = %v, want ErrPoolAgentUnsupported and not a missing sandbox", err)
	}
}

func TestExplicitStartWaitsForOldAgentRouteWithoutSendingUnfenced(t *testing.T) {
	ctx := context.Background()
	runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
	manager := &fakePoolManager{pool: activePool("pool-1"), schedulable: true}
	provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, manager, nil, nil, nil)
	epoch := int64(8)
	ref := sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1", StartEpoch: &epoch}
	state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})
	var starting atomic.Bool
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if starting.Load() {
			http.Error(w, "the pool agent is starting", http.StatusServiceUnavailable)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/start") {
			t.Error("sent an unfenced start")
		}
		http.NotFound(w, r)
	}))
	defer old.Close()
	newURL, newClient := runtimeProvider.baseURL, runtimeProvider.client
	runtimeProvider.baseURL, runtimeProvider.client = old.URL, old.Client()
	if _, err := provider.Start(ctx, ref, state); !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("old agent: %v", err)
	}
	starting.Store(true)
	if _, err := provider.Start(ctx, ref, state); !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatalf("starting agent: %v", err)
	}
	runtimeProvider.baseURL, runtimeProvider.client = newURL, newClient
	if _, err := runtimeProvider.runtime.CreateSandbox(ctx, &poolapimodel.PoolSandboxCreateRequest{SandboxId: ref.SandboxID}); err != nil {
		t.Fatal(err)
	}
	runtimeProvider.runtime.AuthorizeStart = func(context.Context, string, int64) error { return nil }
	if _, err := provider.Start(ctx, ref, state); err != nil {
		t.Fatalf("replacement agent: %v", err)
	}
	runtimeProvider.runtime.AuthorizeStart = func(context.Context, string, int64) error { return errors.New("superseded") }
	if _, err := provider.Start(ctx, ref, state); !errors.Is(err, sandbox.ErrStartNotAuthorized) {
		t.Fatalf("execution refusal: %v", err)
	}
}

func TestPlainAgentStartupRefusalIsPoolUnavailability(t *testing.T) {
	err := mapPoolClientError(&unexpectedPoolAgentResponse{StatusCode: http.StatusServiceUnavailable, Body: "the pool agent is starting"})
	if !errors.Is(err, sandbox.ErrPoolNotReachable) {
		t.Fatal(err)
	}
}

// A scheduled wake's start names the wake's time to a pool whose agent
// declared it takes it, and to no other: an older agent's decoder refuses the
// field (ADR 26-12-05-903 §1).
func TestAWakeStartNamesTheWakeOnlyToAnAgentThatTakesIt(t *testing.T) {
	for _, takes := range []bool{true, false} {
		ctx := context.Background()
		runtimeProvider := newTestRuntimeProvider(t, "project-1", "pool-1")
		pool := activePool("pool-1")
		pool.WakeStarts = takes
		provider := New(runtimeProvider, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: pool, schedulable: true}, nil, nil, nil)
		var body atomic.Value
		agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/start-admitted") {
				http.NotFound(w, r)
				return
			}
			data, _ := io.ReadAll(r.Body)
			body.Store(string(data))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"sandboxId":"sandbox-1"}`)
		}))
		runtimeProvider.baseURL, runtimeProvider.client = agent.URL, agent.Client()
		epoch := int64(3)
		wakeAt := time.Date(2026, 12, 5, 12, 0, 0, 0, time.FixedZone("x", 3600))
		ref := sandbox.SandboxRef{ProjectID: "project-1", SandboxID: "sandbox-1", StartEpoch: &epoch, WakeAt: &wakeAt}
		state := poolRuntimeState(t, &sandbox.Sandbox{SandboxID: "sandbox-1", Metadata: map[string]string{"pool_id": "pool-1"}})
		if _, err := provider.Start(ctx, ref, state); err != nil {
			agent.Close()
			t.Fatalf("takes=%v: %v", takes, err)
		}
		agent.Close()
		sent, _ := body.Load().(string)
		var decoded struct {
			StartEpoch *int64     `json:"startEpoch"`
			WakeAt     *time.Time `json:"wakeAt"`
		}
		if err := json.Unmarshal([]byte(sent), &decoded); err != nil {
			t.Fatalf("takes=%v: decode %q: %v", takes, sent, err)
		}
		if decoded.StartEpoch == nil || *decoded.StartEpoch != epoch {
			t.Fatalf("takes=%v: sent %s, want startEpoch %d", takes, sent, epoch)
		}
		switch {
		case takes && (decoded.WakeAt == nil || !decoded.WakeAt.Equal(wakeAt)):
			t.Fatalf("sent %s to an agent that takes the wake's time, want wakeAt %s", sent, wakeAt.UTC())
		case !takes && decoded.WakeAt != nil:
			t.Fatalf("sent %s to an agent that does not take the wake's time, want no wakeAt", sent)
		}
	}
}

// A call whose budget ran out after the pool accepted its operation is the
// pool answering that it goes on with it: its own sentinel, read before any
// other 503, and never the pool unreachable. A stop that waited behind such an
// operation is the pool not answering for every caller but the one that tells
// a person (ADR 26-12-12-825 §3).
func TestMapPoolClientErrorKeepsAnOperationTheAgentGoesOnWithApartFromAnUnreachablePool(t *testing.T) {
	running := mapPoolClientError(poolStatusError(http.StatusServiceUnavailable, poolapimodel.ErrorTypeOperationRunning))
	if !errors.Is(running, sandbox.ErrPoolOperationRunning) || errors.Is(running, sandbox.ErrPoolNotReachable) {
		t.Fatalf("mapped = %v, want the operation running, not the pool unreachable", running)
	}
	behind := mapPoolClientError(poolStatusError(http.StatusServiceUnavailable, poolapimodel.ErrorTypeBehindOperation))
	if !errors.Is(behind, sandbox.ErrPoolBehindOperation) || !errors.Is(behind, sandbox.ErrPoolNotReachable) {
		t.Fatalf("mapped = %v, want a stop behind an operation, read as not answered", behind)
	}
	if got := mapPoolClientError(poolStatusError(http.StatusServiceUnavailable, poolapimodel.ErrorTypeCallBudgetSpent)); errors.Is(got, sandbox.ErrPoolOperationRunning) || !errors.Is(got, sandbox.ErrPoolNotReachable) {
		t.Fatalf("a call that gave up before it was accepted = %v, want the pool not answering", got)
	}
}

// The attempt that ended on an operation the pool goes on with is not its
// deadline expiring: it is returned at once, without waiting out the caller's.
func TestAnOperationTheAgentGoesOnWithIsNotACallDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	callCtx, cancelCall := withCallDeadline(ctx, time.Nanosecond)
	defer cancelCall()
	<-callCtx.Done()
	running := fmt.Errorf("%w: a start is running", sandbox.ErrPoolOperationRunning)
	if got := expiredCallError(ctx, callCtx, running, "start", "pool-1", "sb-1", time.Minute); got != nil {
		t.Fatalf("expiredCallError = %v, want nil so the operation running is returned as it is", got)
	}
}

// A create that asks for a start carries the epoch the start was decided on.
// The pool does not check a create without one, so losing the field would let a
// create undo a stop with no error (#2734). A create that asks for no start has
// nothing to check.
func TestACreateSendsTheEpochItsStartWasDecidedOn(t *testing.T) {
	epoch := int64(7)
	for _, start := range []bool{true, false} {
		var body atomic.Value
		agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, _ := io.ReadAll(r.Body)
			body.Store(data)
			http.Error(w, "enough", http.StatusTeapot)
		}))
		pool := activePool("pool-1")
		client := newPoolAgentClient(pool, &fakePoolManager{pool: pool}, transport.NewHTTPClientLeaseWithBaseURL(agent.Client(), agent.URL, func() {}))
		_, _, _ = client.Create(context.Background(), sandbox.SandboxRef{ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", StartEpoch: &epoch}, nil, sandbox.CreateOptions{Start: start})
		agent.Close()
		sent, _ := body.Load().([]byte)
		var decoded struct {
			StartEpoch *int64 `json:"startEpoch"`
		}
		if err := json.Unmarshal(sent, &decoded); err != nil {
			t.Fatalf("start=%v: decode %q: %v", start, sent, err)
		}
		if start && (decoded.StartEpoch == nil || *decoded.StartEpoch != epoch) {
			t.Fatalf("a create that starts sent %s, want startEpoch %d", sent, epoch)
		}
		if !start && decoded.StartEpoch != nil {
			t.Fatalf("a create that does not start sent %s, want no startEpoch", sent)
		}
	}
}
