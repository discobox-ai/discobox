package proxyagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/proxy"
	"github.com/discobox-ai/discobox/proxy/egress"
)

func TestUpsertAndRemoveSentinels(t *testing.T) {
	root := withTestRoot(t)

	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A", "SENT-B"}}}); err != nil {
		t.Fatalf("upsert sb-1: %v", err)
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-2", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-C"}}}); err != nil {
		t.Fatalf("upsert sb-2: %v", err)
	}

	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}
	if len(doc.Clients["sb-1"]) != 2 || doc.Clients["sb-2"][0] != "SENT-C" {
		t.Fatalf("unexpected doc: %#v", doc.Clients)
	}

	if err := RemoveSandboxPolicy(t.Context(), root, testProjectID, testPoolID, "sb-1"); err != nil {
		t.Fatalf("remove sb-1: %v", err)
	}
	doc, _, _ = loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if _, ok := doc.Clients["sb-1"]; ok {
		t.Fatal("sb-1 should be removed")
	}
	if _, ok := doc.Clients["sb-2"]; !ok {
		t.Fatal("sb-2 should remain")
	}

	clients := secretClients(doc.Clients, nil, nil, nil)
	if len(clients) != 1 || clients[0].ClientID != "sb-2" {
		t.Fatalf("secretClients = %#v", clients)
	}
}

func TestResolverApproved(t *testing.T) {
	root := withTestRoot(t)
	var gotAuth, gotPath string
	var gotBody resolveRequestBody
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		// Spelled as the server's resolve-sandbox-secret answer spells it, not
		// with this package's own struct, so a wrong field name shows here.
		exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
		_, _ = w.Write([]byte(`{"status":"approved","value":"real-secret","expiresAt":"` + exp + `","secretId":"sec_1","reportScope":[{"host":"api.example.com","paths":["/v1/messages"],"statuses":[403]}]}`))
	}))
	defer srv.Close()

	if err := WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok-123"); err != nil {
		t.Fatalf("write context: %v", err)
	}
	resolver := newSecretResolver(root, testProjectID, testPoolID)
	res, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "api.example.com"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if res.Value != "real-secret" {
		t.Fatalf("value = %q", res.Value)
	}
	// The requests that answer for the credential, which the proxy holds its
	// reports to (ADR 26-10-13-595).
	if !res.ReportScope.Covers("api.example.com", "/v1/messages/count_tokens") || res.ReportScope.Covers("api.example.com", "/v1/code/runners") {
		t.Fatalf("report scope = %#v, want /v1/messages on api.example.com and nothing else", res.ReportScope)
	}
	// And the statuses besides 401 that refuse it there (ADR 26-12-01-379).
	if got := res.ReportScope.Statuses("api.example.com", "/v1/messages"); !slices.Equal(got, []int{403}) {
		t.Fatalf("refusing statuses = %v, want [403]", got)
	}
	// The secret the value is, which the proxy records on the request
	// (ADR 26-10-01-240).
	if res.SecretID != "sec_1" {
		t.Fatalf("secretId = %q, want sec_1", res.SecretID)
	}
	if gotAuth != "Bearer tok-123" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotPath != "/api/pool-agent/"+testPoolID+"/resolve-sandbox-secret" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotBody.SandboxID != "sb-1" || gotBody.Sentinel != "SENT" || gotBody.Host != "api.example.com" {
		t.Fatalf("body = %#v", gotBody)
	}
}

// An SSH key is resolved for the host and port the box dialed, spelled as the
// server's resolve-sandbox-secret body spells them: its SSH routes open only
// the ports they name.
func TestResolverAsksForAnSSHKeyAtItsPort(t *testing.T) {
	root := withTestRoot(t)
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		_, _ = w.Write([]byte(`{"status":"approved","value":"key"}`))
	}))
	defer srv.Close()
	if err := WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	resolver := newSecretResolver(root, testProjectID, testPoolID)
	if _, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "handle", Host: "git.example", SSH: true, Port: 2222}); err != nil {
		t.Fatal(err)
	}
	if got["ssh"] != true || got["port"] != float64(2222) || got["host"] != "git.example" {
		t.Fatalf("body = %v, want ssh to git.example at 2222", got)
	}
}

func TestResolverPendingIsDenied(t *testing.T) {
	root := withTestRoot(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(resolveResponseBody{Status: "pending"})
	}))
	defer srv.Close()
	_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok")

	resolver := newSecretResolver(root, testProjectID, testPoolID)
	_, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h"})
	if !errors.Is(err, proxy.ErrSecretResolveDenied) {
		t.Fatalf("err = %v, want ErrSecretResolveDenied", err)
	}
}

// A status that says the resolve went unanswered — the control plane erroring,
// timing out, or rate limiting — is transient, so the proxy holds the request
// instead of sending its sentinel; a status that answers is a denial
// (ADR 26-10-14-482 §2).
func TestResolverTellsAnUnansweredResolveFromADenial(t *testing.T) {
	for status, transient := range map[int]bool{
		http.StatusInternalServerError: true,
		http.StatusBadGateway:          true,
		http.StatusServiceUnavailable:  true,
		http.StatusRequestTimeout:      true,
		http.StatusTooEarly:            true,
		http.StatusTooManyRequests:     true,
		http.StatusUnauthorized:        true,
		http.StatusForbidden:           false,
		http.StatusNotFound:            false,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			root := withTestRoot(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()
			_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok")

			resolver := newSecretResolver(root, testProjectID, testPoolID)
			_, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h"})
			if err == nil {
				t.Fatal("resolved, want an error")
			}
			if denied := errors.Is(err, proxy.ErrSecretResolveDenied); denied == transient {
				t.Fatalf("err = %v, want transient %v", err, transient)
			}
		})
	}
}

// A 401 from the control plane is about the pool's own assertion — expired
// across a host sleep, or minted by a guest whose clock lags — not about the
// sandbox's credential. It is transient, so the proxy keeps serving what it
// cached or holds the request, and never sends the sentinel upstream for the
// harness to read as a dead login.
func TestResolverTreatsAnExpiredPoolAssertionAsTransient(t *testing.T) {
	root := withTestRoot(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// What the server's PoolAuthenticator answers for an assertion past
		// its exp (server/internal/auth/middleware.go).
		http.Error(w, "invalid pool agent assertion: token has expired (control plane clock 2026-11-17T04:45:59Z)", http.StatusUnauthorized)
	}))
	defer srv.Close()
	_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok-expired")

	resolver := newSecretResolver(root, testProjectID, testPoolID)
	_, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "api.anthropic.com"})
	if err == nil {
		t.Fatal("resolved, want a transient error")
	}
	if errors.Is(err, proxy.ErrSecretResolveDenied) {
		t.Fatalf("err = %v, want transient: a 401 for the pool's assertion is not a denial of the sandbox's credential", err)
	}
}

// A proxy that serves before the pool agent has written its first assertion
// holds the request rather than sending the sentinel: having no credential yet
// says nothing about the sandbox's (ADR 26-11-17-078 §1).
func TestResolverWithNoContextIsTransient(t *testing.T) {
	root := withTestRoot(t)
	resolver := newSecretResolver(root, testProjectID, testPoolID)
	_, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h"})
	if err == nil || errors.Is(err, proxy.ErrSecretResolveDenied) {
		t.Fatalf("err = %v, want a transient error when there is no context file", err)
	}
}

// A raw resolve answered 401 keeps a value already held standing, as any
// transient failure does (ADR 26-11-17-078 §1).
func TestResolveRawTreatsA401AsTransient(t *testing.T) {
	root := withTestRoot(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok-expired")

	resolver := newSecretResolver(root, testProjectID, testPoolID)
	_, err := resolver.ResolveRaw(context.Background(), proxy.SecretRawRequest{ClientID: "sb-1", Sentinel: "SENT"})
	if err == nil || errors.Is(err, proxy.ErrSecretResolveDenied) {
		t.Fatalf("err = %v, want a transient error", err)
	}
}

// A report names the sentinel the upstream refused, and never the value
// (ADR 0132 §2).
func TestReportNamesTheSentinel(t *testing.T) {
	root := withTestRoot(t)
	var got rejectionRequestBody
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok")

	resolver := newSecretResolver(root, testProjectID, testPoolID)
	err := resolver.Report(context.Background(), proxy.SecretReportRequest{
		ClientID: "sb-1", Sentinel: "SENTINEL", Host: "api.example.com", Outcome: proxy.SecretRejected,
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if gotPath != "/api/pool-agent/"+testPoolID+"/sandbox-secret-rejections" {
		t.Fatalf("path = %q", gotPath)
	}
	want := rejectionRequestBody{SandboxID: "sb-1", Sentinel: "SENTINEL", Host: "api.example.com", Outcome: string(proxy.SecretRejected)}
	if got != want {
		t.Fatalf("report = %+v, want %+v", got, want)
	}
}

// A document a pool agent wrote before route lists — one list a sentinel, no
// version — reads as that one list, with a route a judge read (a use) blocked,
// so the upgrade never sends a request on it unjudged; a route without one
// reads as it was written (ADR 26-10-27-880 §8).
func TestARoutePersistedWithAUseReadsBlocked(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"clients":{"sb-1":["SENT"]},"routes":{"sb-1":{"SENT":[` +
		`{"host":"githubcopilot.com"},` +
		`{"host":"githubcopilot.com","path":"/mcp","useId":"use_mcp"},` +
		`{"host":"github.com","useId":"use_gh"}]}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	// Each host covered the hosts beneath it, and each path the paths
	// beneath it (secretroute.FromLegacy).
	want := [][]secretroute.Route{secretroute.RefusingList()}
	if got := doc.Routes["sb-1"]["SENT"]; !reflect.DeepEqual(got, oneGrant(want)) {
		t.Fatalf("routes = %+v, want %+v", got, want)
	}
	r := &secretResolver{}
	r.setSentinelRoutes(doc.Routes)
	if verdict, _ := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
		ClientID: "sb-1", Sentinels: []string{"SENT"}, Host: "api.githubcopilot.com", URL: "https://api.githubcopilot.com/mcp/x",
	}); verdict.Allow {
		t.Fatal("a route a judge used to read was allowed after the upgrade")
	}
	// Written back by this pool, as lists, it keeps saying so.
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-2", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"OTHER"}}}); err != nil {
		t.Fatal(err)
	}
	if doc, _, err = loadSecretsDoc(path); err != nil || !reflect.DeepEqual(doc.Routes["sb-1"]["SENT"], oneGrant(want)) {
		t.Fatalf("after a rewrite: routes = %+v (%v), want %+v", doc.Routes["sb-1"]["SENT"], err, want)
	}
}

// A sentinel a document from before route lists held to no route at all reads
// as held to any host, as it was enforced (ADR 26-10-27-939), until the
// control plane pushes its lists; one this pool wrote with no lists is sent
// nowhere.
func TestAnUnroutedSentinelReadsAsItsDocumentMeantIt(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"clients":{"sb-1":["SENT-PLAIN","SENT-ROUTED"]},"routes":{"sb-1":{"SENT-ROUTED":[{"host":"github.com"}]}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := doc.Routes["sb-1"]["SENT-PLAIN"]; !reflect.DeepEqual(got, anyHost) {
		t.Fatalf("an unrouted sentinel of an old document = %+v, want any host", got)
	}
	if got := doc.Routes["sb-1"]["SENT-ROUTED"]; !reflect.DeepEqual(got, oneGrant([][]secretroute.Route{parsedRoutes(t, "github.com,*.github.com")})) {
		t.Fatalf("a routed sentinel of an old document = %+v, want its one list", got)
	}

	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-2", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-NEW"}}}); err != nil {
		t.Fatal(err)
	}
	if doc, _, err = loadSecretsDoc(path); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Routes["sb-2"]["SENT-NEW"]; ok {
		t.Fatalf("a sentinel written with no lists read as %+v, want none", doc.Routes["sb-2"]["SENT-NEW"])
	}
	r := &secretResolver{}
	r.setSentinelRoutes(doc.Routes)
	if verdict, _ := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
		ClientID: "sb-2", Sentinels: []string{"SENT-NEW"}, Host: "example.com", URL: "https://example.com/",
	}); verdict.Allow {
		t.Fatal("a sentinel with no lists was sent")
	}
	// The old document's unrouted sentinel keeps its reading once rewritten.
	if got := doc.Routes["sb-1"]["SENT-PLAIN"]; !reflect.DeepEqual(got, anyHost) {
		t.Fatalf("after a rewrite the unrouted sentinel = %+v, want any host", got)
	}
}

// A request is held to every route list of every sentinel it carries: off a
// route of any list, or on a blocked one, it is refused with a reason; a
// sentinel with no lists is sent nowhere (ADR 26-10-27-880 §§1, 4).
func TestAuthorizeHoldsARequestToItsSentinelsRouteLists(t *testing.T) {
	r := &secretResolver{}
	r.setSentinelRoutes(sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {
		"SENT-COPILOT": {parsedRoutes(t,
			"*.githubcopilot.com/v1/**",
		)},
		// A secret open to any host, narrowed by its binding.
		"SENT-NARROWED": {
			parsedRoutes(t, "*"),
			parsedRoutes(t, "api.github.com/repos/acme/**"),
		},
	}}))
	for _, tc := range []struct {
		name      string
		sentinels []string
		url       string
		allowed   bool
	}{
		{"on a route", []string{"SENT-COPILOT"}, "https://api.githubcopilot.com/v1/messages", true},
		{"off the allowed path", []string{"SENT-COPILOT"}, "https://api.githubcopilot.com/mcp/x", false},
		{"off every route", []string{"SENT-COPILOT"}, "https://api.github.com/user", false},
		{"on every list", []string{"SENT-NARROWED"}, "https://api.github.com/repos/acme/web", true},
		{"off the binding's list", []string{"SENT-NARROWED"}, "https://api.github.com/user", false},
		{"a sentinel with no lists", []string{"SENT-PLAIN"}, "https://api.github.com/user", false},
		{"one sentinel off its routes refuses the request", []string{"SENT-NARROWED", "SENT-COPILOT"}, "https://api.github.com/repos/acme/web", false},
	} {
		host, _ := strings.CutPrefix(tc.url, "https://")
		host, _, _ = strings.Cut(host, "/")
		verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: tc.sentinels, Method: http.MethodGet, Host: host, URL: tc.url,
		})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if verdict.Allow != tc.allowed || (!verdict.Allow && verdict.Reason == "") {
			t.Fatalf("%s: verdict = %+v, want allowed %v with a reason for a refusal", tc.name, verdict, tc.allowed)
		}
	}
	// Another sandbox's lists are not this one's: holding none, it is sent
	// nowhere.
	if verdict, _ := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
		ClientID: "sb-2", Sentinels: []string{"SENT-COPILOT"}, Host: "api.githubcopilot.com", URL: "https://api.githubcopilot.com/v1/messages",
	}); verdict.Allow {
		t.Fatalf("sb-2 was allowed under sb-1's lists: %+v", verdict)
	}
}

// Route lists are written only for sentinels the sandbox holds, and replaced
// with its sentinel set.
func TestSandboxSentinelsKeepsRoutesOfHeldSentinels(t *testing.T) {
	root := withTestRoot(t)
	routes := map[string][][]secretroute.Route{
		"SENT-A":    {parsedRoutes(t, "github.com"), parsedRoutes(t, "api.github.com")},
		"SENT-GONE": {parsedRoutes(t, "example.com")},
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A", "SENT-B"}, Grants: grantsOf(routes)}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}
	if got := doc.Routes["sb-1"]; len(got) != 1 || !reflect.DeepEqual(got["SENT-A"], oneGrant(routes["SENT-A"])) {
		t.Fatalf("routes = %#v, want only SENT-A's lists", doc.Routes)
	}
	if doc.Version != secretsDocVersion {
		t.Fatalf("version = %d, want %d", doc.Version, secretsDocVersion)
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	doc, _, _ = loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if _, ok := doc.Routes["sb-1"]; ok {
		t.Fatalf("routes = %#v, want them replaced with the set", doc.Routes)
	}
}

// While the sentinel set moves, no sentinel reads as having no lists: one
// arriving has its lists before it is swappable, and one leaving keeps its
// own until it is gone.
func TestStagedRoutesCoverSentinelsArrivingAndLeaving(t *testing.T) {
	r := &secretResolver{}
	leaving := [][]secretroute.Route{parsedRoutes(t, "github.com/old/**")}
	r.setSentinelRoutes(sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {"SENT-OLD": leaving}}))

	arriving := [][]secretroute.Route{parsedRoutes(t, "githubcopilot.com")}
	next := sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {"SENT-NEW": arriving}})
	r.stageSentinelRoutes(next)
	if got := r.heldGrants("sb-1", "SENT-NEW"); !reflect.DeepEqual(got, oneGrant(arriving)) {
		t.Fatalf("arriving lists = %#v, want them staged before the sentinel set moves", got)
	}
	if got := r.heldGrants("sb-1", "SENT-OLD"); !reflect.DeepEqual(got, oneGrant(leaving)) {
		t.Fatalf("leaving lists = %#v, want them kept until the sentinel set has moved", got)
	}
	if _, ok := next["sb-1"]["SENT-OLD"]; ok {
		t.Fatal("staging wrote the leaving sentinel's lists into the caller's map")
	}

	r.setSentinelRoutes(next)
	if got := r.heldGrants("sb-1", "SENT-OLD"); len(got) != 0 {
		t.Fatalf("leaving lists = %#v, want them dropped once the set has moved", got)
	}
}

// parsedRoutes reads routes in the typed form a person writes them.
func parsedRoutes(t *testing.T, texts ...string) []secretroute.Route {
	t.Helper()
	routes := make([]secretroute.Route, 0, len(texts))
	for _, text := range texts {
		route, err := secretroute.Parse(text)
		if err != nil {
			t.Fatalf("parse %q: %v", text, err)
		}
		routes = append(routes, route)
	}
	return routes
}

// A version 2 document's route lists read through secretroute.FromLegacy,
// each kept apart. A legacy route the new shape cannot say — a path holding
// `*`, literal then and a glob now — fails closed: an open one is left out, a
// blocked one blocks its path cut back before the `*`, outranking the open
// route it was a carve-out from, and a blocked one whose host does not read
// either makes its list refuse everything (secretroute.FromLegacyList).
// None is dropped open.
func TestAVersion2DocumentReadsThroughFromLegacy(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"version":2,"clients":{"sb-1":["SENT","SENT-BAD-HOST"]},"routes":{"sb-1":{` +
		`"SENT":[` +
		`[{"host":"*"}],` +
		`[{"host":"api.github.com","path":"/repos/acme/"},` +
		`{"host":"api.github.com","path":"/repos/acme/web/*","blocked":true},` +
		`{"host":"api.github.com","path":"/orgs/*"}]],` +
		`"SENT-BAD-HOST":[[{"host":"github.com"},{"host":"git*hub.com","path":"/x*","blocked":true}]]` +
		`}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := [][]secretroute.Route{
		parsedRoutes(t, "*"),
		secretroute.RefusingList(),
	}
	if got := doc.Routes["sb-1"]["SENT"]; !reflect.DeepEqual(got, oneGrant(want)) {
		t.Fatalf("routes = %+v, want %+v", got, want)
	}
	if got := doc.Routes["sb-1"]["SENT-BAD-HOST"]; !reflect.DeepEqual(got, oneGrant([][]secretroute.Route{secretroute.RefusingList()})) {
		t.Fatalf("a list with an unreadable blocked route = %+v, want one refusing every request", got)
	}

	r := &secretResolver{}
	r.setSentinelRoutes(doc.Routes)
	for _, tc := range []struct {
		sentinel, url string
	}{
		{"SENT", "https://api.github.com/repos/acme/web/settings"},
		{"SENT", "https://api.github.com/repos/acme/web/*/x"},
		{"SENT", "https://api.github.com/orgs/acme"},
		{"SENT-BAD-HOST", "https://github.com/"},
	} {
		host, _ := strings.CutPrefix(tc.url, "https://")
		host, _, _ = strings.Cut(host, "/")
		if verdict, _ := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: []string{tc.sentinel}, Method: http.MethodGet, Host: host, URL: tc.url,
		}); verdict.Allow {
			t.Fatalf("%s to %s was allowed after a legacy route it fell under could not be read", tc.sentinel, tc.url)
		}
	}

	// Rewritten by this pool, the document is version 3 and reads the same.
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-2", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"OTHER"}}}); err != nil {
		t.Fatal(err)
	}
	if doc, _, err = loadSecretsDoc(path); err != nil || doc.Version != secretsDocVersion || !reflect.DeepEqual(doc.Routes["sb-1"]["SENT"], oneGrant(want)) {
		t.Fatalf("after a rewrite: version %d, routes = %+v (%v), want %+v", doc.Version, doc.Routes["sb-1"]["SENT"], err, want)
	}
}

// A route is written normalized, and one that does not normalize fails
// closed: an open one is left out, and a blocked one refuses its whole list,
// since no narrower block can be known to cover what it did.
func TestSandboxSentinelsHoldsAnUnreadableRouteClosed(t *testing.T) {
	root := withTestRoot(t)
	routes := map[string][][]secretroute.Route{"SENT": {
		{
			{Hosts: []string{"API.GitHub.com"}, Methods: []string{"get"}},
			{Hosts: []string{"api.github.com"}, Paths: []string{"no-slash"}},
		},
		{
			{Hosts: []string{"uploads.github.com"}},
			{Hosts: []string{"uploads.github.com"}, Paths: []string{"no-slash"}},
		},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grantsOf(routes)}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatal(err)
	}
	want := [][]secretroute.Route{secretroute.RefusingList(), secretroute.RefusingList()}
	if got := doc.Routes["sb-1"]["SENT"]; !reflect.DeepEqual(got, oneGrant(want)) {
		t.Fatalf("routes = %+v, want %+v", got, want)
	}
}

// A route's protocol block is matched against the request body the proxy
// hands the authorizer: a GraphQL query is allowed and a mutation refused
// under a route to queries alone, and a body that cannot be read matches no
// open route.
func TestAuthorizeMatchesAProtocolBlockOnTheBody(t *testing.T) {
	r := &secretResolver{}
	r.setSentinelRoutes(sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {
		"SENT": {parsedRoutes(t, "api.x.test/graphql graphql=query")},
	}}))
	authorize := func(body func() ([]byte, bool)) bool {
		t.Helper()
		verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: []string{"SENT"}, Method: http.MethodPost,
			Host: "api.x.test", URL: "https://api.x.test/graphql", Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		return verdict.Allow
	}
	body := func(text string) func() ([]byte, bool) {
		return func() ([]byte, bool) { return []byte(text), true }
	}
	if !authorize(body(`{"query":"query { viewer { login } }"}`)) {
		t.Fatal("a query was refused under a route to queries")
	}
	if authorize(body(`{"query":"mutation { deleteRepository(input: {}) { clientMutationId } }"}`)) {
		t.Fatal("a mutation was allowed under a route to queries")
	}
	if authorize(func() ([]byte, bool) { return nil, false }) {
		t.Fatal("a body past the limit was allowed under a protocol route")
	}
	if authorize(nil) {
		t.Fatal("no body was allowed under a protocol route")
	}
}

// The authorizer holds a request to the method its headers name besides its
// request line: a POST overriding itself to DELETE falls on the route that
// blocks DELETE.
func TestAuthorizeReadsAMethodOverride(t *testing.T) {
	r := &secretResolver{}
	r.setSentinelRoutes(sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {
		"SENT": {parsedRoutes(t, "POST api.x.test/**")},
	}}))
	authorize := func(header http.Header) bool {
		t.Helper()
		verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: []string{"SENT"}, Method: http.MethodPost,
			Host: "api.x.test", URL: "https://api.x.test/repos/a", Header: header,
			Body: func() ([]byte, bool) { return []byte(`{}`), true },
		})
		if err != nil {
			t.Fatal(err)
		}
		return verdict.Allow
	}
	if authorize(http.Header{"Content-Type": {"application/json"}, "X-Http-Method-Override": {"DELETE"}}) {
		t.Fatal("a POST overridden to DELETE was allowed under a route blocking DELETE")
	}
	if !authorize(http.Header{"Content-Type": {"application/json"}}) {
		t.Fatal("a plain JSON POST was refused")
	}
}

// A pushed list none of whose routes normalizes refuses every request rather
// than reading as no list.
func TestHeldListOfNothingReadableRefuses(t *testing.T) {
	got, err := heldList([]secretroute.Route{{Hosts: []string{"api.github.com"}, Paths: []string{"no-slash"}}})
	if !reflect.DeepEqual(got, secretroute.RefusingList()) || err == nil {
		t.Fatalf("heldList = %+v, %v; want RefusingList and why", got, err)
	}
}

// A route stored before the route rules refused it (here a literal holding
// an escape) holds its list as refusing every request, delivered or read
// back, and the pool agent's log says which sandbox and route, so the owner
// learns why the credential stopped being sent.
func TestAStoredRouteTheRulesNowRefuseIsHeldAsRefusingAndLogged(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	root := withTestRoot(t)
	stored := []secretroute.Route{
		{Hosts: []string{"gitlab.com"}, Paths: []string{"/api/v4/projects/g/p/**"}},
		{Hosts: []string{"gitlab.com"}, Paths: []string{"/api/v4/projects/g%2Fp/**"}},
	}
	grants := map[string][]secretroute.Grant{"SENT-A": {{Lists: [][]secretroute.Route{stored}, Binding: "sbd-1"}}}
	// A sentinel both placed and delivered raw is held, and logged, once.
	raw := map[string]RawSentinel{"SENT-A": {EnvName: "TOKEN", Delivery: "env"}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}, Raw: raw, Grants: grants}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if n := strings.Count(logged.String(), "refuses every request"); n != 1 {
		t.Fatalf("log = %q, want the refusal logged once, not %d times", logged.String(), n)
	}
	for _, want := range []string{"refuses every request", "sandbox=sb-1", "binding=sbd-1", "g%2Fp"} {
		if !strings.Contains(logged.String(), want) {
			t.Fatalf("log = %q, want it to hold %q", logged.String(), want)
		}
	}
	if strings.Contains(logged.String(), "SENT-A") {
		t.Fatalf("log = %q, names the sentinel", logged.String())
	}

	// A file a pool agent wrote before the rules changed holds the route
	// itself: one stored as /api/v4/projects/g%2Fp/** is read back held as
	// refusing, and logged.
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}, Grants: map[string][]secretroute.Grant{"SENT-A": {{Lists: [][]secretroute.Route{stored[:1], {{Hosts: []string{"gitlab.com"}, Paths: []string{"/api/v4/projects/gXp/**"}}}}, Binding: "sbd-1"}}}}}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(data, []byte("gXp")) {
		t.Fatalf("read %s: %v, want it to hold the second list's route", path, err)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte("gXp"), []byte("g%2Fp")), 0o600); err != nil {
		t.Fatal(err)
	}
	logged.Reset()
	doc, notes, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatalf("read doc: %v", err)
	}
	got := doc.Routes["sb-1"]["SENT-A"]
	if len(got) != 1 || len(got[0].Lists) != 2 || !reflect.DeepEqual(got[0].Lists[1], secretroute.RefusingList()) {
		t.Fatalf("stored grants read back = %+v, want the second list held as refusing", got)
	}
	// Reading notes it and logs nothing: a sandbox polls its raw secrets,
	// which read the file every few seconds.
	if logged.Len() != 0 {
		t.Fatalf("log on read = %q, want nothing", logged.String())
	}
	if len(notes) != 1 || notes[0].sandbox != "sb-1" || notes[0].binding != "sbd-1" || !strings.Contains(notes[0].detail, "g%2Fp") {
		t.Fatalf("notes on read = %+v, want one naming sb-1, sbd-1 and the route", notes)
	}
	// The next update logs it and stores the list as it is held, even one
	// that changes nothing else, so the file then reads with nothing to note.
	if err := updateSecretsDoc(root, testProjectID, testPoolID, func(*secretsDoc) bool { return false }); err != nil {
		t.Fatalf("write: %v", err)
	}
	for _, want := range []string{"refuses every request", "sandbox=sb-1", "binding=sbd-1", "g%2Fp"} {
		if !strings.Contains(logged.String(), want) {
			t.Fatalf("log on write = %q, want it to hold %q", logged.String(), want)
		}
	}
	if _, notes, err := loadSecretsDoc(path); err != nil || len(notes) != 0 {
		t.Fatalf("read after the write: notes %+v, %v; want none", notes, err)
	}
	allowed, _ := secretroute.Decide(got[0].Lists, secretroute.Request{Method: "GET", Host: "gitlab.com", URL: "https://gitlab.com/api/v4/projects/g/p/issues"})
	if allowed {
		t.Fatal("a request the list's other route names was allowed")
	}
}

// oneGrant is route lists as the one grant, with no expiry, they were before
// grants (ADR 26-11-03-329 §3).
func oneGrant(lists [][]secretroute.Route) []secretroute.Grant {
	return []secretroute.Grant{{Lists: lists}}
}

// grantsOf is each sentinel's route lists as its one grant.
func grantsOf(routes map[string][][]secretroute.Route) map[string][]secretroute.Grant {
	out := make(map[string][]secretroute.Grant, len(routes))
	for sentinel, lists := range routes {
		out[sentinel] = oneGrant(lists)
	}
	return out
}

// sandboxGrants is grantsOf for each sandbox.
func sandboxGrants(routes map[string]map[string][][]secretroute.Route) map[string]map[string][]secretroute.Grant {
	out := make(map[string]map[string][]secretroute.Grant, len(routes))
	for sandboxID, sentinels := range routes {
		out[sandboxID] = grantsOf(sentinels)
	}
	return out
}

// A sentinel is held to its grants (ADR 26-11-03-329 §3): an addition
// allows what the base does not, each grant decided whole, and from its
// expiry, by this pool's clock and with no delivery having removed it, the
// addition allows nothing while the base keeps allowing what it did.
func TestAuthorizeHoldsASentinelToItsGrantsAndTheirExpiry(t *testing.T) {
	root := withTestRoot(t)
	soon := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	secret := parsedRoutes(t, "api.github.com/**")
	grants := map[string][]secretroute.Grant{"SENT": {
		{Lists: [][]secretroute.Route{secret, parsedRoutes(t, "GET api.github.com/repos/acme/web/issues/**")}},
		{Lists: [][]secretroute.Route{secret, parsedRoutes(t, "POST api.github.com/repos/acme/web/pulls")}, ExpiresAt: &soon},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatal(err)
	}
	if got := doc.Routes["sb-1"]["SENT"]; len(got) != 2 || got[1].ExpiresAt == nil || !got[1].ExpiresAt.Equal(soon) {
		t.Fatalf("grants = %+v, want both, the addition with its expiry", got)
	}
	r := &secretResolver{}
	r.setSentinelRoutes(doc.Routes)
	authorize := func(method, url string) bool {
		verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: []string{"SENT"}, Method: method, Host: "api.github.com", URL: url,
			Body: func() ([]byte, bool) { return nil, true },
		})
		if err != nil {
			t.Fatal(err)
		}
		return verdict.Allow
	}
	if !authorize("POST", "https://api.github.com/repos/acme/web/pulls") {
		t.Fatal("the addition's route was refused while it stands")
	}
	if !authorize("GET", "https://api.github.com/repos/acme/web/issues") {
		t.Fatal("the base's route was refused")
	}
	// The addition lapses: held as the file has it, with nothing pushed.
	lapsed := time.Now().Add(-time.Second)
	doc.Routes["sb-1"]["SENT"][1].ExpiresAt = &lapsed
	r.setSentinelRoutes(doc.Routes)
	if authorize("POST", "https://api.github.com/repos/acme/web/pulls") {
		t.Fatal("a lapsed addition's route was allowed")
	}
	if !authorize("GET", "https://api.github.com/repos/acme/web/issues") {
		t.Fatal("the base's route was refused once the addition lapsed")
	}
}

// A version 3 document's route lists read as one grant with no expiry, what
// they meant before grants.
func TestAVersion3DocumentReadsAsOneGrant(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	old := `{"version":3,"clients":{"sb-1":["SENT"]},"routes":{"sb-1":{"SENT":[[{"hosts":["*"]}],[{"hosts":["api.github.com"],"methods":["GET"]}]]}}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	want := oneGrant([][]secretroute.Route{parsedRoutes(t, "*"), parsedRoutes(t, "GET api.github.com")})
	if got := doc.Routes["sb-1"]["SENT"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("grants = %+v, want %+v", got, want)
	}
}

// Each sentinel's value generation is kept beside it, replaced with its
// sandbox's set and removed with it, and reaches the proxy with its client
// (#1022). A sentinel delivered with none, as a control plane that predates
// generations delivers every one, is written with none.
func TestSandboxSentinelsKeepsTheirValueGenerations(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A", "SENT-B"}, Generations: map[string]string{"SENT-A": "g1", "GONE": "g9"}}}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"SENT-A": "g1"}; !reflect.DeepEqual(doc.Generations["sb-1"], want) {
		t.Fatalf("generations = %v, want %v: only the set's sentinels, and only those named", doc.Generations["sb-1"], want)
	}
	clients := secretClients(doc.Clients, nil, nil, doc.Generations)
	if len(clients) != 1 || clients[0].Generations["SENT-A"] != "g1" {
		t.Fatalf("secretClients = %#v, want SENT-A's generation carried to the proxy", clients)
	}

	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}}}); err != nil {
		t.Fatal(err)
	}
	if doc, _, _ = loadSecretsDoc(path); doc.Generations["sb-1"] != nil {
		t.Fatalf("generations = %v, want none after a delivery naming none", doc.Generations["sb-1"])
	}

	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-A"}, Generations: map[string]string{"SENT-A": "g2"}}}); err != nil {
		t.Fatal(err)
	}
	if err := RemoveSandboxPolicy(t.Context(), root, testProjectID, testPoolID, "sb-1"); err != nil {
		t.Fatal(err)
	}
	if doc, _, _ = loadSecretsDoc(path); doc.Generations["sb-1"] != nil {
		t.Fatalf("generations = %v, want them removed with the sandbox", doc.Generations["sb-1"])
	}
}

// The value generation the control plane answers a resolve with reaches the
// proxy, and a report about the value names it back (#1022); a report about a
// value handed out with none sends none, so a control plane that predates
// generations is sent no field it does not know.
func TestResolveAndReportCarryTheValueGeneration(t *testing.T) {
	root := withTestRoot(t)
	var reported map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/resolve-sandbox-secret") {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "approved", "value": "REAL", "secretId": "sec_1", "valueGeneration": "g7"})
			return
		}
		reported = nil
		_ = json.NewDecoder(r.Body).Decode(&reported)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	_ = WriteResolveContext(root, testProjectID, testPoolID, srv.URL, "tok")
	resolver := newSecretResolver(root, testProjectID, testPoolID)

	result, err := resolver.Resolve(context.Background(), proxy.SecretResolveRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Generation != "g7" {
		t.Fatalf("generation = %q, want g7", result.Generation)
	}
	if err := resolver.Report(context.Background(), proxy.SecretReportRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h", Outcome: proxy.SecretRejected, Generation: "g7"}); err != nil {
		t.Fatal(err)
	}
	if reported["valueGeneration"] != "g7" {
		t.Fatalf("report = %v, want valueGeneration g7", reported)
	}
	if err := resolver.Report(context.Background(), proxy.SecretReportRequest{ClientID: "sb-1", Sentinel: "SENT", Host: "h", Outcome: proxy.SecretRejected}); err != nil {
		t.Fatal(err)
	}
	if _, ok := reported["valueGeneration"]; ok {
		t.Fatalf("report = %v, want no valueGeneration when the value had none", reported)
	}
}

// A body route survives the SecretsFile, names its places for the requests it
// covers, and holds each use of a sentinel to one grant: its headers and each
// body place it stands at (#1012).
func TestAuthorizeHoldsEveryUseOfASentinelToOneGrant(t *testing.T) {
	root := withTestRoot(t)
	const exchange = "https://app.boxd.sh/api/v1/auth/token"
	grants := map[string][]secretroute.Grant{"SENT": {
		{Lists: [][]secretroute.Route{parsedRoutes(t, "POST app.boxd.sh/api/v1/auth/token body=/api_key")}},
		{Lists: [][]secretroute.Route{parsedRoutes(t, "app.boxd.sh")}},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(testProjectID, testPoolID))
	if err != nil {
		t.Fatal(err)
	}
	r := &secretResolver{}
	r.setSentinelRoutes(doc.Routes)
	if got := r.BodyPlaces(context.Background(), proxy.SecretPlacesRequest{ClientID: "sb-1", Method: "POST", Host: "app.boxd.sh", URL: exchange}); len(got) != 1 || got[0] != "/api_key" {
		t.Fatalf("BodyPlaces = %q, want /api_key", got)
	}
	if got := r.BodyPlaces(context.Background(), proxy.SecretPlacesRequest{ClientID: "sb-1", Method: "GET", Host: "app.boxd.sh", URL: "https://app.boxd.sh/other"}); len(got) != 0 {
		t.Fatalf("BodyPlaces elsewhere = %q, want none", got)
	}
	authorize := func(headers bool, places ...string) bool {
		req := proxy.SecretAuthorizeRequest{ClientID: "sb-1", Method: "POST", Host: "app.boxd.sh", URL: exchange, Body: func() ([]byte, bool) { return nil, true }}
		if headers {
			req.Sentinels = []string{"SENT"}
		}
		for _, at := range places {
			req.Places = append(req.Places, proxy.SecretPlace{Sentinel: "SENT", At: at})
		}
		verdict, err := r.Authorize(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		return verdict.Allow
	}
	if !authorize(false, "/api_key") {
		t.Fatal("the body place was refused")
	}
	if !authorize(true) {
		t.Fatal("the header use was refused")
	}
	if authorize(false, "/other") {
		t.Fatal("a place no route names was allowed")
	}
	if authorize(true, "/api_key") {
		t.Fatal("two grants, each allowing one use, allowed both together")
	}
}

// SecretsFile keeps body routes where a pool agent from before body places
// never reads them (#1012): read as that agent reads the file, a body route
// is absent rather than an open route for the headers, and read as this
// agent reads it, it is back in its grant and list.
func TestSecretsFileKeepsBodyRoutesFromAnOlderReader(t *testing.T) {
	root := withTestRoot(t)
	grants := map[string][]secretroute.Grant{"SENT": {
		{Lists: [][]secretroute.Route{parsedRoutes(t, "api.x.test", "POST app.boxd.sh/api/v1/auth/token body=/api_key")}},
		{Lists: [][]secretroute.Route{parsedRoutes(t, "POST app.boxd.sh/api/v1/auth/token body=/api_key")}},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An older agent: version 4 grants, no body field, no bodyRoutes.
	var older struct {
		Routes map[string]map[string][]struct {
			Lists [][]struct {
				Hosts []string `json:"hosts"`
			} `json:"lists"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatal(err)
	}
	held := older.Routes["sb-1"]["SENT"]
	if len(held) != 2 || len(held[0].Lists[0]) != 1 || held[0].Lists[0][0].Hosts[0] != "api.x.test" || len(held[1].Lists[0]) != 0 {
		t.Fatalf("an older reader holds %+v, want the header route alone and an empty list", held)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Routes["sb-1"]["SENT"]
	if len(got) != 2 || len(got[0].Lists[0]) != 2 || len(got[1].Lists[0]) != 1 || got[1].Lists[0][0].Body == nil {
		t.Fatalf("read back %+v, want each body route in its grant and list", got)
	}
}

// SecretsFile keeps WebSocket routes in a key of their own, where neither an
// agent from before body places nor one from before message places reads
// them: an agent that reads bodyRoutes would otherwise read a WebSocket route
// there as an open route for the headers. Read back, each is in its grant and
// list again.
func TestSecretsFileKeepsWebSocketRoutesFromAnOlderReader(t *testing.T) {
	root := withTestRoot(t)
	grants := map[string][]secretroute.Grant{"SENT": {
		{Lists: [][]secretroute.Route{parsedRoutes(t, "api.x.test", `GET gateway.discord.gg ws=[{"at":"/d/token","when":{"op":2}}]`)}},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An agent from after body places, before message places: it reads
	// routes and bodyRoutes, and knows no websocket field.
	type olderRoute struct {
		Hosts []string `json:"hosts"`
	}
	var older struct {
		Routes map[string]map[string][]struct {
			Lists [][]olderRoute `json:"lists"`
		} `json:"routes"`
		BodyRoutes map[string]map[string][]struct {
			Route olderRoute `json:"route"`
		} `json:"bodyRoutes"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatal(err)
	}
	held := older.Routes["sb-1"]["SENT"]
	if len(held) != 1 || len(held[0].Lists[0]) != 1 || held[0].Lists[0][0].Hosts[0] != "api.x.test" || len(older.BodyRoutes) != 0 {
		t.Fatalf("an older reader holds %+v and body routes %+v, want the header route alone", held, older.BodyRoutes)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Routes["sb-1"]["SENT"]
	if len(got) != 1 || len(got[0].Lists[0]) != 2 || got[0].Lists[0][1].WebSocket == nil || string(got[0].Lists[0][1].WebSocket.Places[0].When["op"]) != "2" {
		t.Fatalf("read back %+v, want the WebSocket route in its grant and list", got)
	}
}

// SecretsFile keeps SSH routes in a key of their own, which no agent from
// before SSH routes reads: such an agent knows no ssh field, and would read an
// ssh=auth route as an open route for HTTP to its hosts. Read as it reads the
// file, the SSH identity's list is empty, which refuses everything; read as
// this agent reads it, the route is back in its grant and list. The box is
// told the identity by its binding, never by its handle.
func TestSecretsFileKeepsSSHRoutesFromAnOlderReader(t *testing.T) {
	root := withTestRoot(t)
	grants := map[string][]secretroute.Grant{"HANDLE": {
		{Lists: [][]secretroute.Route{parsedRoutes(t, "git.example ssh=auth")}},
	}}
	ssh := map[string]sandboxconfig.SSHIdentity{"HANDLE": {PublicKey: "ssh-ed25519 AAAA", BindingID: "sbd_ssh"}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Grants: grants, SSH: ssh}}); err != nil {
		t.Fatal(err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An agent from before SSH routes: it reads routes and the keys set
	// aside before them, and knows no ssh field.
	type olderRoute struct {
		Hosts []string `json:"hosts"`
	}
	type olderPlaced map[string]map[string][]struct {
		Route olderRoute `json:"route"`
	}
	var older struct {
		Routes map[string]map[string][]struct {
			Lists [][]olderRoute `json:"lists"`
		} `json:"routes"`
		BodyRoutes         olderPlaced `json:"bodyRoutes"`
		WebSocketRoutes    olderPlaced `json:"websocketRoutes"`
		StrictMethodRoutes olderPlaced `json:"strictMethodRoutes"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatal(err)
	}
	held := older.Routes["sb-1"]["HANDLE"]
	if len(held) != 1 || len(held[0].Lists) != 1 || len(held[0].Lists[0]) != 0 {
		t.Fatalf("an older reader holds %+v, want one grant whose one list is empty", held)
	}
	if len(older.BodyRoutes)+len(older.WebSocketRoutes)+len(older.StrictMethodRoutes) != 0 {
		t.Fatalf("an older reader finds the SSH route set aside where it reads: %+v", older)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Routes["sb-1"]["HANDLE"]
	if len(got) != 1 || len(got[0].Lists[0]) != 1 || got[0].Lists[0][0].SSH == nil || got[0].Lists[0][0].Hosts[0] != "git.example" {
		t.Fatalf("read back %+v, want the SSH route in its grant and list", got)
	}

	pool, err := ReadPoolSecrets(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatal(err)
	}
	identities := pool.SSHIdentities("sb-1")
	identity, ok := identities["sbd_ssh"]
	if len(identities) != 1 || !ok || identity.PublicKey != "ssh-ed25519 AAAA" || len(identity.Grants) != 1 || identity.Grants[0].Lists[0][0].SSH == nil {
		t.Fatalf("the box is told %+v, want the identity by its binding, with its SSH route", identities)
	}
	if strings.Contains(fmt.Sprint(identities), "HANDLE") {
		t.Fatalf("the box is told the handle: %+v", identities)
	}
}

// A sandbox whose policy is already gone (an archive removed it) needs no write
// to remove again: a delete on a pool whose proxy directory cannot be written
// must not fail on rewriting a file it would leave unchanged.
func TestRemoveSandboxPolicyAlreadyGoneWritesNothing(t *testing.T) {
	root := withTestRoot(t)
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-2", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT-C"}}}); err != nil {
		t.Fatalf("upsert sb-2: %v", err)
	}
	dir := root.ProxyPool(testProjectID, testPoolID)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if err := RemoveSandboxPolicy(t.Context(), root, testProjectID, testPoolID, "sb-1"); err != nil {
		t.Fatalf("remove a sandbox with no policy on an unwritable proxy directory: %v", err)
	}
}

// A refusal names its credential by the variables it is delivered in, the
// name the sandbox knows it by, so whoever ran the refused request can find
// its routes (#2259). A credential delivered in none keeps the reason alone.
func TestAuthorizeNamesTheRefusedCredentialsVariables(t *testing.T) {
	r := &secretResolver{policy: &policyPublisher{applied: secretsDoc{Environment: map[string]map[string]string{
		"sb-1": {"GH_TOKEN": "SENT-GH", "GITHUB_TOKEN": "SENT-GH"},
		// Another sandbox's variable for the same sentinel is not this one's.
		"sb-2": {"OTHER": "SENT-HARNESS"},
	}}}}
	r.setSentinelRoutes(sandboxGrants(map[string]map[string][][]secretroute.Route{"sb-1": {
		"SENT-GH":      {parsedRoutes(t, "api.github.com")},
		"SENT-HARNESS": {parsedRoutes(t, "api.github.com")},
	}}))
	const reason = "this credential has no route to GET github.com/o/r/info/refs"
	for sentinel, want := range map[string]string{
		"SENT-GH":      "GH_TOKEN, GITHUB_TOKEN: " + reason,
		"SENT-HARNESS": reason,
	} {
		verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
			ClientID: "sb-1", Sentinels: []string{sentinel}, Method: http.MethodGet, Host: "github.com", URL: "https://github.com/o/r/info/refs?service=git-upload-pack",
		})
		if err != nil || verdict.Allow || verdict.Reason != want {
			t.Fatalf("%s: verdict = %+v, %v, want refused with %q", sentinel, verdict, err, want)
		}
	}
	// A WebSocket message's refusal is a close reason, cut at 123 bytes:
	// it keeps the route and names no variable.
	verdict, err := r.Authorize(context.Background(), proxy.SecretAuthorizeRequest{
		ClientID: "sb-1", Sentinels: []string{"SENT-GH"}, Method: http.MethodGet, Host: "github.com", URL: "https://github.com/socket",
		Message: &secretroute.Message{},
	})
	if err != nil || verdict.Allow || strings.Contains(verdict.Reason, "GH_TOKEN") {
		t.Fatalf("message verdict = %+v, %v, want refused naming no variable", verdict, err)
	}
}

func TestUpgradeStoredPoliciesPreservesRefusalForVersionFourReaders(t *testing.T) {
	root := withTestRoot(t)
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	raw := `{"version":4,"clients":{"box":["SENT"]},"routes":{"box":{"SENT":[
 {"lists":[[{"hosts":["example.test"]},{"hosts":["example.test"],"paths":["/admin"],"blocked":true}]]},
 {"lists":[[{"hosts":["example.test"],"methods":["POST"],"blocked":false}]]}
 ]}}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpgradeStoredPolicies(root, testProjectID, testPoolID); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The previous reader (version 4) reads only "routes", each route with a
	// "blocked" member it honors and POST read leniently. Read here in that
	// shape, not the current decoder's: it must find no block, no POST route,
	// and the retired list as the refusal an older reader drops to nothing,
	// which refuses, so it allows nothing the new reader would refuse.
	var old struct {
		Routes map[string]map[string][]struct {
			Lists [][]map[string]json.RawMessage `json:"lists"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(stored, &old); err != nil {
		t.Fatal(err)
	}
	oldGrants := old.Routes["box"]["SENT"]
	if len(oldGrants) != 2 {
		t.Fatalf("an older reader sees %d grants, want 2: %s", len(oldGrants), stored)
	}
	for _, grant := range oldGrants {
		for _, list := range grant.Lists {
			for _, route := range list {
				if _, ok := route["blocked"]; ok {
					t.Fatalf("an older reader sees a blocked route: %s", stored)
				}
				var methods []string
				if raw, ok := route["methods"]; ok {
					if err := json.Unmarshal(raw, &methods); err != nil {
						t.Fatal(err)
					}
				}
				if slices.Contains(methods, "POST") {
					t.Fatalf("an older reader sees a POST route it would read leniently: %s", stored)
				}
			}
		}
	}
	if got := oldGrants[0].Lists; len(got) != 1 || len(got[0]) != 1 || string(got[0][0]["hosts"]) != "[]" || len(got[0][0]) != 1 {
		t.Fatalf("an older reader sees the retired list as %s, want [{\"hosts\":[]}]", stored)
	}
	if got := oldGrants[1].Lists; len(got) != 1 || len(got[0]) != 0 {
		t.Fatalf("an older reader sees the POST grant as %s, want an empty list it refuses with", stored)
	}
	current, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	req := secretroute.Request{Method: "POST", Host: "example.test", URL: "https://example.test/work", Body: func() ([]byte, bool) { return nil, true }}
	grants := current.Routes["box"]["SENT"]
	if len(grants) != 2 || !reflect.DeepEqual(grants[0].Lists, [][]secretroute.Route{secretroute.RefusingList()}) {
		t.Fatalf("the upgraded file lost the explicit refusal: %+v", grants)
	}
	if allowed, reason := secretroute.DecideGrants(grants, time.Now(), req); !allowed {
		t.Fatalf("the independent grant was lost: %s", reason)
	}
}

// A raw SSH key is never spent by the pool, which terminates SSH to every host
// but a passthrough one, so the box is given its routes on the sandbox's
// passthrough hosts alone, where its own key reaches the remote; a key the
// pool holds keeps every route.
func TestSSHIdentitiesGiveARawKeysRoutesOnPassthroughHostsAlone(t *testing.T) {
	root := withTestRoot(t)
	grants := map[string][]secretroute.Grant{
		"HELD": {{Lists: [][]secretroute.Route{parsedRoutes(t, "pass.example,term.example ssh=auth")}}},
		"RAW":  {{Lists: [][]secretroute.Route{parsedRoutes(t, "pass.example,term.example ssh=auth")}}},
	}
	ssh := map[string]sandboxconfig.SSHIdentity{
		"HELD": {PublicKey: "ssh-ed25519 HELD", BindingID: "sbd_held"},
		"RAW":  {PublicKey: "ssh-ed25519 RAW", BindingID: "sbd_raw", RawFile: "DEPLOY_KEY"},
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Grants: grants, SSH: ssh}}); err != nil {
		t.Fatal(err)
	}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Egress: new(egress.Policy{Passthrough: []string{"pass.example"}})}); err != nil {
		t.Fatal(err)
	}
	pool, err := ReadPoolSecrets(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatal(err)
	}
	identities := pool.SSHIdentities("sb-1")
	hosts := func(identity sandboxconfig.SSHIdentity) []string {
		var out []string
		for _, grant := range identity.Grants {
			for _, list := range grant.Lists {
				for _, route := range list {
					out = append(out, route.Hosts...)
				}
			}
		}
		return out
	}
	if got := hosts(identities["sbd_held"]); !slices.Equal(got, []string{"pass.example", "term.example"}) {
		t.Fatalf("held key's route hosts = %v, want both", got)
	}
	if got := hosts(identities["sbd_raw"]); !slices.Equal(got, []string{"pass.example"}) {
		t.Fatalf("raw key's route hosts = %v, want the passthrough host alone", got)
	}
}

// SecretsFile keeps Git routes in a key of their own, so an agent from
// before Git blocks, which refuses a route field it does not know, still
// reads the file, and holds each list without its Git routes. Read back, each
// is in its grant and list again.
func TestSecretsFileKeepsGitRoutesFromAnOlderReader(t *testing.T) {
	root := withTestRoot(t)
	grants := map[string][]secretroute.Grant{"SENT": {
		{Lists: [][]secretroute.Route{parsedRoutes(t, "api.github.com", "github.com/acme/web git=fetch")}},
	}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{"SENT"}, Grants: grants}}); err != nil {
		t.Fatal(err)
	}
	path := root.ProxySecretsFile(testProjectID, testPoolID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// An agent from before Git blocks: every route it reads must be one it
	// knows every field of.
	type olderRoute struct {
		Hosts []string `json:"hosts"`
		Paths []string `json:"paths,omitempty"`
	}
	var older struct {
		Routes map[string]map[string][]struct {
			Lists [][]json.RawMessage `json:"lists"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(data, &older); err != nil {
		t.Fatal(err)
	}
	held := older.Routes["sb-1"]["SENT"]
	if len(held) != 1 || len(held[0].Lists[0]) != 1 {
		t.Fatalf("an older reader holds %+v, want the header route alone", held)
	}
	decoder := json.NewDecoder(bytes.NewReader(held[0].Lists[0][0]))
	decoder.DisallowUnknownFields()
	var route olderRoute
	if err := decoder.Decode(&route); err != nil || route.Hosts[0] != "api.github.com" {
		t.Fatalf("an older reader reads %s as %+v: %v", held[0].Lists[0][0], route, err)
	}
	doc, _, err := loadSecretsDoc(path)
	if err != nil {
		t.Fatal(err)
	}
	got := doc.Routes["sb-1"]["SENT"]
	if len(got) != 1 || len(got[0].Lists[0]) != 2 || got[0].Lists[0][1].Git == nil || got[0].Lists[0][1].Paths[0] != "/acme/web" {
		t.Fatalf("read back %+v, want the Git route in its grant and list", got)
	}
}
