package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/cli/internal/tui"
	"github.com/discobox-ai/discobox/internal/hostid"
	"github.com/discobox-ai/discobox/pkg/endpoint"
)

const (
	sandboxA = "sbx_9qk5n25t2hh2rv0a"
	sandboxB = "sbx_9qk5n25t2hh2rv0b"
	sandboxC = "sbx_9qk5n25t2hh2rv0c"
)

// listedSandboxJSON is one discobox the way a server lists it.
func listedSandboxJSON(id, created string) string {
	// Named after its ID's last character, so a test can tell the name from
	// the ID.
	name := "box-" + id[len(id)-1:]
	return fmt.Sprintf(`{"id":%q,"projectId":"project-1","createdByUserId":"user-1","displayName":%q,`+
		`"config":{"name":%q,"image":""},"runtime":{"state":"ready","runtimeState":"running","displayState":"running",`+
		`"desiredState":"present","generation":1,"observedGeneration":1},"createdAt":%q,"updatedAt":%q}`,
		id, name, name, created, created)
}

// fakeServerHandler answers what listing, finding and registering ask a
// server: what it is called, its projects, and its discoboxes.
func fakeServerHandler(name string, sandboxIDs ...string) http.Handler {
	return fakePeerServerHandler(name, "", sandboxIDs...)
}

// fakePeerServerHandler is fakeServerHandler for a server that listens for
// peers as peerID.
func fakePeerServerHandler(name, peerID string, sandboxIDs ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/server":
			_, _ = fmt.Fprintf(w, `{"name":%q}`, name)
		case r.Method == http.MethodGet && r.URL.Path == "/peer":
			if peerID == "" {
				_, _ = w.Write([]byte(`{}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"peerId":%q}`, peerID)
		case r.Method == http.MethodGet && r.URL.Path == "/projects":
			_, _ = w.Write([]byte(`{"projects":[]}`))
		case r.URL.Path == "/ssh":
			_, _ = w.Write([]byte(sshConfigEnabledIngress))
		case strings.HasSuffix(r.URL.Path, "/ssh-keys"):
			if r.Method == http.MethodPost {
				_, _ = fmt.Fprintf(w, `{"id":"sshkey_1","projectId":%q,"publicKey":"ssh-ed25519 AAAA","fingerprint":"SHA256:test","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`, fakeProjectID(name))
				return
			}
			_, _ = w.Write([]byte(`{"sshKeys":[]}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/") && strings.Count(r.URL.Path, "/") == 2:
			// Whatever project was asked for, this server's own: the files a
			// sync writes are named by what the server says it is.
			_, _ = fmt.Fprintf(w, `{"id":%q,"name":"P","ownerUserId":"user-1","default":false,`+
				`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`, fakeProjectID(name))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/") && strings.HasSuffix(r.URL.Path, "/approval-requests"):
			// One request waiting on each discobox, named for the server, so a
			// test can tell whose inbox a request came from.
			rows := make([]string, 0, len(sandboxIDs))
			for _, id := range sandboxIDs {
				rows = append(rows, fmt.Sprintf(`{"kind":"credential","credential":{"id":"sreq_%s_%s","projectId":%q,"sandboxId":%q,"requestedBy":"agent","status":"pending",`+
					`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}}`, name, id, fakeProjectID(name), id))
			}
			_, _ = fmt.Fprintf(w, `{"approvalRequests":[%s]}`, strings.Join(rows, ","))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/") && strings.HasSuffix(r.URL.Path, "/sandboxes"):
			rows := make([]string, 0, len(sandboxIDs))
			for i, id := range sandboxIDs {
				rows = append(rows, listedSandboxJSON(id, fmt.Sprintf("2026-01-0%dT00:00:00Z", i+1)))
			}
			_, _ = fmt.Fprintf(w, `{"sandboxes":[%s]}`, strings.Join(rows, ","))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

// fakeProjectID is the project one fake server reports, which is what names
// the files a config sync writes for it.
func fakeProjectID(server string) string {
	return "proj_" + sanitizeServerName(server)
}

func fakeServer(t *testing.T, name string, sandboxIDs ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(fakeServerHandler(name, sandboxIDs...))
	t.Cleanup(server.Close)
	return server
}

// deadServer is an address no request gets an answer at. Its listener stays
// open until the test ends, so no later test server is given the same port.
// It accepts each connection and closes it without a response, so a caller
// sees an EOF, not a refused connection.
func deadServer(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func commandForTest() (*cobra.Command, *bytes.Buffer) {
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	return cmd, &stderr
}

// A listing is every server's, each discobox named by the server it is on, and
// a server registered under a second address lists nothing twice.
func TestListEveryServerListsEachServerOnce(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "Alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB, sandboxA)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	listed, unreachable, err := app.listEveryServer(context.Background(), sandboxFilter{})
	if err != nil {
		t.Fatalf("listEveryServer() error = %v", err)
	}
	if len(unreachable) != 0 {
		t.Fatalf("unreachable = %+v, want none", unreachable)
	}
	got := map[string]string{}
	for _, row := range listed {
		got[row.sandbox.ID] = row.server.name
	}
	// The primary nobody registered goes by the name it offers.
	want := map[string]string{sandboxA: "Alpha", sandboxB: "beta"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("listed = %v, want %v", got, want)
	}
}

// A registered server that does not answer costs the listing its own
// discoboxes and nothing else; the primary not answering fails it, as it
// always did.
func TestListEveryServerLeavesOutARegisteredServerThatDoesNotAnswer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	registerForTest(t, registeredServer{Name: "gone", Address: deadServer(t)})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	listed, unreachable, err := app.listEveryServer(context.Background(), sandboxFilter{})
	if err != nil {
		t.Fatalf("listEveryServer() error = %v", err)
	}
	if len(listed) != 1 || listed[0].sandbox.ID != sandboxA {
		t.Fatalf("listed = %+v, want the primary's discobox", listed)
	}
	if len(unreachable) != 1 || unreachable[0].server.name != "gone" {
		t.Fatalf("unreachable = %+v, want gone", unreachable)
	}

	app = &App{serverURL: deadServer(t), projectID: "project-1"}
	if _, _, err := app.listEveryServer(context.Background(), sandboxFilter{}); err == nil {
		t.Fatal("listEveryServer() succeeded with the primary down")
	}
}

// shortenRegisteredServerTimeout keeps a test of the limit on a registered
// server's silence from waiting it out in full.
func shortenRegisteredServerTimeout(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := registeredServerTimeout
	registeredServerTimeout = limit
	t.Cleanup(func() { registeredServerTimeout = previous })
}

// tricklingServer starts its listing at once and keeps sending it, a piece at
// a time, for sendFor: a large listing on a slow link, not a server that has
// gone quiet.
func tricklingServer(t *testing.T, name string, sendFor time.Duration, sandboxIDs ...string) *httptest.Server {
	t.Helper()
	answers := fakeServerHandler(name, sandboxIDs...)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/sandboxes") {
			answers.ServeHTTP(w, r)
			return
		}
		full := httptest.NewRecorder()
		answers.ServeHTTP(full, r)
		body := full.Body.Bytes()
		w.Header().Set("Content-Type", "application/json")
		const pieces = 50
		size := len(body)/pieces + 1
		for len(body) > 0 {
			n := min(size, len(body))
			if _, err := w.Write(body[:n]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			body = body[n:]
			select {
			case <-time.After(sendFor / pieces):
			case <-r.Context().Done():
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// A registered server still sending its listing has answered: its discoboxes
// are found however long the transfer takes, in the listing of every server,
// in one narrowed to it, and by ID. The three are asked at once, so the test
// takes one transfer's time.
func TestARegisteredServerStillSendingIsWaitedFor(t *testing.T) {
	// What keeps the transfer alive is the limit less the gap between two
	// writes, so the limit is seconds: a loaded runner stalls for less.
	shortenRegisteredServerTimeout(t, 4*time.Second)
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	large := tricklingServer(t, "beta", 6*time.Second, sandboxB, sandboxC)
	registerForTest(t, registeredServer{Name: "beta", Address: large.URL})

	listing := func(on string) func(*App) error {
		return func(app *App) error {
			listed, unreachable, err := app.listEveryServer(context.Background(), sandboxFilter{server: on})
			if err != nil {
				return err
			}
			for _, silent := range unreachable {
				return fmt.Errorf("%s was left out while it was still sending: %w", silent.server.name, silent.err)
			}
			got := map[string]bool{}
			for _, row := range listed {
				got[row.sandbox.ID] = true
			}
			if !got[sandboxB] || !got[sandboxC] {
				return fmt.Errorf("listed = %v, want both of beta's discoboxes", got)
			}
			return nil
		}
	}
	var wg sync.WaitGroup
	for name, ask := range map[string]func(*App) error{
		"every server": listing(""),
		"beta alone":   listing("beta"),
		"by ID": func(app *App) error {
			set, err := app.servers()
			if err != nil {
				return err
			}
			found, _, sandboxID, _, err := app.findOnEveryServer(context.Background(), set, sandboxB)
			if err != nil {
				return err
			}
			if found.name != "beta" || sandboxID != sandboxB {
				return fmt.Errorf("found %s on %s, want %s on beta", sandboxID, found.name, sandboxB)
			}
			return nil
		},
	} {
		wg.Go(func() {
			started := time.Now()
			if err := ask(&App{serverURL: primary.URL, projectID: "project-1"}); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			// Otherwise a limit on the whole request would pass too.
			if took := time.Since(started); took <= registeredServerTimeout {
				t.Errorf("%s: took %s, want a transfer longer than the %s limit", name, took, registeredServerTimeout)
			}
		})
	}
	wg.Wait()
}

// stallingServer sends the start of its listing and then nothing more.
func stallingServer(t *testing.T) *httptest.Server {
	t.Helper()
	gone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandboxes":[`))
		w.(http.Flusher).Flush()
		select {
		case <-gone:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(gone) })
	return server
}

// A registered server that goes quiet, before its answer or partway through
// it, holds the others' discoboxes back for the limit and no longer.
func TestListEveryServerLeavesOutARegisteredServerThatGoesSilent(t *testing.T) {
	shortenRegisteredServerTimeout(t, 500*time.Millisecond)
	for name, silentServer := range map[string]func(*testing.T) *httptest.Server{
		"never answers": func(t *testing.T) *httptest.Server {
			server, _ := hangingServer(t)
			return server
		},
		"stops partway": stallingServer,
	} {
		t.Run(name, func(t *testing.T) {
			useTempServersFile(t)
			primary := fakeServer(t, "alpha", sandboxA)
			registerForTest(t, registeredServer{Name: "beta", Address: silentServer(t).URL})

			// A limit that never fires fails the test rather than hanging it.
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			app := &App{serverURL: primary.URL, projectID: "project-1"}
			listed, unreachable, err := app.listEveryServer(ctx, sandboxFilter{})
			if err != nil {
				t.Fatalf("listEveryServer() error = %v", err)
			}
			if ctx.Err() != nil {
				t.Fatal("listEveryServer() waited on a silent server past its limit")
			}
			if len(listed) != 1 || listed[0].sandbox.ID != sandboxA {
				t.Fatalf("listed = %+v, want the primary's discobox", listed)
			}
			if len(unreachable) != 1 || unreachable[0].server.name != "beta" {
				t.Fatalf("unreachable = %+v, want beta", unreachable)
			}
			if err := unreachable[0].err; !strings.Contains(err.Error(), "nothing arrived for 500ms") || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("err = %v, want the silence named, as a deadline", err)
			}
		})
	}
}

// shortenRegisteredServerTotalTimeout keeps a test of the limit on a
// registered server's whole answer from waiting it out in full.
func shortenRegisteredServerTotalTimeout(t *testing.T, limit time.Duration) {
	t.Helper()
	previous := registeredServerTotalTimeout
	registeredServerTotalTimeout = limit
	t.Cleanup(func() { registeredServerTotalTimeout = previous })
}

// endlessServer starts its listing and never finishes it, sending a space
// every 100ms: never silent, never done.
func endlessServer(t *testing.T) *httptest.Server {
	t.Helper()
	gone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sandboxes":[`))
		for {
			w.(http.Flusher).Flush()
			select {
			case <-gone:
				return
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := w.Write([]byte(" ")); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(gone) })
	return server
}

// A registered server that keeps sending, never silent for long enough to be
// left out for its silence, is left out once its whole answer has taken the
// total limit.
func TestListEveryServerLeavesOutARegisteredServerThatNeverFinishesSending(t *testing.T) {
	// The silence limit is seconds above the gap between the server's writes,
	// so it is the total limit that ends the answer, not a stall.
	shortenRegisteredServerTimeout(t, 4*time.Second)
	shortenRegisteredServerTotalTimeout(t, 6*time.Second)
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	registerForTest(t, registeredServer{Name: "beta", Address: endlessServer(t).URL})

	// A limit that never fires fails the test rather than hanging it.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	started := time.Now()
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	listed, unreachable, err := app.listEveryServer(ctx, sandboxFilter{})
	if err != nil {
		t.Fatalf("listEveryServer() error = %v", err)
	}
	if ctx.Err() != nil {
		t.Fatal("listEveryServer() waited on a server past its total limit")
	}
	// Not before the total limit, which shows the total limit ended it.
	if took := time.Since(started); took < registeredServerTotalTimeout {
		t.Fatalf("listEveryServer() gave up after %s, before the %s total limit", took, registeredServerTotalTimeout)
	}
	if len(listed) != 1 || listed[0].sandbox.ID != sandboxA {
		t.Fatalf("listed = %+v, want the primary's discobox", listed)
	}
	if len(unreachable) != 1 || unreachable[0].server.name != "beta" {
		t.Fatalf("unreachable = %+v, want beta", unreachable)
	}
	if err := unreachable[0].err; !strings.Contains(err.Error(), "the answer took longer than 6s") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the total limit named, as a deadline", err)
	}
	// It answered, too slowly: every message about it says so, not that it
	// did not answer.
	var noted []string
	unreachable[0].note(func(format string, args ...any) { noted = append(noted, fmt.Sprintf(format, args...)) }, "listed")
	for _, got := range append(noted, unansweredWhy(unreachable)) {
		if !strings.Contains(got, "beta was still sending when the time ran out") || strings.Contains(got, "did not answer") {
			t.Errorf("message = %q, want beta said to be still sending", got)
		}
	}
}

// A listing narrowed to a server is that server's alone, by the name it is
// listed under — a registered server's, or the one a primary nobody registered
// offers. The others are not asked, so one that is down goes unremarked; the
// named one being down, or naming nothing, fails the listing.
func TestListEveryServerNarrowedToOneServerAsksItAlone(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "Alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL}, registeredServer{Name: "gone", Address: deadServer(t)})

	for name, want := range map[string]string{"beta": sandboxB, "Alpha": sandboxA} {
		app := &App{serverURL: primary.URL, projectID: "project-1"}
		listed, unreachable, err := app.listEveryServer(context.Background(), sandboxFilter{server: name})
		if err != nil {
			t.Fatalf("server %s: listEveryServer() error = %v", name, err)
		}
		if len(listed) != 1 || listed[0].sandbox.ID != want || listed[0].server.name != name {
			t.Fatalf("server %s: listed = %+v, want %s alone", name, listed, want)
		}
		if len(unreachable) != 0 {
			t.Fatalf("server %s: unreachable = %+v, want the other servers left unasked", name, unreachable)
		}
	}

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	if _, _, err := app.listEveryServer(context.Background(), sandboxFilter{server: "gone"}); err == nil {
		t.Fatal("listEveryServer() succeeded narrowed to a server that is down")
	}
	// A registered primary's name is known, so an unknown name is refused
	// without asking it — down or not.
	down := deadServer(t)
	registerForTest(t, registeredServer{Name: "alpha", Address: down}, registeredServer{Name: "beta", Address: other.URL})
	app = &App{serverURL: down, projectID: "project-1"}
	if _, _, err := app.listEveryServer(context.Background(), sandboxFilter{server: "nope"}); err == nil || !strings.Contains(err.Error(), `no server named "nope"`) {
		t.Fatalf("error = %v, want nope refused by name with the primary down", err)
	}
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL}, registeredServer{Name: "gone", Address: deadServer(t)})
	app = &App{serverURL: primary.URL, projectID: "project-1"}
	_, _, err := app.listEveryServer(context.Background(), sandboxFilter{server: "nope"})
	if err == nil || !strings.Contains(err.Error(), `"nope"`) || !strings.Contains(err.Error(), "beta") {
		t.Fatalf("error = %v, want it to refuse nope and name the servers there are", err)
	}
}

func TestLsNamesEachDiscoboxesServer(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	run := func(args ...string) string {
		t.Helper()
		cmd := NewRootCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(new(strings.Builder))
		cmd.SetArgs(append([]string{"--server", primary.URL, "--project", "project-1"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out.String()
	}

	table := run("ls")
	header := strings.Fields(strings.SplitN(table, "\n", 2)[0])
	if len(header) < 3 || header[2] != "SERVER" {
		t.Fatalf("header = %v, want a SERVER column after NAME", header)
	}
	for _, want := range []string{sandboxA + "  ", "alpha", sandboxB, "beta"} {
		if !strings.Contains(table, want) {
			t.Fatalf("ls =\n%s\nwant it to carry %q", table, want)
		}
	}

	if only := run("ls", "--on", "beta", "-q"); strings.TrimSpace(only) != sandboxB {
		t.Fatalf("ls --on beta -q = %q, want %s alone", only, sandboxB)
	}

	var body struct {
		Sandboxes []struct {
			Server string `json:"server"`
			ID     string `json:"id"`
		} `json:"sandboxes"`
	}
	if err := json.Unmarshal([]byte(run("ls", "-o", "json")), &body); err != nil {
		t.Fatalf("ls -o json: %v", err)
	}
	got := map[string]string{}
	for _, row := range body.Sandboxes {
		got[row.ID] = row.Server
	}
	if !reflect.DeepEqual(got, map[string]string{sandboxA: "alpha", sandboxB: "beta"}) {
		t.Fatalf("ls -o json servers = %v", got)
	}
}

// An ID copied from `discobox ls` works whichever server listed it: the
// primary is asked first, and a registered server only when the primary has no
// such discobox.
func TestSelectSandboxFindsAnIDOnWhicheverServerHasIt(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB, sandboxA)
	third := fakeServer(t, "gamma", sandboxC)
	registerForTest(t,
		registeredServer{Name: "beta", Address: other.URL},
		registeredServer{Name: "gamma", Address: third.URL},
	)
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	target, projectID, sandboxID, _, err := app.selectSandbox(cmd, sandboxB)
	if err != nil {
		t.Fatalf("selectSandbox(%s) error = %v", sandboxB, err)
	}
	if target.serverURL != other.URL || projectID != defaultProjectAlias || sandboxID != sandboxB {
		t.Fatalf("selectSandbox(%s) = %s %s %s, want beta's default project", sandboxB, target.serverURL, projectID, sandboxID)
	}

	target, projectID, _, _, err = app.selectSandbox(cmd, sandboxA)
	if err != nil || target != app || projectID != "project-1" {
		t.Fatalf("selectSandbox(%s) = %v, %s, %v, want the primary first", sandboxA, target, projectID, err)
	}

	if _, _, _, _, err := app.selectSandbox(cmd, "sbx_zzzz"); err == nil || !strings.Contains(err.Error(), "any server") {
		t.Fatalf("selectSandbox(unknown short ID) error = %v, want it to say no server has it", err)
	}
}

// discobox:///<discobox> is the discobox on the command's primary, and only
// there: an address, not a bare ID, so a registered server that has it is
// never asked, and nothing is registered (ADR 26-11-03-113 §2).
func TestSelectSandboxLocalAddressIsThePrimarys(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, stderr := commandForTest()

	target, projectID, sandboxID, _, err := app.selectSandbox(cmd, "discobox:///"+sandboxA)
	if err != nil {
		t.Fatalf("selectSandbox(discobox:///%s) error = %v", sandboxA, err)
	}
	if target != app || projectID != "project-1" || sandboxID != sandboxA {
		t.Fatalf("selectSandbox(discobox:///%s) = %s %s %s, want the primary's", sandboxA, target.serverURL, projectID, sandboxID)
	}

	if _, _, _, _, err := app.selectSandbox(cmd, "discobox:///"+sandboxB); err == nil {
		t.Fatalf("selectSandbox(discobox:///%s) found beta's discobox, want it looked for on the primary alone", sandboxB)
	}
	if reg, _ := loadServerRegistry(); len(reg.Servers) != 1 {
		t.Fatalf("registry = %+v, want only beta", reg.Servers)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q, want nothing registered and nothing said", stderr.String())
	}
}

// A discobox's address names its server, and reaching the discobox there
// registers the server under the name it offers (ADR 0116 §6).
func TestSelectSandboxAddressRegistersItsServer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	// discobox://<ip>:<port> is https.
	remote := httptest.NewTLSServer(fakeServerHandler("Gamma Box", sandboxC))
	t.Cleanup(remote.Close)
	previous := http.DefaultTransport
	http.DefaultTransport = remote.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previous })
	server := "discobox://" + strings.TrimPrefix(remote.URL, "https://")

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, stderr := commandForTest()

	// A mistyped address leaves nothing behind.
	if _, _, _, _, err := app.selectSandbox(cmd, server+"/sbx_9qk5n25t2hh2rv0z"); err == nil {
		t.Fatal("selectSandbox() found a discobox the server does not have")
	}
	if reg, _ := loadServerRegistry(); len(reg.Servers) != 0 {
		t.Fatalf("registry = %+v after a miss, want nothing registered", reg.Servers)
	}

	target, _, sandboxID, _, err := app.selectSandbox(cmd, server+"/"+sandboxC)
	if err != nil {
		t.Fatalf("selectSandbox(address) error = %v", err)
	}
	if target.serverURL != server || sandboxID != sandboxC {
		t.Fatalf("selectSandbox(address) = %s %s", target.serverURL, sandboxID)
	}
	reg, err := loadServerRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if want := []registeredServer{{Name: "gamma-box", Address: server}}; !reflect.DeepEqual(reg.Servers, want) {
		t.Fatalf("registry = %+v, want %+v", reg.Servers, want)
	}
	if !strings.Contains(stderr.String(), "Registered server gamma-box") {
		t.Fatalf("stderr = %q, want it to say the server was registered", stderr.String())
	}

	// Once is enough: the second time is an ordinary registered server.
	stderr.Reset()
	app = &App{serverURL: primary.URL, projectID: "project-1"}
	if _, _, _, _, err := app.selectSandbox(cmd, server+"/"+sandboxC); err != nil {
		t.Fatalf("selectSandbox(address) again error = %v", err)
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr = %q the second time, want nothing", stderr.String())
	}
}

func TestServersCommandRegistersRenamesAndRemoves(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha")
	delta := fakeServer(t, "Delta Box")
	epsilon := fakeServer(t, "delta-box")

	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var out strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(new(strings.Builder))
		cmd.SetArgs(append([]string{"--server", primary.URL}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	if out, err := run("admin", "remote", "add", delta.URL); err != nil || out != "delta-box\n" {
		t.Fatalf("servers add = %q, %v, want the name it offers", out, err)
	}
	// Two servers offering one name are both registered, under two names.
	if out, err := run("admin", "remote", "add", epsilon.URL); err != nil || out != "delta-box-2\n" {
		t.Fatalf("servers add (same offered name) = %q, %v", out, err)
	}
	if _, err := run("admin", "remote", "add", delta.URL); err == nil {
		t.Fatal("servers add registered one server twice")
	}
	if _, err := run("admin", "remote", "add", deadServer(t)); err == nil {
		t.Fatal("servers add registered a server that does not answer")
	}
	if _, err := run("admin", "remote", "rename", "delta-box", "delta-box-2"); err == nil {
		t.Fatal("servers rename took a name already registered")
	}
	if _, err := run("admin", "remote", "rename", "delta-box", "lab"); err != nil {
		t.Fatalf("servers rename: %v", err)
	}
	if _, err := run("admin", "remote", "rm", "delta-box-2"); err != nil {
		t.Fatalf("servers rm: %v", err)
	}

	// Through the alias, which is the same command.
	out, err := run("admin", "remotes", "-o", "json")
	if err != nil {
		t.Fatalf("servers: %v", err)
	}
	var body struct {
		Servers []serverRow `json:"servers"`
	}
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("servers -o json: %v\n%s", err, out)
	}
	want := []serverRow{
		{Name: "alpha", Address: primary.URL, Primary: true},
		{Name: "lab", Address: delta.URL, Registered: true},
	}
	if !reflect.DeepEqual(body.Servers, want) {
		t.Fatalf("servers = %+v, want %+v", body.Servers, want)
	}
	// -q is what rename and rm take: the names.
	if out, err := run("admin", "remote", "ls", "-q"); err != nil || out != "alpha\nlab\n" {
		t.Fatalf("remote ls -q = %q, %v", out, err)
	}
}

// Making a registered server the primary is what every command without
// --server talks to from then on, and it registers nothing: the primary it
// replaces, here only ever named by --server, is left unregistered (ADR 0135).
func TestServersPrimaryIsWhatACommandWithoutServerTalksTo(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(serverEnv, "")
	alpha := fakeServer(t, "alpha")
	lab := fakeServer(t, "lab")
	beta := fakeServer(t, "beta")
	registerForTest(t, registeredServer{Name: "alpha", Address: alpha.URL}, registeredServer{Name: "lab", Address: lab.URL})

	run := func(args ...string) (string, string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var out, errOut strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}
	listed := func(args ...string) []serverRow {
		t.Helper()
		out, _, err := run(append(args, "admin", "remote", "-o", "json")...)
		if err != nil {
			t.Fatalf("admin remote: %v", err)
		}
		var body struct {
			Servers []serverRow `json:"servers"`
		}
		if err := json.Unmarshal([]byte(out), &body); err != nil {
			t.Fatalf("admin remote -o json: %v\n%s", err, out)
		}
		return body.Servers
	}

	if _, _, err := run("--server", beta.URL, "admin", "remote", "primary", "nowhere"); err == nil {
		t.Fatal("admin remote primary took a server nobody registered")
	}
	_, errOut, err := run("--server", beta.URL, "admin", "remote", "primary", "lab")
	if err != nil {
		t.Fatalf("admin remote primary lab: %v", err)
	}
	if !strings.Contains(errOut, "here they still do") {
		t.Fatalf("admin remote primary said %q, want it to say --server still wins here", errOut)
	}

	want := []serverRow{
		{Name: "lab", Address: lab.URL, Primary: true, Registered: true},
		{Name: "alpha", Address: alpha.URL, Registered: true},
	}
	if got := listed(); !reflect.DeepEqual(got, want) {
		t.Fatalf("servers with no --server = %+v, want %+v", got, want)
	}
	if out, _, err := run("admin", "remote", "primary"); err != nil || out != "lab\t"+lab.URL+"\n" {
		t.Fatalf("admin remote primary = %q, %v, want lab", out, err)
	}
	// --server still wins for the command it is given to, by name as well.
	if out, _, err := run("--server", "alpha", "admin", "remote", "primary"); err != nil || !strings.HasPrefix(out, "alpha\t") {
		t.Fatalf("--server alpha admin remote primary = %q, %v, want alpha", out, err)
	}
	t.Setenv(serverEnv, alpha.URL)
	if out, _, err := run("admin", "remote", "primary"); err != nil || !strings.HasPrefix(out, "alpha\t") {
		t.Fatalf("%s=alpha admin remote primary = %q, %v, want alpha", serverEnv, out, err)
	}
	t.Setenv(serverEnv, "")

	if _, _, err := run("admin", "remote", "rm", "lab"); err == nil || !strings.Contains(err.Error(), "primary") {
		t.Fatalf("admin remote rm of the primary error = %v, want a refusal", err)
	}
	// Renaming it keeps it the primary: what is recorded is its address.
	if _, _, err := run("admin", "remote", "rename", "lab", "workstation"); err != nil {
		t.Fatalf("admin remote rename: %v", err)
	}
	if out, _, err := run("admin", "remote", "primary"); err != nil || !strings.HasPrefix(out, "workstation\t") {
		t.Fatalf("admin remote primary after a rename = %q, %v", out, err)
	}

	if _, errOut, err := run("admin", "remote", "primary", "alpha"); err != nil || errOut != "" {
		t.Fatalf("admin remote primary alpha = %q, %v, want no notes", errOut, err)
	}
	want = []serverRow{
		{Name: "alpha", Address: alpha.URL, Primary: true, Registered: true},
		{Name: "workstation", Address: lab.URL, Registered: true},
	}
	if got := listed(); !reflect.DeepEqual(got, want) {
		t.Fatalf("servers after switching back = %+v, want %+v", got, want)
	}
	if _, _, err := run("admin", "remote", "rm", "workstation"); err != nil {
		t.Fatalf("admin remote rm of a server no longer the primary: %v", err)
	}
}

// --register-current registers the primary being replaced, here only ever
// named by --server, under the name it offers; one that does not answer fails
// the command with nothing written, as add does (ADR 0135).
func TestServersPrimaryRegisterCurrent(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(serverEnv, "")
	lab := fakeServer(t, "lab")
	beta := fakeServer(t, "beta")
	down := deadServer(t)
	registerForTest(t, registeredServer{Name: "lab", Address: lab.URL})

	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var errOut strings.Builder
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return errOut.String(), err
	}
	registry := func() serverRegistry {
		t.Helper()
		reg, err := loadServerRegistry()
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}

	if _, err := run("--server", down, "--auto-start-server=false", "admin", "remote", "primary", "lab", "--register-current"); err == nil {
		t.Fatal("admin remote primary --register-current succeeded with a primary that does not answer")
	}
	// A name nobody registered is said to be one, not a primary that is down.
	if _, err := run("--server", down, "--auto-start-server=false", "admin", "remote", "primary", "nowhere", "--register-current"); err == nil || !strings.Contains(err.Error(), "no server named nowhere") {
		t.Fatalf("admin remote primary nowhere --register-current error = %v, want it to name the unregistered server", err)
	}
	unchanged := serverRegistry{Servers: []registeredServer{{Name: "lab", Address: lab.URL}}}
	if got := registry(); !reflect.DeepEqual(got, unchanged) {
		t.Fatalf("registry after a failed --register-current = %+v, want it unchanged", got)
	}
	if _, err := run("admin", "remote", "primary", "--register-current"); err == nil {
		t.Fatal("admin remote primary --register-current took no server to make the primary")
	}

	errOut, err := run("--server", beta.URL, "admin", "remote", "primary", "lab", "--register-current")
	if err != nil {
		t.Fatalf("admin remote primary lab --register-current: %v", err)
	}
	if !strings.Contains(errOut, "as beta") {
		t.Fatalf("admin remote primary --register-current said %q, want it to say beta was registered", errOut)
	}
	want := serverRegistry{Primary: lab.URL, Servers: []registeredServer{{Name: "lab", Address: lab.URL}, {Name: "beta", Address: beta.URL}}}
	if got := registry(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry = %+v, want %+v", got, want)
	}
	// Registered already, so nothing is registered twice.
	if _, err := run("--server", "beta", "admin", "remote", "primary", "lab", "--register-current"); err != nil {
		t.Fatalf("admin remote primary --register-current again: %v", err)
	}
	if got := registry(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry after a second --register-current = %+v, want %+v", got, want)
	}
}

// --unset clears the recorded primary, so the local server is the primary
// again, and rm can then remove the server that was the primary. It takes no
// name, and the server it replaces stays registered.
func TestServersPrimaryUnsetGoesBackToTheLocalServer(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(serverEnv, "")
	lab := fakeServer(t, "lab")
	registerForTest(t, registeredServer{Name: "lab", Address: lab.URL})

	run := func(args ...string) (string, string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var out, errOut strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return out.String(), errOut.String(), err
	}
	registry := func() serverRegistry {
		t.Helper()
		reg, err := loadServerRegistry()
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}

	if _, _, err := run("admin", "remote", "primary", "lab"); err != nil {
		t.Fatalf("admin remote primary lab: %v", err)
	}
	if _, _, err := run("admin", "remote", "rm", "lab"); err == nil || !strings.Contains(err.Error(), "--unset") {
		t.Fatalf("admin remote rm of the primary error = %v, want a refusal naming --unset", err)
	}
	if _, _, err := run("admin", "remote", "primary", "lab", "--unset"); err == nil {
		t.Fatal("admin remote primary lab --unset took a server name")
	}
	if got := registry(); got.Primary != lab.URL {
		t.Fatalf("primary after a refused --unset = %q, want lab still", got.Primary)
	}

	_, errOut, err := run("admin", "remote", "primary", "--unset")
	if err != nil || errOut != "" {
		t.Fatalf("admin remote primary --unset = %q, %v, want no notes", errOut, err)
	}
	want := serverRegistry{Servers: []registeredServer{{Name: "lab", Address: lab.URL}}}
	if got := registry(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry after --unset = %+v, want %+v", got, want)
	}
	// The local server is the primary a command without --server talks to.
	if out, _, err := run("--auto-start-server=false", "admin", "remote", "primary"); err != nil || !strings.HasSuffix(out, "\t"+endpoint.DefaultEndpoint()+"\n") {
		t.Fatalf("admin remote primary after --unset = %q, %v, want the local server", out, err)
	}
	// Nothing recorded already: unsetting again changes nothing.
	if _, _, err := run("admin", "remote", "primary", "--unset"); err != nil {
		t.Fatalf("admin remote primary --unset again: %v", err)
	}
	if got := registry(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry after a second --unset = %+v, want %+v", got, want)
	}
	// --server still wins for the command it is given to, and the note says so.
	if _, errOut, err := run("--server", "lab", "admin", "remote", "primary", "--unset"); err != nil || !strings.Contains(errOut, "The local server is the primary wherever --server") {
		t.Fatalf("--server lab admin remote primary --unset = %q, %v, want it to say --server still wins here", errOut, err)
	}
	if _, _, err := run("admin", "remote", "rm", "lab"); err != nil {
		t.Fatalf("admin remote rm of the former primary: %v", err)
	}
	if got := registry(); len(got.Servers) != 0 || got.Primary != "" {
		t.Fatalf("registry after rm = %+v, want it empty", got)
	}
}

// --unset --register-current registers the primary it replaces when nothing
// registered is that server, as a named primary does. The local server is
// never that primary: it is the one --unset makes the primary again, so it is
// neither asked nor registered, and a local server that is down does not fail
// the command.
func TestServersPrimaryUnsetRegisterCurrent(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(serverEnv, "")
	beta := fakeServer(t, "beta")

	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var errOut strings.Builder
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(&errOut)
		cmd.SetArgs(args)
		err := cmd.Execute()
		return errOut.String(), err
	}
	registry := func() serverRegistry {
		t.Helper()
		reg, err := loadServerRegistry()
		if err != nil {
			t.Fatal(err)
		}
		return reg
	}

	// Nothing recorded and no --server: the primary being replaced is the
	// local server, which must be neither asked nor registered, whether or
	// not one is running.
	if _, err := run("--auto-start-server=false", "admin", "remote", "primary", "--unset", "--register-current"); err != nil {
		t.Fatalf("admin remote primary --unset --register-current with the local server down: %v", err)
	}
	if got := registry(); !reflect.DeepEqual(got, serverRegistry{}) {
		t.Fatalf("registry after replacing the local server with itself = %+v, want it empty", got)
	}

	errOut, err := run("--server", beta.URL, "admin", "remote", "primary", "--unset", "--register-current")
	if err != nil {
		t.Fatalf("admin remote primary --unset --register-current: %v", err)
	}
	if !strings.Contains(errOut, "as beta") {
		t.Fatalf("admin remote primary --unset --register-current said %q, want it to say beta was registered", errOut)
	}
	want := serverRegistry{Servers: []registeredServer{{Name: "beta", Address: beta.URL}}}
	if got := registry(); !reflect.DeepEqual(got, want) {
		t.Fatalf("registry = %+v, want %+v", got, want)
	}
}

// The launcher lists every server, names each row's, and sends what is done to
// a discobox to the server it was listed from.
func TestLauncherListsEveryServerAndRoutesToIt(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	other := httptest.NewServer(fakeServerHandler("beta", sandboxB))
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	session, err := ds.Session(context.Background())
	if err != nil {
		t.Fatalf("Session() error = %v", err)
	}
	if !reflect.DeepEqual(session.Servers, []string{"alpha", "beta"}) {
		t.Fatalf("Session().Servers = %v, want the primary then beta", session.Servers)
	}

	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	got := map[string]string{}
	for _, box := range listing.Sandboxes {
		got[box.ID] = box.Server
	}
	if !reflect.DeepEqual(got, map[string]string{sandboxA: "alpha", sandboxB: "beta"}) {
		t.Fatalf("List() = %v", got)
	}
	if ds.ForServer("alpha").(*apiDataSource).client != ds.client {
		t.Fatal("the primary's discobox is not routed to the primary")
	}
	if at := ds.ForServer("beta").(*apiDataSource); at.app.serverURL != other.URL || at.projectID != defaultProjectAlias {
		t.Fatalf("beta's discobox is routed to %s %s", at.app.serverURL, at.projectID)
	}

	// A server that stops answering is reported, not waited on.
	other.Close()
	listing, err = ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() with beta down error = %v", err)
	}
	if len(listing.Sandboxes) != 1 || !reflect.DeepEqual(listing.Unreachable, []string{"beta"}) {
		t.Fatalf("List() with beta down = %+v", listing)
	}
}

// The inbox is every server's (ADR 0131 §1): each request names the server
// it is waiting on, and a server-scoped call names its server to reach it.
func TestLauncherGathersEveryServersRequests(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	other := httptest.NewServer(fakeServerHandler("beta", sandboxB))
	t.Cleanup(other.Close)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	ds := launcherDataSource(t, primary.URL)
	requests, err := ds.CredentialRequests(context.Background())
	if err != nil {
		t.Fatalf("CredentialRequests() error = %v", err)
	}
	got := map[string]string{}
	for _, req := range requests {
		got[req.ID] = req.Server
	}
	want := map[string]string{"sreq_alpha_" + sandboxA: "alpha", "sreq_beta_" + sandboxB: "beta"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CredentialRequests() = %v, want %v", got, want)
	}

	for _, name := range []string{"", "alpha"} {
		if on, err := ds.on(context.Background(), name); err != nil || on != ds {
			t.Fatalf("on(%q) = %v, %v, want the primary's own", name, on, err)
		}
	}
	on, err := ds.on(context.Background(), "beta")
	if err != nil {
		t.Fatal(err)
	}
	if on.app.serverURL != other.URL || on.projectID != defaultProjectAlias {
		t.Fatalf("on(beta) is aimed at %s %s", on.app.serverURL, on.projectID)
	}
	if _, err := ds.on(context.Background(), "gamma"); err == nil {
		t.Fatal("on() found a server the window does not list")
	}

	// A server that stops answering has nothing waiting as far as the window
	// can tell, and the rest are still the inbox.
	other.Close()
	requests, err = ds.CredentialRequests(context.Background())
	if err != nil {
		t.Fatalf("CredentialRequests() with beta down error = %v", err)
	}
	if len(requests) != 1 || requests[0].Server != "alpha" {
		t.Fatalf("CredentialRequests() with beta down = %+v, want alpha's alone", requests)
	}
}

// One server registered under two addresses lists its requests once, as it
// lists its discoboxes once: a request counted twice marks a row twice and sits
// in two servers' inboxes.
func TestLauncherListsARequestOnce(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	beta := fakeServer(t, "beta", sandboxB)
	again := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: beta.URL}, registeredServer{Name: "beta-2", Address: again.URL})

	ds := launcherDataSource(t, primary.URL)
	requests, err := ds.CredentialRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var onB []string
	for _, req := range requests {
		if req.SandboxID == sandboxB {
			onB = append(onB, req.Server)
		}
	}
	if !reflect.DeepEqual(onB, []string{"beta"}) {
		t.Fatalf("beta's request is listed under %v, want once under beta", onB)
	}
}

// A primary that offers a registered server's name keeps its address in the
// window: names route configuration and approvals (on), and two servers under
// one would send one's approvals to the other.
func TestLauncherServerNamesAreUnique(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "beta", sandboxA)
	registered := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: registered.URL})

	ds := launcherDataSource(t, primary.URL)
	session, err := ds.Session(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(session.Servers) != 2 || session.Servers[0] == session.Servers[1] {
		t.Fatalf("Session().Servers = %v, want two different names", session.Servers)
	}
	on, err := ds.on(context.Background(), "beta")
	if err != nil {
		t.Fatal(err)
	}
	if on.app.serverURL != registered.URL {
		t.Fatalf("on(beta) is aimed at %s, want the registered beta", on.app.serverURL)
	}
}

// Answering a request takes it out of the inbox however slow its server is to
// list again: an answer that was in flight when the request was answered is
// discarded when it lands, rather than putting the request back.
func TestAnAnsweredRequestIsNotPutBackByAStaleRead(t *testing.T) {
	d := &apiDataSource{}
	s := &tuiServer{server: &server{name: "alpha", primary: true}, source: d}
	d.servers = []*tuiServer{s}
	req := tui.CredentialRequest{ID: "sreq_1"}
	poll := func(s *tuiServer) *serverPoll[tui.CredentialRequest] { return &s.requests }
	answer := func(context.Context, *apiDataSource) ([]tui.CredentialRequest, error) {
		return []tui.CredentialRequest{req}, nil
	}

	pollEveryServer(context.Background(), d, poll, answer)
	if len(s.requests.last) != 1 {
		t.Fatalf("first poll holds %v, want the request", s.requests.last)
	}

	// A read that is slower than the poll's patience, and so still out when
	// the request is answered.
	release, landed := make(chan struct{}), make(chan struct{})
	slow := func(context.Context, *apiDataSource) ([]tui.CredentialRequest, error) {
		defer close(landed)
		<-release
		return []tui.CredentialRequest{req}, nil
	}
	pollEveryServer(context.Background(), d, poll, slow)

	d.mu.Lock()
	stale(&s.requests, func(r tui.CredentialRequest) bool { return r.ID == req.ID })
	d.mu.Unlock()
	if len(s.requests.last) != 0 {
		t.Fatalf("after the answer the poll holds %v, want it gone", s.requests.last)
	}

	close(release)
	<-landed
	// The landing takes the lock just after the read returns.
	time.Sleep(100 * time.Millisecond)
	d.mu.Lock()
	got := append([]tui.CredentialRequest(nil), s.requests.last...)
	d.mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("the read taken before the answer put %v back", got)
	}
	none := func(context.Context, *apiDataSource) ([]tui.CredentialRequest, error) { return nil, nil }
	pollEveryServer(context.Background(), d, poll, none)
	if len(s.requests.last) != 0 {
		t.Fatalf("the next poll holds %v, want nothing waiting", s.requests.last)
	}
}

// hangingServer is a server that takes the connection and then thinks about
// it forever, counting what it was asked. Its requests are released before it
// is closed, so a test never waits on one it is done with. The event stream
// the window dials beside its listing hangs too, and is not counted: it is
// one request for the window's life, not one a poll sends.
func hangingServer(t *testing.T) (*httptest.Server, func() int) {
	t.Helper()
	gone := make(chan struct{})
	var asked atomic.Int64
	// The port probe is not a client; see ignoringPortProbe.
	server := httptest.NewServer(ignoringPortProbe(func(_ http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/events") {
			asked.Add(1)
		}
		select {
		case <-gone:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(gone) })
	return server, func() int { return int(asked.Load()) }
}

// A server that hangs holds nothing up: the poll comes back with what the
// other servers said, and the next one does not stack a second request onto
// the server that has not finished the first.
func TestLauncherDoesNotWaitOnAServerThatHangs(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	hanging, asked := hangingServer(t)
	registerForTest(t, registeredServer{Name: "beta", Address: hanging.URL})

	ds := launcherDataSource(t, primary.URL)
	started := time.Now()
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	// Its patience, and the slack a loaded test machine needs — nothing near
	// the leash the request itself is on (pollTimeout).
	if waited := time.Since(started); waited > listPatience+5*time.Second {
		t.Fatalf("List() waited %s on a server that hangs, want no longer than its patience", waited.Round(time.Millisecond))
	}
	if len(listing.Sandboxes) != 1 || listing.Sandboxes[0].ID != sandboxA {
		t.Fatalf("List() = %+v, want the server that answered", listing.Sandboxes)
	}
	// Not "not answering": it has not failed, it has not answered yet, and the
	// window says those two differently.
	if len(listing.Unreachable) != 0 {
		t.Fatalf("List() reported %v unreachable while it was still being asked", listing.Unreachable)
	}
	if !reflect.DeepEqual(listing.Waiting, []string{"beta"}) {
		t.Fatalf("List().Waiting = %v, want the server it is still asking", listing.Waiting)
	}

	for range 3 {
		listing, err := ds.List(context.Background(), tui.ListFocus{})
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if !reflect.DeepEqual(listing.Waiting, []string{"beta"}) {
			t.Fatalf("List().Waiting = %v, want the request still in flight", listing.Waiting)
		}
	}
	if got := asked(); got != 1 {
		t.Fatalf("the hanging server was asked %d times, want the one request still in flight", got)
	}
}

// slowServer answers, eventually: a server that takes longer than a poll waits
// is not a server whose answer stops being wanted.
func slowServer(t *testing.T, name string, answerIn time.Duration, sandboxIDs ...string) *httptest.Server {
	t.Helper()
	answers := fakeServerHandler(name, sandboxIDs...)
	// The port probe is not a client; see ignoringPortProbe.
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(answerIn):
		case <-r.Context().Done():
			return
		}
		answers.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

// A server slower than a poll's patience is listed when it answers, not cut
// off at the patience and never listed at all: the poll gives up on it, the
// request does not, and the poll after it draws what came back.
func TestASlowServerIsListedWhenItAnswers(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	slow := slowServer(t, "beta", listPatience*2, sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: slow.URL})

	ds := launcherDataSource(t, primary.URL)
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listing.Sandboxes) != 1 || !reflect.DeepEqual(listing.Waiting, []string{"beta"}) {
		t.Fatalf("List() = %+v, want the primary's row and beta still being asked", listing)
	}

	deadline := time.Now().Add(30 * time.Second)
	for !time.Now().After(deadline) {
		listing, err := ds.List(context.Background(), tui.ListFocus{})
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		if len(listing.Sandboxes) == 2 {
			waitForPollsToLand(t, ds)
			return
		}
		if len(listing.Unreachable) > 0 {
			t.Fatalf("a server that was answering was reported as %v", listing.Unreachable)
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("a server that answered late was never listed")
}

// waitForPollsToLand waits out the requests a poll left in flight. The poll
// that listed the slow server asked it again, and that answer lands on its
// own, writing this machine's host ID under the test's config directory: left
// running, it races the directory's removal.
func waitForPollsToLand(t *testing.T, ds *apiDataSource) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ds.mu.Lock()
		asking := false
		for _, s := range ds.servers {
			asking = asking || s.listing.asking
		}
		ds.mu.Unlock()
		if !asking {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("a poll's request never landed")
}

// The same for the only server there is, which the window does wait for:
// there is nothing to draw without it, so it is waited on however long it
// takes rather than cut off with an error it did not earn.
func TestTheOnlyServerIsWaitedForHoweverSlowItIs(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	slow := slowServer(t, "alpha", listPatience*2, sandboxA)

	ds := launcherDataSource(t, slow.URL)
	started := time.Now()
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listing.Sandboxes) != 1 {
		t.Fatalf("List() = %+v, want the discobox the server answered with", listing)
	}
	if waited := time.Since(started); waited < listPatience {
		t.Fatalf("List() came back in %s without waiting for the answer", waited.Round(time.Millisecond))
	}
}

// A listing says when each server's rows were answered, so a server that has
// stopped answering quickly can be seen to have: its rows stay on screen while
// it is asked again, and how old they are stays what it was.
func TestAListingSaysWhenEachServerAnswered(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	ds := launcherDataSource(t, primary.URL)
	before := time.Now()
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listing.Listed) != 2 {
		t.Fatalf("List().Listed = %v, want a time for each server", listing.Listed)
	}
	for name, at := range listing.Listed {
		if at.Before(before) {
			t.Fatalf("%s answered at %s, before the listing was asked for", name, at)
		}
	}

	// beta is being asked again and has not answered: what it said last is
	// still listed, as old as it is.
	ds.mu.Lock()
	var beta *tuiServer
	for _, s := range ds.servers {
		if s.name == "beta" {
			beta = s
		}
	}
	old := time.Now().Add(-time.Minute)
	beta.listing.asking, beta.listing.answeredAt = true, old
	ds.mu.Unlock()

	listing, err = ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if !listing.Listed["beta"].Equal(old) {
		t.Fatalf("beta listed at %s, want the %s it last answered", listing.Listed["beta"], old)
	}
	if len(listing.Sandboxes) != 2 {
		t.Fatalf("List() = %+v, want beta's rows kept while it is asked again", listing.Sandboxes)
	}
}

// With one server the listing is answered when it comes back.
func TestTheOnlyServersListingSaysWhenItAnswered(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	ds := launcherDataSource(t, fakeServer(t, "alpha", sandboxA).URL)
	before := time.Now()
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if at, ok := listing.Listed[""]; !ok || at.Before(before) {
		t.Fatalf("List().Listed = %v, want the only server answered now", listing.Listed)
	}
}

// The primary is a server like the others here: one that is down is reported
// as not answering, and the rest of the servers are the listing. A window that
// blanked every server because one of them went away would be a window that
// one bad server takes down.
func TestLauncherKeepsListingWhenThePrimaryIsDown(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	down := deadServer(t)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	ds := launcherDataSource(t, down)
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() with the primary down error = %v, want the other servers listed", err)
	}
	if len(listing.Sandboxes) != 1 || listing.Sandboxes[0].Server != "beta" {
		t.Fatalf("List() = %+v, want beta's discobox", listing.Sandboxes)
	}
	if len(listing.Unreachable) != 1 || listing.Unreachable[0] == "beta" {
		t.Fatalf("List().Unreachable = %v, want the primary named", listing.Unreachable)
	}
}

// With one server there is no listing without it, so its failure is the
// listing's failure — what a window with one server has always reported.
func TestLauncherWithOneServerReportsItsFailure(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	ds := launcherDataSource(t, deadServer(t))
	if ds.servers != nil {
		t.Fatalf("one server was set up as %d", len(ds.servers))
	}
	if _, err := ds.List(context.Background(), tui.ListFocus{}); err == nil {
		t.Fatal("List() with the only server down reported no error")
	}
}

// launcherDataSource is the window's data source aimed at a primary, the way
// runConsole builds one.
func launcherDataSource(t *testing.T, serverURL string) *apiDataSource {
	t.Helper()
	app := &App{serverURL: serverURL, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

// A registration records the peer ID the server gives, which is what
// recognizes one server registered again under another address — its http
// address and its peer address, say.
func TestServersAddRecordsThePeerID(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha")
	peer := peerWithKeyByteForCLI(t, 0xaa).String()
	byHTTP := httptest.NewServer(fakePeerServerHandler("box", peer))
	t.Cleanup(byHTTP.Close)
	// A second address answering as the same peer.
	again := httptest.NewServer(fakePeerServerHandler("box", peer))
	t.Cleanup(again.Close)

	run := func(args ...string) (string, error) {
		t.Helper()
		cmd := NewRootCommand()
		var out, errOut strings.Builder
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(append([]string{"--server", primary.URL}, args...))
		err := cmd.Execute()
		return out.String(), err
	}

	if _, err := run("admin", "remote", "add", byHTTP.URL); err != nil {
		t.Fatalf("servers add: %v", err)
	}
	reg, err := loadServerRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if want := []registeredServer{{Name: "box", Address: byHTTP.URL, ID: peer}}; !reflect.DeepEqual(reg.Servers, want) {
		t.Fatalf("registry = %+v, want %+v", reg.Servers, want)
	}
	if _, err := run("admin", "remote", "add", again.URL); err == nil || !strings.Contains(err.Error(), "already registered as box") {
		t.Fatalf("servers add of the same peer at another address error = %v, want it refused", err)
	}

	out, err := run("admin", "remote", "-o", "json")
	if err != nil {
		t.Fatalf("servers: %v", err)
	}
	var body struct {
		Servers []serverRow `json:"servers"`
	}
	if err := json.Unmarshal([]byte(out), &body); err != nil {
		t.Fatalf("servers -o json: %v\n%s", err, out)
	}
	if len(body.Servers) != 2 || body.Servers[1].ID != peer || body.Servers[0].ID != "" {
		t.Fatalf("servers = %+v, want box with its peer ID and a primary with none", body.Servers)
	}
	table, err := run("admin", "remote")
	if err != nil {
		t.Fatalf("servers: %v", err)
	}
	if !strings.Contains(table, peer) || !strings.Contains(strings.SplitN(table, "\n", 2)[0], "ID") {
		t.Fatalf("servers =\n%s\nwant an ID column carrying %s", table, peer)
	}
}

func peerWithKeyByteForCLI(t *testing.T, b byte) endpoint.IrohID {
	t.Helper()
	var key [32]byte
	key[0] = b
	id, err := endpoint.IrohIDFromPublicKey(key[:])
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// status says who the server is as well as how it was reached, in the header
// above the layers.
func TestStatusPrintsTheServersPeerID(t *testing.T) {
	peer := peerWithKeyByteForCLI(t, 0xbb).String()
	var out strings.Builder
	printStatus(&out, colorAuto, statusReport{
		Endpoint:  endpoint.Diagnosis{Endpoint: "http://127.0.0.1:8081"},
		Peer:      &identityValue{PeerID: peer, Source: "the server"},
		Reachable: true,
	})
	if !strings.Contains(out.String(), "peer      "+peer+" (from the server)") {
		t.Fatalf("status =\n%s\nwant a peer row", out.String())
	}

	out.Reset()
	printStatus(&out, colorAuto, statusReport{
		Endpoint:  endpoint.Diagnosis{Endpoint: "unix:///tmp/discobox.sock"},
		Peer:      &identityValue{Source: "the server", Reason: "this server gives no peer ID, which only a server from before every server had one does"},
		Reachable: true,
	})
	if !strings.Contains(out.String(), "peer      none: this server gives no peer ID") {
		t.Fatalf("status =\n%s\nwant the peer row to say there is none", out.String())
	}
}

// useTempSSHMachine puts this machine's ssh files where the test can read them
// and nowhere near the developer's own.
func useTempSSHMachine(t *testing.T) string {
	t.Helper()
	setHome(t, t.TempDir())
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	return state
}

func managedSSHConfigs(t *testing.T, state string) map[string]string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(state, "discobox", "cli", "ssh", "*", "config"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(filepath.Dir(path))] = string(data)
	}
	return out
}

// `--write` covers every server, each into its own files, so one ssh reaches
// the discoboxes on all of them (ADR 0116 §4).
func TestSSHConfigWritesEveryServer(t *testing.T) {
	useTempServersFile(t)
	state := useTempSSHMachine(t)
	enableSSHIncludesForTest(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	cmd := NewRootCommand()
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", primary.URL, "--project", "project-1", "admin", "ssh-config", "--write"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("ssh-config --write: %v", err)
	}

	configs := managedSSHConfigs(t, state)
	if len(configs) != 2 {
		t.Fatalf("wrote %d configs, want one per server: %v", len(configs), configs)
	}
	if got := configs[sshConfigNamespace(primary.URL, fakeProjectID("alpha"))]; !strings.Contains(got, sandboxA) || strings.Contains(got, sandboxB) {
		t.Fatalf("alpha's config carries the wrong discoboxes:\n%s", got)
	}
	if got := configs[sshConfigNamespace(other.URL, fakeProjectID("beta"))]; !strings.Contains(got, sandboxB) || strings.Contains(got, primary.URL) {
		t.Fatalf("beta's config carries the wrong discoboxes or the wrong server:\n%s", got)
	}
	// Each stanza reaches its own server, and ssh Includes both files.
	if got := configs[sshConfigNamespace(other.URL, fakeProjectID("beta"))]; !strings.Contains(got, other.URL) {
		t.Fatalf("beta's stanzas do not reach beta:\n%s", got)
	}
	userConfig, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".ssh", "config"))
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{fakeProjectID("alpha"), fakeProjectID("beta")} {
		if !strings.Contains(string(userConfig), project) {
			t.Fatalf("~/.ssh/config does not Include %s:\n%s", project, userConfig)
		}
	}
}

// Registering a server syncs its stanzas there and then: its discoboxes are
// listed from here now, so ssh reaches them from here too.
func TestServersAddSyncsItsSSHConfig(t *testing.T) {
	useTempServersFile(t)
	state := useTempSSHMachine(t)
	primary := fakeServer(t, "alpha")
	other := fakeServer(t, "beta", sandboxB)

	cmd := NewRootCommand()
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", primary.URL, "admin", "remote", "add", other.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("servers add: %v", err)
	}

	configs := managedSSHConfigs(t, state)
	got, ok := configs[sshConfigNamespace(other.URL, fakeProjectID("beta"))]
	if !ok {
		t.Fatalf("registering beta wrote no config for it: %v", configs)
	}
	if !strings.Contains(got, sandboxB) || !strings.Contains(got, other.URL) {
		t.Fatalf("beta's config does not carry its discobox and its server:\n%s", got)
	}
}

// The lookup a name needs runs under the caller's context, so a resolver that
// never answers costs a listing the bound it set rather than one of its own,
// and an interrupt reaches it.
func TestResolvingANameObeysTheCallersContext(t *testing.T) {
	app := &App{serverURL: "discobox://nothing.invalid"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := app.resolveServerAddress(ctx); err == nil {
		t.Fatal("resolveServerAddress() ignored a canceled context")
	}
}

// One server is one server however it is reached: an address naming the peer a
// registration recorded is that registration, listed once (ADR 0116 §3).
func TestServersListsThePrimaryOnceByItsPeerID(t *testing.T) {
	useTempServersFile(t)
	peer := peerWithKeyByteForCLI(t, 0xcc).String()
	registerForTest(t, registeredServer{Name: "box", Address: "https://10.0.0.9:443", ID: peer})

	app := &App{serverURL: "discobox://" + peer}
	set, err := app.servers()
	if err != nil {
		t.Fatalf("servers() error = %v", err)
	}
	if len(set) != 1 {
		t.Fatalf("servers() = %d servers, want the primary alone", len(set))
	}
	if !set[0].primary || !set[0].registered || set[0].name != "box" || set[0].id != peer {
		t.Fatalf("primary = %+v, want it listed once as box", *set[0])
	}
}

// The primary's name is settled before the window opens, so the first listing
// stamps its rows with the name the session publishes them under.
func TestLauncherSettlesThePrimaryNameBeforeItListsAnything(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "Alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	if got := ds.servers[0].name; got != "Alpha" {
		t.Fatalf("the primary is called %q before anything listed, want the name it offers", got)
	}
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	for _, box := range listing.Sandboxes {
		if box.ID == sandboxA && box.Server != "Alpha" {
			t.Fatalf("the primary's row says %q, want the name the session publishes", box.Server)
		}
	}
}

// shell takes a discobox's address like every other command that takes a
// discobox (ADR 0116 §6), rather than handing the address on as the command.
func TestShellTargetRoutesAnAddress(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	remote := fakeServer(t, "beta", sandboxB)
	address := "discobox+http://" + strings.TrimPrefix(remote.URL, "http://")

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()
	target, projectID, sandboxID, _, args, err := app.selectDiscoboxCommand(cmd, []string{address + "/" + sandboxB, "--", "ls", "-la"})
	if err != nil {
		t.Fatalf("selectDiscoboxCommand(address) error = %v", err)
	}
	if target.serverURL != address || sandboxID != sandboxB || projectID != defaultProjectAlias {
		t.Fatalf("selectDiscoboxCommand(address) = %s %s %s", target.serverURL, projectID, sandboxID)
	}
	if !reflect.DeepEqual(args, []string{"ls", "-la"}) {
		t.Fatalf("command = %v, want the address consumed as the discobox", args)
	}
}

// A discobox on a registered server is reached by its ID or its name as well
// as by its address (ADR 0116 §4): every command's DISCOBOX is resolved across
// every server rather than trusted to the primary.
func TestShellTargetFindsADiscoboxOnARegisteredServer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	// "sbx-…" is the discobox's hostname spelling of its ID (id.Hostname).
	for _, reference := range []string{sandboxB, "box-b", "sbx-9qk5n25t2hh2rv0b"} {
		cmd, _ := commandForTest()
		target, projectID, sandboxID, _, args, err := app.selectDiscoboxCommand(cmd, []string{reference, "--", "ls"})
		if err != nil {
			t.Fatalf("selectDiscoboxCommand(%s) error = %v", reference, err)
		}
		if target.serverURL != other.URL || projectID != defaultProjectAlias || sandboxID != sandboxB {
			t.Fatalf("selectDiscoboxCommand(%s) = %s %s %s, want beta's discobox", reference, target.serverURL, projectID, sandboxID)
		}
		if !reflect.DeepEqual(args, []string{"ls"}) {
			t.Fatalf("selectDiscoboxCommand(%s) command = %v, want the command after --", reference, args)
		}
	}

	// The primary's discobox is still the primary's, and a word that names no
	// discobox is refused rather than taken for the command: the command goes
	// after --.
	cmd, _ := commandForTest()
	target, _, sandboxID, _, _, err := app.selectDiscoboxCommand(cmd, []string{"box-a"})
	if err != nil || target != app || sandboxID != sandboxA {
		t.Fatalf("selectDiscoboxCommand(box-a) = %v %s %v, want the primary's", target, sandboxID, err)
	}
	if _, _, _, _, _, err := app.selectDiscoboxCommand(cmd, []string{"vim"}); err == nil || !strings.Contains(err.Error(), `"vim"`) || !strings.Contains(err.Error(), "goes after --") {
		t.Fatalf("selectDiscoboxCommand(vim) error = %v, want vim refused and the -- named", err)
	}
}

// A renamed discobox on a registered server is reached by the NAME `discobox
// ls` shows for it (#545), the same as one on the primary: its meta name alone
// and the whole listed name, neither of which is its configured name.
func TestShellTargetFindsARenamedDiscoboxOnARegisteredServer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	listed := fakeServerHandler("beta", sandboxB)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/projects/") || !strings.HasSuffix(r.URL.Path, "/sandboxes") {
			listed.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"sandboxes":[{"id":%q,"projectId":"project-1","createdByUserId":"user-1",`+
			`"name":"validate-running","activity":"checking CI","displayName":"validate-running: checking CI","meta":{"name":"validate-running"},`+
			`"config":{"name":"box-b","image":""},"runtime":{"state":"ready","runtimeState":"running","displayState":"running",`+
			`"desiredState":"present","generation":1,"observedGeneration":1},"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}]}`, sandboxB)
	}))
	t.Cleanup(other.Close)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	for _, reference := range []string{"validate-running"} {
		cmd, _ := commandForTest()
		target, _, sandboxID, _, args, err := app.selectDiscoboxCommand(cmd, []string{reference, "--", "true"})
		if err != nil {
			t.Fatalf("selectDiscoboxCommand(%q) error = %v", reference, err)
		}
		if target.serverURL != other.URL || sandboxID != sandboxB || !reflect.DeepEqual(args, []string{"true"}) {
			t.Fatalf("selectDiscoboxCommand(%q) = %s %s %v, want beta's discobox running true", reference, target.serverURL, sandboxID, args)
		}
	}
}

// cp resolves what stands before the colon across every server too, and the
// copy runs against the server the discobox is on.
func TestCPFindsADiscoboxOnARegisteredServer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	for _, reference := range []string{sandboxB, "box-b", "sbx-9qk5n25t2hh2rv0b"} {
		cmd, _ := commandForTest()
		operands := parseCPOperands([]string{reference + ":/tmp/x", "."})
		target, err := app.resolveCPTarget(cmd, operands)
		if err != nil {
			t.Fatalf("resolveCPTarget(%s) error = %v", reference, err)
		}
		if target.app.serverURL != other.URL || target.projectID != defaultProjectAlias {
			t.Fatalf("resolveCPTarget(%s) runs against %s in %s, want beta", reference, target.app.serverURL, target.projectID)
		}
		rewritten, err := target.app.resolveCPOperands(cmd, target.client, target.projectID, operands, target.resolved)
		if err != nil {
			t.Fatalf("resolveCPOperands(%s) error = %v", reference, err)
		}
		if rewritten[0].reference != sandboxB || rewritten[0].path != "/tmp/x" {
			t.Fatalf("operand = %+v, want it rewritten for beta's discobox", rewritten[0])
		}
	}

	cmd, _ := commandForTest()
	if _, err := app.resolveCPTarget(cmd, parseCPOperands([]string{"no-box:/tmp/x", "."})); err == nil || !strings.Contains(err.Error(), `no discobox named "no-box"`) {
		t.Fatalf("resolveCPTarget(no-box) error = %v, want an unknown name refused", err)
	}
}

// A full ID in the discobox's hostname spelling ("sbx-…", id.Hostname) is
// asked of every server as the ID it is: the discobox is found on the
// registered server it is on, by shell and by cp, rather than taken for the
// command or an unknown name.
func TestHostnameSpelledIDFindsADiscoboxOnARegisteredServer(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	const reference = "sbx-9qk5n25t2hh2rv0b"

	cmd, _ := commandForTest()
	target, _, sandboxID, _, args, err := app.selectDiscoboxCommand(cmd, []string{reference, "--", "ls"})
	if err != nil {
		t.Fatalf("selectDiscoboxCommand(%s) error = %v", reference, err)
	}
	if target.serverURL != other.URL || sandboxID != sandboxB || !reflect.DeepEqual(args, []string{"ls"}) {
		t.Fatalf("selectDiscoboxCommand(%s) = %s %s %v, want beta's discobox and the command after --", reference, target.serverURL, sandboxID, args)
	}

	cmd, _ = commandForTest()
	cp, err := app.resolveCPTarget(cmd, parseCPOperands([]string{reference + ":/tmp/x", "."}))
	if err != nil {
		t.Fatalf("resolveCPTarget(%s) error = %v", reference, err)
	}
	if cp.app.serverURL != other.URL || cp.resolved[reference] != sandboxB {
		t.Fatalf("resolveCPTarget(%s) runs against %s with %v, want beta's discobox", reference, cp.app.serverURL, cp.resolved)
	}
}

// Operands naming discoboxes on two servers are refused, as two addresses are:
// one copy reaches one server.
func TestCPRefusesDiscoboxesOnTwoServers(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()
	_, err := app.resolveCPTarget(cmd, parseCPOperands([]string{sandboxA + ":/tmp/x", "box-b:/tmp/y"}))
	if err == nil || !strings.Contains(err.Error(), "one copy reaches one server") || !strings.Contains(err.Error(), "on beta") {
		t.Fatalf("resolveCPTarget() error = %v, want two servers refused by name", err)
	}
}

// cp takes a discobox's address like every other command that takes a
// discobox (ADR 0116 §6): the operand splits at the colon that ends the
// discobox, not at the one in the scheme, and the copy runs against the server
// the address names — registering it on the way, as any other address does.
func TestCPRoutesAnAddress(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	remote := fakeServer(t, "beta", sandboxB)
	server := "discobox+http://" + strings.TrimPrefix(remote.URL, "http://")
	address := server + "/" + sandboxB

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	operands := parseCPOperands([]string{address + ":/tmp/x", "."})
	if !operands[0].remote || operands[0].reference != address || operands[0].path != "/tmp/x" {
		t.Fatalf("operand = %+v, want the address and the path after it", operands[0])
	}

	target, err := app.resolveCPTarget(cmd, operands)
	if err != nil {
		t.Fatalf("resolveCPTarget() error = %v", err)
	}
	if target.app.serverURL != server || target.projectID != defaultProjectAlias {
		t.Fatalf("the copy runs against %s in %s, want the server the address names", target.app.serverURL, target.projectID)
	}
	rewritten, err := target.app.resolveCPOperands(cmd, target.client, target.projectID, operands, target.resolved)
	if err != nil {
		t.Fatalf("resolveCPOperands() error = %v", err)
	}
	if rewritten[0].reference != sandboxB || rewritten[0].path != "/tmp/x" {
		t.Fatalf("operand = %+v, want it rewritten for scp against that discobox", rewritten[0])
	}
	reg, err := loadServerRegistry()
	if err != nil {
		t.Fatal(err)
	}
	if len(reg.Servers) != 1 || reg.Servers[0].Address != server {
		t.Fatalf("registry = %+v, want the address's server registered", reg.Servers)
	}
}

// cp reads discobox:///<discobox> on the primary, as every other command
// does, and a copy pairing it with an address on another server is refused as
// two servers (ADR 26-11-03-113 §2).
func TestCPRoutesALocalAddressToThePrimary(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	remote := fakeServer(t, "beta", sandboxB)
	address := "discobox:///" + sandboxA

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()
	operands := parseCPOperands([]string{address + ":/tmp/x", "."})
	if !operands[0].remote || operands[0].reference != address || operands[0].path != "/tmp/x" {
		t.Fatalf("operand = %+v, want the address and the path after it", operands[0])
	}
	target, err := app.resolveCPTarget(cmd, operands)
	if err != nil {
		t.Fatalf("resolveCPTarget() error = %v", err)
	}
	if target.app != app || target.resolved[address] != sandboxA {
		t.Fatalf("the copy runs against %s with %v, want the primary's discobox", target.app.serverURL, target.resolved)
	}

	other := "discobox+http://" + strings.TrimPrefix(remote.URL, "http://") + "/" + sandboxB
	if _, err := app.resolveCPTarget(cmd, parseCPOperands([]string{address + ":/tmp/x", other + ":/tmp/y"})); err == nil || !strings.Contains(err.Error(), "one copy reaches one server") {
		t.Fatalf("resolveCPTarget() error = %v, want the primary and beta refused as two servers", err)
	}
}

// One scp is pointed at one server, so a copy naming two servers is refused
// rather than half made.
func TestCPRefusesTwoServersInOneCopy(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	first := fakeServer(t, "beta", sandboxB)
	second := fakeServer(t, "gamma", sandboxC)

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()
	operands := parseCPOperands([]string{
		"discobox+http://" + strings.TrimPrefix(first.URL, "http://") + "/" + sandboxB + ":/tmp/x",
		"discobox+http://" + strings.TrimPrefix(second.URL, "http://") + "/" + sandboxC + ":/tmp/y",
	})
	if _, err := app.resolveCPTarget(cmd, operands); err == nil || !strings.Contains(err.Error(), "one copy reaches one server") {
		t.Fatalf("resolveCPTarget() error = %v, want two servers refused", err)
	}
	// Decided from the operands, so neither server was reached — and reaching
	// one through its address is what registers it (ADR 0116 §6).
	if reg, err := loadServerRegistry(); err != nil || len(reg.Servers) != 0 {
		t.Fatalf("registry = %+v (%v), want a refused copy to register nothing", reg.Servers, err)
	}
}

// A trailing colon is the discobox's home directory, exactly as `mybox:` is:
// the same copy to the same place must not depend on how the discobox was
// named.
func TestCPAddressTrailingColonIsTheHomeDirectory(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	remote := fakeServer(t, "beta", sandboxB)
	server := "discobox+http://" + strings.TrimPrefix(remote.URL, "http://")

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()
	operands := parseCPOperands([]string{"x.txt", server + "/" + sandboxB + ":"})
	home := operands[1]
	if !home.remote || home.path != "" || home.addressWithoutPath {
		t.Fatalf("operand = %+v, want the home directory rather than a missing path", home)
	}
	target, err := app.resolveCPTarget(cmd, operands)
	if err != nil {
		t.Fatalf("resolveCPTarget() error = %v, want the home-directory form taken", err)
	}
	rewritten, err := target.app.resolveCPOperands(cmd, target.client, target.projectID, operands, target.resolved)
	if err != nil {
		t.Fatalf("resolveCPOperands() error = %v", err)
	}
	if want := (cpOperand{remote: true, reference: sandboxB, path: "~"}); rewritten[1] != want {
		t.Fatalf("operand = %+v, want %+v", rewritten[1], want)
	}
}

// ?addr= carries host:port, so the colon after it is as likely the port's as
// the path's: the operand is refused by name rather than split somewhere
// plausible and wrong, and nothing is contacted to find that out.
func TestCPRefusesAnAddressCarryingAQuery(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	operands := parseCPOperands([]string{
		"discobox://" + peerWithKeyByteForCLI(t, 0xdd).String() + "/" + sandboxB + "?addr=10.0.0.5:4433:/tmp/x",
		".",
	})
	if !operands[0].addressWithQuery || operands[0].path != "" {
		t.Fatalf("operand = %+v, want a query the split does not guess past", operands[0])
	}
	_, err := app.resolveCPTarget(cmd, operands)
	if err == nil || !strings.Contains(err.Error(), "query") || !strings.Contains(err.Error(), "remote add") {
		t.Fatalf("resolveCPTarget() error = %v, want it refused with the way round it", err)
	}
	if reg, regErr := loadServerRegistry(); regErr != nil || len(reg.Servers) != 0 {
		t.Fatalf("registry = %+v (%v), want nothing registered", reg.Servers, regErr)
	}
}

// An address with nothing after it names a discobox but no file, and says so
// before anything is contacted.
func TestCPAddressNeedsAPath(t *testing.T) {
	useTempServersFile(t)
	app := &App{serverURL: "http://127.0.0.1:1", projectID: "project-1"}
	cmd, _ := commandForTest()
	operands := parseCPOperands([]string{"discobox://box.example.com/" + sandboxB, "."})
	if _, err := app.resolveCPTarget(cmd, operands); err == nil || !strings.Contains(err.Error(), "no file") {
		t.Fatalf("resolveCPTarget() error = %v, want a path demanded", err)
	}
}

// A lookup that failed is not what the App remembers. The context it failed
// under is the caller's — a listing's bound, an interrupt — while the App
// outlives that command: the launcher holds one per registered server for the
// life of the window, so a remembered failure would be a server that never
// came back.
func TestAFailedNameLookupIsNotRemembered(t *testing.T) {
	app := &App{serverURL: "discobox://nothing.invalid"}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := app.resolveServerAddress(canceled); err == nil {
		t.Fatal("resolveServerAddress() ignored a canceled context")
	}

	// Nothing was remembered, so the next caller looks the name up under its
	// own bound. Asserted on the App rather than by resolving again: a second
	// lookup would need a resolver to answer it, and a test that skips its own
	// point reads as coverage while proving nothing.
	if app.resolveDone || !reflect.DeepEqual(app.resolved, endpoint.Endpoint{}) {
		t.Fatalf("the App remembered a failed lookup: done=%v resolved=%#v", app.resolveDone, app.resolved)
	}
}

// A server that found more than one discobox answered, and which discoboxes it
// found is the answer the user needs. Filing that with the servers that could
// not be reached says the opposite happened and throws the matches away, so the
// same typo behaves differently depending on which server holds the boxes.
func TestAnAmbiguousShortIDOnAnotherServerSaysWhichDiscoboxes(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", "sbx_1t1t1t1t1t1t1t1t")
	other := fakeServer(t, "beta", sandboxB, sandboxC)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	_, _, _, _, err := app.selectSandbox(cmd, "sbx_9qk5n25t2hh2rv0")
	if err == nil {
		t.Fatal("an ambiguous short discobox ID resolved to one discobox")
	}
	if !strings.Contains(err.Error(), "ambiguous") || !strings.Contains(err.Error(), sandboxB) || !strings.Contains(err.Error(), sandboxC) {
		t.Fatalf("error = %v, want it to name both discoboxes", err)
	}
	if strings.Contains(err.Error(), "did not") {
		t.Fatalf("error = %v, want beta reported as a server that answered", err)
	}
}

// A server older than tags ignores the tag parameter and lists everything. Its
// discoboxes carry no tags, so a tag filter lists none of them rather than all
// of them (ADR 0136).
func TestListEveryServerFiltersTagsAServerIgnored(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "Alpha", sandboxA, sandboxB)
	app := &App{serverURL: primary.URL, projectID: "project-1"}

	listed, _, err := app.listEveryServer(context.Background(), sandboxFilter{tags: []string{"wip"}})
	if err != nil {
		t.Fatalf("listEveryServer() error = %v", err)
	}
	if len(listed) != 0 {
		t.Fatalf("listed %d discoboxes, want none: none of them is tagged", len(listed))
	}
	if listed, _, _ := app.listEveryServer(context.Background(), sandboxFilter{}); len(listed) != 2 {
		t.Fatalf("listed %d without a filter, want both", len(listed))
	}
}

// A full ID no server lists — a deleted discobox, whose audit trail outlives
// it — is taken on the primary as it stands, with several servers as with one.
func TestSelectSandboxTakesAnUnlistedFullIDOnThePrimary(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := fakeServer(t, "beta", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	const deleted = "sbx_9qk5n25t2hh2rv0d"
	target, _, sandboxID, _, err := app.selectSandbox(cmd, deleted)
	if err != nil || sandboxID != deleted || target.serverURL != primary.URL {
		t.Fatalf("selectSandbox(%s) = %v %s %v, want the primary and the ID as given", deleted, target, sandboxID, err)
	}
}

// A name that could be a short ID is checked against every server's IDs; with
// a server silent that check is short, so the name is refused rather than
// taken on what the silent server might hold.
func TestSelectSandboxRefusesAnIDShapedNameWhileAServerIsSilent(t *testing.T) {
	useTempServersFile(t)
	alpha := fakeServerHandler("alpha")
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sandboxes":[` + namedSandboxJSON("sbx_h1ssjzhp60emtc2n", "calm-heron", "9qk5", "present") + `]}`))
			return
		}
		alpha.ServeHTTP(w, r)
	}))
	t.Cleanup(primary.Close)
	registerForTest(t, registeredServer{Name: "beta", Address: deadServer(t)})
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	_, _, _, _, err := app.selectSandbox(cmd, "9qk5")
	if err == nil || !strings.Contains(err.Error(), "beta did not answer") {
		t.Fatalf("selectSandbox(9qk5) error = %v, want it refused while beta is silent", err)
	}
	// A name no ID could be is the discobox it names, silent server or not.
	if _, _, id, _, err := app.selectSandbox(cmd, "calm-heron"); err != nil || id != "sbx_h1ssjzhp60emtc2n" {
		t.Fatalf("selectSandbox(calm-heron) = %q, %v", id, err)
	}
}

// A box link names its server however the window knows it: the same endpoint
// spelled another way, or the peer ID a listed server answers with — the form
// a box's own address takes — and a server the window does not list is not
// one it knows (ADR 26-11-03-113 §4).
func TestAddressedServerMatchesByEndpointAndPeerID(t *testing.T) {
	useTempServersFile(t)
	t.Chdir(t.TempDir())
	peer := testPeerID(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := httptest.NewServer(fakePeerServerHandler("beta", peer.String(), sandboxB))
	t.Cleanup(other.Close)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		address, name string
		known         bool
	}{
		{"discobox+http://" + strings.TrimPrefix(other.URL, "http://"), "beta", true},
		{"discobox://" + peer.String(), "beta", true},
		{"discobox://" + testPeerID(t).String(), "", false},
		{"discobox://elsewhere.example.com", "", false},
	} {
		if name, known, err := ds.AddressedServer(context.Background(), tc.address); name != tc.name || known != tc.known || err != nil {
			t.Errorf("AddressedServer(%s) = %q, %v, %v, want %q, %v", tc.address, name, known, err, tc.name, tc.known)
		}
	}

	// A listed server that does not answer may be the one named, and the
	// answer says so rather than that the server is unknown.
	registerForTest(t, registeredServer{Name: "gamma", Address: deadServer(t)})
	app = &App{serverURL: primary.URL, projectID: "project-1"}
	ds, err = newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, known, err := ds.AddressedServer(context.Background(), "discobox://"+testPeerID(t).String()); known || err == nil || !strings.Contains(err.Error(), "gamma") {
		t.Errorf("AddressedServer(a peer nobody answered as) = %v, %v, want it unknown, naming gamma as not having said", known, err)
	}

	// A window with one server names none on its rows.
	solo := &App{serverURL: primary.URL, projectID: "project-1"}
	useTempServersFile(t)
	ds, err = newAPIDataSource(t.Context(), solo, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	if name, known, _ := ds.AddressedServer(context.Background(), "discobox+http://"+strings.TrimPrefix(primary.URL, "http://")); name != "" || !known {
		t.Errorf("AddressedServer(the only server) = %q, %v, want it known and unnamed", name, known)
	}
}

func TestServersAddWithoutTTYLeavesUserSSHConfigUnchanged(t *testing.T) {
	useTempServersFile(t)
	useTempSSHMachine(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(home, ".ssh", "config")
	const original = "Host personal\n    User me\n"
	mustWriteFile(t, config, original)

	primary := fakeServer(t, "alpha")
	other := fakeServer(t, "beta", sandboxB)
	cmd := NewRootCommand()
	cmd.SetIn(strings.NewReader(""))
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(new(strings.Builder))
	cmd.SetArgs([]string{"--server", primary.URL, "admin", "remote", "add", other.URL})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("remote add: %v", err)
	}
	if got := readFile(t, config); got != original {
		t.Fatalf("remote add without consent changed ssh config from %q to %q", original, got)
	}
}

// A registered server that answers with a field this CLI does not know is a
// server newer than the CLI, not a server that did not answer: the listing
// says the CLI is older and to upgrade it.
func TestLsSaysTheCLIIsOlderWhenAServerAnswersWithAnUnknownField(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	beta := fakeServerHandler("beta", sandboxB)
	newer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","version":"v99.0.0"}`))
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes"):
			w.Header().Set("Content-Type", "application/json")
			row := strings.Replace(listedSandboxJSON(sandboxB, "2026-01-01T00:00:00Z"), `"config":{`, `"config":{"addedLater":{"x":1},`, 1)
			_, _ = w.Write([]byte(`{"sandboxes":[` + row + `]}`))
		default:
			beta.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(newer.Close)
	registerForTest(t, registeredServer{Name: "beta", Address: newer.URL})

	cmd := NewRootCommand()
	var stderr strings.Builder
	cmd.SetOut(new(strings.Builder))
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--server", primary.URL, "--project", "project-1", "ls"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("ls: %v", err)
	}
	got := stderr.String()
	if strings.Contains(got, "did not answer") {
		t.Fatalf("ls stderr = %q, want beta's answer not called silence", got)
	}
	for _, want := range []string{"older", "v99.0.0", "upgrade"} {
		if !strings.Contains(got, want) {
			t.Fatalf("ls stderr = %q, want it to say %q", got, want)
		}
	}
}

// newerServerForTest is a server at version whose listing carries a field this
// CLI does not declare, as a server newer than the CLI's sends. The field is
// in a discobox's config, whose type rejects unknown fields. The listing's own
// types skip them.
func newerServerForTest(t *testing.T, name, version string, sandboxIDs ...string) *httptest.Server {
	t.Helper()
	inner := fakeServerHandler(name, sandboxIDs...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/healthz":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"ok","version":%q}`, version)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/sandboxes"):
			w.Header().Set("Content-Type", "application/json")
			rows := make([]string, 0, len(sandboxIDs))
			for _, id := range sandboxIDs {
				rows = append(rows, strings.Replace(listedSandboxJSON(id, "2026-01-01T00:00:00Z"), `"config":{`, `"config":{"addedLater":{"x":1},`, 1))
			}
			_, _ = w.Write([]byte(`{"sandboxes":[` + strings.Join(rows, ",") + `]}`))
		default:
			inner.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A primary newer than this CLI fails the listing, as a primary that fails
// always does, with the version skew as the reason rather than the bare decode
// error; --debug adds the decode error back.
func TestLsOnANewerPrimarySaysToUpgradeTheCLI(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := newerServerForTest(t, "alpha", "v99.0.0", sandboxA)

	for _, debug := range []bool{false, true} {
		cmd := NewRootCommand()
		var stderr strings.Builder
		cmd.SetOut(new(strings.Builder))
		cmd.SetErr(&stderr)
		args := []string{"--server", primary.URL, "--project", "project-1", "ls"}
		if debug {
			args = append([]string{"--debug"}, args...)
		}
		cmd.SetArgs(args)
		err := cmd.Execute()
		if err == nil {
			t.Fatal("ls against a server whose listing this CLI cannot read succeeded")
		}
		for _, want := range []string{"older than the server (v99.0.0)", "upgrade the CLI"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("debug=%v: ls error = %q, want it to say %q", debug, err, want)
			}
		}
		if got := strings.Contains(err.Error(), `unexpected field "addedLater"`); got != debug {
			t.Fatalf("debug=%v: ls error = %q, want the decode error only under --debug", debug, err)
		}
	}
}

// Looking a discobox up by ID across servers: a registered server newer than
// this CLI answered, and the lookup says the CLI is too old to read it rather
// than that the server did not answer.
func TestFindingAnIDOnANewerServerSaysToUpgradeTheCLI(t *testing.T) {
	useTempServersFile(t)
	primary := fakeServer(t, "alpha", sandboxA)
	other := newerServerForTest(t, "beta", "v99.0.0", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})
	app := &App{serverURL: primary.URL, projectID: "project-1"}
	cmd, _ := commandForTest()

	_, _, _, _, err := app.selectSandbox(cmd, sandboxB)
	if err == nil {
		t.Fatal("a discobox on a server this CLI cannot read resolved")
	}
	if strings.Contains(err.Error(), "did not answer") || strings.Contains(err.Error(), "; beta did not") {
		t.Fatalf("error = %v, want beta reported as a server that answered", err)
	}
	for _, want := range []string{"older than beta (v99.0.0)", "upgrade the CLI"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to say %q", err, want)
		}
	}
}

// The console's listing carries a server newer than this CLI as unreachable,
// since its discoboxes are missing, and as newer, with the version it reported.
func TestConsoleListingMarksANewerServer(t *testing.T) {
	useTempServersFile(t)
	t.Setenv(hostid.EnvVar, "host_0123456789abcdef")
	t.Chdir(t.TempDir())
	primary := fakeServer(t, "alpha", sandboxA)
	other := newerServerForTest(t, "beta", "v99.0.0", sandboxB)
	registerForTest(t, registeredServer{Name: "beta", Address: other.URL})

	app := &App{serverURL: primary.URL, projectID: "project-1"}
	client, err := app.apiClient()
	if err != nil {
		t.Fatal(err)
	}
	ds, err := newAPIDataSource(t.Context(), app, client, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	listing, err := ds.List(context.Background(), tui.ListFocus{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(listing.Sandboxes) != 1 || !reflect.DeepEqual(listing.Unreachable, []string{"beta"}) {
		t.Fatalf("List() = %+v, want alpha's discobox and beta missing", listing)
	}
	if !reflect.DeepEqual(listing.Newer, map[string]string{"beta": "v99.0.0"}) {
		t.Fatalf("List().Newer = %v, want beta at v99.0.0", listing.Newer)
	}
}
