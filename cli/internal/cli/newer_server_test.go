package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ogen-go/ogen/ogenerrors"

	"github.com/discobox-ai/discobox/internal/hostid"
)

// Two release versions settle whether the server is newer; without them, a
// field this CLI does not know is the sign.
func TestServerIsNewer(t *testing.T) {
	unknownField := errors.New(`decode Sandbox: callback: unexpected field "addedLater"`)
	other := errors.New(`decode Sandbox: callback: invalid: state (unexpected value)`)
	for _, tc := range []struct {
		name           string
		err            error
		client, server string
		want           bool
	}{
		{"newer release", other, "v0.19.5", "v0.20.0", true},
		{"same release, unknown field", unknownField, "v0.19.5", "v0.19.5", false},
		{"older release, unknown field", unknownField, "v0.20.0", "v0.19.5", false},
		{"main build newer than the release before", other, "v0.19.5", "v0.19.6-main.3.gabcdef0", true},
		{"development client, unknown field", unknownField, "0123456789ab", "v99.0.0", true},
		{"development client, other decode error", other, "0123456789ab", "v99.0.0", false},
		{"server did not say which it is, unknown field", unknownField, "v0.19.5", "", true},
		{"server did not say which it is, other decode error", other, "v0.19.5", "", false},
	} {
		if got := serverIsNewer(tc.err, tc.client, tc.server); got != tc.want {
			t.Errorf("%s: serverIsNewer = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A server newer than this CLI answered, so a message about the servers a
// listing is missing does not file it with the ones that did not.
func TestUnansweredWhyTellsNewerServersFromSilentOnes(t *testing.T) {
	silent := unansweredServer{server: &server{name: "beta"}, err: errors.New("connection refused")}
	newer := unansweredServer{server: &server{name: "gamma"}, err: &newerServer{server: "gamma", version: "v99.0.0", client: "v0.19.5", err: errors.New("decode")}}
	got := unansweredWhy([]unansweredServer{silent, newer})
	if !strings.Contains(got, "beta did not answer") || !strings.Contains(got, "older than gamma (v99.0.0)") || !strings.Contains(got, "upgrade the CLI") || strings.Contains(got, "gamma did not") {
		t.Fatalf("unansweredWhy = %q", got)
	}
}

// A newer server's enum value this CLI does not know decodes and then fails
// validation; from a server reporting a newer release than the CLI's, that is
// as much a server newer than the CLI as an unknown field.
func TestAnUnknownEnumValueFromANewerServerSaysToUpgradeTheCLI(t *testing.T) {
	setVersion(t, "v0.19.5")
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	inner := fakeServerHandler("alpha", sandboxA)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"v99.0.0"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes"):
			w.Header().Set("Content-Type", "application/json")
			row := listedSandboxJSON(sandboxA, "2026-01-01T00:00:00Z")
			if !strings.Contains(row, `"state":"ready"`) {
				t.Errorf("listed sandbox has no ready runtime state to replace: %s", row)
			}
			row = strings.Replace(row, `"state":"ready"`, `"state":"addedLater"`, 1)
			_, _ = w.Write([]byte(`{"sandboxes":[` + row + `]}`))
		default:
			inner.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(primary.Close)
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	set, err := app.servers()
	if err != nil {
		t.Fatal(err)
	}
	_, err = set[0].listSandboxes(context.Background(), sandboxFilter{}, false)
	var newer *newerServer
	if !errors.As(err, &newer) || newer.version != "v99.0.0" {
		t.Fatalf("listing error = %v, want the CLI said to be older than v99.0.0", err)
	}
}

// Any command, not only a listing, that cannot read the server's answer says
// the CLI is older than the server.
func TestAnyCommandThatCannotReadANewerServerSaysToUpgradeTheCLI(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"v99.0.0"}`))
	}))
	t.Cleanup(srv.Close)
	app := &App{serverURL: srv.URL}
	decodeErr := fmt.Errorf("list harnesses: %w", &ogenerrors.DecodeBodyError{ContentType: "application/json", Err: errors.New(`unexpected field "addedLater"`)})
	err := app.explainUndecodable(context.Background(), "the server", decodeErr)
	if err == nil || !strings.Contains(err.Error(), "older than the server (v99.0.0)") || !strings.Contains(err.Error(), "upgrade the CLI") {
		t.Fatalf("explainUndecodable = %v", err)
	}
	// Said once: an error that already says it is passed on as it is.
	if again := app.explainUndecodable(context.Background(), "the server", err); !errors.Is(again, err) {
		t.Fatalf("explainUndecodable of its own answer = %v, want it unchanged", again)
	}
	// A server that is not newer is left with its own error.
	plain := errors.New("connection refused")
	if got := app.explainUndecodable(context.Background(), "the server", plain); !errors.Is(got, plain) {
		t.Fatalf("explainUndecodable of a transport error = %v", got)
	}
}

// The primary's App is marked as aimed elsewhere once an App made for another
// server builds its client to send it something — not when that App is
// merely made, as the server set makes one per registered server — which is
// what keeps Execute from asking the primary about a failure another server's
// answer may have caused.
func TestTheAppIsAimedElsewhereOnceAnotherServerIsAsked(t *testing.T) {
	app := &App{serverURL: "http://127.0.0.1:1"}
	other := app.forServer("http://127.0.0.1:2")
	if app.aimedElsewhere.Load() {
		t.Fatal("making an App for another server marked the primary's as aimed elsewhere")
	}
	third := other.forServer("http://127.0.0.1:3")
	if third.madeFrom != app {
		t.Fatal("an App made from another server's is not tied to the primary's")
	}
	if _, err := other.apiClient(); err != nil {
		t.Fatal(err)
	}
	if !app.aimedElsewhere.Load() {
		t.Fatal("asking another server did not mark the primary's App")
	}
	if other.aimedElsewhere.Load() {
		t.Fatal("the other server's App is marked as aimed elsewhere")
	}
}
