package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A rejection is judged against the secret as it was read, and the renewal it
// forces reads the row again under the singleflight. A person saving a new
// login between those two reads has replaced the value that was refused: the
// forced renewal must not spend the new login's refresh token on a refusal it
// never drew, nor be remembered against the old value (ADR 26-11-11-539 §2).
// Nothing is learned, and the new login's own first refusal is judged afresh.
func TestAForcedRenewalOfAValueReplacedSinceItWasRefusedRenewsNothing(t *testing.T) {
	ctx := context.Background()
	svc, st := newInternalFixture(t)

	var minted atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		minted.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "rotated", "refresh_token": "refresh-rotated",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)

	value := func(access, refresh string) []byte {
		t.Helper()
		//nolint:gosec // Test marshals a secret value before store encryption.
		b, err := json.Marshal(model.SecretValue{
			Token: access, RefreshToken: refresh, TokenURL: endpoint.URL, ClientID: "client-1",
			AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: value("old-access", "old-refresh"),
	}
	if err := st.CreateSecret(ctx, sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	refused, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}

	// The new login is saved after the refusal was read and before its
	// renewal runs.
	replacement, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	replacement.EncryptedValue = value("new-access", "new-refresh")
	if err := st.UpdateSecret(ctx, replacement); err != nil {
		t.Fatalf("replace value: %v", err)
	}
	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ValueGeneration() == refused.ValueGeneration() {
		t.Fatalf("generation = %q after a replacement, want it moved", stored.ValueGeneration())
	}

	if got := svc.forceRenew(ctx, refused, ""); got != renewalUnavailable {
		t.Fatalf("forceRenew = %v, want renewalUnavailable: the refused value has been replaced", got)
	}
	if n := minted.Load(); n != 0 {
		t.Fatalf("renewals = %d, want none: the new login's refresh token was spent on the old one's refusal", n)
	}
	if svc.renewedRecently(stored) {
		t.Fatal("the new login is remembered as renewed, but no renewal was spent on it")
	}
}

// Retry-After is seconds or an HTTP date (RFC 9110 §10.2.3), and the backoff
// never waits past its cap whatever the endpoint asks.
func TestRetryAfterReadsSecondsAndDates(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for header, want := range map[string]time.Duration{
		"":                              0,
		"60":                            time.Minute,
		" 30 ":                          30 * time.Second,
		"0":                             0,
		"-5":                            0,
		"3600":                          renewalBackoffMax,
		"99999999999999999999":          renewalBackoffMax,
		"Tue, 01 Dec 2026 12:02:00 GMT": 2 * time.Minute,
		"Tue, 01 Dec 2026 11:00:00 GMT": 0,
		"Tue, 01 Dec 2026 18:00:00 GMT": renewalBackoffMax,
		"soon":                          0,
	} {
		if got := retryAfter(header, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", header, got, want)
		}
	}
}

// A renewal that got no verdict backs its value off from a short floor,
// doubling with each further failure up to a cap, unless the endpoint named a
// wait. The backoff is per value: a value replaced since is renewed at once
// (ADR 26-12-01-840 §2).
func TestARenewalBackoffGrowsPerValueAndIsCapped(t *testing.T) {
	svc := &Service{}
	now := time.Now()

	waits := []time.Duration{}
	for range 8 {
		waits = append(waits, svc.backOff("sec-1", "gen-1", 0, now))
	}
	want := []time.Duration{
		5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second,
		80 * time.Second, 160 * time.Second, renewalBackoffMax, renewalBackoffMax,
	}
	for i := range want {
		if waits[i] != want[i] {
			t.Fatalf("backoff waits = %v, want %v", waits, want)
		}
	}
	if !svc.backingOff("sec-1", "gen-1", now.Add(renewalBackoffMax-time.Second)) {
		t.Fatal("not backing off inside the wait")
	}
	if svc.backingOff("sec-1", "gen-1", now.Add(renewalBackoffMax)) {
		t.Fatal("still backing off once the wait has passed")
	}
	if svc.backingOff("sec-1", "gen-2", now) {
		t.Fatal("a replaced value is held to the backoff of the one it replaced")
	}

	if got := svc.backOff("sec-2", "gen-1", 42*time.Second, now); got != 42*time.Second {
		t.Fatalf("backoff with Retry-After 42s = %v, want 42s", got)
	}
	if got := svc.backOff("sec-3", "gen-1", time.Hour, now); got != renewalBackoffMax {
		t.Fatalf("backoff with Retry-After 1h = %v, want the cap %v", got, renewalBackoffMax)
	}
	if got := svc.backOff("sec-1", "gen-2", 0, now); got != renewalBackoffFloor {
		t.Fatalf("first backoff of a replaced value = %v, want the floor", got)
	}

	svc.clearBackoff("sec-2")
	if svc.backingOff("sec-2", "gen-1", now) {
		t.Fatal("still backing off after a successful renewal cleared it")
	}
}

// Once a backoff has passed, the next resolve renews again, and its success
// ends the backoff: the boxes held meanwhile work on their next request.
func TestARenewalIsTriedAgainOnceItsBackoffPasses(t *testing.T) {
	ctx := context.Background()
	svc, st := newInternalFixture(t)

	var calls atomic.Int32
	var up atomic.Bool
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if !up.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "renewed", "refresh_token": "refresh-renewed",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)

	//nolint:gosec // Test marshals a secret value before store encryption.
	encrypted, err := json.Marshal(model.SecretValue{
		Token: "expired", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(-time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: encrypted,
	}
	if err := st.CreateSecret(ctx, sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	fresh := func() (*model.SecretValue, error) {
		t.Helper()
		stored, err := st.GetSecret(ctx, "project-1", sec.ID)
		if err != nil {
			t.Fatal(err)
		}
		val, err := st.OpenSecretValue(ctx, stored)
		if err != nil {
			t.Fatal(err)
		}
		return svc.ensureFresh(ctx, stored, val, "")
	}

	if _, err := fresh(); err == nil {
		t.Fatal("ensureFresh served an expired token whose renewal got no verdict")
	}
	up.Store(true)
	if _, err := fresh(); !errors.Is(err, errRenewalBackingOff) {
		t.Fatalf("ensureFresh inside the backoff = %v, want it backing off", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d inside the backoff, want 1", n)
	}

	// The backoff passes.
	svc.renewalsMu.Lock()
	b := svc.backoffs[sec.ID]
	b.until = time.Now().Add(-time.Second)
	svc.backoffs[sec.ID] = b
	svc.renewalsMu.Unlock()

	val, err := fresh()
	if err != nil || val.Token != "renewed" {
		t.Fatalf("ensureFresh after the backoff = %#v, %v; want the renewed token", val, err)
	}
	if svc.backingOff(sec.ID, sec.ValueGeneration(), time.Now()) {
		t.Fatal("a successful renewal left the backoff standing")
	}
}

// newInternalFixture is a service over an empty in-memory database holding
// project-1.
func newInternalFixture(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	if err := db.Write.WithContext(ctx).Create(&model.Project{
		ID: "project-1", OwnerUserID: "user-1", Name: "Project",
	}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	st := store.New(db.Write, db.Read)
	return NewService(st, testMember(t, db.Write), sandbox.EndpointPolicy{}), st
}

// A renewal its caller abandoned (the box's request canceled, the pool's
// resolve timing out first) is not abandoned itself: the caller stops waiting
// at once, and the renewal carries on detached. The caller's going away says
// nothing about the endpoint, so it starts no backoff; only the endpoint's own
// answer, when it comes, does.
func TestARenewalItsCallerAbandonedStartsNoBackoff(t *testing.T) {
	svc, st := newInternalFixture(t)
	release := make(chan struct{})
	var released sync.Once
	releaseEndpoint := func() { released.Do(func() { close(release) }) }
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	// Cleanups run last first: the handler is released before Close waits on
	// it, so a failure before the release below fails rather than hangs.
	t.Cleanup(endpoint.Close)
	t.Cleanup(releaseEndpoint)

	//nolint:gosec // Test marshals a secret value before store encryption.
	encrypted, err := json.Marshal(model.SecretValue{
		Token: "expired", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(-time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: encrypted,
	}
	if err := st.CreateSecret(context.Background(), sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	val, err := st.OpenSecretValue(context.Background(), sec)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := svc.ensureFresh(ctx, sec, val, ""); err == nil {
		t.Fatal("ensureFresh served an expired token whose renewal never finished")
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("ensureFresh waited %v for a renewal its caller gave up on", waited)
	}
	if svc.backingOff(sec.ID, sec.ValueGeneration(), time.Now()) {
		t.Fatal("a renewal its caller abandoned started a backoff")
	}

	// The endpoint answers the renewal still in flight, without a verdict:
	// that, not the caller leaving, backs the secret off.
	releaseEndpoint()
	_, _, _ = svc.renewing.Do(sec.ID, func() (any, error) { return nil, nil }) // waits for the one in flight
	if !svc.backingOff(sec.ID, sec.ValueGeneration(), time.Now()) {
		t.Fatal("the endpoint's own 503 to the detached renewal started no backoff")
	}
}

// A refresh the endpoint read and never answered may have rotated the pair:
// it is told apart from one that never reached the endpoint, so it can be
// logged as possibly having spent the refresh token.
func TestARefreshSentAndUnansweredIsMarkedPossiblySpent(t *testing.T) {
	hangUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(hangUp.Close)
	val := &model.SecretValue{RefreshToken: "refresh", TokenURL: hangUp.URL, ClientID: "client-1"}
	if _, err := refreshOAuthToken(context.Background(), tokenHTTPClient, val); !errors.As(err, new(unheardRenewal)) {
		t.Fatalf("refresh the endpoint hung up on = %v, want it marked possibly spent", err)
	}

	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Read to the end, so the server notices the client hanging up.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(slow.Close)
	val.TokenURL = slow.URL
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := refreshOAuthToken(ctx, tokenHTTPClient, val); !errors.As(err, new(unheardRenewal)) {
		t.Fatalf("refresh timed out after it was sent = %v, want it marked possibly spent", err)
	}

	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>renewed</html>"))
	}))
	t.Cleanup(garbled.Close)
	val.TokenURL = garbled.URL
	if _, err := refreshOAuthToken(context.Background(), tokenHTTPClient, val); !errors.As(err, new(unheardRenewal)) {
		t.Fatalf("refresh answered 200 with no usable pair = %v, want it marked possibly spent", err)
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	val.TokenURL = closed.URL
	closed.Close()
	_, err := refreshOAuthToken(context.Background(), tokenHTTPClient, val)
	if err == nil || errors.As(err, new(unheardRenewal)) {
		t.Fatalf("refresh that never reached the endpoint = %v, want an error not marked possibly spent", err)
	}
}

// A renewal that got no answer is logged without its token URL: the
// transport's error names the whole URL, query included.
func TestARenewalErrorIsLoggedWithoutItsURL(t *testing.T) {
	err := fmt.Errorf("oauth refresh request: %w", &url.Error{
		Op: "Post", URL: "https://auth.example.com/token?key=hush", Err: context.DeadlineExceeded,
	})
	got := withoutURL(err).Error()
	if strings.Contains(got, "hush") || strings.Contains(got, "auth.example.com") {
		t.Fatalf("logged error = %q, want it without the token URL", got)
	}
	if !errors.Is(withoutURL(err), context.DeadlineExceeded) {
		t.Fatalf("logged error = %q, want the transport's cause kept", got)
	}
}

func TestARenewalItsCallerAbandonedStoresTheRotatedPair(t *testing.T) {
	svc, st := newInternalFixture(t)
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// The endpoint has rotated the pair; its answer arrives after the
		// caller has given up.
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "rotated", "refresh_token": "refresh-rotated",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)

	//nolint:gosec // Test marshals a secret value before store encryption.
	encrypted, err := json.Marshal(model.SecretValue{
		Token: "expiring", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: encrypted,
	}
	if err := st.CreateSecret(context.Background(), sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	val, err := st.OpenSecretValue(context.Background(), sec)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _ = svc.ensureFresh(ctx, sec, val, "")

	var stored *model.SecretValue
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		row, err := st.GetSecret(context.Background(), "project-1", sec.ID)
		if err != nil {
			t.Fatal(err)
		}
		if stored, err = st.OpenSecretValue(context.Background(), row); err != nil {
			t.Fatal(err)
		}
		if stored.RefreshToken == "refresh-rotated" {
			break
		}
	}
	if stored.RefreshToken != "refresh-rotated" {
		t.Fatalf("stored refresh token = %q after the endpoint rotated it, want %q", stored.RefreshToken, "refresh-rotated")
	}
}

// Stopping the service waits for a renewal in flight rather than canceling
// it: a refresh already sent has spent the stored refresh token, and only
// finishing it stores the pair that replaced it. Once stopped, no renewal
// starts.
func TestStopWaitsForARenewalInFlightAndStartsNoMore(t *testing.T) {
	svc, st := newInternalFixture(t)
	release := make(chan struct{})
	var released sync.Once
	releaseEndpoint := func() { released.Do(func() { close(release) }) }
	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "rotated", "refresh_token": "refresh-rotated",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)
	t.Cleanup(releaseEndpoint)

	//nolint:gosec // Test marshals a secret value before store encryption.
	encrypted, err := json.Marshal(model.SecretValue{
		Token: "expiring", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: encrypted,
	}
	if err := st.CreateSecret(context.Background(), sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	val, err := st.OpenSecretValue(context.Background(), sec)
	if err != nil {
		t.Fatal(err)
	}

	// A caller starts a renewal and leaves; the refresh is sent.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _, _ = svc.ensureFresh(ctx, sec, val, "") }()
	for deadline := time.Now().Add(5 * time.Second); calls.Load() == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the renewal never reached the endpoint")
		}
	}
	cancel()

	short, cancelShort := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelShort()
	if err := svc.Stop(short); err == nil {
		t.Fatal("Stop returned while a renewal was still in flight")
	}
	releaseEndpoint()
	if err := svc.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after the renewal finished: %v", err)
	}
	row, err := st.GetSecret(context.Background(), "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := st.OpenSecretValue(context.Background(), row)
	if err != nil {
		t.Fatal(err)
	}
	if stored.RefreshToken != "refresh-rotated" {
		t.Fatalf("stored refresh token after Stop = %q, want the rotated one", stored.RefreshToken)
	}

	// Stopped: a renewal that would be due starts nothing. The finished call
	// may still be registered: Stop returns once the renewal's work is done,
	// before the singleflight drops its key, and a renew in that window joins
	// the finished call instead of starting one.
	svc.renewing.Forget(row.ID)
	if _, _, err := svc.renew(context.Background(), row, renewalAsk{}); !errors.Is(err, errStopped) {
		t.Fatalf("renewal after Stop = %v, want it refused", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", n)
	}
}

// testMember is the service's server among those sharing db: alone, as one
// test's server always is.
func testMember(t *testing.T, db *gorm.DB) *cluster.Member {
	t.Helper()
	member, err := cluster.Join(context.Background(), db, cluster.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	t.Cleanup(member.Leave)
	return member
}

// Two servers sharing a database that both renew one OAuth secret at once
// spend its refresh token once between them: the second waits for the first's
// renewal lease, re-reads the secret, and finds the pair the first stored. Each
// server has its own singleflight, so only the lease keeps them apart (#2006).
func TestTwoServersRenewingOneSecretSpendItsRefreshTokenOnce(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.ToSlash(filepath.Join(dir, "discobox.db"))})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	if err := db.Write.WithContext(ctx).Create(&model.Project{
		ID: "project-1", OwnerUserID: "user-1", Name: "Project",
	}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	server := func(id string) *Service {
		member, err := cluster.Join(ctx, db.Write, cluster.Options{ID: id})
		if err != nil {
			t.Fatalf("join: %v", err)
		}
		t.Cleanup(member.Leave)
		return NewService(store.New(db.Write, db.Read), member, sandbox.EndpointPolicy{})
	}
	a, b := server("a"), server("b")
	st := store.New(db.Write, db.Read)

	var calls atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		time.Sleep(300 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "rotated", "refresh_token": "refresh-rotated",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)

	//nolint:gosec // Test marshals a secret value before store encryption.
	encrypted, err := json.Marshal(model.SecretValue{
		Token: "expired", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(-time.Hour).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: encrypted,
	}
	if err := st.CreateSecret(ctx, sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}

	var wg sync.WaitGroup
	tokens := make([]string, 2)
	for i, svc := range []*Service{a, b} {
		wg.Go(func() {
			stored, err := st.GetSecret(ctx, "project-1", sec.ID)
			if err != nil {
				t.Error(err)
				return
			}
			val, err := st.OpenSecretValue(ctx, stored)
			if err != nil {
				t.Error(err)
				return
			}
			fresh, err := svc.ensureFresh(ctx, stored, val, "")
			if err != nil {
				t.Errorf("server %d: %v", i, err)
				return
			}
			tokens[i] = fresh.Token
		})
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint called %d times by two servers renewing one secret, want 1", n)
	}
	if tokens[0] != "rotated" || tokens[1] != "rotated" {
		t.Fatalf("the servers got %q, want both the rotated token", tokens)
	}
}

// A server whose renewal lease is lost while it reads the secret spends
// nothing: the server that took the lease renews it, and a second refresh
// would spend a rotating refresh token twice.
func TestARenewalWhoseLeaseIsLostSpendsNoRefreshToken(t *testing.T) {
	ctx := context.Background()
	svc, st := newInternalFixture(t)

	var minted atomic.Int32
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		minted.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "rotated", "refresh_token": "refresh-rotated",
			"expires_in": 3600, "token_type": "Bearer",
		})
	}))
	t.Cleanup(endpoint.Close)
	//nolint:gosec // Test marshals a secret value before store encryption.
	value, err := json.Marshal(model.SecretValue{
		Token: "access", RefreshToken: "refresh", TokenURL: endpoint.URL, ClientID: "client-1",
		AccessTokenExpiresAt: time.Now().Add(-time.Minute).UnixMilli(),
	})
	if err != nil {
		t.Fatal(err)
	}
	sec := &model.Secret{
		ProjectID: "project-1", Name: "claude", Type: model.SecretTypeOAuth,
		Routes:        []model.SecretRoute{{Hosts: []string{"*"}}},
		MaxBindingTTL: 3600, EncryptedValue: value,
	}
	if err := st.CreateSecret(ctx, sec); err != nil {
		t.Fatalf("create secret: %v", err)
	}

	lost := make(chan struct{})
	close(lost)
	if _, err := svc.renewLocked(ctx, "project-1", sec.ID, renewalAsk{}, lost); !errors.Is(err, errRenewalLeaseLost) {
		t.Fatalf("renewLocked with its lease lost = %v, want errRenewalLeaseLost", err)
	}
	if n := minted.Load(); n != 0 {
		t.Fatalf("refreshes = %d, want none once the lease is lost", n)
	}
}
