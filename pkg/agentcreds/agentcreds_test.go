package agentcreds_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// fakeService is a minimal implementation, standing in for the pool-side broker
// so the wire shape can be exercised end to end without one.
type fakeService struct {
	credentials []agentcreds.Credential
	statuses    []agentcreds.RequestStatus
	gotRequest  agentcreds.RequestBody
	environment map[string]string
	statusErr   error
	trusts      []agentcreds.Trust
	gotTrust    agentcreds.TrustRequestBody
	trustStatus agentcreds.TrustRequestStatus
	gotAudit    agentcreds.AuditQuery
	gotList     agentcreds.ListQuery
	exchanges   []agentcreds.AuditExchange
}

func (f *fakeService) List(_ context.Context, query agentcreds.ListQuery) ([]agentcreds.Credential, error) {
	f.gotList = query
	return f.credentials, nil
}

func (f *fakeService) Request(_ context.Context, body agentcreds.RequestBody) (agentcreds.RequestStatus, error) {
	f.gotRequest = body
	return agentcreds.RequestStatus{RequestID: "req-1", Status: agentcreds.StatusPending}, nil
}

func (f *fakeService) RequestStatus(context.Context, string) (agentcreds.RequestStatus, error) {
	if f.statusErr != nil {
		return agentcreds.RequestStatus{}, f.statusErr
	}
	next := f.statuses[0]
	if len(f.statuses) > 1 {
		f.statuses = f.statuses[1:]
	}
	return next, nil
}

func (f *fakeService) Environment(context.Context) (map[string]string, error) {
	return f.environment, nil
}

func (f *fakeService) Trusts(context.Context) ([]agentcreds.Trust, error) {
	return f.trusts, nil
}

func (f *fakeService) RequestTrust(_ context.Context, body agentcreds.TrustRequestBody) (agentcreds.TrustRequestStatus, error) {
	f.gotTrust = body
	return f.trustStatus, nil
}

func (f *fakeService) TrustRequestStatus(context.Context, string) (agentcreds.TrustRequestStatus, error) {
	return f.trustStatus, nil
}

func (*fakeService) AuditSOCKS(context.Context, agentcreds.AuditQuery) ([]agentcreds.AuditSOCKSEvent, error) {
	return nil, nil
}

func (f *fakeService) AuditHTTP(_ context.Context, query agentcreds.AuditQuery) ([]agentcreds.AuditExchange, error) {
	f.gotAudit = query
	return f.exchanges, nil
}

func newTestClient(t *testing.T, svc agentcreds.Service) *agentcreds.Client {
	t.Helper()
	server := httptest.NewServer(agentcreds.NewHandler(svc))
	t.Cleanup(server.Close)
	return agentcreds.NewClient(server.URL)
}

func TestListReportsCredentialsAndNeverValues(t *testing.T) {
	svc := &fakeService{credentials: []agentcreds.Credential{{
		Name:   "github",
		EnvVar: "GITHUB_TOKEN",
		Hosts:  []string{"api.github.com"},
	}, {
		Name:    "github",
		Hosts:   []string{"api.github.com"},
		Purpose: agentcreds.PurposeDelegate,
	}}}
	credentials, err := newTestClient(t, svc).List(context.Background(), agentcreds.ListQuery{})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !reflect.DeepEqual(credentials, svc.credentials) {
		t.Fatalf("list = %#v, want %#v", credentials, svc.credentials)
	}
}

// A list says whether it wants routes, and a query that is neither yes nor no
// is refused rather than read as either.
func TestListCarriesWhetherRoutesAreAsked(t *testing.T) {
	svc := &fakeService{credentials: []agentcreds.Credential{{Name: "github", EnvVar: "GITHUB_TOKEN", Grants: []agentcreds.CredentialGrant{{
		Hosts:      []string{"api.github.com"},
		RouteLists: []agentcreds.RouteList{{Source: agentcreds.RouteSourceSecret, Routes: []string{"GET api.github.com/a/**"}}, {Source: agentcreds.RouteSourceBinding, Routes: []string{}}},
	}}}}}
	client := newTestClient(t, svc)
	for _, routes := range []bool{true, false} {
		credentials, err := client.List(context.Background(), agentcreds.ListQuery{Routes: routes})
		if err != nil || svc.gotList.Routes != routes {
			t.Fatalf("asked %v, service saw %+v (%v)", routes, svc.gotList, err)
		}
		if !reflect.DeepEqual(credentials, svc.credentials) {
			t.Fatalf("list = %#v, want %#v", credentials, svc.credentials)
		}
	}
	recorder := httptest.NewRecorder()
	agentcreds.NewHandler(svc).ServeHTTP(recorder, httptest.NewRequestWithContext(t.Context(), http.MethodGet, agentcreds.PathCredentials+"?routes=some", nil))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("routes=some answered %d, want 400", recorder.Code)
	}
}

func TestRequestCarriesTheAsk(t *testing.T) {
	svc := &fakeService{}
	ask := agentcreds.RequestBody{
		Name:          "github",
		EnvVar:        "GITHUB_TOKEN",
		Hosts:         []string{"api.github.com"},
		Justification: "open a pull request",
	}
	status, err := newTestClient(t, svc).Request(context.Background(), ask)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if status.Status != agentcreds.StatusPending || !reflect.DeepEqual(svc.gotRequest, ask) {
		t.Fatalf("request = %#v, asked %#v, want %#v pending", status, svc.gotRequest, ask)
	}
}

// Both parts of a request, and the policy documents in them, reach the
// service as they were sent (ADR 26-11-02-022 §§1–2).
func TestRequestCarriesBothPartsAndTheirPolicies(t *testing.T) {
	svc := &fakeService{}
	ask := agentcreds.RequestBody{
		Name:     "github",
		EnvVar:   "GH_TOKEN",
		Policies: []agentcreds.Policy{{File: "roles/submit.json", Args: map[string]string{"repo": "web"}, Document: json.RawMessage(`{"version":1,"routes":[{"hosts":["api.github.com"]}]}`)}},
		Delegate: &agentcreds.DelegatePart{Routes: []string{"GET api.github.com/repos/acme/vm/**"}},
	}
	if _, err := newTestClient(t, svc).Request(context.Background(), ask); err != nil {
		t.Fatalf("request: %v", err)
	}
	if !reflect.DeepEqual(svc.gotRequest, ask) {
		t.Fatalf("service saw %#v, want %#v", svc.gotRequest, ask)
	}
	if !svc.gotRequest.Uses() {
		t.Fatal("a request with policies does not report a use part")
	}
	if (agentcreds.RequestBody{Delegate: ask.Delegate}).Uses() {
		t.Fatal("a delegate-only request reports a use part")
	}
}

// A field the protocol does not know is refused as invalid rather than
// dropped, so a client older than a removed field — a request's purpose — is
// told so instead of having its ask read as something else.
func TestRequestRefusesAnUnknownField(t *testing.T) {
	svc := &fakeService{}
	server := httptest.NewServer(agentcreds.NewHandler(svc))
	t.Cleanup(server.Close)
	body := `{"name":"github","hosts":["github.com"],"purpose":"delegate"}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+agentcreds.PathRequests, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var refusal agentcreds.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&refusal); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || refusal.Code != agentcreds.CodeInvalid || !strings.Contains(refusal.Error, "purpose") {
		t.Fatalf("status %d, %#v; want invalid naming purpose", resp.StatusCode, refusal)
	}
	if svc.gotRequest.Name != "" {
		t.Fatalf("service saw %#v, want nothing", svc.gotRequest)
	}
}

// A request carrying policy documents may be as large as MaxBodyBytes.
func TestRequestBodyUpToTheLimitIsRead(t *testing.T) {
	svc := &fakeService{}
	var policies []agentcreds.Policy
	pad := strings.Repeat("x", agentcreds.MaxPolicyBytes-200)
	for range 12 {
		policies = append(policies, agentcreds.Policy{File: "p.json", Document: json.RawMessage(`{"version":1,"description":"` + pad + `","routes":[{"hosts":["a.example"]}]}`)})
	}
	ask := agentcreds.RequestBody{Name: "big", EnvVar: "T", Policies: policies}
	encoded, err := json.Marshal(ask)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= 64<<10 || len(encoded) > agentcreds.MaxBodyBytes {
		t.Fatalf("test body is %d bytes, want between the old limit and MaxBodyBytes", len(encoded))
	}
	if _, err := newTestClient(t, svc).Request(context.Background(), ask); err != nil {
		t.Fatalf("request: %v", err)
	}
	if len(svc.gotRequest.Policies) != 12 {
		t.Fatalf("service saw %d policies, want 12", len(svc.gotRequest.Policies))
	}
}

// Complete is whether every part asked for was granted: what a waiting
// client exits zero on (ADR 26-11-02-022 §4).
func TestCompleteNeedsEveryPartGranted(t *testing.T) {
	granted := &agentcreds.PartStatus{Status: agentcreds.StatusGranted}
	denied := &agentcreds.PartStatus{Status: agentcreds.StatusDenied}
	for name, tc := range map[string]struct {
		status agentcreds.RequestStatus
		want   bool
	}{
		"use granted":     {agentcreds.RequestStatus{Status: agentcreds.StatusGranted, Use: granted}, true},
		"both granted":    {agentcreds.RequestStatus{Status: agentcreds.StatusGranted, Use: granted, Delegate: granted}, true},
		"delegate denied": {agentcreds.RequestStatus{Status: agentcreds.StatusGranted, Use: granted, Delegate: denied}, false},
		"denied":          {agentcreds.RequestStatus{Status: agentcreds.StatusDenied, Use: denied}, false},
		"pending":         {agentcreds.RequestStatus{Status: agentcreds.StatusPending, Use: &agentcreds.PartStatus{Status: agentcreds.StatusPending}}, false},
	} {
		if got := tc.status.Complete(); got != tc.want {
			t.Errorf("%s: Complete() = %v, want %v", name, got, tc.want)
		}
	}
}

// A refusal must survive the round trip as a refusal. The relay chain reports
// what it is told, and flattening a denial into a generic failure would make a
// revoked grant look like an outage.
func TestDenialRoundTripsAsDenial(t *testing.T) {
	svc := &fakeService{statusErr: fmt.Errorf("%w: not this sandbox's request", agentcreds.ErrDenied)}
	_, err := newTestClient(t, svc).RequestStatus(context.Background(), "req-gone")
	if !errors.Is(err, agentcreds.ErrDenied) {
		t.Fatalf("status error = %v, want ErrDenied", err)
	}
}

// An unavailable answer relayed through a second hop (the sandbox relay is an
// agentcreds client of the pool, serving the agent) must reach the agent with
// the service's sentence once, not with each hop's prefix stacked on it.
func TestUnavailableThroughARelayStatesTheMessageOnce(t *testing.T) {
	pool := &fakeService{statusErr: errors.New("the control plane is not reachable from the pool right now")}
	relay := newTestClient(t, pool)
	agent := newTestClient(t, relay)

	_, err := agent.RequestStatus(context.Background(), "req-1")
	if code := agentcreds.Code(err); code != agentcreds.CodeUnavailable {
		t.Fatalf("code = %q, want %q", code, agentcreds.CodeUnavailable)
	}
	message := agentcreds.Message(err)
	if n := strings.Count(message, "credentials service returned"); n > 1 {
		t.Fatalf("message = %q, states the client prefix %d times, want at most once", message, n)
	}
	if !strings.Contains(message, "the control plane is not reachable from the pool right now") {
		t.Fatalf("message = %q, lost the service's sentence", message)
	}
}

// A response with no code of its own (a proxy's 502 in front of the service)
// keeps its status in the message, stated once, however many relays pass it
// on: only the first client could see the status line it describes.
func TestUnclassifiedFailureThroughARelayStatesTheStatusOnce(t *testing.T) {
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "upstream connect error", http.StatusBadGateway)
	}))
	t.Cleanup(gateway.Close)
	agent := newTestClient(t, agentcreds.NewClient(gateway.URL))

	_, err := agent.RequestStatus(context.Background(), "req-1")
	if !errors.Is(err, agentcreds.ErrUnavailable) {
		t.Fatalf("error = %v, want ErrUnavailable", err)
	}
	if got, want := agentcreds.Message(err), "credentials service returned 502: upstream connect error"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestWaitForRequestPollsUntilSettled(t *testing.T) {
	svc := &fakeService{statuses: []agentcreds.RequestStatus{
		{RequestID: "req-1", Status: agentcreds.StatusPending},
		{RequestID: "req-1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN"}}},
	}}
	client := newTestClient(t, svc)
	status, err := client.Request(context.Background(), agentcreds.RequestBody{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if status.Status != agentcreds.StatusPending {
		t.Fatalf("request returned %q, want an unsettled request", status.Status)
	}
	settled, err := client.WaitForRequest(context.Background(), agentcreds.RequestStatus{RequestID: status.RequestID}, time.Millisecond, 0)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if settled.Status != agentcreds.StatusGranted || settled.Use == nil || settled.Use.Credential == nil || settled.Use.Credential.EnvVar != "GITHUB_TOKEN" {
		t.Fatalf("settled = %#v", settled)
	}
}

// Every filter the client sends reaches the service as it was meant, and the
// limit the service sees is always one it may honor.
func TestAuditHTTPCarriesTheQueryAndSettlesTheLimit(t *testing.T) {
	since := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	blocked := true
	svc := &fakeService{exchanges: []agentcreds.AuditExchange{{ID: "http_1", URL: "https://api.github.com/", Blocked: true, BlockedReason: "route: no"}}}
	client := newTestClient(t, svc)
	exchanges, err := client.AuditHTTP(context.Background(), agentcreds.AuditQuery{Host: "api.github.com", Blocked: &blocked, Since: since, Limit: 5000})
	if err != nil {
		t.Fatalf("audit: %v", err)
	}
	if len(exchanges) != 1 || exchanges[0].BlockedReason != "route: no" {
		t.Fatalf("exchanges = %#v", exchanges)
	}
	got := svc.gotAudit
	if got.Host != "api.github.com" || got.Blocked == nil || !*got.Blocked || !got.Since.Equal(since) || got.Limit != agentcreds.MaxAuditLimit {
		t.Fatalf("service saw %+v", got)
	}

	svc.exchanges = nil
	exchanges, err = client.AuditHTTP(context.Background(), agentcreds.AuditQuery{})
	if err != nil || exchanges == nil || len(exchanges) != 0 {
		t.Fatalf("empty audit = %#v, %v; want an empty list", exchanges, err)
	}
	if svc.gotAudit.Limit != agentcreds.DefaultAuditLimit || svc.gotAudit.Blocked != nil {
		t.Fatalf("unfiltered read reached the service as %+v", svc.gotAudit)
	}
}

func TestAuditHTTPRefusesAnUnreadableQuery(t *testing.T) {
	server := httptest.NewServer(agentcreds.NewHandler(&fakeService{}))
	t.Cleanup(server.Close)
	for _, query := range []string{"blocked=maybe", "since=yesterday", "limit=0", "limit=x"} {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, server.URL+agentcreds.PathAuditHTTP+"?"+query, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", query, resp.StatusCode)
		}
	}
}

func TestEnvironmentReportsTheDeliveredVariables(t *testing.T) {
	svc := &fakeService{environment: map[string]string{"GH_TOKEN": "ghp_sentinel"}}
	got, err := newTestClient(t, svc).Environment(context.Background())
	if err != nil {
		t.Fatalf("environment: %v", err)
	}
	if !reflect.DeepEqual(got, svc.environment) {
		t.Fatalf("environment = %v, want %v", got, svc.environment)
	}
	empty, err := newTestClient(t, &fakeService{}).Environment(context.Background())
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("environment with none = %v, %v; want an empty map", empty, err)
	}
}

// waitServer answers a request's status from answers, one per poll, repeating
// the last; an answer of 0 is a pending status, any other number an error
// status the service answered with.
func waitServer(t *testing.T, answers ...int) *agentcreds.Client {
	t.Helper()
	var polls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		code := answers[min(polls, len(answers)-1)]
		polls++
		w.Header().Set("Content-Type", "application/json")
		switch code {
		case 0:
			_, _ = w.Write([]byte(`{"requestId":"req-1","status":"pending"}`))
		case http.StatusOK:
			_, _ = w.Write([]byte(`{"requestId":"req-1","status":"granted"}`))
		default:
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"error":"x"}`))
		}
	}))
	t.Cleanup(server.Close)
	return agentcreds.NewClient(server.URL)
}

// A poll that fails says nothing about the request, which is still waiting on
// a person: the wait polls through it rather than ending on it.
func TestWaitForRequestPollsThroughAFailedPoll(t *testing.T) {
	client := waitServer(t, http.StatusBadGateway, 0, http.StatusGatewayTimeout, http.StatusOK)
	status, err := client.WaitForRequest(context.Background(), agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, 0)
	if err != nil || status.Status != agentcreds.StatusGranted {
		t.Fatalf("wait = %+v, %v; want granted after the failed polls", status, err)
	}
}

// A wait that ends before the answer comes answers with the request still
// pending, not with an error: the request outlives the wait.
func TestWaitForRequestThatEndsFirstIsPending(t *testing.T) {
	client := waitServer(t, 0, http.StatusBadGateway)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	status, err := client.WaitForRequest(ctx, agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, 0)
	if err != nil || status.Status != agentcreds.StatusPending || status.RequestID != "req-1" {
		t.Fatalf("wait = %+v, %v; want req-1 pending and no error", status, err)
	}
}

// What another poll would only repeat ends the wait: an unknown request, one
// the caller may not see, or a refused call. So does a wait that never read a
// status at all.
func TestWaitForRequestEndsOnWhatAPollWouldRepeat(t *testing.T) {
	for _, code := range []int{http.StatusNotFound, http.StatusForbidden, http.StatusBadRequest} {
		_, err := waitServer(t, code).WaitForRequest(context.Background(), agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, 0)
		if err == nil {
			t.Fatalf("wait on %d answered no error", code)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := waitServer(t, http.StatusBadGateway).WaitForRequest(ctx, agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, 0); err == nil {
		t.Fatal("a wait that never read a status answered no error")
	}
}

// A wait that starts from the status that created the request ends pending on
// it even when no poll ever answers.
func TestWaitForRequestEndsOnWhatItStartedWith(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	known := agentcreds.RequestStatus{RequestID: "req-1", Status: agentcreds.StatusPending}
	status, err := waitServer(t, http.StatusBadGateway).WaitForRequest(ctx, known, time.Millisecond, 0)
	if err != nil || status != known {
		t.Fatalf("wait = %+v, %v; want %+v and no error", status, err, known)
	}
}

// A body over MaxBodyBytes is refused naming the limit, not as a bare read
// error: the client can tell its documents together were too large.
func TestRequestOverTheBodyLimitNamesIt(t *testing.T) {
	server := httptest.NewServer(agentcreds.NewHandler(&fakeService{}))
	t.Cleanup(server.Close)
	body := `{"name":"big","justification":"` + strings.Repeat("x", agentcreds.MaxBodyBytes) + `"}`
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, server.URL+agentcreds.PathRequests, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var refusal agentcreds.ErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&refusal); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(refusal.Error, "MaxBodyBytes") {
		t.Fatalf("status %d, %q; want a refusal naming MaxBodyBytes", resp.StatusCode, refusal.Error)
	}
}

// A request granted and still delivering is not settled: the wait goes on
// through it to the granted answer (ADR 26-12-04-514 §3).
func TestWaitForRequestWaitsThroughDelivering(t *testing.T) {
	delivering := agentcreds.RequestStatus{RequestID: "req-1", Status: agentcreds.StatusDelivering, Use: &agentcreds.PartStatus{
		Status:     agentcreds.StatusDelivering,
		Credential: &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Delivery: agentcreds.DeliveryPending, Awaiting: "the pool"},
	}}
	granted := agentcreds.RequestStatus{RequestID: "req-1", Status: agentcreds.StatusGranted, Use: &agentcreds.PartStatus{
		Status:     agentcreds.StatusGranted,
		Credential: &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN"},
	}}
	svc := &fakeService{statuses: []agentcreds.RequestStatus{delivering, delivering, granted}}
	client := newTestClient(t, svc)
	if _, err := client.Request(context.Background(), agentcreds.RequestBody{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}}); err != nil {
		t.Fatal(err)
	}
	status, err := client.WaitForRequest(context.Background(), agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, time.Minute)
	if err != nil || status.Status != agentcreds.StatusGranted {
		t.Fatalf("wait = %+v, %v; want granted after delivering", status, err)
	}
}

// A delivery that does not finish within its bound ends the wait on the
// status as it stands, delivering, and no error: a person said yes, and the
// caller is told delivery is what is stuck (ADR 26-12-04-514 §4).
func TestWaitForRequestEndsAStuckDeliveryAtItsBound(t *testing.T) {
	delivering := agentcreds.RequestStatus{RequestID: "req-1", Status: agentcreds.StatusDelivering, Use: &agentcreds.PartStatus{
		Status:     agentcreds.StatusDelivering,
		Credential: &agentcreds.Credential{Name: "github", EnvVar: "GITHUB_TOKEN", Delivery: agentcreds.DeliveryPending, Awaiting: "the pool"},
	}}
	svc := &fakeService{statuses: []agentcreds.RequestStatus{delivering}}
	client := newTestClient(t, svc)
	if _, err := client.Request(context.Background(), agentcreds.RequestBody{Name: "github", EnvVar: "GITHUB_TOKEN", Hosts: []string{"api.github.com"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	status, err := client.WaitForRequest(ctx, agentcreds.RequestStatus{RequestID: "req-1"}, time.Millisecond, 20*time.Millisecond)
	if err != nil || status.Status != agentcreds.StatusDelivering || ctx.Err() != nil {
		t.Fatalf("wait = %+v, %v (ctx %v); want delivering, ended by its delivery bound", status, err, ctx.Err())
	}
}

// Undelivered holds a granted part back as delivering, and the request with
// it, and never touches a part that was not granted.
func TestUndeliveredOnlyHoldsAGrantBack(t *testing.T) {
	status := agentcreds.RequestStatus{
		Status:   agentcreds.StatusGranted,
		Use:      &agentcreds.PartStatus{Status: agentcreds.StatusGranted, Credential: &agentcreds.Credential{Name: "github"}},
		Delegate: &agentcreds.PartStatus{Status: agentcreds.StatusDenied},
	}
	status.Undelivered(status.Delegate, "x")
	if status.Status != agentcreds.StatusGranted || status.Delegate.Status != agentcreds.StatusDenied {
		t.Fatalf("a denied part moved: %+v", status)
	}
	status.Undelivered(status.Use, "the pool")
	if status.Status != agentcreds.StatusDelivering || status.Use.Status != agentcreds.StatusDelivering ||
		status.Use.Credential.Delivery != agentcreds.DeliveryPending || status.Use.Credential.Awaiting != "the pool" {
		t.Fatalf("status = %+v, use %+v", status, status.Use.Credential)
	}
	if status.Settled() || status.Complete() {
		t.Fatal("a delivering request read as settled or complete")
	}
}
