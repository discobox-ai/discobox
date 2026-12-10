package discovm

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/vm/pkg/machine"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
	"github.com/discobox-ai/discobox/pool-agent/cpmux"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

// testEdgeHeader is the header the test driver's credential is sent in.
const testEdgeHeader = "X-Test-Edge"

// guestEdgeCredential is the credential placed for the pool's sandboxes, as
// the pool's machine holds it now.
func guestEdgeCredential(t *testing.T, r *Runtime, pool *model.Pool) machine.Credential {
	t.Helper()
	data, err := readGuestFile(poolGuest(t, r, pool), bundle.SandboxEdgeCredentialFile)
	if err != nil {
		t.Fatalf("read the sandboxes' credential: %v", err)
	}
	var credential machine.Credential
	if err := json.Unmarshal(data, &credential); err != nil {
		t.Fatal(err)
	}
	return credential
}

// On a driver whose URLs answer only a credential, the server places one for
// the pool's sandboxes beside the bootstrap, records it without its token, and
// keeps it through its first half-life; past that a reconcile places a new one,
// and restarts nothing, since the agent reads it as it decides each sandbox's
// document (ADR 26-11-16-619 §2).
func TestFakePoolMachinePlacesItsSandboxesEdgeCredential(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	first := guestEdgeCredential(t, r, pool)
	record := recordOf(t, pool)
	if first.Header != testEdgeHeader || first.Token == "" || record.SandboxEdge == nil || !record.SandboxEdge.Expires.Equal(first.Expires) {
		t.Fatalf("placed %+v, recorded %+v, want the pool URL's credential placed and its expiry recorded", first, record.SandboxEdge)
	}
	if strings.Contains(string(pool.RuntimeState), first.Token) {
		t.Fatal("the pool's record holds the sandboxes' token")
	}
	if strings.Contains(string(mustJSON(t, driver.applied[0])), first.Token) {
		t.Fatal("the bootstrap carries the sandboxes' token")
	}
	applies := driver.applies()

	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() again: %v", err)
	}
	if again := guestEdgeCredential(t, r, pool); again.Token != first.Token {
		t.Fatal("a credential in its first half-life was replaced")
	}

	// Past half its life: replaced, in place.
	record = recordOf(t, pool)
	record.SandboxEdge.PlacedAt = time.Now().Add(-13 * time.Hour)
	record.SandboxEdge.Expires = time.Now().Add(11 * time.Hour)
	pool.RuntimeState = mustJSON(t, record)
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() past half-life: %v", err)
	}
	renewed := guestEdgeCredential(t, r, pool)
	if renewed.Token == first.Token || !recordOf(t, pool).SandboxEdge.Expires.Equal(renewed.Expires) {
		t.Fatalf("renewed %+v, recorded %+v, want a new credential placed and recorded", renewed, recordOf(t, pool).SandboxEdge)
	}
	if driver.applies() != applies || len(driver.restarts) != 0 {
		t.Fatalf("a renewal applied %d times and restarted %v, want nothing", driver.applies()-applies, driver.restarts)
	}
}

// A credential the pool's agent reports its edge refusing, in a fresh report,
// is replaced on the next reconcile, in its first half-life: matched by its
// expiry, so a report about one since replaced replaces nothing more; not
// within a minute of its placing; and not on a report gone stale (ADR
// 26-12-01-339 §4).
func TestFakePoolMachineReplacesASandboxesEdgeCredentialItsEdgeRefuses(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	// Keep the server's mint older than the sandbox placements this test
	// backdates, so each case exercises the reported refusal or half-life.
	endpoints := &r.host.(*poolMachine).endpoints
	endpoints.mu.Lock()
	for _, held := range endpoints.held {
		held.mu.Lock()
		held.fresh = time.Now().Add(-24 * time.Hour)
		held.mu.Unlock()
	}
	endpoints.mu.Unlock()

	first := guestEdgeCredential(t, r, pool)
	reports := func(expires time.Time, at time.Time) {
		t.Helper()
		pool.Ready, pool.StatusReportedAt = true, &at
		pool.Conditions = model.RawJSON(`{"sandboxEdge":{"status":"refused","expires":"` + expires.Format(time.RFC3339Nano) + `","since":"` + at.Format(time.RFC3339Nano) + `"}}`)
	}
	placedAgo := func(ago time.Duration) {
		t.Helper()
		record := recordOf(t, pool)
		record.SandboxEdge.PlacedAt = time.Now().Add(-ago)
		pool.RuntimeState = mustJSON(t, record)
	}
	ensure := func() machine.Credential {
		t.Helper()
		if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
			t.Fatalf("EnsurePool() error = %v", err)
		}
		return guestEdgeCredential(t, r, pool)
	}

	// Placed moments ago: kept, refused or not.
	reports(first.Expires, time.Now())
	if again := ensure(); again.Token != first.Token {
		t.Fatal("a credential placed under a minute ago was replaced on a refusal")
	}
	// A report gone stale says nothing.
	placedAgo(2 * time.Minute)
	reports(first.Expires, time.Now().Add(-model.PoolHeartbeatTimeout-time.Minute))
	if again := ensure(); again.Token != first.Token {
		t.Fatal("a credential was replaced on a stale report")
	}
	// Fresh: replaced.
	reports(first.Expires, time.Now())
	renewed := ensure()
	if renewed.Token == first.Token || !recordOf(t, pool).SandboxEdge.Expires.Equal(renewed.Expires) {
		t.Fatalf("renewed %+v, recorded %+v, want a new credential placed and recorded", renewed, recordOf(t, pool).SandboxEdge)
	}
	if got := recordOf(t, pool).SandboxEdge.Refusals; got != 1 {
		t.Fatalf("refusals in a row = %d, want 1", got)
	}
	// The same report again names the credential replaced: the new one stays.
	placedAgo(2 * time.Minute)
	if again := ensure(); again.Token != renewed.Token {
		t.Fatal("a report about a credential since replaced replaced the new one too")
	}

	// Refused too: placed over a refusal, it is kept twice as long before
	// the next.
	placedAgo(90 * time.Second)
	reports(renewed.Expires, time.Now())
	if again := ensure(); again.Token != renewed.Token {
		t.Fatal("a credential placed over a refusal was replaced on another within two minutes")
	}
	placedAgo(3 * time.Minute)
	third := ensure()
	if third.Token == renewed.Token || recordOf(t, pool).SandboxEdge.Refusals != 2 {
		t.Fatalf("a second refusal in a row placed %+v, recorded %+v, want a new credential and two refusals in a row", third, recordOf(t, pool).SandboxEdge)
	}

	// A half-life renewal starts the count again.
	record := recordOf(t, pool)
	record.SandboxEdge.PlacedAt = time.Now().Add(-13 * time.Hour)
	record.SandboxEdge.Expires = time.Now().Add(11 * time.Hour)
	pool.RuntimeState = mustJSON(t, record)
	pool.Conditions = nil
	if ensure().Token == third.Token || recordOf(t, pool).SandboxEdge.Refusals != 0 {
		t.Fatalf("a half-life renewal recorded %+v, want no refusals in a row", recordOf(t, pool).SandboxEdge)
	}

	// A fresh server mint takes precedence even when this credential is
	// also eligible for refusal-triggered renewal.
	current := guestEdgeCredential(t, r, pool)
	placedAgo(5 * time.Minute)
	record = recordOf(t, pool)
	record.SandboxEdge.Refusals = 2
	pool.RuntimeState = mustJSON(t, record)
	reports(current.Expires, time.Now())
	endpoints.mu.Lock()
	for _, held := range endpoints.held {
		held.mu.Lock()
		held.fresh = time.Now()
		held.mu.Unlock()
	}
	endpoints.mu.Unlock()
	if ensure().Token == current.Token || recordOf(t, pool).SandboxEdge.Refusals != 0 {
		t.Fatalf("a fresh server mint with a qualifying refusal recorded %+v, want a new credential and no refusals in a row", recordOf(t, pool).SandboxEdge)
	}

}

// A credential placed over refusals in a row is kept a minute, doubled for
// each, and never longer than half its life: an edge that refuses every new
// credential falls back to the half-life's rate of minting.
func TestSandboxEdgeRefusalRenewalBacksOffToTheHalfLife(t *testing.T) {
	placed := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	for refusals, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute} {
		record := sandboxEdgeRecord{PlacedAt: placed, Expires: placed.Add(24 * time.Hour), Refusals: refusals}
		if got := record.refusalRenewAfter(); got != want {
			t.Errorf("after %d refusals in a row kept %s, want %s", refusals, got, want)
		}
	}
	record := sandboxEdgeRecord{PlacedAt: placed, Expires: placed.Add(24 * time.Hour), Refusals: 64}
	if got := record.refusalRenewAfter(); got != 12*time.Hour {
		t.Errorf("after 64 refusals in a row kept %s, want half its life", got)
	}
}

// A repair places everything again, the sandboxes' credential included, so
// one lost from the machine's disk is put back without waiting for its
// renewal.
func TestFakePoolMachineRepairPlacesTheSandboxesEdgeCredentialAgain(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	first := guestEdgeCredential(t, r, pool)
	if err := r.RepairPool(ctx, nil, nil, pool, maker, "test", nil, nil); err != nil {
		t.Fatalf("RepairPool() error = %v", err)
	}
	if again := guestEdgeCredential(t, r, pool); again.Token == first.Token {
		t.Fatal("a repair left the sandboxes' credential as it was, in its first half-life")
	}
}

// A server that starts again holds none of its own credentials, and mints
// them anew; the sandboxes' is placed again with them, since what made the
// server's old ones go (a revoke at the provider, #1879) may have reached
// theirs, and the record says nothing of it. Afterwards nothing is minted
// until a credential is due.
func TestFakePoolMachineServerRestartPlacesTheSandboxesEdgeCredentialAgain(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	first := guestEdgeCredential(t, r, pool)

	// The process's memory is gone; the pool's row is not.
	r.host.(*poolMachine).endpoints = serviceEndpoints{}
	mints := driver.mints()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() after a restart: %v", err)
	}
	again := guestEdgeCredential(t, r, pool)
	if again.Token == first.Token || !recordOf(t, pool).SandboxEdge.Expires.Equal(again.Expires) {
		t.Fatalf("after a restart: placed %+v, recorded %+v; want a new credential for the sandboxes, recorded", again, recordOf(t, pool).SandboxEdge)
	}
	if got := driver.mints() - mints; got != 3 {
		t.Fatalf("a restart's first pass minted %d credentials, want the server's two and the sandboxes' one", got)
	}

	mints = driver.mints()
	for range 3 {
		if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
			t.Fatal(err)
		}
	}
	if driver.mints() != mints || guestEdgeCredential(t, r, pool).Token != again.Token {
		t.Fatal("reconciles after the restart's minted or placed again what was current")
	}

	// The server's own past half their life are renewed; the sandboxes',
	// in its first half-life, is not placed again at every renewal of theirs.
	endpoints := &r.host.(*poolMachine).endpoints
	endpoints.mu.Lock()
	for _, held := range endpoints.held {
		held.mu.Lock()
		held.asked = time.Now().Add(-25 * time.Hour)
		held.mu.Unlock()
	}
	endpoints.mu.Unlock()
	mints = driver.mints()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.AcquirePoolAgentClient(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatal(err)
	}
	if got := driver.mints() - mints; got != 2 || guestEdgeCredential(t, r, pool).Token != again.Token {
		t.Fatalf("renewing the server's credentials minted %d and placed the sandboxes' again: %v; want the server's two alone", got, guestEdgeCredential(t, r, pool).Token != again.Token)
	}
}

// A 401 the pool's agent did not write is its edge refusing the server's
// credential: the server asks for another, and places the sandboxes' again,
// which a revoke at the provider (#1879) took with it. A 401 the agent wrote
// says nothing of the credential, and keeps it.
func TestEdgeRefusalRenewsTheServersAndTheSandboxesCredentials(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	refreshAfter := edgeRefusalRefreshAfter
	t.Cleanup(func() { edgeRefusalRefreshAfter = refreshAfter })
	maker := newTestMaker()
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	sandboxes := guestEdgeCredential(t, r, pool)
	lease, err := r.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	held := lease.Client.Transport.(edgeCredential)

	// Answer one request through the held client's credential with status
	// and, when agent, the agent's mark. The edge's 401 fails the request
	// with ErrPoolEdgeRefused in place of its answer; the agent's is passed
	// on as it is.
	answer := func(status int, agent bool) {
		t.Helper()
		through := held
		through.next = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			header := http.Header{}
			if agent {
				header.Set(workerapimodel.PoolAgentHeader, "1")
			}
			return &http.Response{StatusCode: status, Header: header, Body: http.NoBody, Request: req}, nil
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, held.scheme+"://"+held.host+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := through.RoundTrip(req)
		if edge := status == http.StatusUnauthorized && !agent; edge {
			if !errors.Is(err, sandbox.ErrPoolEdgeRefused) || resp != nil {
				t.Fatalf("the edge's 401 came back as %v, %v; want ErrPoolEdgeRefused in place of it", resp, err)
			}
			return
		}
		if err != nil || resp.StatusCode != status {
			t.Fatalf("the agent's %d came back as %v, %v; want it passed on", status, resp, err)
		}
		_ = resp.Body.Close()
	}
	leased := func() machine.Credential {
		t.Helper()
		lease, err := r.AcquirePoolAgentClient(ctx, pool)
		if err != nil {
			t.Fatal(err)
		}
		return lease.Client.Transport.(edgeCredential).credential
	}

	answer(http.StatusUnauthorized, true)
	answer(http.StatusOK, false)
	if leased().Token != held.credential.Token {
		t.Fatal("a 401 the agent wrote replaced the server's credential")
	}

	// Refused just after it was asked for: kept, so a 401 from an agent too
	// old to mark its own mints at most once a while.
	answer(http.StatusUnauthorized, false)
	if leased().Token != held.credential.Token {
		t.Fatal("a credential refused within edgeRefusalRefreshAfter of its asking was replaced")
	}

	edgeRefusalRefreshAfter = 0
	renewed := leased()
	if renewed.Token == held.credential.Token {
		t.Fatal("the edge refused the server's credential, and the next lease still carries it")
	}
	if err := r.EnsurePool(ctx, nil, nil, pool, maker, nil); err != nil {
		t.Fatal(err)
	}
	if again := guestEdgeCredential(t, r, pool); again.Token == sandboxes.Token {
		t.Fatal("the edge refused the server's credential, and the sandboxes' was not placed again")
	}
	if leased().Token != renewed.Token {
		t.Fatal("the server's renewed credential was replaced again without a refusal")
	}
	// A request on the replaced client, refused late, says nothing of the
	// credential held now.
	answer(http.StatusUnauthorized, false)
	if leased().Token != renewed.Token {
		t.Fatal("a late refusal of the replaced credential replaced the renewed one")
	}
}

// A 401 without the agent's mark is failed as the edge's refusal only once
// the agent behind the edge has been seen to mark its answers. Until then it
// is passed on: an agent too old to mark them may have written it, or proxied
// a sandbox's. Either way the credential is flagged for renewal.
func TestEdgeCredentialFailsAMarklessRefusalOnlyOnceTheAgentMarks(t *testing.T) {
	var refused, agentMarks atomic.Bool
	marked := false
	answer := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		header := http.Header{}
		status := http.StatusUnauthorized
		if marked {
			header.Set(workerapimodel.PoolAgentHeader, "1")
			status = http.StatusOK
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: http.NoBody, Request: req}, nil
	})
	edge := edgeCredential{scheme: "https", host: "pool.example", credential: machine.Credential{Header: testEdgeHeader, Token: "t"}, next: answer, refused: &refused, agentMarks: &agentMarks}
	// send is one request's status, 0 for none, and error.
	send := func() (int, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://pool.example/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := edge.RoundTrip(req)
		if resp == nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, err
	}

	if status, err := send(); err != nil || status != http.StatusUnauthorized || !refused.Load() {
		t.Fatalf("a markless 401 from an agent never seen to mark = %d, %v, flagged %v; want it passed on, and the credential flagged", status, err, refused.Load())
	}
	marked = true
	if status, err := send(); err != nil || status != http.StatusOK || !agentMarks.Load() {
		t.Fatalf("a marked answer = %d, %v; want it passed on, and the agent known to mark", status, err)
	}
	marked = false
	if status, err := send(); !errors.Is(err, sandbox.ErrPoolEdgeRefused) || status != 0 {
		t.Fatalf("a markless 401 once the agent marks = %d, %v; want ErrPoolEdgeRefused in place of it", status, err)
	}
}

// A driver whose URLs need no credential places none, and records none.
func TestFakePoolMachinePlacesNoEdgeCredentialWithoutAnEdge(t *testing.T) {
	r, _ := newFakePool(t, "")
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	if recordOf(t, pool).SandboxEdge != nil {
		t.Fatal("a pool with no edge recorded a sandboxes' credential")
	}
	if _, err := readGuestFile(poolGuest(t, r, pool), bundle.SandboxEdgeCredentialFile); err == nil {
		t.Fatal("a pool with no edge was placed a sandboxes' credential")
	}
}

// The server reaches the pool's agent with a credential of its own, never the
// sandboxes': held across leases until half its life has passed, sent on every
// request, over HTTP/1.1 even to a front that offers HTTP/2.
func TestAgentClientCarriesTheServersOwnEdgeCredential(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge = true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
		t.Fatalf("EnsurePool() error = %v", err)
	}
	sandboxes := guestEdgeCredential(t, r, pool)
	// One each: the server's ingress URL and pool URL, held, and the
	// sandboxes' own.
	if got := driver.mints(); got != 3 {
		t.Fatalf("making the pool minted %d credentials, want 3", got)
	}
	// Every reconcile runs once a minute: one whose credentials are in their
	// first half-life mints none.
	for range 3 {
		if err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil); err != nil {
			t.Fatal(err)
		}
	}
	lease, err := r.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	again, err := r.AcquirePoolAgentClient(ctx, pool)
	if err != nil {
		t.Fatal(err)
	}
	if got := driver.mints(); got != 3 {
		t.Fatalf("reconciles and leases minted %d credentials in all, want the 3 held", got)
	}
	if lease.Client != again.Client {
		t.Fatal("two leases of the pool's agent built two clients, so they share no connections")
	}

	var mu sync.Mutex
	var seen []string
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Proto+" "+r.Header.Get(testEdgeHeader))
		mu.Unlock()
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	t.Cleanup(front.Close)
	for _, l := range []string{"first", "second"} {
		client := lease.Client
		if l == "second" {
			client = again.Client
		}
		held, ok := client.Transport.(edgeCredential)
		if !ok {
			t.Fatalf("the lease's transport is %T, want one that sends the edge's credential", client.Transport)
		}
		// The same client, trusting the test front.
		base, _ := front.Client().Transport.(*http.Transport)
		base.ForceAttemptHTTP2 = true
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, front.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := mustEdgeClient(t, base, front.URL, held.credential).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if held.credential.Token == sandboxes.Token {
			t.Fatal("the server reaches the pool's agent with the sandboxes' credential")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != seen[1] || !strings.HasPrefix(seen[0], "HTTP/1.1 edge-token-") {
		t.Fatalf("the front saw %q, want both requests over HTTP/1.1 with the one credential held", seen)
	}
}

// credentialedFront is a provider's edge in front of a pool agent's API that
// answers 401 to a request without its credential, before anything reaches
// the agent, and offers HTTP/2, as Archil's does (ADR 26-11-16-619 §2).
func credentialedFront(t *testing.T, backend, token string) *httptest.Server {
	t.Helper()
	target, err := url.Parse(backend)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 || r.Header.Get(testEdgeHeader) != token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	t.Cleanup(front.Close)
	return front
}

// The control-plane channel opens through an edge that answers 401 without
// its credential once the server's client carries it, and not before.
func TestTheChannelOpensThroughACredentialedEdge(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	poolPublic, poolKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, _ := serverKey.Public().(ed25519.PublicKey)
	channel, err := cpchannel.New(slog.New(slog.DiscardHandler), poolKey, serverPublic)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(cpchannel.Path("proj", "pool"), channel)
	agentAPI := httptest.NewServer(mux)
	t.Cleanup(agentAPI.Close)
	front := credentialedFront(t, agentAPI.URL, "server-token")
	base, _ := front.Client().Transport.(*http.Transport)
	base.ForceAttemptHTTP2 = true

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if conn, err := cpchannel.Dial(ctx, base, front.URL, "proj", "pool", "token", serverKey, poolPublic); err == nil {
		_ = conn.Close()
		t.Fatal("the channel opened without the edge's credential")
	} else if !strings.Contains(err.Error(), "401") {
		t.Fatalf("Dial without the edge's credential = %v, want the edge's 401", err)
	}

	client := mustEdgeClient(t, base, front.URL, machine.Credential{Header: testEdgeHeader, Token: "server-token", Expires: time.Now().Add(time.Hour)})
	conn, err := cpchannel.Dial(ctx, client.Transport, front.URL, "proj", "pool", "token", serverKey, poolPublic)
	if err != nil {
		t.Fatalf("Dial with the edge's credential: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := cpmux.Client(conn); err != nil {
		t.Fatal(err)
	}
	if err := channel.Wait(ctx); err != nil {
		t.Fatalf("Wait: %v", err)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Closing a credentialed client's idle connections reaches its transport, so
// a machine forgotten or a credential renewed leaves no connection to the edge
// idle behind it.
func TestEdgeClientClosesItsIdleConnections(t *testing.T) {
	closed := make(chan struct{}, 1)
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	front.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			select {
			case closed <- struct{}{}:
			default:
			}
		}
	}
	front.StartTLS()
	t.Cleanup(front.Close)
	base, _ := front.Client().Transport.(*http.Transport)
	client := mustEdgeClient(t, base, front.URL, machine.Credential{Header: testEdgeHeader, Token: "t", Expires: time.Now().Add(time.Hour)})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	client.CloseIdleConnections()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the edge's idle connection was left open")
	}
}

func mustEdgeClient(t *testing.T, base *http.Transport, url string, credential machine.Credential) *http.Client {
	t.Helper()
	client, err := edgeHTTPClient(base, machine.Endpoint{URL: url, Credential: &credential}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// The server's credential goes to the edge's own host alone: a redirect to
// another host, which the client follows, arrives without it.
func TestEdgeClientSendsItsCredentialToItsHostAlone(t *testing.T) {
	elsewhere := make(chan string, 1)
	other := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		elsewhere <- r.Header.Get(testEdgeHeader)
	}))
	t.Cleanup(other.Close)
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(testEdgeHeader) != "server-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		// Another port is another host.
		http.Redirect(w, r, other.URL, http.StatusFound)
	}))
	t.Cleanup(edge.Close)
	base, _ := edge.Client().Transport.(*http.Transport)
	client := mustEdgeClient(t, base, edge.URL, machine.Credential{Header: testEdgeHeader, Token: "server-token", Expires: time.Now().Add(time.Hour)})
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edge.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := <-elsewhere; got != "" {
		t.Fatalf("a redirect to another host carried the edge's credential %q", got)
	}

	// Nor in the clear to the same host.
	plain := edgeCredential{scheme: "https", host: "edge.example", credential: machine.Credential{Header: testEdgeHeader, Token: "server-token"}, next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if got := r.Header.Get(testEdgeHeader); got != "" {
			t.Errorf("a plain http request to the edge's host carried the credential %q", got)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Request: r}, nil
	})}
	plainReq, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://edge.example/", nil)
	if err != nil {
		t.Fatal(err)
	}
	plainResp, err := plain.RoundTrip(plainReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = plainResp.Body.Close()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestASignedURLsCredentialIsHeldAndSendsNoHeader(t *testing.T) {
	// A driver whose URL itself carries the token (a signed URL) gives a
	// credential with no header: the token as the URL holds it, so it can be
	// kept out of logs, and its expiry, for renewal (disco-vm ADR
	// 26-12-04-945 §1).
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "signed" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if len(r.Header.Values(testEdgeHeader)) != 0 {
			http.Error(w, "a header was sent", http.StatusBadRequest)
		}
	}))
	t.Cleanup(edge.Close)
	endpoint := machine.Endpoint{URL: edge.URL + "/?token=signed", Credential: &machine.Credential{Token: "signed", Expires: time.Now().Add(time.Hour)}}
	if err := heldCredential(endpoint, time.Now()); err != nil {
		t.Errorf("heldCredential(signed URL) = %v, want it held until it expires", err)
	}
	base, _ := edge.Client().Transport.(*http.Transport)
	client := mustEdgeClient(t, base, endpoint.URL, *endpoint.Credential)
	// Its callers address the stand-in, and the client sends it to the URL
	// (ADR 26-12-10-098 §2).
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edgeStandIn+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("a request to a signed URL failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("a request to a signed URL answered %s, want 200", resp.Status)
	}
}

// A credential in its URL is sent by addressing the URL, and the URL never
// leaves the client's transport: its callers address the stand-in, and an
// error names the stand-in, never the token. A 403 the agent did not mark is
// the edge refusing it, as a 401 is (ADR 26-12-10-098 §2).
func TestEdgeClientSendsACredentialInItsURLFromBehindAStandIn(t *testing.T) {
	const token = "s1gned"
	status := http.StatusOK
	seen := make(chan *http.Request, 4)
	edge := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r
		w.WriteHeader(status)
	}))
	t.Cleanup(edge.Close)
	endpoint := machine.Endpoint{URL: edge.URL + "/p/?token=" + token, Credential: &machine.Credential{Token: token, Expires: time.Now().Add(time.Hour)}}
	base, _ := edge.Client().Transport.(*http.Transport)
	var refused atomic.Bool
	client, err := edgeHTTPClient(base, endpoint, &refused, nil)
	if err != nil {
		t.Fatal(err)
	}
	// get is one request's status, 0 for none, and error.
	get := func() (int, error) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edgeStandIn+"/healthz?x=1", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}

	if code, err := get(); err != nil || code != http.StatusOK {
		t.Fatalf("a request to the stand-in = %d, %v; want it answered at the URL", code, err)
	}
	got := <-seen
	if got.URL.Path != "/p/healthz" || got.URL.Query().Get("token") != token || got.URL.Query().Get("x") != "1" {
		t.Fatalf("the edge saw %s, want the URL's path and query before the request's", got.URL)
	}
	for name := range got.Header {
		if strings.Contains(strings.Join(got.Header[name], ""), token) {
			t.Fatalf("the edge saw the token in header %s, want it in the URL alone", name)
		}
	}
	if refused.Load() {
		t.Fatal("an answered request flagged the credential")
	}

	status = http.StatusForbidden
	if code, err := get(); err != nil || code != http.StatusForbidden || !refused.Load() {
		t.Fatalf("a markless 403 = %d, %v, flagged %v; want it passed on and the credential flagged", code, err, refused.Load())
	}
	<-seen

	edge.Close()
	_, err = get()
	if err == nil {
		t.Fatal("a request to a closed edge succeeded")
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), edge.URL) || !strings.Contains(err.Error(), "pool-machine.invalid") {
		t.Fatalf("a failed request's error = %v, want the stand-in named and neither the URL nor its token", err)
	}
}

// A credential in its URL is held for the server's own calls, behind the
// stand-in, and never placed: not in the pool's bootstrap, nor for its
// sandboxes (ADR 26-12-10-098 §§2–3). The refusal names neither the URL nor
// the token.
func TestFakePoolMachineNeverPlacesACredentialInItsURL(t *testing.T) {
	r, driver := newFakePool(t, "")
	driver.edge, driver.inURL = true, true
	ctx := context.Background()
	pool := &model.Pool{ID: "pool_0123456789abcdef", ProjectID: "project-1"}
	t.Cleanup(func() { _ = r.RemovePool(context.Background(), nil, nil, pool) })
	err := r.EnsurePool(ctx, nil, nil, pool, newTestMaker(), nil)
	if err == nil || !strings.Contains(err.Error(), "never places") {
		t.Fatalf("EnsurePool() = %v, want the placement refused for a credential in its URL", err)
	}
	if strings.Contains(err.Error(), "edge-token") {
		t.Fatalf("EnsurePool() = %v, which names a token", err)
	}
	for _, bootstrap := range driver.applied {
		if strings.Contains(string(mustJSON(t, bootstrap)), "edge-token") {
			t.Fatal("a bootstrap holds a token")
		}
	}

	inst, err := r.host.(*poolMachine).instance(ctx, pool)
	if err != nil {
		t.Fatalf("no machine named for the pool: %v", err)
	}
	endpoint, client, err := r.host.(*poolMachine).endpoints.endpoint(ctx, r.engine, inst, machine.URLIngress)
	if err != nil {
		t.Fatalf("the server's own credential in its URL was not held: %v", err)
	}
	if endpoint.URL != edgeStandIn || client == nil {
		t.Fatalf("the server's callers were handed %q, want the stand-in %q", endpoint.URL, edgeStandIn)
	}
}

// A signed URL's token in its hostname is in what net names when that host
// fails to resolve: the error names the stand-in instead, and a host that no
// longer resolves is the edge refusing the credential, since a revoked token
// names no host (disco-vm ADR 26-12-04-945 §4).
func TestEdgeClientHidesATokenInItsHostname(t *testing.T) {
	const token = "s1gned"
	endpoint := machine.Endpoint{URL: "https://8080-" + token + ".invalid", Credential: &machine.Credential{Token: token, Expires: time.Now().Add(time.Hour)}}
	var refused atomic.Bool
	// No proxy from the environment, which would answer for any host.
	client, err := edgeHTTPClient(&http.Transport{}, endpoint, &refused, nil)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, edgeStandIn+"/healthz", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("a request to a host that does not resolve succeeded")
	}
	if strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "pool-machine.invalid") {
		t.Fatalf("error = %v, want the stand-in named and no token", err)
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("error = %v, want the lookup's failure still in its chain", err)
	}
	if !refused.Load() {
		t.Fatal("a host that no longer resolves did not flag the credential")
	}
}
