package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/lifetime"
	"github.com/discobox-ai/discobox/pkg/bindingplan"
)

const bindTestSecretJSON = `{"id":"sec_1github","projectId":"project-1","name":"github","type":"token","maxBindingTTLSeconds":0,` +
	`"routes":[{"hosts":["api.github.com"]}],"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`

const bindTestUseBinding = `{"id":"sbd_1","projectId":"project-1","secretId":"sec_1github","secretName":"github",` +
	`"targetKind":"project","targetId":"project-1","use":true,"delegate":false,"envVar":"GH_TOKEN","routes":[],` +
	`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`

// bindTestListing is what the binding listing answers; tests replace it.
type bindTestListing struct {
	bindings string
	patched  []map[string]any
}

// bindTestServer answers what `secret bind`, `unbind` and `bound` ask: the
// binding a create sends back, the secret it names, a listing and a delete.
func bindTestServer(t *testing.T, posted *map[string]any, deleted *[]string) *httptest.Server {
	t.Helper()
	return bindTestServerListing(t, posted, deleted, &bindTestListing{bindings: bindTestUseBinding})
}

func bindTestServerListing(t *testing.T, posted *map[string]any, deleted *[]string, listing *bindTestListing) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-bindings":
			if err := json.NewDecoder(r.Body).Decode(posted); err != nil {
				t.Fatalf("decode binding body: %v", err)
			}
			envVar, _ := (*posted)["envVar"].(string)
			use := envVar != ""
			_, _ = w.Write([]byte(`{"id":"sbd_1","projectId":"project-1","secretId":"sec_1github","secretName":"github",` +
				`"targetKind":"project","targetId":"project-1","use":` + map[bool]string{true: "true", false: "false"}[use] +
				`,"delegate":false,"envVar":"` + envVar + `","routes":[{"hosts":["api.github.com"],"paths":["/repos/acme/**"]}],` +
				`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets/sec_1github":
			_, _ = w.Write([]byte(bindTestSecretJSON))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings":
			if r.URL.Query().Get("secret") != "github" || r.URL.Query().Get("targetKind") != "project" {
				t.Fatalf("listing query = %s, want the secret on the project", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"secretBindings":[` + listing.bindings + `]}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/projects/project-1/secret-bindings/sbd_1":
			var patch map[string]any
			if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
				t.Fatalf("decode patch: %v", err)
			}
			listing.patched = append(listing.patched, patch)
			_, _ = w.Write([]byte(bindTestUseBinding))
		case r.Method == http.MethodDelete && r.URL.Path == "/projects/project-1/secret-bindings/sbd_1":
			*deleted = append(*deleted, "sbd_1")
			_, _ = w.Write([]byte(`{"deleted":["sbd_1","sbd_2","sbd_3"]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/bound-secrets":
			if r.URL.Query().Get("targetKind") != "project" {
				t.Fatalf("bound query = %s, want the project", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{"boundSecrets":[{"secretId":"sec_1github","secretName":"github","bindingId":"sbd_1","from":"project",` +
				`"fromId":"project-1","use":true,"delegate":false,"envVar":"GH_TOKEN","routes":[[{"hosts":["api.github.com"]}],[{"hosts":["api.github.com"],"paths":["/repos/acme/**"]}]]}]}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func runBindCommand(t *testing.T, server *httptest.Server, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1", "secret"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

// A bind says what it did in a sentence: what the target now holds, where it
// may be sent, and for how long — not a record of IDs.
func TestSecretBindSaysWhatItDid(t *testing.T) {
	var posted map[string]any
	server := bindTestServer(t, &posted, new([]string))

	out, err := runBindCommand(t, server, "bind", "github", "--project-wide", "--as", "GH_TOKEN", "--route", "api.github.com/repos/acme/**", "--for", "forever")
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	want := map[string]any{
		"secret": "github", "targetKind": "project", "use": true, "envVar": "GH_TOKEN",
		"routes": []any{map[string]any{"hosts": []any{"api.github.com"}, "paths": []any{"/repos/acme/**"}}}, "ttlSeconds": float64(0),
	}
	if !reflect.DeepEqual(posted, want) {
		t.Fatalf("posted = %#v, want %#v", posted, want)
	}
	if !strings.Contains(out, "github is now GH_TOKEN in every discobox of the project, sent to api.github.com/repos/acme/** (within the secret's api.github.com); it never lapses.") {
		t.Fatalf("output = %q, want the sentence", out)
	}
	if strings.Contains(out, "sbd_1") || strings.Contains(out, "discobox-access env") {
		t.Fatalf("output = %q, want no IDs, and the shell hint only for a discobox", out)
	}
}

// Left out, the variable is the secret's name upper-snaked, as for `run --bind`.
func TestSecretBindNamesTheVariableAfterTheSecret(t *testing.T) {
	var posted map[string]any
	server := bindTestServer(t, &posted, new([]string))

	if _, err := runBindCommand(t, server, "bind", "github", "--project-wide"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if posted["envVar"] != "GITHUB" || posted["use"] != true {
		t.Fatalf("posted = %#v, want GITHUB", posted)
	}
	if _, err := runBindCommand(t, server, "bind", "github", "--project-wide", "--harness", "claude-code"); err == nil {
		t.Fatal("two targets were accepted")
	}
}

// Unbinding names what went with it: the bindings a discobox handed on under
// the one taken back.
func TestSecretUnbindSaysWhatElseWent(t *testing.T) {
	var deleted []string
	server := bindTestServer(t, new(map[string]any), &deleted)

	out, err := runBindCommand(t, server, "unbind", "github", "--project-wide")
	if err != nil {
		t.Fatalf("unbind: %v", err)
	}
	if len(deleted) != 1 {
		t.Fatalf("deleted = %v, want the one binding", deleted)
	}
	if !strings.Contains(out, "github (GH_TOKEN) taken back from every discobox of the project, and from the 2 discoboxes it was handed on to.") {
		t.Fatalf("output = %q", out)
	}
	if _, err := runBindCommand(t, server, "unbind", "github", "--project-wide", "--as", "OTHER"); err == nil || !strings.Contains(err.Error(), "not bound") {
		t.Fatalf("unbind of a variable nothing holds = %v, want it refused", err)
	}
}

// `bound` is the resolved view: each variable, its secret, where it comes
// from, and every route list a request carrying it is held to.
func TestSecretBoundShowsTheResolvedView(t *testing.T) {
	server := bindTestServer(t, new(map[string]any), new([]string))

	out, err := runBindCommand(t, server, "bound")
	if err != nil {
		t.Fatalf("bound: %v", err)
	}
	for _, want := range []string{"VARIABLE", "GH_TOKEN", "github", "project", "api.github.com/repos/acme/** within api.github.com", "forever"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want %q", out, want)
		}
	}
}

// A refused approval exits non-zero with the server's reason, so a script
// answering requests knows it did not take.
func TestSecretRequestApproveFailsWhenRefused(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"secretRequests":[` + namedRequestJSON("sreq_1", "github", "use") + `]}`))
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/sreq_1" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(namedRequestJSON("sreq_1", "github", "use")))
			return
		}
		if serveApproveSecretReads(w, r) {
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/secret-requests/sreq_1/approve" {
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"status":422,"title":"Unprocessable Entity","detail":"github allows at most 1h"}`))
	}))
	t.Cleanup(server.Close)

	_, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--for", "1w")
	if err == nil || !strings.Contains(err.Error(), "at most 1h") {
		t.Fatalf("err = %v, want the refusal", err)
	}
}

// A binding that both delivers a variable and may be given on loses only the
// half asked for; a delegation alone is not taken back by a plain unbind.
func TestSecretUnbindTakesBackOneHalf(t *testing.T) {
	both := strings.Replace(bindTestUseBinding, `"delegate":false`, `"delegate":true`, 1)
	var deleted []string
	listing := &bindTestListing{bindings: both}
	server := bindTestServerListing(t, new(map[string]any), &deleted, listing)

	out, err := runBindCommand(t, server, "unbind", "github", "--project-wide", "--delegate")
	if err != nil {
		t.Fatalf("unbind --delegate: %v", err)
	}
	if len(deleted) != 0 || len(listing.patched) != 1 || !reflect.DeepEqual(listing.patched[0], map[string]any{"delegate": false}) {
		t.Fatalf("deleted = %v, patched = %v; want only the delegation turned off", deleted, listing.patched)
	}
	if !strings.Contains(out, "may no longer be given on") || !strings.Contains(out, "stays in GH_TOKEN") {
		t.Fatalf("output = %q", out)
	}

	if _, err := runBindCommand(t, server, "unbind", "github", "--project-wide"); err != nil {
		t.Fatalf("unbind: %v", err)
	}
	if len(deleted) != 0 || len(listing.patched) != 2 || !reflect.DeepEqual(listing.patched[1], map[string]any{"use": false}) {
		t.Fatalf("deleted = %v, patched = %v; want only the variable turned off", deleted, listing.patched)
	}

	listing.bindings = strings.Replace(strings.Replace(bindTestUseBinding, `"use":true`, `"use":false`, 1), `"delegate":false`, `"delegate":true`, 1)
	_, err = runBindCommand(t, server, "unbind", "github", "--project-wide")
	if err == nil || !strings.Contains(err.Error(), "only given on") || !strings.Contains(err.Error(), "--delegate") {
		t.Fatalf("unbind of a delegation alone = %v, want it to say so", err)
	}
}

// `bound` names where a binding comes from as a person does — the discobox's
// name — and escapes what a discobox wrote: a child's variable and routes.
func TestSecretBoundNamesAndEscapes(t *testing.T) {
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/bound-secrets":
			_, _ = w.Write([]byte(`{"boundSecrets":[{"secretId":"sec_1github","secretName":"github","bindingId":"sbd_1","from":"sandbox",` +
				`"fromId":"sbx_nfkv7n8v46gvn7t2","use":true,"delegate":false,"envVar":"EVIL\u001b[2J","routes":[[{"hosts":["x\u001b]0;pwned\u0007.example"]}]]}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/sandboxes/sbx_nfkv7n8v46gvn7t2":
			_, _ = w.Write([]byte(`{"id":"sbx_nfkv7n8v46gvn7t2","projectId":"project-1","createdByUserId":"user-1","displayName":"childbox",` +
				`"config":{"name":"childbox","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},` +
				`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	out, err := runBindCommand(t, server, "bound", "--project-wide")
	if err != nil {
		t.Fatalf("bound: %v", err)
	}
	if !strings.Contains(out, "discobox childbox") || strings.Contains(out, "sbx_nfkv7n8v46gvn7t2") {
		t.Fatalf("output = %q, want the discobox by name", out)
	}
	if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(out, 0x07) {
		t.Fatalf("output = %q, want what the discobox wrote escaped", out)
	}
}

// --route is one route per flag everywhere, read as `secret create --route`
// reads one; a comma inside it is the route's own, joining its hosts.
func TestApproveTakesOneRoutePerFlag(t *testing.T) {
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests":
			_, _ = w.Write([]byte(`{"secretRequests":[` + namedRequestJSON("sreq_1", "github", "use") + `]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/sreq_1":
			_, _ = w.Write([]byte(namedRequestJSON("sreq_1", "github", "use")))
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/sreq_1/approve":
			approved = nil
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"id":"sreq_1","projectId":"project-1","requestedBy":"agent","status":"approved",` +
				`"use":{"outcome":"approved"},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
		case serveApproveSecretReads(w, r):
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	if _, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--route", "api.github.com", "--route", "github.com/repos=blocked"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	want := []any{map[string]any{"hosts": []any{"api.github.com"}}, map[string]any{"hosts": []any{"github.com"}, "paths": []any{"/repos"}, "blocked": true}}
	if !reflect.DeepEqual(usePart(approved)["routes"], want) {
		t.Fatalf("routes = %#v, want %#v", usePart(approved)["routes"], want)
	}
	// A comma belongs to the route: two hosts of one route, not two routes.
	if _, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--route", "a.example,b.example"); err != nil {
		t.Fatalf("approve: %v", err)
	}
	want = []any{map[string]any{"hosts": []any{"a.example", "b.example"}}}
	if !reflect.DeepEqual(usePart(approved)["routes"], want) {
		t.Fatalf("routes = %#v, want %#v", usePart(approved)["routes"], want)
	}
}

// `admin binding update` turns either half of a binding off with --use=false
// or --delegate=false, and spells the variable and lifetime as the person's
// verbs do: --as and --for.
func TestAdminBindingUpdateSpellsThePersonsWords(t *testing.T) {
	var patched map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch || r.URL.Path != "/projects/project-1/secret-bindings/sbd_1" {
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&patched); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(bindTestUseBinding))
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	cmd.SetOut(new(bytes.Buffer))
	cmd.SetErr(new(bytes.Buffer))
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "binding", "update", "sbd_1",
		"--as", "GH_TOKEN", "--for", "1h", "--delegate=false"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("update: %v", err)
	}
	want := map[string]any{"envVar": "GH_TOKEN", "ttlSeconds": float64(3600), "delegate": false}
	if !reflect.DeepEqual(patched, want) {
		t.Fatalf("patched = %#v, want %#v", patched, want)
	}
}

// Approving says what was granted — the binding's routes and lifetime, which
// may be narrower than what the agent asked for — not the ask, part by part:
// a part denied says so, and a part approved narrower than its roles says
// the roles no longer describe it (ADR 26-11-02-022 §§3–4).
func TestApproveSaysWhatWasGranted(t *testing.T) {
	const asked = `{"id":"sreq_1","projectId":"project-1","requestedBy":"agent","status":"pending","sandboxId":"sbx_nfkv7n8v46gvn7t2","name":"github","envName":"GH_TOKEN",` +
		`"use":{"routes":[{"hosts":["172.17.0.1"]}],"policies":[{"file":"roles/local.json","name":"local","digest":"d1","routes":[{"hosts":["172.17.0.1"]}]}]},` +
		`"delegate":{"routes":[{"hosts":["172.17.0.1"]}]},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`
	var approved map[string]any
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests":
			_, _ = w.Write([]byte(`{"secretRequests":[` + asked + `]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-requests/sreq_1":
			_, _ = w.Write([]byte(asked))
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/secret-requests/sreq_1/approve":
			if err := json.NewDecoder(r.Body).Decode(&approved); err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write([]byte(`{"id":"sreq_1","projectId":"project-1","requestedBy":"agent","status":"approved","sandboxId":"sbx_nfkv7n8v46gvn7t2",` +
				`"use":{"outcome":"approved","bindingId":"sbd_1","routes":[{"hosts":["172.17.0.1"]}],"policies":[{"file":"roles/local.json","name":"local","digest":"d1","routes":[{"hosts":["172.17.0.1"]}]}]},` +
				`"delegate":{"outcome":"denied","routes":[{"hosts":["172.17.0.1"]}]},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secret-bindings/sbd_1":
			_, _ = w.Write([]byte(`{"id":"sbd_1","projectId":"project-1","secretId":"sec_1github","secretName":"github",` +
				`"targetKind":"sandbox","targetId":"sbx_nfkv7n8v46gvn7t2","use":true,"delegate":false,"envVar":"GH_TOKEN",` +
				`"routes":[{"hosts":["172.17.0.1"],"paths":["/ok"]}],"expiresAt":"2999-01-01T00:00:00Z",` +
				`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/secrets/sec_1github":
			_, _ = w.Write([]byte(bindTestSecretJSON))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/sandboxes/sbx_nfkv7n8v46gvn7t2":
			_, _ = w.Write([]byte(`{"id":"sbx_nfkv7n8v46gvn7t2","projectId":"project-1","createdByUserId":"user-1","displayName":"childbox",` +
				`"config":{"name":"childbox","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},` +
				`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case serveApproveSecretReads(w, r):
		default:
			t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)

	// Both parts asked: an answer that leaves one out is refused here,
	// naming the flag, and nothing is sent.
	_, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--use", "approve")
	if err == nil || !strings.Contains(err.Error(), "--delegate") || approved != nil {
		t.Fatalf("err = %v, sent %v; want the missing --delegate named and nothing sent", err, approved)
	}
	_, err = runBindCommand(t, server, "request", "approve", "sreq_1")
	if err == nil || !strings.Contains(err.Error(), "--use") {
		t.Fatalf("err = %v, want both answers asked for", err)
	}

	out, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--use", "approve", "--delegate", "deny", "--route", "172.17.0.1/ok", "--for", "1h")
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if use, _ := approved["use"].(map[string]any); use["decision"] != "approve" || use["ttlSeconds"] != float64(3600) || use["routes"] == nil {
		t.Fatalf("use answer = %#v", approved["use"])
	}
	if delegate, _ := approved["delegate"].(map[string]any); delegate["decision"] != "deny" || delegate["ttlSeconds"] != nil {
		t.Fatalf("delegate answer = %#v, want a bare deny", approved["delegate"])
	}
	for _, want := range []string{
		"github is now GH_TOKEN in childbox, sent to 172.17.0.1/ok", "it lasts",
		"The delegate part is denied",
		"roles no longer describe it",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("output = %q, want %q", out, want)
		}
	}

	// --raw is the use part's: refused when the use part is denied.
	if _, err := runBindCommand(t, server, "request", "approve", "sreq_1", "--use", "deny", "--delegate", "approve", "--raw", "env"); err == nil || !strings.Contains(err.Error(), "--raw") {
		t.Fatalf("err = %v, want --raw refused on a denied use part", err)
	}
}

// `admin box create -s` says where each inline secret is sent once the create
// has succeeded, and nothing for one that failed.
func TestAdminBoxCreateReportsInlineSecretsOnlyOnceCreated(t *testing.T) {
	for _, fail := range []bool{true, false} {
		server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/skills-sources" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"skillsSources":[]}`))
				return
			}
			if r.Method != http.MethodPost || r.URL.Path != "/projects/project-1/sandboxes" {
				t.Fatalf("unexpected request = %s %s", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			if fail {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"status":400,"title":"Bad Request","detail":"no"}`))
				return
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"sbx_nfkv7n8v46gvn7t2","projectId":"project-1","createdByUserId":"user-1","displayName":"box",` +
				`"config":{"name":"box","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},` +
				`"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		}))
		cmd := NewRootCommand()
		var errOut bytes.Buffer
		cmd.SetOut(new(bytes.Buffer))
		cmd.SetErr(&errOut)
		cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "box", "create", "--name", "box", "-s", "DB_PASS=hunter2@corp.example"})
		err := cmd.Execute()
		server.Close()
		said := strings.Contains(errOut.String(), "DB_PASS: stored, sent to corp.example")
		if fail && (err == nil || said) {
			t.Fatalf("failed create: err = %v, stderr = %q; want the failure and nothing said stored", err, errOut.String())
		}
		if !fail && (err != nil || !said) {
			t.Fatalf("create: err = %v, stderr = %q; want where DB_PASS is sent", err, errOut.String())
		}
	}
}

// A discobox names itself, so the name an approval prints is escaped in
// every sentence that carries it (cli/REVIEW.md).
func TestWriteBoundEscapesTheDiscoboxName(t *testing.T) {
	binding := &apimodel.SecretBinding{SecretName: apiclientgen.NewOptString("github"), Use: true, Delegate: true, EnvVar: apiclientgen.NewOptString("GH_TOKEN")}
	var out bytes.Buffer
	if err := writeBound(&out, binding, &apimodel.Secret{Name: "github"}, bindingTarget{kind: apiclientgen.CreateSecretBindingBodyTargetKindSandbox, said: "box\x1b[2J"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if strings.ContainsRune(out.String(), 0x1b) || strings.Count(out.String(), `box\x1b[2J`) != 3 {
		t.Fatalf("output = %q, want the name escaped in all three sentences", out.String())
	}
}

// A value handed over in its variable reaches only a process started after
// it, so binding it to a discobox says that a running one, its harness
// included, reads it from the file env names in VAR_FILE (ADR 26-12-01-794).
func TestWriteBoundSaysARunningHarnessReadsARawValueFromItsFile(t *testing.T) {
	binding := &apimodel.SecretBinding{SecretName: apiclientgen.NewOptString("archil"), Use: true, EnvVar: apiclientgen.NewOptString("ARCHIL_API_KEY"), Raw: apiclientgen.NewOptSecretBindingRaw(apiclientgen.SecretBindingRawEnv)}
	var out bytes.Buffer
	if err := writeBound(&out, binding, &apimodel.Secret{Name: "archil"}, bindingTarget{kind: apiclientgen.CreateSecretBindingBodyTargetKindSandbox, said: "box"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := `Every process started in box from now on has it in ARCHIL_API_KEY. One already running, a harness included, does not; it reads the value from the file eval "$(discobox-access env)" names in ARCHIL_API_KEY_FILE.`
	if !strings.Contains(out.String(), want) {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

// --use-as says how an approved use part is granted (ADR 26-11-03-329 §4):
// sent only when given, so left out the server grants it as the request
// asked; refused on a use part denied or a request with none.
func TestApproveUseAsSaysHowTheUsePartIsGranted(t *testing.T) {
	ask := func(add bool, parts ...string) *apimodel.SecretRequest {
		request := &apimodel.SecretRequest{ID: "request-1"}
		for _, part := range parts {
			switch part {
			case "use":
				request.Use = apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{Add: apiclientgen.NewOptBool(add)})
			case "delegate":
				request.Delegate = apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{})
			}
		}
		return request
	}
	answer := func(use string, as bindingplan.As) approvalAnswer {
		a := approvalAnswer{lifetime: lifetime.NewFlag(), useAs: asFlag{value: as}}
		if use != "" {
			_ = a.use.Set(use)
		}
		return a
	}
	body, err := approvalBody(ask(true, "use"), answer("", ""))
	if err != nil {
		t.Fatal(err)
	}
	if part, _ := body.Use.Get(); part.As.Set {
		t.Fatalf("use part = %+v, want no way sent when none is given", part)
	}
	if got := grantedAs(ask(true, "use"), body.Use); got != bindingplan.Add {
		t.Fatalf("granted as %q, want what the request asked, add", got)
	}
	body, err = approvalBody(ask(true, "use"), answer("", bindingplan.Replace))
	if err != nil {
		t.Fatal(err)
	}
	if part, _ := body.Use.Get(); part.As.Or("") != apiclientgen.SecretRequestPartDecisionAsReplace {
		t.Fatalf("use part = %+v, want it sent as a replacement", part)
	}
	if got := grantedAs(ask(true, "use"), body.Use); got != bindingplan.Replace {
		t.Fatalf("granted as %q, want the answer's way, replace", got)
	}
	if _, err := approvalBody(ask(false, "use"), answer("deny", bindingplan.Add)); err == nil || !strings.Contains(err.Error(), "--use-as") {
		t.Fatalf("--use-as on a denied use part = %v, want it refused naming the flag", err)
	}
	if _, err := approvalBody(ask(false, "delegate"), answer("", bindingplan.Add)); err == nil || !strings.Contains(err.Error(), "--use-as") {
		t.Fatalf("--use-as on a request only to delegate = %v, want it refused naming the flag", err)
	}
}

// --replaces names the binding of another secret an approval rebinds the
// variable from (ADR 26-11-19-927 §2): sent on an approved use part granted
// as a replacement, refused with an addition or a denial.
func TestApproveReplacesNamesTheBindingItRebinds(t *testing.T) {
	request := &apimodel.SecretRequest{ID: "request-1", Use: apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{})}
	answer := approvalAnswer{lifetime: lifetime.NewFlag(), replaces: "sbd_old"}
	body, err := approvalBody(request, answer)
	if err != nil {
		t.Fatal(err)
	}
	if part, _ := body.Use.Get(); part.Replaces.Or("") != "sbd_old" {
		t.Fatalf("use part = %+v, want it to name sbd_old", part)
	}
	added := answer
	added.useAs = asFlag{value: bindingplan.Add}
	if _, err := approvalBody(request, added); err == nil || !strings.Contains(err.Error(), "--replaces") {
		t.Fatalf("--replaces with --use-as add = %v, want it refused", err)
	}
	denied := answer
	_ = denied.use.Set("deny")
	if _, err := approvalBody(request, denied); err == nil || !strings.Contains(err.Error(), "--replaces") {
		t.Fatalf("--replaces on a denied use part = %v, want it refused", err)
	}
}

// A rebind is said with both secrets and their routes, what the replaced
// binding loses and keeps, the value it handed over, and the sentinel (ADR
// 26-11-19-927 §6).
func TestARebindSaysBothSecretsAndWhatTheOldBindingKeeps(t *testing.T) {
	route := []apimodel.SecretRoute{{Hosts: []string{"api.github.com"}}}
	view := &rebindView{
		envVar:   "GH_TOKEN",
		replaced: apimodel.SecretBinding{ID: "sbd_old", Use: true, Delegate: true, Raw: apiclientgen.NewOptSecretBindingRaw(apiclientgen.SecretBindingRawEnv)},
		from:     apimodel.Secret{ID: "sec_a", Name: "personal", Routes: apiclientgen.NewOptNilSecretRouteArray(route), Format: apiclientgen.NewOptString("ghp_{alnum:36}")},
		to:       apimodel.Secret{ID: "sec_b", Name: "team", Routes: apiclientgen.NewOptNilSecretRouteArray(route), Format: apiclientgen.NewOptString("ghp_{alnum:36}")},
		toRoutes: "(the secret's)",
		plan:     bindingplan.Plan{Steps: []bindingplan.Step{{Binding: bindingplan.Binding{ID: "sbd_old", Use: true, Delegate: true}, Fate: bindingplan.LosesUse}}},
		byID:     map[string]apimodel.SecretBinding{"sbd_old": {ID: "sbd_old"}},
		handedOn: 2, sentinel: sentinelKept,
	}
	var out bytes.Buffer
	view.write(&out, false)
	for _, want := range []string{"GH_TOKEN moves from personal (sec_a) to team (sec_b)", "secret personal: api.github.com", "secret team: api.github.com",
		"sbd_old (sent to (the secret's), with no expiry) loses its use in GH_TOKEN", "value stays with processes already running",
		"its delegation of personal, and the 2 bindings handed on under it", "kept; running processes switch to team"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("rebind = %q, want %q", out.String(), want)
		}
	}
}

// The bound listing marks an addition after the binding it stacks on, and
// one that does not apply with why (ADR 26-11-03-329 §2).
func TestBoundListsAdditionsAfterWhatTheyStackOn(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	route := [][]apimodel.SecretRoute{{{Hosts: []string{"api.github.com"}}}}
	bound := []apimodel.BoundSecret{
		{BindingId: "sbd_base", SecretId: "sec_1", SecretName: apiclientgen.NewOptString("github"), From: apiclientgen.BoundSecretFromHarnessConfig, FromId: "hc-1", Use: true, EnvVar: apiclientgen.NewOptString("GH_TOKEN"), Routes: route},
		{BindingId: "sbd_add", SecretId: "sec_1", SecretName: apiclientgen.NewOptString("github"), From: apiclientgen.BoundSecretFromSandbox, FromId: "sbx-1", Use: true, Adds: apiclientgen.NewOptBool(true), EnvVar: apiclientgen.NewOptString("GH_TOKEN"), Routes: route, ExpiresAt: apiclientgen.NewOptDateTime(now.Add(time.Hour))},
		{BindingId: "sbd_npm", SecretId: "sec_2", SecretName: apiclientgen.NewOptString("npm"), From: apiclientgen.BoundSecretFromSandbox, FromId: "sbx-1", Use: true, Adds: apiclientgen.NewOptBool(true), EnvVar: apiclientgen.NewOptString("GH_TOKEN"), Routes: route,
			NotApplied: apiclientgen.NewOptString("GH_TOKEN is delivered by a binding of another secret")},
	}
	var out bytes.Buffer
	if err := writeBoundSecrets(&out, bound, map[string]string{"hc-1": "codex", "sbx-1": "box"}, now); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	base, added, unapplied := strings.Index(text, "GH_TOKEN  "), strings.Index(text, "GH_TOKEN (+ added)"), strings.Index(text, "GH_TOKEN (+ added, not applied)")
	if base < 0 || added < base || unapplied < added {
		t.Fatalf("listing:\n%s\nwant the base, then its addition, then the one not applied", text)
	}
	if !strings.Contains(text, "addition sbd_npm does not apply: GH_TOKEN is delivered by a binding of another secret") {
		t.Fatalf("listing:\n%s\nwant why the addition does not apply", text)
	}
}

// A plain binding that does not apply, one stored in a variable the discobox
// runs on (#1545), is marked and its reason given as a binding's; one that
// delegates as well is marked as delegating still.
func TestBoundListsAPlainBindingThatDoesNotApply(t *testing.T) {
	now := time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC)
	bound := []apimodel.BoundSecret{{BindingId: "sbd_path", SecretId: "sec_1", SecretName: apiclientgen.NewOptString("github"), From: apiclientgen.BoundSecretFromSandbox, FromId: "sbx-1", Use: true,
		EnvVar: apiclientgen.NewOptString("PATH"), NotApplied: apiclientgen.NewOptString("PATH is a variable the discobox runs on, so no credential is delivered in it")}}
	var out bytes.Buffer
	if err := writeBoundSecrets(&out, bound, map[string]string{"sbx-1": "box"}, now); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	if !strings.Contains(text, "PATH (not applied)") || !strings.Contains(text, "binding sbd_path does not apply: PATH is a variable the discobox runs on") {
		t.Fatalf("listing:\n%s\nwant the binding marked not applied, with why", text)
	}

	// One that delegates too says only its use is not applied.
	bound[0].Delegate = true
	out.Reset()
	if err := writeBoundSecrets(&out, bound, map[string]string{"sbx-1": "box"}, now); err != nil {
		t.Fatal(err)
	}
	text = out.String()
	if !strings.Contains(text, "PATH (+ delegate) (use not applied)") || !strings.Contains(text, "binding sbd_path delivers nothing here: PATH is a variable the discobox runs on, so no credential is delivered in it; what it delegates still applies") {
		t.Fatalf("listing:\n%s\nwant the use alone marked not applied, its delegation standing", text)
	}
}

// Explicit forever must be sent as zero, rather than omitted (which defaults
// to a finite grant), for either an explicit addition or the request's default.
func TestApproveAdditionForeverSendsExplicitZero(t *testing.T) {
	for _, as := range []bindingplan.As{"", bindingplan.Add} {
		t.Run(string(as), func(t *testing.T) {
			request := &apimodel.SecretRequest{ID: "request-1", Use: apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{Add: apiclientgen.NewOptBool(true)})}
			answer := approvalAnswer{lifetime: lifetime.NewFlag(), useAs: asFlag{value: as}}
			if err := answer.lifetime.Set("forever"); err != nil {
				t.Fatal(err)
			}
			body, err := approvalBody(request, answer)
			if err != nil {
				t.Fatal(err)
			}
			part := body.Use.Value
			if !part.TtlSeconds.Set || part.TtlSeconds.Value != 0 || grantedAs(request, body.Use) != bindingplan.Add {
				t.Fatalf("use = %+v, want an addition with explicit zero lifetime", part)
			}
		})
	}
}

func TestApprovalScopesAreIndependentAndRejectConflictingFlags(t *testing.T) {
	request := &apimodel.SecretRequest{Use: apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{}), Delegate: apiclientgen.NewOptSecretRequestPart(apimodel.SecretRequestPart{})}
	answer := approvalAnswer{use: decisionFlag{value: "approve"}, delegate: decisionFlag{value: "deny"}, useScope: scopeFlag{value: "anywhere"}, lifetime: lifetime.NewFlag()}
	body, err := approvalBody(request, answer)
	if err != nil || body.Use.Value.Scope.Or("") != "anywhere" || body.Delegate.Value.Scope.Set {
		t.Fatalf("body=%+v, %v", body, err)
	}
	answer.useRoutes = []apimodel.SecretRouteInput{{Hosts: []string{"github.com"}}}
	if _, err := approvalBody(request, answer); err == nil || !strings.Contains(err.Error(), "--use-scope routes") {
		t.Fatalf("conflict = %v", err)
	}
	answer.useRoutes = nil
	answer.delegateScope = scopeFlag{value: "hosts"}
	if _, err := approvalBody(request, answer); err == nil {
		t.Fatal("scope on denied delegate accepted")
	}
}

func TestSandboxApprovalNeedsNoChildBindingReads(t *testing.T) {
	const receipt = `{"bindingId":"bind_1","requestId":"sreq_1","secretId":"sec_1","secretName":"github","sandboxId":"sbx_child","envVar":"GH_TOKEN","parentId":"bind_parent","actor":"sbx_lead","at":"2026-11-05T00:00:00Z","routeLists":[[{"hosts":["api.github.com"]}]]}`
	asked := pendingRequestJSON("sreq_1", "use")
	posted := false
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /projects/project-1/secret-requests":
			fmt.Fprintf(w, `{"secretRequests":[%s]}`, asked)
		case "GET /projects/project-1/secret-requests/sreq_1":
			fmt.Fprint(w, asked)
		case "GET /projects/project-1/secrets":
			fmt.Fprint(w, `{"secrets":[`+bindTestSecretJSON+`]}`)
		case "POST /projects/project-1/secret-requests/sreq_1/approve":
			posted = true
			fmt.Fprintf(w, `{"id":"sreq_1","projectId":"project-1","requestedBy":"agent","status":"approved","use":{"outcome":"approved","bindingId":"bind_1","approvedScope":"hosts","receipt":%s},"createdAt":"2026-11-05T00:00:00Z","updatedAt":"2026-11-05T00:00:00Z"}`, receipt)
		default:
			t.Errorf("forbidden or unexpected read: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(403)
		}
		return w.Result(), nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	out, err := runBindCommand(t, &httptest.Server{URL: "https://api.discobox.internal"}, "request", "approve", "sreq_1", "--secret", "github", "--use-scope", "hosts")
	if err != nil || !posted || !strings.Contains(out, "Approved by sbx_lead") || !strings.Contains(out, "bind_parent") || !strings.Contains(out, "use scope is hosts") {
		t.Fatalf("posted=%v output=%q err=%v", posted, out, err)
	}
}

func TestHistoryKeepsEventAndGrantAttributionSeparate(t *testing.T) {
	const body = `{"secretBindingEvents":[{"id":"event_1","projectId":"project-1","bindingId":"bind_1","actor":"person_later","event":"updated","at":"2026-11-06T00:00:00Z","binding":{"id":"bind_1","projectId":"project-1","secretId":"sec_1","targetKind":"sandbox","targetId":"sbx_child","use":true,"delegate":false,"createdAt":"2026-11-05T00:00:00Z","updatedAt":"2026-11-06T00:00:00Z","receipt":{"bindingId":"bind_1","secretId":"sec_1","secretName":"github","sandboxId":"sbx_child","envVar":"GH","parentId":"bind_parent","actor":"sbx_original","at":"2026-11-05T00:00:00Z","routeLists":[[{"hosts":["api.github.com"]}]]}}} ]}`
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}))
	defer server.Close()
	client, err := apiclientgen.NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	ds := &apiDataSource{client: client, projectID: "project-1"}
	history, err := ds.BindingHistory(context.Background(), "", "sec_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Actor != "person_later" || history[0].At.Day() != 6 || history[0].GrantedBy != "sbx_original" || history[0].GrantedAt.Day() != 5 {
		t.Fatalf("history = %+v", history)
	}
}

// A binding in its last minute is still live: it reads as the seconds it has
// left, never as lapsed or as lasting forever.
func TestBindingInItsLastMinuteReadsAsSecondsLeft(t *testing.T) {
	now := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	expires := apiclientgen.NewOptDateTime(now.Add(20 * time.Second))
	if got := bindingLastsText(expires, now); !strings.HasPrefix(got, "lasts 20 seconds") {
		t.Errorf("bindingLastsText = %q, want it to last 20 seconds", got)
	}
	route := [][]apimodel.SecretRoute{{{Hosts: []string{"example.com"}}}}
	bound := []apimodel.BoundSecret{{BindingId: "sbd_1", SecretId: "sec_1", SecretName: apiclientgen.NewOptString("dur"), From: apiclientgen.BoundSecretFromSandbox, FromId: "sbx-1", Use: true, EnvVar: apiclientgen.NewOptString("DUR"), Routes: route, ExpiresAt: expires}}
	var out bytes.Buffer
	if err := writeBoundSecrets(&out, bound, map[string]string{"sbx-1": "box"}, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "20 seconds left") {
		t.Errorf("listing:\n%s\nwant 20 seconds left", out.String())
	}

	// One the server still lists but the clock already sees as past (skew, or
	// a read at the moment it lapses) is lapsed, never "forever left".
	for _, at := range []time.Time{now, now.Add(-time.Second)} {
		bound[0].ExpiresAt = apiclientgen.NewOptDateTime(at)
		out.Reset()
		if err := writeBoundSecrets(&out, bound, map[string]string{"sbx-1": "box"}, now); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "lapsed") || strings.Contains(out.String(), "forever") {
			t.Errorf("listing with the expiry %v from now:\n%s\nwant lapsed", at.Sub(now), out.String())
		}
	}
}
