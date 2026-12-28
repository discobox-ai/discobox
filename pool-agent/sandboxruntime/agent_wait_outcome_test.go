package sandboxruntime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/moby/moby/client"
)

// A Docker box whose agent never answers within the wait ends failed, as a
// machine's does, though the last health check's error is a deadline or a
// dial that failed (ADR 26-12-12-853 §1). A wait its caller's context ended
// is not the agent's to answer for, and is not marked as one.
func TestDockerAgentThatNeverAnswersEndsFailed(t *testing.T) {
	t.Run("the wait ran out", func(t *testing.T) {
		runtime := unreachableAgentDaemon(t, "sbx_1", nil)
		runtime.agentReadyTimeout = 300 * time.Millisecond
		err := runtime.waitForSandboxAgent(t.Context(), "sbx_1")
		if err == nil {
			t.Fatal("a wait on an agent that never answered ended without an error")
		}
		if errors.Is(PowerOutcome(err), ErrStalled) {
			t.Fatalf("PowerOutcome(%v) is stalled, want failed", err)
		}
		if !errors.Is(err, errAgentNeverUp) {
			t.Fatalf("waitForSandboxAgent = %v, want it marked errAgentNeverUp", err)
		}
	})
	t.Run("the caller's context ended", func(t *testing.T) {
		runtime := unreachableAgentDaemon(t, "sbx_1", nil)
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		err := runtime.waitForSandboxAgent(ctx, "sbx_1")
		if err == nil || errors.Is(err, errAgentNeverUp) {
			t.Fatalf("waitForSandboxAgent = %v, want an error not marked errAgentNeverUp", err)
		}
	})
}

// The end of the wait is the agent's failure only if the daemon was answering
// for its container. A daemon that stopped answering left the agent unasked,
// and the box may be up, so the outcome is stalled. An inspect that the end of
// the wait itself cut says nothing of the daemon. A daemon that answered and
// then hangs is caught by the inspect's own bound before the wait ends.
func TestDockerAgentWaitThatLostItsDaemonEndsStalled(t *testing.T) {
	for name, tc := range map[string]struct {
		// inspected runs as inspect number pass, from 1, is asked for.
		inspected func(server *httptest.Server, r *http.Request, pass int32)
		// inspectTimeout is the runtime's agentInspectTimeout; zero leaves
		// the default, longer than the wait.
		inspectTimeout time.Duration
		stalled        bool
	}{
		"the daemon went away after a pass": {func(server *httptest.Server, _ *http.Request, _ int32) {
			_ = server.Listener.Close()
		}, 0, true},
		"the daemon never answered an inspect": {func(_ *httptest.Server, r *http.Request, _ int32) {
			<-r.Context().Done()
		}, 0, true},
		"the daemon answered, then hung": {func(_ *httptest.Server, r *http.Request, pass int32) {
			if pass > 1 {
				<-r.Context().Done()
			}
		}, 100 * time.Millisecond, true},
		"the end of the wait cut an inspect": {func(_ *httptest.Server, r *http.Request, pass int32) {
			if pass > 1 {
				<-r.Context().Done()
			}
		}, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			runtime := unreachableAgentDaemon(t, "sbx_1", tc.inspected)
			runtime.agentReadyTimeout = 500 * time.Millisecond
			runtime.agentInspectTimeout = tc.inspectTimeout
			err := runtime.waitForSandboxAgent(t.Context(), "sbx_1")
			if err == nil {
				t.Fatal("a wait on an agent that never answered ended without an error")
			}
			if got := errors.Is(PowerOutcome(err), ErrStalled); got != tc.stalled {
				t.Fatalf("PowerOutcome(%v) stalled = %t, want %t", err, got, tc.stalled)
			}
			if got := errors.Is(err, errAgentNeverUp); got == tc.stalled {
				t.Fatalf("waitForSandboxAgent = %v, marked errAgentNeverUp = %t, want %t", err, got, !tc.stalled)
			}
		})
	}
}

// unreachableAgentDaemon is a Docker daemon holding one running container,
// whose address is the broadcast one, which no TCP connection can be made to: a
// host's transparent proxy may answer for any other. Its connections are not
// kept, so one whose listener is closed is gone. inspected, if any, runs before
// each inspect of the container is answered.
func unreachableAgentDaemon(t *testing.T, sandboxID string, inspected func(server *httptest.Server, r *http.Request, pass int32)) *DockerSandboxRuntime {
	t.Helper()
	var passes atomic.Int32
	var server *httptest.Server
	server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Api-Version", "1.45")
		switch {
		case strings.HasSuffix(r.URL.Path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(r.URL.Path, "/containers/json"):
			_, _ = w.Write([]byte(`[{"Id":"ctr-1"}]`))
		case strings.HasSuffix(r.URL.Path, "/containers/ctr-1/json"):
			if inspected != nil {
				inspected(server, r, passes.Add(1))
			}
			_, _ = w.Write([]byte(`{"Id":"ctr-1","Config":{"Labels":{"` + sandboxLabelSandbox + `":"` + sandboxID + `"}},` +
				`"State":{"Status":"running","Running":true},` +
				`"NetworkSettings":{"Networks":{"bridge":{"IPAddress":"255.255.255.255"}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	server.Config.SetKeepAlivesEnabled(false)
	server.Start()
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return testDockerRuntime(&DockerSandboxRuntime{root: withTestRoot(t), client: cli, projectID: "proj_a", poolID: "pool_a"})
}
