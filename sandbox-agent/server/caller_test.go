package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// testCaller is who a test's operations are made by, where the test does not
// say otherwise.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}

// callerSigner is a key that signs this sandbox's tokens with the caller claim
// a test gives it, and no claim for nil.
type callerSigner struct {
	public string
	secret paseto.V4AsymmetricSecretKey
}

func newCallerSigner(t *testing.T) callerSigner {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := paseto.NewV4AsymmetricSecretKeyFromEd25519(private)
	if err != nil {
		t.Fatal(err)
	}
	return callerSigner{public: base64.StdEncoding.EncodeToString(public), secret: secret}
}

func (s callerSigner) token(t *testing.T, caller any, scopes ...string) string {
	t.Helper()
	now := time.Now()
	token := paseto.NewToken()
	token.SetAudience(SandboxAgentAudience)
	token.SetIssuedAt(now)
	token.SetNotBefore(now.Add(-time.Minute))
	token.SetExpiration(now.Add(time.Hour))
	token.SetString("project_id", "project-1")
	token.SetString("sandbox_id", "sandbox-1")
	token.SetString("pool_id", "worker-1")
	if err := token.Set("scopes", scopes); err != nil {
		t.Fatal(err)
	}
	if caller != nil {
		if err := token.Set(execcaller.Claim, caller); err != nil {
			t.Fatal(err)
		}
	}
	return token.V4Sign(s.secret, nil)
}

type listedCaller struct {
	Execs []struct {
		ID     string
		Caller *execcaller.Caller
	}
	Events []struct {
		ExecID string
		Type   string
		Caller *execcaller.Caller
	}
	CallerFilter   *string
	UnknownCallers *int
}

// Who made a request is what the server signed into its token: it is on the
// exec, on its events, and in what a caller filter selects. What the request
// itself says of it is not read, and a token that names nobody leaves nobody
// recorded, not the agent (ADR 26-12-21-903 §1, §7).
func TestAnExecNamesTheCallerTheServerSigned(t *testing.T) {
	signer := newCallerSigner(t)
	cfg := testConfigWithRunner(t, signer.public, execstest.NewUnits(t))
	// An exec's socket is under it, and a socket's path has a short limit.
	cfg.RuntimeDir = shorttmp.Dir(t)
	cfg.ExecAuditRecorder = nil
	cfg.Store = openAgentStore(t)
	router, err := NewRouter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string, caller any, want int) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(context.Background(), method, "/api/projects/project-1/sandboxes/sandbox-1"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+signer.token(t, caller, "exec:*"))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Discobox-Caller", `{"kind":"user","id":"forged"}`)
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("%s %s = %d %s, want %d", method, path, resp.Code, resp.Body, want)
		}
		return resp.Body.Bytes()
	}
	create := func(caller any) string {
		t.Helper()
		var created struct{ Exec struct{ ID string } }
		body := do(http.MethodPost, "/execs", `{"command":["true"],"metadata":{"caller":"forged"}}`, caller, http.StatusCreated)
		if err := json.Unmarshal(body, &created); err != nil {
			t.Fatal(err)
		}
		return created.Exec.ID
	}
	list := func(path string) listedCaller {
		t.Helper()
		var out listedCaller
		if err := json.Unmarshal(do(http.MethodGet, path, "", testCaller, http.StatusOK), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	box := execcaller.Caller{Kind: execcaller.KindSandbox, ID: "sbx_other", User: "user_test"}
	byBox, byNobody := create(box), create(nil)

	all := list("/execs")
	if len(all.Execs) != 2 || all.CallerFilter != nil || all.UnknownCallers != nil {
		t.Fatalf("unfiltered listing = %+v", all)
	}
	for _, exec := range all.Execs {
		switch {
		case exec.ID == byBox && (exec.Caller == nil || *exec.Caller != box):
			t.Errorf("the box's exec names %+v, want %+v", exec.Caller, box)
		case exec.ID == byNobody && exec.Caller != nil:
			t.Errorf("the exec of a token with no caller names %+v", exec.Caller)
		}
	}
	for filter, want := range map[string]string{"sandbox": byBox, "sbx_other": byBox, "unknown": byNobody, "user_test": ""} {
		listed := list("/execs?caller=" + filter)
		var got string
		for _, exec := range listed.Execs {
			got += exec.ID
		}
		if got != want || listed.CallerFilter == nil || *listed.CallerFilter != filter || listed.UnknownCallers == nil || *listed.UnknownCallers != 1 {
			t.Errorf("caller=%s listed %q (%+v), want %q, the filter, and one unknown", filter, got, listed, want)
		}
	}
	for _, path := range []string{"/exec-events", "/execs/" + byBox + "/events"} {
		events := list(path + "?caller=sbx_other")
		if len(events.Events) != 1 || events.Events[0].Type != "exec.created" || events.Events[0].Caller == nil || *events.Events[0].Caller != box {
			t.Errorf("%s for the box = %+v, want its create alone", path, events.Events)
		}
		if events.CallerFilter == nil || *events.CallerFilter != "sbx_other" {
			t.Errorf("%s does not name its filter: %v", path, events.CallerFilter)
		}
	}
	do(http.MethodDelete, "/execs/"+byNobody, "", testCaller, http.StatusNoContent)
	var deleted bool
	for _, event := range list("/exec-events?caller=user_test").Events {
		deleted = deleted || event.Type == "exec.deleted" && event.ExecID == byNobody
	}
	if !deleted {
		t.Error("the delete does not name the user that made it")
	}
	for _, path := range []string{"/execs", "/exec-events"} {
		do(http.MethodGet, path+"?caller=", "", testCaller, http.StatusBadRequest)
	}

	// The agent knows its own execs by these, and records itself for them.
	for _, body := range []string{`{"command":["true"],"metadata":{"KEY":"x"}}`, `{"harnessId":"shell","metadata":{"KEY":"true"}}`} {
		for _, key := range []string{"primary", "harnessId", "serviceId", "serviceName", "monitorId", "monitorName", "monitorInstanceId"} {
			do(http.MethodPost, "/execs", strings.Replace(body, "KEY", key, 1), testCaller, http.StatusBadRequest)
		}
	}
	if got := len(list("/execs").Execs); got != 1 {
		t.Errorf("%d execs after the refusals, want the one left", got)
	}

	// A claim that is there and says nothing the server could mean is a
	// token refused, not a caller guessed at.
	for _, claim := range []any{
		map[string]any{}, map[string]any{"kind": ""}, map[string]any{"kind": "agent"}, map[string]any{"kind": "unknown"}, "user", map[string]any{"kind": 1},
	} {
		do(http.MethodGet, "/execs", "", claim, http.StatusUnauthorized)
	}
}

// The pool signs tokens of its own, and does not say who a caller is.
func TestAPoolTokensCallerIsNotRead(t *testing.T) {
	server, pool := newCallerSigner(t), newCallerSigner(t)
	auth, err := NewSignedTokenAuthenticator(Identity{ProjectID: "project-1", SandboxID: "sandbox-1", PoolID: "worker-1"}, server.public, pool.public)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		signer callerSigner
		want   execcaller.Caller
	}{{server, testCaller}, {pool, execcaller.Caller{}}} {
		served := false
		handler := auth.Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			served = true
			if got := requestCaller(r.Context()); got != tc.want {
				t.Errorf("caller = %+v, want %+v", got, tc.want)
			}
		}))
		req := httptest.NewRequestWithContext(context.Background(), http.MethodPost, "/api/projects/project-1/sandboxes/sandbox-1/cache/clear", nil)
		req.Header.Set("Authorization", "Bearer "+tc.signer.token(t, testCaller, ScopeCacheClear))
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if !served {
			t.Errorf("refused: %d %s", resp.Code, resp.Body)
		}
	}
}
