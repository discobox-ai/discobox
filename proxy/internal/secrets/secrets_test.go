package secrets

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type fakeResolver struct {
	calls   atomic.Int64
	fn      func(ResolveRequest) (ResolveResult, error)
	lastReq ResolveRequest
	reports []ReportRequest
	// raw answers ResolveRaw; nil denies every raw sentinel.
	raw func(RawRequest) (RawResult, error)
}

func (f *fakeResolver) ResolveRaw(_ context.Context, req RawRequest) (RawResult, error) {
	if f.raw == nil {
		return RawResult{}, ErrDenied
	}
	return f.raw(req)
}

func (f *fakeResolver) Report(_ context.Context, req ReportRequest) error {
	f.reports = append(f.reports, req)
	return nil
}

func (f *fakeResolver) Gate(context.Context, GateRequest) (GateAdmission, error) {
	return GateAdmission{}, &GateRefusal{Reason: "no gate here"}
}

func (f *fakeResolver) Authorize(context.Context, AuthorizeRequest) (Verdict, error) {
	return Verdict{Allow: true}, nil
}

func (f *fakeResolver) Resolve(_ context.Context, req ResolveRequest) (ResolveResult, error) {
	f.calls.Add(1)
	f.lastReq = req
	return f.fn(req)
}

func newRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()
	return httptest.NewRequestWithContext(context.Background(), method, url, nil)
}

func TestSwapHeaderValue(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "sk-real-secret", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"sk-ant-oat01-SENTINEL"}}})

	req := newRequest(t, http.MethodGet, "https://api.anthropic.com/v1/messages")
	req.Header.Set("Authorization", "Bearer sk-ant-oat01-SENTINEL")

	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	if !res.Swapped() {
		t.Fatal("expected swap")
	}
	if got := req.Header.Get("Authorization"); got != "Bearer sk-real-secret" {
		t.Fatalf("Authorization = %q, want swapped value", got)
	}
	if len(res.Headers) != 1 || res.Headers[0] != "Authorization" {
		t.Fatalf("Headers = %v, want [Authorization]", res.Headers)
	}
	if resolver.lastReq.Host != "api.anthropic.com" {
		t.Fatalf("resolve host = %q, want api.anthropic.com", resolver.lastReq.Host)
	}
	if resolver.lastReq.ClientID != "sandbox-1" {
		t.Fatalf("resolve clientID = %q", resolver.lastReq.ClientID)
	}
}

func TestSwapQueryParam(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "REALKEY", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{
		Sentinels: map[string][]string{"sandbox-1": {"SENTINELKEY"}},
	})

	req := newRequest(t, http.MethodGet, "https://example.com/api?key=SENTINELKEY&foo=bar")
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	if !res.Swapped() {
		t.Fatal("expected swap")
	}
	if got := req.URL.Query().Get("key"); got != "REALKEY" {
		t.Fatalf("key = %q, want REALKEY", got)
	}
	if got := req.URL.Query().Get("foo"); got != "bar" {
		t.Fatalf("foo = %q, want bar", got)
	}
	if len(res.QueryParams) != 1 || res.QueryParams[0] != "key" {
		t.Fatalf("QueryParams = %v, want [key]", res.QueryParams)
	}
}

// A swap rewrites only the swapped values of a query: the rest goes upstream
// byte for byte, in the client's order and escaping, as the client sent it.
// A value is read decoded, so a percent-encoded sentinel is swapped too, and
// the value written back is encoded. A parameter the query parser would not
// read is not read here either: sent as it is, unless it carries a sentinel,
// when Match refuses the request, as it refuses such a form body.
func TestSwapQueryKeepsTheRestOfTheQuery(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "real key&=+/", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL-KEY"}}})

	tests := []struct {
		name, query, want string
		params            []string
		refused           error
	}{
		{
			name:   "order and escaping kept",
			query:  "z=1&q=a%20b+c&key=SENTINEL-KEY&a=%7e&flag&&a=2",
			want:   "z=1&q=a%20b+c&key=real%20key%26%3D%2B%2F&a=%7e&flag&&a=2",
			params: []string{"key"},
		},
		{
			name:   "percent-encoded sentinel",
			query:  "key=SENTINEL%2DKEY",
			want:   "key=real%20key%26%3D%2B%2F",
			params: []string{"key"},
		},
		{
			name:   "sentinel inside a value",
			query:  "auth=Bearer%20SENTINEL-KEY",
			want:   "auth=Bearer%20real%20key%26%3D%2B%2F",
			params: []string{"auth"},
		},
		{
			name:   "a plus beside a sentinel kept as written",
			query:  "auth=Bearer+SENTINEL-KEY&ts=2026-12-01T00:00:00+01:00",
			want:   "auth=Bearer+real%20key%26%3D%2B%2F&ts=2026-12-01T00:00:00+01:00",
			params: []string{"auth"},
		},
		{
			name:   "escapes on both sides kept as written",
			query:  "sig=a+%2Bb%7eSENTINEL-KEY%7e+c",
			want:   "sig=a+%2Bb%7ereal%20key%26%3D%2B%2F%7e+c",
			params: []string{"sig"},
		},
		{
			name:  "unreadable parameters without a sentinel sent as they are",
			query: "a=%zz&b=1;c=2&d=%",
			want:  "a=%zz&b=1;c=2&d=%",
		},
		{
			name:    "a sentinel in a parameter split by a semicolon",
			query:   "x=1;key=SENTINEL-KEY",
			want:    "x=1;key=SENTINEL-KEY",
			refused: ErrQueryNotReadable,
		},
		{
			name:    "a sentinel beside a bad escape",
			query:   "key=SENTINEL-KEY%zz",
			want:    "key=SENTINEL-KEY%zz",
			refused: ErrQueryNotReadable,
		},
		{
			name:    "a percent-encoded sentinel beside a bad escape",
			query:   "key=%53ENTINEL%2DKEY%",
			want:    "key=%53ENTINEL%2DKEY%",
			refused: ErrQueryNotReadable,
		},
		{
			name:    "a sentinel as a name",
			query:   "SENTINEL-KEY=1",
			want:    "SENTINEL-KEY=1",
			refused: ErrQueryNameSentinel,
		},
		{
			name:    "a bare sentinel",
			query:   "a=1&SENTINEL%2DKEY",
			want:    "a=1&SENTINEL%2DKEY",
			refused: ErrQueryNameSentinel,
		},
		{
			name:    "a sentinel inside a name",
			query:   "x-SENTINEL-KEY=1",
			want:    "x-SENTINEL-KEY=1",
			refused: ErrQueryNameSentinel,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newRequest(t, http.MethodGet, "https://example.com/api?"+tt.query)
			matched, err := sw.Match(req, "sandbox-1")
			if tt.refused != nil {
				if !errors.Is(err, tt.refused) {
					t.Fatalf("Match() error = %v, want %v", err, tt.refused)
				}
			} else if err != nil || (len(matched) > 0) != (len(tt.params) > 0) {
				t.Fatalf("Match() = %v, %v, want a match only where Apply swaps", matched, err)
			}
			res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
			if req.URL.RawQuery != tt.want {
				t.Fatalf("RawQuery = %q, want %q", req.URL.RawQuery, tt.want)
			}
			if !slices.Equal(res.QueryParams, tt.params) {
				t.Fatalf("QueryParams = %v, want %v", res.QueryParams, tt.params)
			}
		})
	}
}

func TestDeniedLeavesSentinelAndCaches(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{
		Sentinels:   map[string][]string{"sandbox-1": {"SENTINEL"}},
		NegativeTTL: time.Minute,
	})

	for i := 0; i < 3; i++ {
		req := newRequest(t, http.MethodGet, "https://evil.com/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
		if res.Swapped() {
			t.Fatal("denied sentinel must not be swapped")
		}
		if got := req.Header.Get("Authorization"); got != "Bearer SENTINEL" {
			t.Fatalf("Authorization = %q, want sentinel left in place", got)
		}
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver called %d times, want 1 (denial cached)", calls)
	}
}

func TestPositiveResultCached(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "REAL", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})

	for i := 0; i < 5; i++ {
		req := newRequest(t, http.MethodGet, "https://api.example.com/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		if res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{}); !res.Swapped() {
			t.Fatal("expected swap")
		}
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver called %d times, want 1 (value cached)", calls)
	}
}

func TestCacheKeyedByHost(t *testing.T) {
	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "real-" + req.Host, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})

	for _, host := range []string{"a.example.com", "b.example.com"} {
		req := newRequest(t, http.MethodGet, "https://"+host+"/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	}
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver called %d times, want 2 (distinct hosts)", calls)
	}
}

func TestTransientErrorNotCached(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{}, context.DeadlineExceeded
	}}
	sw := New(resolver, Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL"}},
		ResolveRetry: time.Nanosecond,
	})

	var asked int64
	for i := 0; i < 2; i++ {
		req := newRequest(t, http.MethodGet, "https://api.example.com/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
		if res.Swapped() {
			t.Fatal("transient error must not swap")
		}
		if len(res.Errors) != 1 {
			t.Fatalf("Errors = %v, want one transient error", res.Errors)
		}
		calls := resolver.calls.Load()
		if calls <= asked {
			t.Fatalf("Apply %d did not ask the resolver: a transient failure was cached", i+1)
		}
		asked = calls
	}
}

// A control plane that comes back inside the retry window is waited for: the
// request swaps and reports no error (ADR 26-10-14-482 §2).
func TestTransientErrorRetriedWithinTheWindow(t *testing.T) {
	var failures atomic.Int64
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if failures.Add(1) <= 2 {
			return ResolveResult{}, errors.New("connection refused")
		}
		return ResolveResult{Value: "REAL", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL"}},
		ResolveRetry: 5 * time.Second,
	})

	got, ok := swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if !ok || got != "Bearer REAL" {
		t.Fatalf("Authorization = %q (swapped %v), want the value resolved on the third ask", got, ok)
	}
	if calls := resolver.calls.Load(); calls != 3 {
		t.Fatalf("resolver asked %d times, want 3", calls)
	}
}

// A failure that outlasts the window is reported in Errors, once the window
// has passed and not before.
func TestTransientErrorOutlastingTheWindowIsReported(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{}, errors.New("connection refused")
	}}
	const window = 300 * time.Millisecond
	sw := New(resolver, Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL"}},
		ResolveRetry: window,
	})

	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	start := time.Now()
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	waited := time.Since(start)

	if res.Swapped() || len(res.Errors) != 1 {
		t.Fatalf("Result = %+v, want no swap and one error", res)
	}
	if waited < window {
		t.Fatalf("Apply returned after %v, before the %v window passed", waited, window)
	}
	if calls := resolver.calls.Load(); calls < 2 {
		t.Fatalf("resolver asked %d times, want it asked again inside the window", calls)
	}
}

// A denial is the control plane's answer, so it is neither retried nor an error:
// the sentinel stays in place and the request goes (ADR 26-10-14-482 §3).
func TestDenialIsNotRetried(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL"}},
		ResolveRetry: 5 * time.Second,
	})

	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	if res.Swapped() || len(res.Errors) != 0 {
		t.Fatalf("Result = %+v, want no swap and no error", res)
	}
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver asked %d times, want once", calls)
	}
}

// Reconfigure keeps what was resolved for every sentinel still in its client's
// set: a value, a denial, and the value a rotation displaced (ADR 26-10-14-482
// §1).
func TestReconfigureKeepsWhatAnUnchangedSentinelResolved(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "OLD"
	down := false
	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		if down {
			return ResolveResult{}, errors.New("connection refused")
		}
		if req.Sentinel == "DENIED" {
			return ResolveResult{}, ErrDenied
		}
		return ResolveResult{Value: value, ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	cfg := Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL", "DENIED"}},
		NegativeTTL:  time.Hour,
		ResolveRetry: time.Nanosecond,
	}
	sw := New(resolver, cfg)
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	// Rotation: past the hard expiry, NEW is resolved and displaces OLD.
	now = now.Add(time.Minute)
	value = "NEW"
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	swapAuth(t, sw, "sandbox-1", "DENIED")
	asked := resolver.calls.Load()

	down = true
	cfg.Sentinels = map[string][]string{
		"sandbox-1": {"SENTINEL", "DENIED"},
		"sandbox-2": {"ELSEWHERE"},
	}
	sw.Reconfigure(cfg)

	if got, ok := swapAuth(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer NEW" {
		t.Fatalf("Authorization = %q (swapped %v), want the cached value", got, ok)
	}
	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer OLD" {
		t.Fatalf("previous = %q (swapped %v), want the displaced value", got, ok)
	}
	if _, ok := swapAuth(t, sw, "sandbox-1", "DENIED"); ok {
		t.Fatal("a cached denial swapped")
	}
	if calls := resolver.calls.Load(); calls != asked {
		t.Fatalf("resolver asked %d more times after the reconfigure, want none", calls-asked)
	}
}

// A sentinel that leaves its client's set is forgotten for that client: put
// back, it resolves again, and its displaced value is gone.
func TestReconfigureForgetsARemovedSentinel(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "OLD"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	with := Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL", "OTHER"}}}
	sw := New(resolver, with)
	sw.now = func() time.Time { return now }
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = now.Add(time.Minute)
	value = "NEW"
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if _, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok {
		t.Fatal("the rotation left no displaced value to forget")
	}

	sw.Reconfigure(Config{Sentinels: map[string][]string{"sandbox-1": {"OTHER"}}})
	if _, ok := swapAuth(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatal("a removed sentinel still swapped")
	}

	sw.Reconfigure(with)
	asked := resolver.calls.Load()
	if _, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatal("the displaced value outlived the sentinel's removal")
	}
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if calls := resolver.calls.Load(); calls != asked+1 {
		t.Fatalf("resolver asked %d times after the sentinel came back, want once", calls-asked)
	}
}

// A resolve still in flight when its sentinel is removed does not store its
// answer, so the sentinel cannot come back with it.
func TestReconfigureDropsALateAnswerForARemovedSentinel(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		select {
		case entered <- struct{}{}:
			<-release
		default:
		}
		return ResolveResult{Value: "REAL", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	with := Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}}
	sw := New(resolver, with)

	done := make(chan struct{})
	go func() {
		defer close(done)
		req := newRequest(t, http.MethodGet, "https://api.example.com/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	}()
	<-entered
	sw.Reconfigure(Config{Sentinels: map[string][]string{"sandbox-1": {"OTHER"}}})
	close(release)
	<-done

	sw.Reconfigure(with)
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver asked %d times, want the late answer discarded and the sentinel resolved again", calls)
	}
}

// A delivery naming another value generation for a sentinel says the value
// behind it was replaced (#1022): the value the proxy holds, and the one a
// rotation displaced before it, are dropped, and the next request resolves the
// new one rather than spending the replaced one first. The same generation,
// and a sentinel delivered with none, keep what they hold.
func TestReconfigureDropsAValueItsSecretReplaced(t *testing.T) {
	now := time.Unix(1000, 0)
	value, generation := "OLD", "g1"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: now.Add(time.Hour), Generation: generation}, nil
	}}
	cfg := Config{
		Sentinels:   map[string][]string{"sandbox-1": {"SENTINEL", "UNNAMED"}},
		Generations: map[string]map[string]string{"sandbox-1": {"SENTINEL": "g1"}},
	}
	sw := New(resolver, cfg)
	sw.now = func() time.Time { return now }
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	swapAuth(t, sw, "sandbox-1", "UNNAMED")
	asked := resolver.calls.Load()

	// The same generation again: nothing was replaced.
	sw.Reconfigure(cfg)
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if calls := resolver.calls.Load(); calls != asked {
		t.Fatalf("resolver asked %d more times after an unchanged delivery, want none", calls-asked)
	}

	value, generation = "NEW", "g2"
	cfg.Generations = map[string]map[string]string{"sandbox-1": {"SENTINEL": "g2"}}
	sw.Reconfigure(cfg)
	if got, ok := swapAuth(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer NEW" {
		t.Fatalf("Authorization = %q (swapped %v), want the replacing value resolved", got, ok)
	}
	if _, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatal("the replaced value was kept as a retry fallback")
	}
	// UNNAMED was delivered with no generation, as a control plane that
	// predates them delivers every sentinel: it keeps the value it holds.
	if got, ok := swapAuth(t, sw, "sandbox-1", "UNNAMED"); !ok || got != "Bearer OLD" {
		t.Fatalf("Authorization = %q (swapped %v), want the cached value of a sentinel with no generation", got, ok)
	}
	if calls := resolver.calls.Load(); calls != asked+1 {
		t.Fatalf("resolver asked %d times after the replacement, want once", calls-asked)
	}
}

// A resolve that left before a delivery replaced the value, and answers with
// the replaced one after it, is used for its request and never cached.
func TestAReplacedValueAnsweredLateIsNotCached(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	var late atomic.Bool
	late.Store(true)
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if late.Load() {
			entered <- struct{}{}
			<-release
			return ResolveResult{Value: "OLD", ExpiresAt: time.Now().Add(time.Hour), Generation: "g1"}, nil
		}
		return ResolveResult{Value: "NEW", ExpiresAt: time.Now().Add(time.Hour), Generation: "g2"}, nil
	}}
	cfg := Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}}
	sw := New(resolver, cfg)

	done := make(chan struct{})
	go func() {
		defer close(done)
		swapAuth(t, sw, "sandbox-1", "SENTINEL")
	}()
	<-entered
	cfg.Generations = map[string]map[string]string{"sandbox-1": {"SENTINEL": "g2"}}
	sw.Reconfigure(cfg)
	late.Store(false)
	close(release)
	<-done

	if got, ok := swapAuth(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer NEW" {
		t.Fatalf("Authorization = %q (swapped %v), want the late replaced answer left uncached", got, ok)
	}
}

// A swap names the generation of each value it substituted, which a report
// about the request carries, and the statuses besides 401 a harness declared
// refuse a sentinel on this request (ADR 26-12-01-379 §2).
func TestApplyNamesGenerationsAndRefusingStatuses(t *testing.T) {
	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		result := ResolveResult{Value: "REAL-" + req.Sentinel, ExpiresAt: time.Now().Add(time.Hour), Generation: "gen-" + req.Sentinel}
		switch req.Sentinel {
		case "SCOPED":
			result.ReportScope = ReportScope{
				{Host: "api.example.com", Paths: []string{"/v1/messages"}, Statuses: []int{403}},
				{Host: "example.com", Paths: []string{"/v1"}, Statuses: []int{403, 402}},
			}
		case "UNDECLARED":
			result.ReportScope = ReportScope{{Host: "api.example.com", Paths: []string{"/v1/messages"}}}
		}
		return result, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SCOPED", "UNDECLARED", "OPEN"}}})
	req := newRequest(t, http.MethodPost, "https://api.example.com/v1/messages")
	req.Header.Set("Authorization", "Bearer SCOPED")
	req.Header.Set("X-Other", "OPEN")
	req.Header.Set("X-Third", "UNDECLARED")
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	if want := map[string]string{"SCOPED": "gen-SCOPED", "OPEN": "gen-OPEN", "UNDECLARED": "gen-UNDECLARED"}; !maps.Equal(res.Generations, want) {
		t.Fatalf("Generations = %v, want %v", res.Generations, want)
	}
	if want := map[string][]int{"SCOPED": {402, 403}}; !maps.EqualFunc(res.Refusing, want, slices.Equal) {
		t.Fatalf("Refusing = %v, want %v: every covering rule's statuses, once, and none for a rule that declares none", res.Refusing, want)
	}

	elsewhere := newRequest(t, http.MethodGet, "https://api.example.com/api/oauth/profile")
	elsewhere.Header.Set("Authorization", "Bearer SCOPED")
	if res := sw.Apply(context.Background(), elsewhere, "sandbox-1", BodyUses{}); len(res.Refusing) != 0 {
		t.Fatalf("Refusing = %v, want none outside the scope", res.Refusing)
	}
}

func TestInactiveClientSkipped(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "REAL", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})

	if sw.Active("other") {
		t.Fatal("unknown client must be inactive")
	}
	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	if res := sw.Apply(context.Background(), req, "other", BodyUses{}); res.Swapped() {
		t.Fatal("must not swap for unknown client")
	}
	if resolver.calls.Load() != 0 {
		t.Fatal("resolver must not be called for unknown client")
	}
}

func TestNilResolverNeverSwaps(t *testing.T) {
	sw := New(nil, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	if sw.Active("sandbox-1") {
		t.Fatal("nil resolver must be inactive")
	}
	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	if res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{}); res.Swapped() {
		t.Fatal("nil resolver must not swap")
	}
}

func TestExpiredGrantRefetched(t *testing.T) {
	now := time.Unix(1000, 0)
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "REAL", ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	sw.now = func() time.Time { return now }

	apply := func() {
		req := newRequest(t, http.MethodGet, "https://api.example.com/")
		req.Header.Set("Authorization", "Bearer SENTINEL")
		sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	}
	apply()
	apply()
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver called %d times before expiry, want 1", calls)
	}
	now = now.Add(time.Minute) // past the grant expiry
	apply()
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver called %d times after expiry, want 2", calls)
	}
}

// swapAuth applies the swapper to a request bearing sentinel and returns the
// resulting Authorization header and whether a swap occurred.
func swapAuth(t *testing.T, sw *Swapper, clientID, sentinel string) (string, bool) {
	t.Helper()
	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer "+sentinel)
	res := sw.Apply(context.Background(), req, clientID, BodyUses{})
	return req.Header.Get("Authorization"), res.Swapped()
}

// waitFor polls cond until it holds or the deadline passes, for observing a
// background refresh that completes asynchronously.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

// Past the soft refresh interval but within the hard grant expiry, the cached
// value is served immediately and a background refresh updates it.
func TestSoftRefreshUpdatesValueInBackground(t *testing.T) {
	base := time.Unix(1000, 0)
	now := base
	var calls atomic.Int64
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		// First value differs from later refreshes so the update is observable.
		v := "v2"
		if calls.Add(1) == 1 {
			v = "v1"
		}
		return ResolveResult{Value: v, ExpiresAt: base.Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{
		Sentinels:       map[string][]string{"sandbox-1": {"SENTINEL"}},
		RefreshInterval: 30 * time.Second,
	})
	sw.now = func() time.Time { return now }

	if v, _ := swapAuth(t, sw, "sandbox-1", "SENTINEL"); v != "Bearer v1" {
		t.Fatalf("primed swap = %q, want Bearer v1", v)
	}
	// Enter the soft window; the cached value is still served synchronously.
	now = base.Add(31 * time.Second)
	if v, _ := swapAuth(t, sw, "sandbox-1", "SENTINEL"); v != "Bearer v1" {
		t.Fatalf("soft-window swap = %q, want cached Bearer v1", v)
	}
	// The background refresh eventually replaces the value.
	waitFor(t, func() bool {
		v, _ := swapAuth(t, sw, "sandbox-1", "SENTINEL")
		return v == "Bearer v2"
	})
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver called %d times, want 2 (prime + one refresh)", calls)
	}
}

// A transient background-refresh failure keeps serving the cached value until
// its hard expiry, preserving availability when the control plane is down.
func TestSoftRefreshTransientFailureKeepsValue(t *testing.T) {
	base := time.Unix(1000, 0)
	now := base
	var calls atomic.Int64
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if calls.Add(1) == 1 {
			return ResolveResult{Value: "v1", ExpiresAt: base.Add(time.Hour)}, nil
		}
		return ResolveResult{}, context.DeadlineExceeded // transient
	}}
	sw := New(resolver, Config{
		Sentinels:       map[string][]string{"sandbox-1": {"SENTINEL"}},
		RefreshInterval: 30 * time.Second,
	})
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = base.Add(31 * time.Second)
	// Triggers a background refresh that fails transiently.
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	waitFor(t, func() bool { return calls.Load() >= 2 })

	// The cached value is retained despite the failed refresh.
	if v, swapped := swapAuth(t, sw, "sandbox-1", "SENTINEL"); !swapped || v != "Bearer v1" {
		t.Fatalf("post-failure swap = %q swapped=%v, want Bearer v1 true", v, swapped)
	}
}

// An authoritative denial during a background refresh invalidates the cached
// value promptly rather than serving it until hard expiry.
func TestSoftRefreshDeniedInvalidates(t *testing.T) {
	base := time.Unix(1000, 0)
	now := base
	var calls atomic.Int64
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if calls.Add(1) == 1 {
			return ResolveResult{Value: "v1", ExpiresAt: base.Add(time.Hour)}, nil
		}
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{
		Sentinels:       map[string][]string{"sandbox-1": {"SENTINEL"}},
		RefreshInterval: 30 * time.Second,
	})
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = base.Add(31 * time.Second)
	swapAuth(t, sw, "sandbox-1", "SENTINEL") // triggers refresh that is denied

	// After the denial the sentinel is left in place.
	waitFor(t, func() bool {
		v, swapped := swapAuth(t, sw, "sandbox-1", "SENTINEL")
		return !swapped && v == "Bearer SENTINEL"
	})
}

// applyPrevious runs ApplyPrevious over a request bearing sentinel and reports
// the resulting Authorization header.
func applyPrevious(t *testing.T, sw *Swapper, clientID, sentinel string) (string, bool) {
	t.Helper()
	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer "+sentinel)
	res := sw.ApplyPrevious(req, clientID)
	return req.Header.Get("Authorization"), res.Swapped()
}

// When a rotation replaces a value, the one it displaced stays available: the
// upstream may not have started honoring the new credential yet, and the
// displaced one is the only other thing to try.
func TestPreviousValueAvailableAfterRotation(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "FIRST"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	sw.now = func() time.Time { return now }

	if got, _ := swapAuth(t, sw, "sandbox-1", "SENTINEL"); got != "Bearer FIRST" {
		t.Fatalf("Authorization = %q, want the first value", got)
	}
	if _, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatal("ApplyPrevious swapped with nothing displaced yet")
	}

	// Rotation: past the hard expiry, the next use resolves and stores anew.
	now = now.Add(time.Minute)
	value = "SECOND"
	if got, _ := swapAuth(t, sw, "sandbox-1", "SENTINEL"); got != "Bearer SECOND" {
		t.Fatalf("Authorization = %q, want the rotated value", got)
	}
	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer FIRST" {
		t.Fatalf("ApplyPrevious = %q (swapped %v), want the displaced value", got, ok)
	}

	// Invalidating the rejected value must not take the fallback with it: the
	// retry path invalidates before it re-resolves.
	sw.Invalidate("sandbox-1", "api.example.com")
	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer FIRST" {
		t.Fatalf("ApplyPrevious after Invalidate = %q (swapped %v), want the displaced value", got, ok)
	}

	now = now.Add(previousValueGrace + time.Second)
	if _, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatal("ApplyPrevious swapped past the grace window")
	}
}

func TestDeniedValueIsNotKeptAsPrevious(t *testing.T) {
	base := time.Unix(1000, 0)
	now := base
	var calls atomic.Int64
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if calls.Add(1) == 1 {
			return ResolveResult{Value: "v1", ExpiresAt: base.Add(time.Hour)}, nil
		}
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{
		Sentinels:       map[string][]string{"sandbox-1": {"SENTINEL"}},
		RefreshInterval: 30 * time.Second,
	})
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = base.Add(31 * time.Second)
	swapAuth(t, sw, "sandbox-1", "SENTINEL") // triggers a refresh that is denied
	waitFor(t, func() bool {
		v, swapped := swapAuth(t, sw, "sandbox-1", "SENTINEL")
		return !swapped && v == "Bearer SENTINEL"
	})

	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatalf("ApplyPrevious substituted %q after a denial, want nothing", got)
	}
}

// A denial also drops the value an earlier rotation displaced. This runs the
// 401 retry's own order: Invalidate, the fresh resolve (denied), then
// ApplyPrevious. The denial finds no cached value to replace, and the
// displaced one must go all the same.
func TestDenialDropsPreviousFromRotation(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "FIRST"
	var deny bool
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		if deny {
			return ResolveResult{}, ErrDenied
		}
		return ResolveResult{Value: value, ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = now.Add(time.Minute)
	value = "SECOND"
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer FIRST" {
		t.Fatalf("ApplyPrevious after rotation = %q (swapped %v), want the displaced value", got, ok)
	}

	sw.Invalidate("sandbox-1", "api.example.com")
	deny = true
	if got, swapped := swapAuth(t, sw, "sandbox-1", "SENTINEL"); swapped || got != "Bearer SENTINEL" {
		t.Fatalf("Authorization after denial = %q (swapped %v), want the sentinel left in place", got, swapped)
	}
	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); ok {
		t.Fatalf("ApplyPrevious substituted %q after a denial, want nothing", got)
	}
}

// Invalidate drops the cached value so the next use resolves again.
func TestInvalidateForcesReresolve(t *testing.T) {
	now := time.Unix(1000, 0)
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "REAL", ExpiresAt: now.Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	sw.now = func() time.Time { return now }

	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if calls := resolver.calls.Load(); calls != 1 {
		t.Fatalf("resolver called %d times, want the second use served from cache", calls)
	}
	sw.Invalidate("sandbox-1", "api.example.com:443")
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver called %d times after Invalidate, want a fresh resolve", calls)
	}
}

// Every swapped value names its secret — both halves of Git's basic auth, and
// a cached value as much as one just resolved (ADR 26-10-01-240).
func TestSwapReportsSecretIDForEverySentinel(t *testing.T) {
	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		switch req.Sentinel {
		case "SENTINELUSER":
			return ResolveResult{Value: "real-user", SecretID: "sec_user", ExpiresAt: time.Now().Add(time.Hour)}, nil
		case "SENTINELPASS":
			return ResolveResult{Value: "real-pass", SecretID: "sec_pass", ExpiresAt: time.Now().Add(time.Hour)}, nil
		}
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINELUSER", "SENTINELPASS"}}})

	for i := range 2 {
		req := newRequest(t, http.MethodGet, "https://github.com/org/repo.git/info/refs")
		req.Header.Set("Authorization", basicAuth("SENTINELUSER:SENTINELPASS"))
		res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
		if !slices.Equal(res.SecretIDs, []string{"sec_pass", "sec_user"}) {
			t.Fatalf("request %d: SecretIDs = %v, want both secrets", i, res.SecretIDs)
		}
	}
	if calls := resolver.calls.Load(); calls != 2 {
		t.Fatalf("resolver calls = %d, want 2 (the second request should hit the cache)", calls)
	}
}

// The retry with the value a rotation displaced spends the same secret, and
// its row names it.
func TestApplyPreviousReportsTheSecret(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "FIRST"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, SecretID: "sec_key", ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}})
	sw.now = func() time.Time { return now }
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	now = now.Add(time.Minute)
	value = "SECOND"
	swapAuth(t, sw, "sandbox-1", "SENTINEL")

	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	res := sw.ApplyPrevious(req, "sandbox-1")
	if !res.Swapped() || !slices.Equal(res.SecretIDs, []string{"sec_key"}) {
		t.Fatalf("ApplyPrevious swapped %v with SecretIDs %v, want the displaced value's secret", res.Swapped(), res.SecretIDs)
	}
}

// What Match reports is what Apply would swap. The two walk the same surface
// through the same scan, and a sentinel Apply substitutes without Match having
// named it would be a credential sent on a request nothing authorized
// (ADR 26-09-22-838 §4).
func TestMatchReportsEverythingApplyWouldSwap(t *testing.T) {
	const (
		header = "sk-ant-oat01-HEADER"
		query  = "sk-ant-oat01-QUERY"
		basic  = "sk-ant-oat01-BASIC"
		unused = "sk-ant-oat01-UNUSED"
	)
	sentinels := []string{header, query, basic, unused}
	build := func(t *testing.T) *http.Request {
		t.Helper()
		req := newRequest(t, http.MethodPost, "https://api.github.com/repos?token="+query)
		req.Header.Set("Authorization", "Bearer "+header)
		req.Header.Set("X-Other", "Basic "+base64.StdEncoding.EncodeToString([]byte("git:"+basic)))
		return req
	}

	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "real-" + req.Sentinel, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": sentinels}})

	matched, err := sw.Match(build(t), "sandbox-1")
	if err != nil {
		t.Fatalf("Match() error = %v", err)
	}
	slices.Sort(matched)
	want := []string{basic, header, query}
	slices.Sort(want)
	if !slices.Equal(matched, want) {
		t.Fatalf("Match() = %v, want the three sentinels the request carries", matched)
	}
	if resolver.calls.Load() != 0 {
		t.Fatalf("Match() resolved %d sentinels, want a read that resolves nothing", resolver.calls.Load())
	}

	swapped := build(t)
	res := sw.Apply(context.Background(), swapped, "sandbox-1", BodyUses{})
	slices.Sort(res.Sentinels)
	if !slices.Equal(res.Sentinels, want) {
		t.Fatalf("Apply() swapped %v, want the same set Match reported", res.Sentinels)
	}
}

// Match leaves the request exactly as it found it: it is asked before anything
// is authorized, on a request that may yet be refused.
func TestMatchDoesNotTouchTheRequest(t *testing.T) {
	const sentinel = "sk-ant-oat01-SENTINEL"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "sk-real-secret", ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {sentinel}}})

	req := newRequest(t, http.MethodGet, "https://api.github.com/user?token="+sentinel)
	req.Header.Set("Authorization", "Bearer "+sentinel)
	encoded := base64.StdEncoding.EncodeToString([]byte("git:" + sentinel))
	req.Header.Set("X-Other", "Basic "+encoded)

	if got, err := sw.Match(req, "sandbox-1"); err != nil || len(got) != 1 || got[0] != sentinel {
		t.Fatalf("Match() = %v, want the one sentinel", got)
	}
	if got := req.Header.Get("Authorization"); got != "Bearer "+sentinel {
		t.Fatalf("Authorization = %q, want it untouched", got)
	}
	if got := req.Header.Get("X-Other"); got != "Basic "+encoded {
		t.Fatalf("X-Other = %q, want the token byte-for-byte", got)
	}
	if got := req.URL.Query().Get("token"); got != sentinel {
		t.Fatalf("token = %q, want it untouched", got)
	}
}

// A destination with a port is bound to the same use as one without: the
// authorizer is told the host resolution will ask about.
func TestAuthorizeStatesTheHostResolutionWill(t *testing.T) {
	resolver := &hostRecordingResolver{}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"sk-ant-oat01-SENTINEL"}}})
	if _, err := sw.Authorize(context.Background(), AuthorizeRequest{
		ClientID: "sandbox-1",
		Host:     "api.github.com:8443",
		URL:      "https://api.github.com:8443/user",
	}); err != nil {
		t.Fatalf("Authorize() error = %v", err)
	}
	if resolver.host != "api.github.com" {
		t.Fatalf("authorizer was told host %q, want it without the port", resolver.host)
	}
}

type hostRecordingResolver struct {
	fakeResolver
	host string
}

func (r *hostRecordingResolver) Authorize(_ context.Context, req AuthorizeRequest) (Verdict, error) {
	r.host = req.Host
	return Verdict{Allow: true}, nil
}

func TestReportScopeCovers(t *testing.T) {
	scope := ReportScope{
		{Host: "api.anthropic.com", Paths: []string{"/v1/messages", "/v1/complete/"}},
		{Host: "example.com"},
	}
	for _, tc := range []struct {
		host, path string
		want       bool
	}{
		{"api.anthropic.com", "/v1/messages", true},
		{"api.anthropic.com", "/v1/messages/count_tokens", true},
		{"api.anthropic.com", "/v1/complete", true},
		{"api.anthropic.com", "/v1/messagesX", false},
		{"api.anthropic.com", "/v1/code/runners/self-hosted/spawn-hints/poll", false},
		{"api.anthropic.com", "/api/event_logging/v2/batch", false},
		{"console.anthropic.com", "/v1/messages", false},
		{"example.com", "/anything", true},
		{"api.example.com", "", true},
	} {
		if got := scope.Covers(tc.host, tc.path); got != tc.want {
			t.Errorf("Covers(%q, %q) = %v, want %v", tc.host, tc.path, got, tc.want)
		}
	}
	if !(ReportScope(nil)).Covers("anywhere.test", "/any") {
		t.Error("an empty scope must cover every request")
	}
}

// Whether a request answers for a credential is asked of every request that
// carries it, so the scope has to come back from the cache as well as from
// the resolve.
func TestSwapNamesTheSentinelsARequestAnswersFor(t *testing.T) {
	resolver := &fakeResolver{fn: func(req ResolveRequest) (ResolveResult, error) {
		res := ResolveResult{Value: "real", ExpiresAt: time.Now().Add(time.Hour)}
		if req.Sentinel == "SENTINELSCOPED" {
			res.ReportScope = ReportScope{{Host: "api.example.com", Paths: []string{"/v1/messages"}}}
		}
		return res, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINELSCOPED", "SENTINELPLAIN"}}})

	apply := func(url string) Result {
		req := newRequest(t, http.MethodPost, url)
		req.Header.Set("Authorization", "Bearer SENTINELSCOPED")
		req.Header.Set("X-Other", "SENTINELPLAIN")
		return sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	}
	for i := range 2 {
		res := apply("https://api.example.com/v1/other")
		if !slices.Equal(res.Sentinels, []string{"SENTINELPLAIN", "SENTINELSCOPED"}) || !slices.Equal(res.Reportable, []string{"SENTINELPLAIN"}) {
			t.Fatalf("request %d outside the scope: Sentinels = %v Reportable = %v", i, res.Sentinels, res.Reportable)
		}
		res = apply("https://api.example.com/v1/messages?beta=true")
		if !slices.Equal(res.Reportable, []string{"SENTINELPLAIN", "SENTINELSCOPED"}) {
			t.Fatalf("request %d inside the scope: Reportable = %v, want both", i, res.Reportable)
		}
	}
}

// A control plane that hangs instead of refusing is bounded by the window as
// well: each ask is given a deadline, never less than resolveAttemptFloor.
func TestAHungResolveIsBoundedByTheWindow(t *testing.T) {
	resolver := &ctxResolver{}
	sw := New(resolver, Config{
		Sentinels:    map[string][]string{"sandbox-1": {"SENTINEL"}},
		ResolveRetry: 100 * time.Millisecond,
	})

	req := newRequest(t, http.MethodGet, "https://api.example.com/")
	req.Header.Set("Authorization", "Bearer SENTINEL")
	start := time.Now()
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	waited := time.Since(start)

	if len(res.Errors) != 1 {
		t.Fatalf("Errors = %v, want the hung ask reported", res.Errors)
	}
	if waited > resolveAttemptFloor+time.Second {
		t.Fatalf("Apply held the request %v, want about the attempt floor (%v)", waited, resolveAttemptFloor)
	}
}

// ctxResolver resolves nothing: it waits for the ask's context to end.
type ctxResolver struct{ fakeResolver }

func (r *ctxResolver) Resolve(ctx context.Context, _ ResolveRequest) (ResolveResult, error) {
	<-ctx.Done()
	return ResolveResult{}, ctx.Err()
}

func (*fakeResolver) BodyPlaces(context.Context, PlacesRequest) []string   { return nil }
func (*fakeResolver) InspectsMessages(context.Context, PlacesRequest) bool { return false }

func (*hostRecordingResolver) BodyPlaces(context.Context, PlacesRequest) []string   { return nil }
func (*hostRecordingResolver) InspectsMessages(context.Context, PlacesRequest) bool { return false }

// Whatever the client wrote around a sentinel, the spliced value reads, as a
// form reads it, as the swap made it, and every byte outside what the swap
// changed is the client's own.
func TestSpliceQueryValueReadsAsTheSwap(t *testing.T) {
	const sentinel = "SENTINEL-KEY"
	raws := []string{
		"SENTINEL-KEY", "SENTINEL%2DKEY", "%53ENTINEL-KEY", "+SENTINEL-KEY+",
		"%C3%A9+SENTINEL-KEY%2B", "a+b%20SENTINEL-KEY+SENTINEL-KEY%7e",
		"real", "SENTINEL-KEYSENTINEL-KEY",
	}
	for _, real := range []string{"real key&=+/", "SENTINEL-KEY2", "é", ""} {
		for _, raw := range raws {
			value, err := url.QueryUnescape(raw)
			if err != nil {
				t.Fatal(err)
			}
			swapped := strings.ReplaceAll(value, sentinel, real)
			got, stretch := spliceQueryValue(raw, value, swapped)
			if value != swapped && !strings.Contains(got, stretch) {
				t.Fatalf("spliceQueryValue(%q) with %q = %q, which lacks the stretch %q it wrote", raw, real, got, stretch)
			}
			if read, err := url.QueryUnescape(got); err != nil || read != swapped {
				t.Fatalf("spliceQueryValue(%q) with %q = %q, which reads as %q, %v; want %q", raw, real, got, read, err, swapped)
			}
			if value == swapped && got != raw {
				t.Fatalf("spliceQueryValue(%q) with nothing swapped = %q, want it as written", raw, got)
			}
			// An RFC 3986 reader, for which "+" is a plus, reads what the
			// client wrote with the sentinel replaced, but where a "+" lies
			// between two sentinels (the stated limit).
			if strings.Count(value, sentinel) > 1 {
				continue
			}
			rfcRaw, _ := url.PathUnescape(raw)
			rfcGot, err := url.PathUnescape(got)
			if want := strings.ReplaceAll(rfcRaw, sentinel, real); err != nil || rfcGot != want {
				t.Fatalf("spliceQueryValue(%q) with %q = %q, which RFC 3986 reads as %q, %v; want %q", raw, real, got, rfcGot, err, want)
			}
		}
	}
}

// A swap says the forms its values may come back in, for whatever records
// the answer to keep them out: each value, its encodings, and a base64 token
// re-encoded around one. Nothing it did not swap is among them.
func TestApplyReportsTheFormsOfWhatItSwapped(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "real/val+ue & more"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: now.Add(30 * time.Second)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL", "IDLE"}}})
	sw.now = func() time.Time { return now }

	req := newRequest(t, http.MethodGet, "https://api.example.com/ws?token=SENTINEL")
	req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte("bot:SENTINEL")))
	req.Header.Set("X-Other", "plain")
	res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
	if !res.Swapped() {
		t.Fatal("expected swap")
	}
	echoes := map[string]bool{}
	for _, echo := range res.Echoes {
		echoes[string(echo)] = true
	}
	token := base64.StdEncoding.EncodeToString([]byte("bot:" + value))
	for _, want := range []string{value, url.QueryEscape(value), escapeQueryValue(value), base64.StdEncoding.EncodeToString([]byte(value)), token} {
		if !echoes[want] {
			t.Fatalf("echoes %v lack %q", slices.Collect(maps.Keys(echoes)), want)
		}
	}
	for echo := range echoes {
		if strings.Contains(echo, "SENTINEL") || echo == "plain" || echo == "Basic" {
			t.Fatalf("echoes hold %q, which was not swapped", echo)
		}
	}

	// The retry with a displaced value says its forms too.
	now = now.Add(time.Minute)
	value = "second"
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	retry := newRequest(t, http.MethodGet, "https://api.example.com/ws")
	retry.Header.Set("Authorization", "Bearer SENTINEL")
	prev := sw.ApplyPrevious(retry, "sandbox-1")
	if !prev.Swapped() || !slices.ContainsFunc(prev.Echoes, func(echo []byte) bool { return string(echo) == "real/val+ue & more" }) {
		t.Fatalf("ApplyPrevious echoes %q lack the displaced value", prev.Echoes)
	}
}

// A query swap keeps the client's own spelling of the bytes the sentinel and
// the value share, so what an upstream repeating its URL sends back is no
// re-encoding of the value. Whatever the client wrote, the outgoing query
// with Result.Echoes taken out holds nothing of the value: not with the
// shared prefix percent-encoded, nor with a Basic token's "/" and "=" raw.
func TestApplyEchoesWhatAQuerySwapWrote(t *testing.T) {
	const (
		sentinel = "sk-ant-api03-SENTINEL0000000000"
		value    = "sk-ant-api03-REALSECRET>>??0"
	)
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{Sentinels: map[string][]string{"sandbox-1": {sentinel}}})
	percent := func(s string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
		return b.String()
	}
	token := func(secret string) string { return base64.StdEncoding.EncodeToString([]byte("b>?xy:" + secret)) }
	if !strings.ContainsAny(token(sentinel), "/=") {
		t.Fatalf("token %q holds no raw / or =", token(sentinel))
	}
	for name, query := range map[string]string{
		"shared prefix percent-encoded": "v=1&key=" + percent("sk-ant-api03-") + "SENTINEL0000000000",
		"basic token written raw":       "v=1&auth=" + token(sentinel),
		"inside a longer value":         "v=1&key=Bearer%20" + sentinel + "+tail",
	} {
		t.Run(name, func(t *testing.T) {
			req := newRequest(t, http.MethodGet, "https://api.example.com/ws?"+query)
			res := sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
			if !res.Swapped() {
				t.Fatalf("no swap in %q", query)
			}
			sent := req.URL.RawQuery
			echoes := slices.Clone(res.Echoes)
			slices.SortStableFunc(echoes, func(a, b []byte) int { return len(b) - len(a) })
			kept := sent
			for _, echo := range echoes {
				kept = strings.ReplaceAll(kept, string(echo), "[R]")
			}
			decoded, err := url.QueryUnescape(kept)
			if err != nil {
				decoded = kept
			}
			for _, text := range []string{kept, decoded} {
				if strings.Contains(text, "REALSECRET") {
					t.Fatalf("sent %q, kept %q: the value survives", sent, kept)
				}
				for _, word := range base64Token.FindAllString(text, -1) {
					if raw, err := tokenEncoding(word).DecodeString(word); err == nil && strings.Contains(string(raw), "REALSECRET") {
						t.Fatalf("sent %q, kept %q: a token of the value survives", sent, kept)
					}
				}
			}
		})
	}
}

// A sandbox chooses the host names it sends a sentinel to, so an answer that
// has expired must not stay in the cache for the life of the proxy. That is
// true of a resolved value and of a denial.
func TestExpiredEntriesLeaveTheCache(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(fmt.Sprintf("denied=%v", denied), func(t *testing.T) {
			now := time.Unix(1000, 0)
			resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
				if denied {
					return ResolveResult{}, ErrDenied
				}
				return ResolveResult{Value: "REAL", ExpiresAt: now.Add(time.Minute)}, nil
			}}
			cfg := Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}}
			sw := New(resolver, cfg)
			sw.now = func() time.Time { return now }

			const hosts = 1000
			for i := range hosts {
				req := newRequest(t, http.MethodGet, fmt.Sprintf("https://h%d.example.com/", i))
				req.Header.Set("Authorization", "Bearer SENTINEL")
				sw.Apply(context.Background(), req, "sandbox-1", BodyUses{})
			}
			if calls := resolver.calls.Load(); calls != hosts {
				t.Fatalf("resolver asked %d times, want once for each of %d hosts", calls, hosts)
			}

			now = now.Add(24 * time.Hour)
			sw.Reconfigure(cfg)

			sw.mu.Lock()
			held := len(sw.cache)
			sw.mu.Unlock()
			if held != 0 {
				t.Fatalf("cache holds %d entries a day after they expired, want 0", held)
			}
		})
	}
}

// The sweep runs on its own: nothing has to publish or resolve after a burst of
// hosts for what it left to go. The denial outlives the first sweeps, so it
// goes only if the timer sets itself again.
func TestExpiredEntriesLeaveTheCacheUnprompted(t *testing.T) {
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{}, ErrDenied
	}}
	sw := New(resolver, Config{
		Sentinels:   map[string][]string{"sandbox-1": {"SENTINEL"}},
		NegativeTTL: 50 * time.Millisecond,
	})
	sw.sweepEvery = time.Millisecond

	applyOnce(t, sw, "sandbox-1", "SENTINEL")

	deadline := time.Now().Add(5 * time.Second)
	for {
		sw.mu.Lock()
		held, sweeping := len(sw.cache), sw.sweeping
		sw.mu.Unlock()
		if held == 0 && !sweeping {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache holds %d entries, sweeping %v, want none and no timer", held, sweeping)
		}
		time.Sleep(time.Millisecond)
	}
}

// An expired value outlives the sweep for previousValueGrace: a new value
// resolved in that time keeps it for the retry after a 401. A displaced value
// goes once its own grace has passed.
func TestSweepKeepsAnExpiredValueForTheRetry(t *testing.T) {
	now := time.Unix(1000, 0)
	value := "OLD"
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: value, ExpiresAt: now.Add(time.Minute)}, nil
	}}
	cfg := Config{Sentinels: map[string][]string{"sandbox-1": {"SENTINEL"}}}
	sw := New(resolver, cfg)
	sw.now = func() time.Time { return now }
	held := func() (int, int) {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		return len(sw.cache), len(sw.previous)
	}

	applyOnce(t, sw, "sandbox-1", "SENTINEL")
	now = now.Add(time.Minute + previousValueGrace - time.Second)
	sw.Reconfigure(cfg)
	value = "NEW"
	applyOnce(t, sw, "sandbox-1", "SENTINEL")

	if got, ok := applyPrevious(t, sw, "sandbox-1", "SENTINEL"); !ok || got != "Bearer OLD" {
		t.Fatalf("ApplyPrevious = %q (swapped %v), want the expired value", got, ok)
	}

	now = now.Add(previousValueGrace)
	sw.Reconfigure(cfg)
	if cached, previous := held(); cached != 1 || previous != 0 {
		t.Fatalf("holds %d cached and %d displaced, want the new value alone", cached, previous)
	}
	now = now.Add(time.Minute)
	sw.Reconfigure(cfg)
	if cached, previous := held(); cached != 0 || previous != 0 {
		t.Fatalf("holds %d cached and %d displaced, want nothing", cached, previous)
	}
}

// applyOnce runs Apply over a request bearing sentinel.
func applyOnce(t *testing.T, sw *Swapper, clientID, sentinel string) {
	t.Helper()
	req := newRequest(t, http.MethodGet, "https://api.example.com/v1")
	req.Header.Set("Authorization", "Bearer "+sentinel)
	sw.Apply(context.Background(), req, clientID, BodyUses{})
}

// A request that read the entry as soft-expired before a background refresh
// stored its new value must not start a second refresh once that one is done:
// the entry it read is gone, and the stored one is not due.
func TestSoftRefreshNotRepeatedForStaleRead(t *testing.T) {
	base := time.Unix(1000, 0)
	now := base
	resolver := &fakeResolver{fn: func(ResolveRequest) (ResolveResult, error) {
		return ResolveResult{Value: "v", ExpiresAt: base.Add(time.Hour)}, nil
	}}
	sw := New(resolver, Config{
		Sentinels:       map[string][]string{"sandbox-1": {"SENTINEL"}},
		RefreshInterval: 30 * time.Second,
	})
	sw.now = func() time.Time { return now }
	swapAuth(t, sw, "sandbox-1", "SENTINEL")
	var key cacheKey
	sw.mu.Lock()
	for k := range sw.cache {
		key = k
	}
	sw.mu.Unlock()

	now = base.Add(31 * time.Second)
	sw.triggerRefresh(key)
	waitFor(t, func() bool {
		sw.mu.Lock()
		defer sw.mu.Unlock()
		_, busy := sw.refreshing[key]
		return !busy && resolver.calls.Load() == 2
	})
	// The interleaving the race hits: a request that read the old entry calls
	// triggerRefresh only now, after the refresh above stored and finished.
	sw.triggerRefresh(key)
	// A refresh is claimed before triggerRefresh returns, so no wait is needed:
	// one that started is still claimed, or has already called the resolver.
	sw.mu.Lock()
	_, started := sw.refreshing[key]
	sw.mu.Unlock()
	if calls := resolver.calls.Load(); started || calls != 2 {
		t.Fatalf("refresh started = %v, resolver called %d times, want none started and 2 calls: the entry is no longer due", started, calls)
	}
}
