package proxy

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discobox-ai/discobox/proxy/internal/secrets"
)

// A sentinel in the query string of a request the binding allows is swapped
// for the value, as one in a header is: a route without a body block allows
// a credential in the headers and query (secretroute), and an API that takes
// its key as `?key=` must get the value, not the sentinel. The proxy runs
// with the secrets settings the pool agent gives it, DefaultConfig's.
func TestHTTPProxySwapsASentinelInTheQueryString(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "dbxtest_SENTINEL000000000000000000000000000000"
	const value = "dbxtest_REALVALUE00000000000000000000000000000"

	var gotQuery, gotHeader string
	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Get("k")
		gotHeader = r.Header.Get("X-Dbx-Test")
		_, _ = io.WriteString(w, "ok")
	})
	defer origin.Close()

	_, client := startSecretProxy(ctx, t, sentinel, stubResolver{value: value}, func(cfg *Config) {
		clients := cfg.Secrets.Clients
		cfg.Secrets = DefaultConfig().Secrets
		cfg.Secrets.Clients = clients
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/get?k="+url.QueryEscape(sentinel), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Dbx-Test", sentinel)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if gotHeader != value {
		t.Fatalf("upstream header = %q, want the swapped value", gotHeader)
	}
	if gotQuery != value {
		t.Fatalf("upstream query k = %q, want the swapped value %q", gotQuery, value)
	}
}

// A sentinel in the query string is judged as one in a header is, and refused
// before anything is resolved, never reaching the upstream: off the binding's
// routes, and, on them, in a parameter an upstream could read otherwise than
// the proxy (a semicolon some servers split on, a bad escape), as a form body
// is refused, or in a parameter's name, which is never swapped.
func TestHTTPProxyRefusesASentinelInTheQuery(t *testing.T) {
	const sentinel = "dbxtest_SENTINEL000000000000000000000000000000"
	const offRoute = "this credential has no route to GET 127.0.0.1/get"

	for _, tc := range []struct {
		name, query, deny, reason string
	}{
		{name: "off the route", query: "k=" + url.QueryEscape(sentinel), deny: offRoute, reason: offRoute},
		{name: "split by a semicolon", query: "x=1;k=" + sentinel, reason: secrets.ErrQueryNotReadable.Error()},
		{name: "beside a bad escape", query: "k=" + sentinel + "%zz", reason: secrets.ErrQueryNotReadable.Error()},
		{name: "as a bare parameter", query: "a=1&" + sentinel, reason: secrets.ErrQueryNameSentinel.Error()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var reached atomic.Bool
			origin := newOrigin(func(w http.ResponseWriter, _ *http.Request) {
				reached.Store(true)
				_, _ = io.WriteString(w, "ok")
			})
			defer origin.Close()

			var resolved atomic.Int64
			_, client := startSecretProxy(ctx, t, sentinel, stubResolver{value: "dbxtest_REALVALUE", deny: tc.deny, resolved: &resolved})

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.URL+"/get?"+tc.query, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("client.Do() error = %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()

			if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), tc.reason) {
				t.Fatalf("status = %d, body = %q, want a 403 naming %q", resp.StatusCode, body, tc.reason)
			}
			if reached.Load() {
				t.Fatal("the refused request reached the upstream")
			}
			if n := resolved.Load(); n != 0 {
				t.Fatalf("resolved %d sentinels for a refused request, want none", n)
			}
		})
	}
}

// The answer to a query swap is the credential's exchange, as a body swap's
// is: an upstream repeats its URL, the swapped value with it, in a redirect's
// Location, a Link header or a body. So its audit row keeps the URL the
// sandbox sent, every response header value but the framing ones redacted, and
// no spooled response body.
func TestHTTPProxyKeepsAQuerySwapsAnswerOutOfTheTrail(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "dbxtest_SENTINEL000000000000000000000000000000"
	const value = "dbxtest_REALVALUE00000000000000000000000000000"

	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", r.URL.String())
		w.Header().Set("Link", "<"+r.URL.String()+">; rel=next")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"next":"`+r.URL.String()+`"}`)
	})
	defer origin.Close()

	var dsn string
	_, client := startSecretProxy(ctx, t, sentinel, stubResolver{value: value}, func(cfg *Config) {
		cfg.Recording.BodyDir = filepath.Join(filepath.Dir(cfg.DatabaseDSN), "bodies")
		dsn = cfg.DatabaseDSN
	})

	sent := origin.URL + "/list?k=" + sentinel
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sent, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do() error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), value) {
		t.Fatalf("status = %d, body = %q, want the upstream's echo of the swapped value", resp.StatusCode, body)
	}

	row := waitForHTTPExchange(t, dsn, "client_id = ? AND url = ?", "sandbox-1", sent)
	if row.ResponseBodyFile != "" || row.ResponseBodyFormat != "" {
		t.Fatalf("the answer to a query swap was spooled: %q/%q", row.ResponseBodyFormat, row.ResponseBodyFile)
	}
	if strings.Contains(row.ResponseHeaders, value) || !strings.Contains(row.ResponseHeaders, "application/json") {
		t.Fatalf("the audit kept %s, want every response header value redacted but the framing ones", row.ResponseHeaders)
	}
}
