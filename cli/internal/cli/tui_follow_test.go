package cli

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// followServer is a server with a project of running boxes and an event
// stream, counting what the window asks it: whole listings, reads of one
// box, and harness-change previews.
type followServer struct {
	t      *testing.T
	stream bool
	// dropFirst ends the first connection once it has caught up; silent
	// sends nothing after that, not even the idle comment.
	dropFirst bool
	// cursors is the Last-Event-ID of each connection, in order.
	cursors []string
	// summary serves a summary listing when one is asked for, as a server
	// that has the view does; without it the view is ignored, as an older
	// server ignores it, and every row carries its agent report.
	summary bool
	// failReads answers every read of one box with an error.
	failReads bool
	// views is the view each whole listing asked for, in order.
	views []string
	// login is a secret every box's usage names, whose plan windows the
	// server serves at utilization; "" names none.
	login       string
	utilization float64
	// failSecretLists answers every secret listing with an error.
	failSecretLists bool

	mu       sync.Mutex
	names    map[string]string
	order    []string
	lists    int
	reads    map[string]int
	previews map[string]int
	events   chan string
	// secretLists and secretReads count the secret listings and reads of one
	// secret.
	secretLists int
	secretReads map[string]int
}

func newFollowServer(t *testing.T, stream bool, ids ...string) (*followServer, *httptest.Server) {
	f := &followServer{t: t, stream: stream, names: map[string]string{}, reads: map[string]int{}, previews: map[string]int{}, events: make(chan string, 16), secretReads: map[string]int{}}
	for _, id := range ids {
		f.names[id] = "box-" + id
		f.order = append(f.order, id)
	}
	server := httptest.NewServer(ignoringPortProbe(f.serve))
	t.Cleanup(server.Close)
	return f, server
}

// sandboxJSON is one running box, offering a harness change. A full row
// carries its agent report and when it was observed; a summary row carries
// the candidate in its agent summary instead, and no observation time.
func (f *followServer) sandboxJSON(id string, summary bool) string {
	agent := `"agentStatus":{"harnessConfigCandidate":"cand"},"agentStatusObservedAt":"2026-01-01T00:00:00Z"`
	if summary {
		agent = `"agentSummary":{"harnessConfigCandidate":"cand"}`
	}
	usage := ""
	if f.login != "" {
		usage = fmt.Sprintf(`"usage":{"total":{"requests":1,"inputTokens":10,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":0,"reasoningTokens":0},"models":[],"planSecretIds":[%q],"reportedAt":"2026-01-01T00:00:00Z"},`, f.login)
	}
	return fmt.Sprintf(`{"id":%q,"projectId":"project-1","createdByUserId":"user-1","name":%[2]q,"displayName":%[2]q,`+
		`"config":{"name":%[1]q,"image":""},"runtime":{"state":"ready","runtimeState":"running","displayState":"running",`+
		`"desiredState":"present","generation":1,"observedGeneration":1,%[3]s},%[4]s`+
		`"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`, id, f.names[id], agent, usage)
}

// secretJSON is the login, with its plan windows. The caller holds mu.
func (f *followServer) secretJSON() string {
	return fmt.Sprintf(`{"id":%q,"projectId":"project-1","name":"claude","type":"token","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z","maxBindingTTLSeconds":0,`+
		`"planUsage":{"observedAt":"2026-01-01T00:00:00Z","windows":[{"name":"5h","utilization":%g}]}}`, f.login, f.utilization)
}

func (f *followServer) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasSuffix(path, "/events"):
		if !f.stream {
			// As an older server answers a route it never had.
			f.mu.Lock()
			f.cursors = append(f.cursors, r.Header.Get("Last-Event-ID"))
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		cursor := r.Header.Get("Last-Event-ID")
		f.mu.Lock()
		f.cursors = append(f.cursors, cursor)
		first := len(f.cursors) == 1
		// The current state, ended by where the stream stands, unless the
		// client resumes from a cursor: then only what came after it.
		if cursor == "" {
			fmt.Fprint(w, "retry: 10\n\n")
			for i, id := range f.order {
				fmt.Fprintf(w, "id: %d\nevent: sandbox.created\ndata: {\"sandboxId\":%q}\n\n", i+1, id)
			}
			fmt.Fprint(w, "id: 10\n\n")
		}
		f.mu.Unlock()
		w.(http.Flusher).Flush()
		if first && f.dropFirst {
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case event := <-f.events:
				fmt.Fprint(w, event)
				w.(http.Flusher).Flush()
			}
		}
	case strings.HasSuffix(path, "/harness-config-changes"):
		id := strings.TrimSuffix(strings.TrimPrefix(path[strings.Index(path, "/sandboxes/"):], "/sandboxes/"), "/harness-config-changes")
		f.mu.Lock()
		f.previews[id]++
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"candidateId":"cand","harnessConfigId":"harness","configRevision":2,"state":"pending","files":[],"credentials":[{"provider":"fixture","envName":"TOKEN","type":"token"}]}`)
	case strings.HasSuffix(path, "/secrets"):
		f.mu.Lock()
		defer f.mu.Unlock()
		f.secretLists++
		if f.failSecretLists {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"detail":"unavailable","status":500,"title":"Internal Server Error"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"secrets":[%s]}`, f.secretJSON())
	case strings.Contains(path, "/secrets/"):
		f.mu.Lock()
		defer f.mu.Unlock()
		f.secretReads[path[strings.LastIndex(path, "/")+1:]]++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, f.secretJSON())
	case strings.HasSuffix(path, "/sandboxes"):
		f.mu.Lock()
		defer f.mu.Unlock()
		f.lists++
		view := r.URL.Query().Get("view")
		f.views = append(f.views, view)
		rows := make([]string, 0, len(f.order))
		for _, id := range f.order {
			rows = append(rows, f.sandboxJSON(id, f.summary && view == "summary"))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"sandboxes":[%s]}`, strings.Join(rows, ","))
	case strings.Contains(path, "/sandboxes/"):
		id := path[strings.LastIndex(path, "/")+1:]
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reads[id]++
		if f.failReads {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"detail":"unavailable","status":500,"title":"Internal Server Error"}`)
			return
		}
		if _, ok := f.names[id]; !ok {
			// As the server answers it.
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"detail":"sandbox not found","status":404,"title":"Not Found"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, f.sandboxJSON(id, false))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// connections is the Last-Event-ID of every stream connection so far.
func (f *followServer) connections() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cursors...)
}

// counts is what the server has been asked so far.
func (f *followServer) counts() (lists int, reads, previews map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lists, maps.Clone(f.reads), maps.Clone(f.previews)
}

func followDataSource(t *testing.T, serverURL string) *apiDataSource {
	t.Helper()
	useTempServersFile(t)
	app := &App{serverURL: serverURL, projectID: "project-1", autoStart: autoStartServerFalse}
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

// awaitWake waits for the data source to tell the window its listing moved.
func awaitWake(t *testing.T, ds *apiDataSource) {
	t.Helper()
	select {
	case <-ds.ListingChanged():
	case <-time.After(10 * time.Second):
		t.Fatal("the stream never woke the window")
	}
}

func list(t *testing.T, ds *apiDataSource, focus string) map[string]tui.Sandbox {
	t.Helper()
	listing, err := ds.List(context.Background(), tui.ListFocus{ID: focus})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	rows := map[string]tui.Sandbox{}
	for _, row := range listing.Sandboxes {
		rows[row.ID] = row
	}
	return rows
}

// A followed server is listed whole once its stream has caught up, and after
// that a beat reads only the box in focus and the boxes an event named; a
// deleted box drops without a read, and a whole listing comes round again
// after relistEvery (ADR 26-12-03-793).
func TestConsoleFollowsTheEventStream(t *testing.T) {
	server, httpServer := newFollowServer(t, true, "sbx_a", "sbx_b", "sbx_c")
	ds := followDataSource(t, httpServer.URL)

	// Before the stream has caught up there is nothing to trust but a
	// listing.
	if rows := list(t, ds, ""); len(rows) != 3 {
		t.Fatalf("first List() = %v, want every box", rows)
	}
	awaitWake(t, ds)
	// What the stream replayed on its start is read as one listing.
	list(t, ds, "")
	lists, reads, previews := server.counts()
	if lists != 2 || len(reads) != 0 {
		t.Fatalf("after catching up: lists=%d reads=%v, want 2 listings and no reads", lists, reads)
	}
	if previews["sbx_b"] != 2 {
		t.Fatalf("previews = %v, want one per box on each whole listing", previews)
	}

	// Quiet: the beat reads the box in focus and nothing else.
	rows := list(t, ds, "sbx_a")
	lists, reads, previews = server.counts()
	if lists != 2 || reads["sbx_a"] != 1 || len(reads) != 1 {
		t.Fatalf("a quiet beat: lists=%d reads=%v, want the focus read alone", lists, reads)
	}
	if previews["sbx_b"] != 2 || previews["sbx_a"] != 3 {
		t.Fatalf("previews = %v, want only the box read asked again", previews)
	}
	if !rows["sbx_b"].HarnessConfigPending {
		t.Fatal("a box not read lost the harness change it was offering")
	}

	// An event names a box: the window is woken, and that box is read.
	server.mu.Lock()
	server.names["sbx_b"] = "renamed"
	server.mu.Unlock()
	server.events <- "id: 11\nevent: sandbox.updated\ndata: {\"sandboxId\":\"sbx_b\"}\n\n"
	awaitWake(t, ds)
	rows = list(t, ds, "")
	lists, reads, _ = server.counts()
	if lists != 2 || reads["sbx_b"] != 1 {
		t.Fatalf("after an event: lists=%d reads=%v, want sbx_b read and no listing", lists, reads)
	}
	if rows["sbx_b"].Name != "renamed" {
		t.Fatalf("sbx_b = %q, want the name read after its event", rows["sbx_b"].Name)
	}

	// A deleted box drops, and is read once more, to the server's 404, for a
	// read that was in flight when it went.
	server.mu.Lock()
	delete(server.names, "sbx_c")
	server.order = server.order[:2]
	server.mu.Unlock()
	server.events <- "id: 12\nevent: sandbox.deleted\ndata: {\"sandboxId\":\"sbx_c\"}\n\n"
	awaitWake(t, ds)
	rows = list(t, ds, "")
	if _, ok := rows["sbx_c"]; ok {
		t.Fatal("a deleted box is still listed")
	}
	list(t, ds, "")
	if _, reads, _ = server.counts(); reads["sbx_c"] != 1 {
		t.Fatalf("reads = %v, want the deleted box read once, to its 404", reads)
	}

	// What no event carries is caught up by a whole listing now and then.
	ds.follow.mu.Lock()
	ds.follow.listedAt = ds.follow.listedAt.Add(-relistEvery)
	ds.follow.mu.Unlock()
	list(t, ds, "")
	if lists, _, _ = server.counts(); lists != 3 {
		t.Fatalf("lists = %d after relistEvery, want a third", lists)
	}
}

// A server with no stream is listed whole on every beat, as the window did
// before there was one, and its refusal is taken as the answer: the stream
// is not dialed again.
func TestConsoleListsEveryBeatWithoutAStream(t *testing.T) {
	server, httpServer := newFollowServer(t, false, "sbx_a")
	ds := followDataSource(t, httpServer.URL)
	for range 3 {
		list(t, ds, "sbx_a")
	}
	lists, reads, _ := server.counts()
	// The server ignores the summary view, as one older than it does, so
	// the focus's row already carries its detail and is not read again.
	if lists != 3 || len(reads) != 0 {
		t.Fatalf("lists=%d reads=%v, want a whole listing every beat", lists, reads)
	}
	// Longer than the first retry would wait, had the refusal been taken
	// for a dropped stream.
	time.Sleep(defaultEventsRetry + time.Second)
	if got := server.connections(); len(got) != 1 {
		t.Fatalf("the refused stream was dialed %d times, want once", len(got))
	}
}

// A dropped stream is resumed from its last event, and what it replays after
// the cursor marks its boxes as any event does: no whole listing for it.
func TestConsoleResumesADroppedStream(t *testing.T) {
	server, httpServer := newFollowServer(t, true, "sbx_a", "sbx_b")
	server.dropFirst = true
	ds := followDataSource(t, httpServer.URL)

	list(t, ds, "")
	awaitWake(t, ds)
	list(t, ds, "")
	// What it missed while it was down, sent once it is back.
	server.events <- "id: 11\nevent: sandbox.updated\ndata: {\"sandboxId\":\"sbx_b\"}\n\n"
	awaitWake(t, ds)
	if got := server.connections(); len(got) < 2 || got[1] != "10" {
		t.Fatalf("connections = %q, want a second resuming from 10", got)
	}
	before, _, _ := server.counts()
	list(t, ds, "")
	lists, reads, _ := server.counts()
	if lists != before || reads["sbx_b"] != 1 {
		t.Fatalf("after resuming: lists %d -> %d, reads=%v, want sbx_b read and no listing", before, lists, reads)
	}
}

// A stream that sends nothing, not even its idle comment, is taken for dead
// and dialed again, rather than trusted for as long as TCP takes to notice.
func TestConsoleRedialsAQuietStream(t *testing.T) {
	idle := sandboxEventsIdle.Load()
	sandboxEventsIdle.Store(int64(200 * time.Millisecond))
	t.Cleanup(func() { sandboxEventsIdle.Store(idle) })
	server, httpServer := newFollowServer(t, true, "sbx_a")
	ds := followDataSource(t, httpServer.URL)
	list(t, ds, "")
	deadline := time.Now().Add(10 * time.Second)
	for len(server.connections()) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("a quiet stream was never dialed again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// quietFollow is a follow already caught up, with no stream behind it: what
// the events and reads below do to it is all there is.
func quietFollow(ids ...string) *sandboxFollow {
	f := &sandboxFollow{started: true, following: true, notify: func() {}}
	boxes := make([]apimodel.Sandbox, 0, len(ids))
	for _, id := range ids {
		boxes = append(boxes, apimodel.Sandbox{ID: id})
	}
	f.listed(boxes, time.Now())
	return f
}

func updated(id string) sandboxEvent {
	return sandboxEvent{ID: "1", Event: "sandbox.updated", Data: sandboxEventData{SandboxID: id}}
}

// A delete never undoes the mark a read in flight still needs: the read,
// answered before the delete, puts the box back, and the next read asks again.
func TestFollowADeleteOutlivesTheReadInFlight(t *testing.T) {
	f := quietFollow("sbx_a")
	f.event(updated("sbx_a"))
	whole, ids := f.read(time.Now(), "")
	if whole || !slices.Equal(ids, []string{"sbx_a"}) {
		t.Fatalf("read = %v %v, want sbx_a", whole, ids)
	}
	f.event(sandboxEvent{ID: "2", Event: "sandbox.deleted", Data: sandboxEventData{SandboxID: "sbx_a"}})
	// The read sent before the delete lands after it.
	f.got("sbx_a", &apimodel.Sandbox{ID: "sbx_a"})
	if whole, ids = f.read(time.Now(), ""); whole || !slices.Equal(ids, []string{"sbx_a"}) {
		t.Fatalf("read after the delete = %v %v, want sbx_a read again", whole, ids)
	}
}

// More marks than a few reads are worth is one listing.
func TestFollowManyMarksAreOneListing(t *testing.T) {
	f := quietFollow()
	for i := range relistMarks + 1 {
		f.event(updated(fmt.Sprintf("sbx_%d", i)))
	}
	if whole, _ := f.read(time.Now(), ""); !whole {
		t.Fatal("a read with more than relistMarks marks was not a whole listing")
	}
	if whole, ids := f.read(time.Now(), ""); whole || len(ids) != 0 {
		t.Fatalf("the read after it = %v %v, want nothing owed", whole, ids)
	}
}

// A read that failed is owed again.
func TestFollowAFailedReadIsAskedAgain(t *testing.T) {
	f := quietFollow("sbx_a")
	f.event(updated("sbx_a"))
	whole, ids := f.read(time.Now(), "")
	f.failed(whole, ids)
	if whole, ids = f.read(time.Now(), ""); whole || !slices.Equal(ids, []string{"sbx_a"}) {
		t.Fatalf("read after a failure = %v %v, want sbx_a again", whole, ids)
	}
	_, _ = f.read(time.Now(), "")
	f.failed(true, nil)
	if whole, _ = f.read(time.Now(), ""); !whole {
		t.Fatal("a failed whole listing was not asked again")
	}
}

// A reset lists whole until the stream has caught up again, then once more
// for what it replayed; the window's own change to a box marks it.
func TestFollowAResetAndATouch(t *testing.T) {
	f := quietFollow("sbx_a")
	f.event(sandboxEvent{Event: sandboxEventReset})
	f.event(updated("sbx_a"))
	if whole, _ := f.read(time.Now(), ""); !whole {
		t.Fatal("a read after a reset was not a whole listing")
	}
	f.listed([]apimodel.Sandbox{{ID: "sbx_a"}}, time.Now())
	f.event(sandboxEvent{ID: "9"})
	if whole, _ := f.read(time.Now(), ""); !whole {
		t.Fatal("the replay after a reset was not read as a whole listing")
	}
	f.listed([]apimodel.Sandbox{{ID: "sbx_a"}}, time.Now())
	f.touch("sbx_a")
	if whole, ids := f.read(time.Now(), ""); whole || !slices.Equal(ids, []string{"sbx_a"}) {
		t.Fatalf("read after a touch = %v %v, want sbx_a", whole, ids)
	}
}

// A server with the summary view is listed with it, and the box in focus is
// read in detail beside it, once a beat, whatever the listing's size: its
// row has what only the report holds, and the rows nobody has focused keep
// what the summary carries (ADR 26-12-07-683 §2).
func TestConsoleReadsTheFocusBesideASummaryListing(t *testing.T) {
	server, httpServer := newFollowServer(t, false, "sbx_a", "sbx_b", "sbx_c")
	server.summary = true
	ds := followDataSource(t, httpServer.URL)
	var rows map[string]tui.Sandbox
	for range 3 {
		rows = list(t, ds, "sbx_a")
	}
	lists, reads, _ := server.counts()
	if lists != 3 || reads["sbx_a"] != 3 || len(reads) != 1 {
		t.Fatalf("lists=%d reads=%v, want a listing and a read of the focus every beat", lists, reads)
	}
	server.mu.Lock()
	views := slices.Clone(server.views)
	server.mu.Unlock()
	if slices.ContainsFunc(views, func(v string) bool { return v != "summary" }) {
		t.Fatalf("views = %v, want every listing a summary one", views)
	}
	if rows["sbx_a"].Summary || rows["sbx_a"].AgentObservedAt.IsZero() {
		t.Fatalf("focus row = %+v, want its detail", rows["sbx_a"])
	}
	if !rows["sbx_b"].Summary || !rows["sbx_b"].AgentObservedAt.IsZero() || rows["sbx_b"].HarnessConfigCandidate != "cand" {
		t.Fatalf("unfocused row = %+v, want the summary's candidate and no observation", rows["sbx_b"])
	}

	// No focus, no read.
	list(t, ds, "")
	if _, reads, _ = server.counts(); reads["sbx_a"] != 3 || len(reads) != 1 {
		t.Fatalf("reads = %v, want no read without a focus", reads)
	}
}

// A focus whose read fails keeps its summary row: the listing is still the
// listing, and the next beat asks again.
func TestConsoleKeepsTheSummaryRowWhenTheFocusReadFails(t *testing.T) {
	server, httpServer := newFollowServer(t, false, "sbx_a", "sbx_b")
	server.summary, server.failReads = true, true
	ds := followDataSource(t, httpServer.URL)
	rows := list(t, ds, "sbx_a")
	if len(rows) != 2 || rows["sbx_a"].HarnessConfigCandidate != "cand" {
		t.Fatalf("rows = %v, want both rows, the focus's from its summary", rows)
	}
	list(t, ds, "sbx_a")
	if _, reads, _ := server.counts(); reads["sbx_a"] != 2 {
		t.Fatalf("reads = %v, want the focus asked again", reads)
	}
}

// A followed server's whole listing is a summary one too, and the focus is
// read beside it once: no read fans out across the rows it seeds.
func TestConsoleSeedsAFollowedListingWithTheFocusAlone(t *testing.T) {
	server, httpServer := newFollowServer(t, true, "sbx_a", "sbx_b", "sbx_c")
	server.summary = true
	ds := followDataSource(t, httpServer.URL)
	rows := list(t, ds, "sbx_b")
	lists, reads, _ := server.counts()
	if lists != 1 || reads["sbx_b"] != 1 || len(reads) != 1 {
		t.Fatalf("lists=%d reads=%v, want one summary listing and the focus read", lists, reads)
	}
	if rows["sbx_b"].Summary || rows["sbx_b"].AgentObservedAt.IsZero() || !rows["sbx_a"].Summary {
		t.Fatalf("rows = %v, want the focus's detail alone", rows)
	}
}

// Boxes created in the same second keep one order from beat to beat, whether
// the beat was a whole listing or read from what the stream keeps.
func TestConsoleKeepsTheOrderOfBoxesCreatedTogether(t *testing.T) {
	_, httpServer := newFollowServer(t, true, "sbx_a", "sbx_b", "sbx_c", "sbx_d", "sbx_e")
	ds := followDataSource(t, httpServer.URL)

	order := func() []string {
		t.Helper()
		listing, err := ds.List(context.Background(), tui.ListFocus{})
		if err != nil {
			t.Fatalf("List() error = %v", err)
		}
		ids := make([]string, 0, len(listing.Sandboxes))
		for _, row := range listing.Sandboxes {
			ids = append(ids, row.ID)
		}
		return ids
	}
	first := order()
	awaitWake(t, ds)
	for beat := range 20 {
		if got := order(); !slices.Equal(got, first) {
			t.Fatalf("beat %d listed %v, want the first listing's order %v", beat, got, first)
		}
	}
}

// A login's plan windows are read with the listing: a whole listing lists the
// secrets once, a followed beat reads only the logins of the boxes it read,
// and a box it did not read, or a read that failed, keeps the windows last
// read for its login.
func TestConsoleReadsLoginPlansOnlyForWhatABeatRead(t *testing.T) {
	server, httpServer := newFollowServer(t, true, "sbx_a", "sbx_b")
	server.login, server.utilization = "sec_1", 0.25
	ds := followDataSource(t, httpServer.URL)
	planOf := func(row tui.Sandbox) float64 {
		t.Helper()
		if len(row.Tokens.Plans) != 1 || len(row.Tokens.Plans[0].Windows) != 1 {
			t.Fatalf("%s's plans = %+v, want its login's", row.ID, row.Tokens.Plans)
		}
		return row.Tokens.Plans[0].Windows[0].Utilization
	}
	secretCounts := func() (int, int) {
		server.mu.Lock()
		defer server.mu.Unlock()
		return server.secretLists, server.secretReads["sec_1"]
	}

	list(t, ds, "")
	awaitWake(t, ds)
	rows := list(t, ds, "")
	if lists, reads := secretCounts(); lists != 2 || reads != 0 {
		t.Fatalf("whole listings: secret lists=%d reads=%d, want one listing each", lists, reads)
	}
	if planOf(rows["sbx_a"]) != 0.25 {
		t.Fatalf("plan = %+v, want the login's", rows["sbx_a"].Tokens.Plans)
	}

	// Quiet beats read the focus's login, and list no secrets.
	server.mu.Lock()
	server.utilization = 0.5
	server.mu.Unlock()
	for range 3 {
		rows = list(t, ds, "sbx_a")
	}
	if lists, reads := secretCounts(); lists != 2 || reads != 3 {
		t.Fatalf("followed beats: secret lists=%d reads=%d, want no listing and the focus's login read each beat", lists, reads)
	}
	if planOf(rows["sbx_a"]) != 0.5 || planOf(rows["sbx_b"]) != 0.5 {
		t.Fatalf("plans = %+v / %+v, want the login's newest on both boxes on it", rows["sbx_a"].Tokens.Plans, rows["sbx_b"].Tokens.Plans)
	}

	// A beat that read no box reads no secret, and keeps every plan.
	rows = list(t, ds, "")
	if lists, reads := secretCounts(); lists != 2 || reads != 3 {
		t.Fatalf("a beat with nothing read: secret lists=%d reads=%d, want none asked", lists, reads)
	}
	if planOf(rows["sbx_a"]) != 0.5 || planOf(rows["sbx_b"]) != 0.5 {
		t.Fatal("a beat with nothing read lost the plans")
	}

	// A whole listing whose secret listing fails keeps the plans last read.
	server.mu.Lock()
	server.failSecretLists = true
	server.mu.Unlock()
	ds.follow.mu.Lock()
	ds.follow.listedAt = ds.follow.listedAt.Add(-relistEvery)
	ds.follow.mu.Unlock()
	rows = list(t, ds, "")
	if lists, _ := secretCounts(); lists != 3 {
		t.Fatalf("secret lists = %d, want the whole listing's", lists)
	}
	if planOf(rows["sbx_a"]) != 0.5 || planOf(rows["sbx_b"]) != 0.5 {
		t.Fatal("a failed secret listing lost the plans kept")
	}
}
