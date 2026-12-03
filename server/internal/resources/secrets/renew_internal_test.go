package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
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
	return NewService(st), st
}

// A renewal its caller abandoned (the box's request canceled, the pool's
// resolve timing out first) never heard from the endpoint: it starts no
// backoff, which would hold every other box on the secret off for an endpoint
// that may be fine.
func TestARenewalItsCallerAbandonedStartsNoBackoff(t *testing.T) {
	svc, st := newInternalFixture(t)
	release := make(chan struct{})
	endpoint := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	// Cleanups run last first: the handler is released before Close waits on it.
	t.Cleanup(endpoint.Close)
	t.Cleanup(func() { close(release) })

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
	if _, err := svc.ensureFresh(ctx, sec, val, ""); err == nil {
		t.Fatal("ensureFresh served an expired token whose renewal never finished")
	}
	if svc.backingOff(sec.ID, sec.ValueGeneration(), time.Now()) {
		t.Fatal("a renewal its caller abandoned started a backoff")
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
