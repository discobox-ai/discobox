package secrets_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
)

// captureRenewalLog swaps the default logger for one writing JSON lines, and
// returns the records whose message names an OAuth renewal.
func captureRenewalLog(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			var rec map[string]any
			if json.Unmarshal([]byte(line), &rec) == nil && strings.Contains(strings.ToLower(rec["msg"].(string)), "renewal") {
				out = append(out, rec)
			}
		}
		return out
	}
}

// renewalLogFixture stores an OAuth login due for renewal against tokenURL,
// held by box sb-1 under SENTINEL-OC.
func renewalLogFixture(t *testing.T, tokenURL string) (*resourcesecrets.Service, *model.Secret) {
	t.Helper()
	svc, st := newResolveFixture(t)
	//nolint:gosec // Test literals, not real credentials.
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "at-old",
		RefreshToken:         "rt-old",
		TokenURL:             tokenURL,
		ClientID:             "client-x",
		AccessTokenExpiresAt: time.Now().UTC().Add(time.Minute).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-OC")
	return svc, sec
}

// oneRenewalLine is the single renewal line logged, checked for what every
// line carries and for carrying no token.
func oneRenewalLine(t *testing.T, recs []map[string]any, sec *model.Secret, trigger string) map[string]any {
	t.Helper()
	if len(recs) != 1 {
		t.Fatalf("renewal log lines = %d (%v), want exactly one per refresh attempt", len(recs), recs)
	}
	rec := recs[0]
	for key, want := range map[string]any{
		"secretId":         sec.ID,
		"secretName":       "claude",
		"trigger":          trigger,
		"sandboxId":        "sb-1",
		"generationBefore": sec.ValueGeneration(),
	} {
		if rec[key] != want {
			t.Errorf("renewal line %s = %v, want %v: %v", key, rec[key], want, rec)
		}
	}
	for _, key := range []string{"durationMs", "revisionBefore"} {
		if _, ok := rec[key]; !ok {
			t.Errorf("renewal line has no %q: %v", key, rec)
		}
	}
	line, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal renewal line: %v", err)
	}
	if bytes.Contains(line, []byte("rt-")) || bytes.Contains(line, []byte("at-")) || bytes.Contains(line, []byte("provider-private-diagnostic")) {
		t.Errorf("renewal line carries a token value: %s", line)
	}
	return rec
}

// Every upstream refresh leaves one line saying how it ended: a successful
// one, a refused one, one that got no verdict, and one whose answer was never
// read alike. Without the first and the last, a login that dies leaves no
// trace of the renewal that killed it (#2007).
func TestEveryOAuthRefreshAttemptLogsItsOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		handler func(cancel context.CancelFunc) http.HandlerFunc
		closed  bool // the endpoint is gone before the refresh
		outcome string
		level   string
		attrs   map[string]any
	}{
		"rotated": {
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new","expires_in":28800}`))
				}
			},
			outcome: "rotated",
			level:   "INFO",
			attrs:   map[string]any{"refreshTokenRotated": true, "stored": true},
		},
		"refused": {
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, `{"error":"invalid_grant","error_description":"provider-private-diagnostic"}`, http.StatusBadRequest)
				}
			},
			outcome: "refused",
			level:   "WARN",
			attrs:   map[string]any{"status": float64(http.StatusBadRequest)},
		},
		"no verdict": {
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "busy", http.StatusServiceUnavailable)
				}
			},
			outcome: "no-verdict",
			level:   "WARN",
			attrs:   map[string]any{"status": float64(http.StatusServiceUnavailable)},
		},
		"never sent": {
			// Nothing reached the endpoint, so nothing was spent.
			closed:  true,
			outcome: "no-verdict",
			level:   "WARN",
			attrs:   map[string]any{"callerGone": false},
		},
		"caller stops waiting": {
			// The endpoint processes the refresh, rotating the pair, but the
			// resolve gives up before the service stores the pair.
			handler: func(cancel context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					cancel()
					time.Sleep(100 * time.Millisecond)
					_, _ = w.Write([]byte(`{"access_token":"at-new","refresh_token":"rt-new","expires_in":28800}`))
				}
			},
			outcome: "rotated",
			level:   "INFO",
			attrs:   map[string]any{"stored": true},
		},
		"granted unusably": {
			// A 2xx spends the refresh token; one that is not a token loses
			// the pair it should have carried.
			handler: func(context.CancelFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, _ *http.Request) {
					_, _ = w.Write([]byte(`<html>maintenance</html>`))
				}
			},
			outcome: "unknown",
			level:   "WARN",
			attrs:   map[string]any{"callerGone": false},
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureRenewalLog(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var handler http.HandlerFunc
			if tc.handler != nil {
				handler = tc.handler(cancel)
			}
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			if tc.closed {
				srv.Close()
			}
			svc, sec := renewalLogFixture(t, srv.URL)

			_, _ = svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-OC", "api.anthropic.com")

			stopCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			if err := svc.Stop(stopCtx); err != nil {
				t.Fatalf("wait for renewal to finish: %v", err)
			}

			rec := oneRenewalLine(t, logs(), sec, "expiring")
			if rec["outcome"] != tc.outcome || rec["level"] != tc.level {
				t.Fatalf("renewal logged level=%v outcome=%v, want level=%s outcome=%s: %v", rec["level"], rec["outcome"], tc.level, tc.outcome, rec)
			}
			for key, want := range tc.attrs {
				if rec[key] != want {
					t.Errorf("renewal line %s = %v, want %v: %v", key, rec[key], want, rec)
				}
			}
		})
	}
}

// A renewal forced by a box's report that a credential was refused logs as
// that: triggered by the rejection, for the box that reported it.
func TestRejectionRenewalLogsItsTrigger(t *testing.T) {
	logs := captureRenewalLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)
	svc, sec := renewalLogFixture(t, srv.URL)

	if err := svc.RecordSandboxSecretRejection(context.Background(), "pool-1", "sb-1", "SENTINEL-OC", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, sec.ValueGeneration()); err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	rec := oneRenewalLine(t, logs(), sec, "rejected")
	if rec["outcome"] != "refused" || rec["status"] != float64(http.StatusBadRequest) {
		t.Fatalf("renewal line = %v, want a refusal with HTTP status 400", rec)
	}
}
