package sandboxruntime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"aidanwoods.dev/go-paseto"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/pool-agent/sandboxtoken"
)

// Each source is named with where the sandbox fetches it from: a source on
// the client's machine, live or pushed, at this pool's origins host, and a
// remote-URL source at its remote. Whether it was delivered, and its token,
// carry over from the document as recorded.
func TestRuntimeSourcesNameWhereEachOriginIs(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	remote, err := url.Parse("https://github.com/example/remote.git")
	if err != nil {
		t.Fatal(err)
	}
	sources := []sandboxSource{
		{slug: "primary", target: "/workspace", git: workerapimodel.GitSource{
			Kind: workerclient.GitSourceKindGit, LocalDirectory: workerclient.NewOptString("/src/app"),
			Checkout: workerclient.NewOptGitSourceCheckout(workerapimodel.GitSourceCheckout{Commit: workerclient.NewOptString("abc123")}),
		}},
		{slug: "hooks", target: "/workspace/hooks", git: pushDeliveredSource("main")},
		{slug: "lib", target: "/workspace/lib", git: workerapimodel.GitSource{Kind: workerclient.GitSourceKindGit, URL: workerclient.NewOptURI(*remote)}},
	}
	prior := []sandboxconfig.RuntimeSource{
		{Slug: "primary", OriginURL: proxyagent.OriginURL("proj_a", "pool_a", "sbx_1", "primary"), OriginToken: "kept", Delivered: true},
		{Slug: "hooks", OriginURL: "/.discobox/origins/hooks", OriginToken: "stale"},
	}
	got := r.runtimeSources("sbx_1", sources, prior)
	want := []sandboxconfig.RuntimeSource{
		{Slug: "primary", Target: "/workspace", OriginURL: "https://git.discobox.internal/api/project/proj_a/pool/pool_a/sandboxes/sbx_1/git-origins/primary.git", OriginToken: "kept", Commit: "abc123", Delivered: true},
		{Slug: "hooks", Target: "/workspace/hooks", OriginURL: "https://git.discobox.internal/api/project/proj_a/pool/pool_a/sandboxes/sbx_1/git-origins/hooks.git"},
		{Slug: "lib", Target: "/workspace/lib", OriginURL: "https://github.com/example/remote.git"},
	}
	if len(got) != len(want) {
		t.Fatalf("sources = %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("source %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// Deciding the document gives every origin this pool serves a token that
// fetches this sandbox's origins and nothing else, keeps it while it has long
// to live — so deciding again is not a new revision — renews it near its end,
// and gives a remote none.
func TestOriginTokensAreIssuedKeptAndRenewed(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	setSources := func(doc *sandboxconfig.RuntimeConfig) {
		doc.Sources = []sandboxconfig.RuntimeSource{
			{Slug: "primary", Target: "/workspace", OriginURL: proxyagent.OriginURL("proj_a", "pool_a", "sbx_1", "primary")},
			{Slug: "lib", Target: "/workspace/lib", OriginURL: "https://github.com/example/remote.git", OriginToken: "not-ours"},
		}
	}
	doc, err := r.decideRuntimeConfig("sbx_1", setSources)
	if err != nil {
		t.Fatal(err)
	}
	public, _ := r.identityKey.Public().(ed25519.PublicKey)
	verifier, err := sandboxtoken.NewVerifier(public)
	if err != nil {
		t.Fatal(err)
	}
	claims, err := verifier.Verify(doc.Sources[0].OriginToken)
	if err != nil {
		t.Fatalf("the origin token does not verify: %v", err)
	}
	if claims.SandboxID != "sbx_1" || claims.PoolID != "pool_a" || len(claims.Scopes) != 1 || claims.Scopes[0] != sandboxtoken.ScopeOriginFetch {
		t.Fatalf("origin token claims = %+v", claims)
	}
	if doc.Sources[1].OriginToken != "" {
		t.Fatal("a remote's origin was given a token")
	}

	again, err := r.decideRuntimeConfig("sbx_1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision != doc.Revision || again.Sources[0].OriginToken != doc.Sources[0].OriginToken {
		t.Fatalf("deciding again = revision %d, a new token %v; want the same document", again.Revision, again.Sources[0].OriginToken != doc.Sources[0].OriginToken)
	}

	// A token near its end is replaced.
	expiring, err := sandboxtoken.Issue(r.identityKey, sandboxtoken.Claims{ProjectID: "proj_a", PoolID: "pool_a", SandboxID: "sbx_1", Scopes: []string{sandboxtoken.ScopeOriginFetch}}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.decideRuntimeConfig("sbx_1", func(doc *sandboxconfig.RuntimeConfig) { doc.Sources[0].OriginToken = expiring }); err != nil {
		t.Fatal(err)
	}
	renewed, err := r.readRuntimeConfigRecord(t)
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Sources[0].OriginToken == expiring {
		t.Fatal("a token an hour from its end was kept")
	}
	if claims, err := verifier.Verify(renewed.Sources[0].OriginToken); err != nil || time.Until(claims.Expires) < originTokenRenewBefore {
		t.Fatalf("the renewed token = %+v, %v", claims, err)
	}
}

func (r *DockerSandboxRuntime) readRuntimeConfigRecord(t *testing.T) (sandboxconfig.RuntimeConfig, error) {
	t.Helper()
	record, _, err := r.readRuntimeConfig("sbx_1")
	return record.Document, err
}

// fakeSourcesAgent is the sandbox agent's two source routes: it checks the
// pool-signed token the way the agent does, and answers with the states it is
// told to, in order, and with a project layer. Reads from holdFrom on, when
// it is set, are held unanswered until the caller gives up on them. The
// project layer reads are answered with layerFailures' statuses first, in
// order, and the last of them for good when failLayer is set.
type fakeSourcesAgent struct {
	t        *testing.T
	key      ed25519.PublicKey
	layer    string
	holdFrom int

	mu            sync.Mutex
	states        [][]sourceState
	reads         int
	layerFailures []int
	failLayer     bool
	layerReads    int
}

func (f *fakeSourcesAgent) layerReadCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.layerReads
}

func (f *fakeSourcesAgent) readCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads
}

func (f *fakeSourcesAgent) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
		return // the sandbox agent's port probe, inside a discobox; see REVIEW.md
	}
	public, err := paseto.NewV4AsymmetricPublicKeyFromEd25519(f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience("sandbox-agent"))
	token, err := parser.ParseV4Public(public, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "), nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	var scopes []string
	_ = token.Get("scopes", &scopes)
	if len(scopes) != 1 || scopes[0] != sandboxconfig.RuntimeConfigScope {
		http.Error(w, "scope", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch req.URL.Path {
	case "/api/projects/proj_a/sandboxes/sbx_1/sources":
		f.mu.Lock()
		read := f.reads
		states := f.states[min(read, len(f.states)-1)]
		f.reads++
		f.mu.Unlock()
		if f.holdFrom > 0 && read >= f.holdFrom {
			select {
			case <-req.Context().Done():
			case <-f.t.Context().Done():
			}
			return
		}
		if err := json.NewEncoder(w).Encode(struct {
			Sources []sourceState `json:"sources"`
		}{states}); err != nil {
			f.t.Error(err)
		}
	case "/api/projects/proj_a/sandboxes/sbx_1/sources/primary/project-layer":
		f.mu.Lock()
		read := f.layerReads
		f.layerReads++
		status := 0
		if read < len(f.layerFailures) {
			status = f.layerFailures[read]
		} else if f.failLayer && len(f.layerFailures) > 0 {
			status = f.layerFailures[len(f.layerFailures)-1]
		}
		f.mu.Unlock()
		if status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		body := struct {
			Slug         string          `json:"slug"`
			Commit       string          `json:"commit"`
			ProjectLayer json.RawMessage `json:"projectLayer,omitempty"`
		}{Slug: "primary", Commit: "abc123"}
		if f.layer != "" {
			body.ProjectLayer = json.RawMessage(f.layer)
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			f.t.Error(err)
		}
	default:
		f.t.Errorf("request %s %s", req.Method, req.URL.Path)
		http.NotFound(w, req)
	}
}

func newFakeSourcesAgent(t *testing.T, r *DockerSandboxRuntime, layer string, states ...[]sourceState) (*fakeSourcesAgent, *Dialer) {
	t.Helper()
	public, _ := r.identityKey.Public().(ed25519.PublicKey)
	agent := &fakeSourcesAgent{t: t, key: public, layer: layer, states: states}
	return agent, intakeDialer(t, agent)
}

// A create waits until the sandbox reports every source materialized, and
// says on every read which source it is waiting on and how far its clone has
// got, so the phase stays current for the whole of a long clone (#138).
func TestAwaitSourcesMaterializedWaitsForEverySource(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	observed, stop := watchProgress(t, r)
	defer stop()
	at := time.Now()
	receiving := &sourceCloneProgress{Stage: "receiving", Objects: 5, ObjectsTotal: 10, Bytes: 4096}
	agent, dial := newFakeSourcesAgent(t, r, "",
		[]sourceState{{Slug: "primary", State: "waiting", UpdatedAt: at}},
		[]sourceState{{Slug: "primary", State: "cloning", Progress: receiving, UpdatedAt: at.Add(time.Second)}, {Slug: "lib", State: "cloning"}},
		[]sourceState{{Slug: "primary", State: "materialized", UpdatedAt: at.Add(2 * time.Second)}, {Slug: "lib", State: "cloning"}},
		[]sourceState{{Slug: "primary", State: "materialized", UpdatedAt: at.Add(2 * time.Second)}, {Slug: "lib", State: "materialized"}},
	)
	sources := []sandboxconfig.RuntimeSource{{Slug: "primary"}, {Slug: "lib"}}
	labels := map[string]string{"primary": "github.com/discobox-ai/discobox"}
	if err := r.awaitSourcesMaterialized(context.Background(), dial, "sbx_1", sources, labels); err != nil {
		t.Fatalf("await = %v", err)
	}
	if agent.reads != 4 {
		t.Fatalf("the sandbox was asked %d times, want until both were materialized (4)", agent.reads)
	}
	want := []CloneProgress{
		{Source: "github.com/discobox-ai/discobox"},
		{Source: "github.com/discobox-ai/discobox", Stage: "receiving", Objects: 5, ObjectsTotal: 10, Bytes: 4096},
		// A source with no label is named by its slug.
		{Source: "lib"},
	}
	for i, clone := range want {
		select {
		case got := <-observed:
			if got.SandboxID != "sbx_1" || got.Phase != PhaseMaterializingSource || got.Clone == nil || *got.Clone != clone {
				t.Fatalf("report %d = %+v (clone %+v), want materializing_source with %+v", i, got, got.Clone, clone)
			}
		case <-time.After(time.Second):
			t.Fatalf("report %d was never published", i)
		}
	}
	// The wait ends on a bare phase past the source step, so the record it
	// leaves carries no clone for a client that cannot decode one, and does
	// not say the sandbox is still checking a source out (#1881).
	select {
	case got := <-observed:
		if got.Phase != PhaseWaitingForAgent || got.Clone != nil {
			t.Fatalf("last report = %+v (clone %+v), want the bare waiting_for_agent", got, got.Clone)
		}
	case <-time.After(time.Second):
		t.Fatal("the wait did not end on a bare phase")
	}
	select {
	case got := <-observed:
		t.Fatalf("published %+v after the wait ended", got)
	default:
	}
}

// A sandbox whose sources have settled — here it has none — and that is still
// provisioning itself does not go on reporting that it is checking out a
// source: the last phase it leaves says the source step is done.
func TestAwaitSourcesMaterializedDoesNotEndOnMaterializingSource(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	observed, stop := watchProgress(t, r)
	defer stop()
	_, dial := newFakeSourcesAgent(t, r, "", []sourceState{})
	if err := r.awaitSourcesMaterialized(context.Background(), dial, "sbx_1", nil, nil); err != nil {
		t.Fatalf("await = %v", err)
	}
	var last *SandboxProgressObservation
	for {
		select {
		case got := <-observed:
			last = &got
			continue
		case <-time.After(time.Second):
		}
		break
	}
	if last == nil {
		t.Fatal("the wait published no phase")
	}
	if last.Phase == PhaseMaterializingSource {
		t.Fatalf("last phase = %q with no sources left to check out, want a phase past the source step", last.Phase)
	}
}

// A create settling a sandbox with no source to check out — none at all, or
// every one delivered before — reports no source step: the phase it leaves is
// the boot's, so a box stuck provisioning itself afterwards is not shown
// checking out a source (#1881).
func TestSettleSourcesWithNothingToSettleReportsNoSourcePhase(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	observed, stop := watchProgress(t, r)
	defer stop()
	sb := &Sandbox{SandboxID: "sbx_1", Status: StatusRunning}
	req := &workerapimodel.PoolSandboxCreateRequest{}
	for _, sources := range [][]sandboxconfig.RuntimeSource{
		nil,
		{{Slug: "primary", Delivered: true}},
	} {
		if err := r.recordRuntimeConfig("sbx_1", func(doc *sandboxconfig.RuntimeConfig) {
			doc.Sources = sources
		}); err != nil {
			t.Fatal(err)
		}
		if rebuild, err := r.settleSources(context.Background(), sb, req); err != nil || rebuild {
			t.Fatalf("settle with sources %+v = %v, %v, want nothing to do", sources, rebuild, err)
		}
		select {
		case got := <-observed:
			t.Fatalf("settling sources %+v published %+v", sources, got)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// A create settling a running sandbox with a source left to settle reports
// checking it out before anything else, even when the source is a client's
// that has not been pushed yet: that report is the only phase a parked box
// shows, since it never reaches the wait that reports clone progress.
func TestSettleSourcesWithASourceLeftReportsMaterializingSource(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	observed, stop := watchProgress(t, r)
	defer stop()
	if err := r.recordRuntimeConfig("sbx_1", func(doc *sandboxconfig.RuntimeConfig) {
		doc.Sources = []sandboxconfig.RuntimeSource{{Slug: sandboxconfig.PrimarySourceSlug}}
	}); err != nil {
		t.Fatal(err)
	}
	req := &workerapimodel.PoolSandboxCreateRequest{}
	req.Config.Source = workerclient.NewOptGitSource(pushDeliveredSource(""))
	sb := &Sandbox{SandboxID: "sbx_1", Status: StatusRunning}
	// Nothing was pushed to its origin, so the sandbox parks.
	if rebuild, err := r.settleSources(context.Background(), sb, req); err != nil || rebuild {
		t.Fatalf("settle = %v, %v, want parked", rebuild, err)
	}
	select {
	case got := <-observed:
		if got.SandboxID != "sbx_1" || got.Phase != PhaseMaterializingSource || got.Clone != nil {
			t.Fatalf("report = %+v (clone %+v), want the bare materializing_source", got, got.Clone)
		}
	case <-time.After(time.Second):
		t.Fatal("settling a source left to settle reported no phase")
	}
	select {
	case got := <-observed:
		t.Fatalf("published %+v after parking", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// A source is named for the person waiting on it: a remote by its host and
// path, a local checkout by its directory — on either OS's path spelling —
// and anything else by its slug.
func TestSourceLabelNamesWhatIsCloned(t *testing.T) {
	remote, err := url.Parse("https://github.com/discobox-ai/discobox.git")
	if err != nil {
		t.Fatal(err)
	}
	escaped, err := url.Parse("https://example.com/a%1Bb.git")
	if err != nil {
		t.Fatal(err)
	}
	push := workerclient.GitSourceDeliveryPush
	cases := []struct {
		name   string
		source sandboxSource
		want   string
	}{
		{"remote", sandboxSource{slug: "primary", git: workerapimodel.GitSource{URL: workerclient.NewOptURI(*remote)}}, "github.com/discobox-ai/discobox"},
		{"pushed", sandboxSource{slug: "primary", git: workerapimodel.GitSource{URL: workerclient.NewOptURI(*remote), Delivery: workerclient.NewOptGitSourceDelivery(push), LocalDirectory: workerclient.NewOptString("/home/dev/src/disco2/")}}, "disco2"},
		{"windows", sandboxSource{slug: "primary", git: workerapimodel.GitSource{LocalDirectory: workerclient.NewOptString(`C:\Users\dev\src\hooks`)}}, "hooks"},
		{"neither", sandboxSource{slug: "lib"}, "lib"},
		{"escaped", sandboxSource{slug: "primary", git: workerapimodel.GitSource{URL: workerclient.NewOptURI(*escaped)}}, "example.com/a%1Bb"},
	}
	for _, tc := range cases {
		if got := sourceLabel(tc.source); got != tc.want {
			t.Errorf("%s: label = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A source the sandbox keeps failing to clone fails the create with what the
// sandbox said, once it has failed attempts the wait itself saw — not on a
// failure from before the wait woke the agent.
func TestAwaitSourcesMaterializedGivesUpOnASourceThatKeepsFailing(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	observed, stop := watchProgress(t, r)
	defer stop()
	at := time.Now()
	failed := func(n int) []sourceState {
		return []sourceState{{Slug: "primary", State: "failed", Error: "fatal: repository not found", UpdatedAt: at.Add(time.Duration(n) * time.Second)}}
	}
	agent, dial := newFakeSourcesAgent(t, r, "", failed(0), failed(1), failed(2), failed(3))
	err := r.awaitSourcesMaterialized(context.Background(), dial, "sbx_1", []sandboxconfig.RuntimeSource{{Slug: "primary"}}, nil)
	if err == nil || !strings.Contains(err.Error(), "repository not found") {
		t.Fatalf("await = %v, want the sandbox's failure", err)
	}
	if agent.reads != 4 {
		t.Fatalf("gave up after %d reads, want the earlier failure and %d more", agent.reads, sourceFailureLimit)
	}
	// A wait that stopped on a source ends on the bare source phase: the
	// source step is what failed, not the box coming up (#1881).
	var last *SandboxProgressObservation
	for {
		select {
		case got := <-observed:
			last = &got
			continue
		case <-time.After(200 * time.Millisecond):
		}
		break
	}
	if last == nil || last.Phase != PhaseMaterializingSource || last.Clone != nil {
		t.Fatalf("last report = %+v, want the bare materializing_source", last)
	}
}

// A source waiting on the sandbox itself (a git that cannot take the origin's
// token yet) is waited on for as long as the create is, and a create that runs
// out says why the sandbox could not clone it rather than only that it ran out
// — whether the deadline passes between reads or while one is in flight, which
// fails and says nothing new (#464).
func TestAwaitSourcesMaterializedNamesWhyTheSandboxCouldNotCloneYet(t *testing.T) {
	waiting := []sourceState{{Slug: "primary", State: "waiting", WaitingOn: sourceWaitingOnSandbox, Error: "waiting for a git that takes a bearer credential (2.46 or later): this box's is 2.43", UpdatedAt: time.Now()}}
	cases := []struct {
		name string
		// holdFrom is the first read the sandbox never answers, 0 for none.
		holdFrom int
		timeout  time.Duration
		reads    int
	}{
		// The one read answers, and the deadline falls well inside the poll
		// that follows it.
		{"between reads", 0, sourceStatePollInterval / 2, 1},
		// The second read is still in flight when the deadline passes.
		{"during a read", 1, 3 * sourceStatePollInterval / 2, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := runtimeConfigTestRuntime(t)
			agent, dial := newFakeSourcesAgent(t, r, "", waiting)
			agent.holdFrom = tc.holdFrom
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			err := r.awaitSourcesMaterialized(ctx, dial, "sbx_1", []sandboxconfig.RuntimeSource{{Slug: "primary"}}, nil)
			if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "this box's is 2.43") {
				t.Fatalf("await = %v, want the deadline with the sandbox's reason", err)
			}
			if reads := agent.readCount(); reads != tc.reads {
				t.Fatalf("the sandbox was asked %d times, want %d", reads, tc.reads)
			}
		})
	}
}

// Settling reads the primary source's project layer from the sandbox and asks
// for a rebuild only when it is not the layer the container was built with,
// recording it for that rebuild.
func TestSettleProjectLayerRebuildsOnlyForALayerTheContainerLacks(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	_, dial := newFakeSourcesAgent(t, r, `{"runCommand":["./run.sh"]}`, nil)
	rebuild, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", "", 0)
	if err != nil || !rebuild {
		t.Fatalf("settle against a container built with no layer = %v, %v; want a rebuild", rebuild, err)
	}
	record, err := r.readProjectLayerRecord("sbx_1")
	if err != nil || record.Project == nil || len(record.Project.RunCommand) != 1 || record.Project.RunCommand[0] != "./run.sh" || record.Source == nil || *record.Source != "primary" {
		t.Fatalf("record = %+v, %v; want the layer the sandbox read", record, err)
	}
	rebuild, err = r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", projectLayerDigest(record.Project), 0)
	if err != nil || rebuild {
		t.Fatalf("settle against the rebuilt container = %v, %v; want it final", rebuild, err)
	}

	// A sandbox with no primary source has no layer to read.
	if rebuild, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "", "", 0); err != nil || rebuild {
		t.Fatalf("settle with no primary source = %v, %v", rebuild, err)
	}
}

// A create goes on asking for the project layer while the sandbox's answer is
// one that can change — its agent refusing the pool's token, or failing — and
// settles once it answers, rather than failing the create on the first such
// answer, which left a box owed its source for good (#2067).
func TestSettleProjectLayerRetriesAnAnswerThatCanChange(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	agent, dial := newFakeSourcesAgent(t, r, `{"runCommand":["./run.sh"]}`, nil)
	agent.layerFailures = []int{http.StatusUnauthorized, http.StatusServiceUnavailable}
	rebuild, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", "", time.Minute)
	if err != nil || !rebuild {
		t.Fatalf("settle = %v, %v; want the layer read once the sandbox answered", rebuild, err)
	}
	if reads := agent.layerReadCount(); reads != 3 {
		t.Fatalf("the sandbox was asked %d times, want 3", reads)
	}
}

// An answer that is the same every time (a 403, a 422) is not asked again; one that can
// change but does not is given up on after the retry window, with what the
// sandbox last said and why a sandbox refuses the pool's token. A settle with
// no window — the status poll's, which the next poll retries — asks once.
func TestSettleProjectLayerGivesUpWithWhatTheSandboxSaid(t *testing.T) {
	t.Run("not retried", func(t *testing.T) {
		r := runtimeConfigTestRuntime(t)
		agent, dial := newFakeSourcesAgent(t, r, "", nil)
		for _, status := range []int{http.StatusForbidden, http.StatusUnprocessableEntity} {
			agent.mu.Lock()
			agent.layerFailures, agent.failLayer, agent.layerReads = []int{status}, true, 0
			agent.mu.Unlock()
			_, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", "", time.Minute)
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("status %d", status)) {
				t.Fatalf("settle = %v, want the %d", err, status)
			}
			if reads := agent.layerReadCount(); reads != 1 {
				t.Fatalf("a %d: the sandbox was asked %d times, want 1", status, reads)
			}
		}
	})
	t.Run("retried until the window ends", func(t *testing.T) {
		r := runtimeConfigTestRuntime(t)
		agent, dial := newFakeSourcesAgent(t, r, "", nil)
		agent.layerFailures, agent.failLayer = []int{http.StatusUnauthorized}, true
		_, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", "", 3*sourceStatePollInterval/2)
		// At least one retry falls in the window; how many depends on how
		// promptly a loaded machine runs them, so the count is the error's.
		reads := agent.layerReadCount()
		if reads < 2 {
			t.Fatalf("the sandbox was asked %d times, want it asked again", reads)
		}
		if err == nil || !strings.Contains(err.Error(), "status 401") || !strings.Contains(err.Error(), "refused the pool's token") || !strings.Contains(err.Error(), fmt.Sprintf("asked %d times", reads)) {
			t.Fatalf("settle = %v, want the 401 explained, after %d reads", err, reads)
		}
	})
	t.Run("no window", func(t *testing.T) {
		r := runtimeConfigTestRuntime(t)
		agent, dial := newFakeSourcesAgent(t, r, "", nil)
		agent.layerFailures, agent.failLayer = []int{http.StatusServiceUnavailable}, true
		if _, err := r.settleProjectLayer(context.Background(), dial, "sbx_1", "primary", "", 0); err == nil {
			t.Fatal("settle succeeded against a failing sandbox")
		}
		if reads := agent.layerReadCount(); reads != 1 {
			t.Fatalf("the sandbox was asked %d times, want 1", reads)
		}
	})
}

// A container built before the label existed carries none, which reads as no
// layer — what every such container was built with.
func TestProjectLayerDigestOfNoneIsEmpty(t *testing.T) {
	if projectLayerDigest(nil) != "" {
		t.Fatal("no layer has a digest")
	}
	a := projectLayerDigest(&sandboxconfig.ProjectLayer{RunCommand: []string{"a"}})
	b := projectLayerDigest(&sandboxconfig.ProjectLayer{RunCommand: []string{"b"}})
	if a == "" || a == b {
		t.Fatalf("digests %q and %q", a, b)
	}
}

// An agent that cannot report its sources — an image from before the route,
// or one with no converger — fails a create at once, not after the whole wait.
func TestAwaitSourcesMaterializedFailsAtOnceOnAnAgentWithoutTheRoute(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	for _, status := range []int{http.StatusNotFound, http.StatusServiceUnavailable} {
		dial := intakeDialer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "no", status)
		}))
		started := time.Now()
		err := r.awaitSourcesMaterialized(context.Background(), dial, "sbx_1", []sandboxconfig.RuntimeSource{{Slug: "primary"}}, nil)
		if !errors.Is(err, ErrSourceStatesUnsupported) || time.Since(started) > 5*time.Second {
			t.Fatalf("status %d: await = %v after %s, want ErrSourceStatesUnsupported at once", status, err, time.Since(started))
		}
	}
}

// A source that names its branch has its origin's HEAD there from the moment
// the origin is made, so a clone made the moment the push lands resolves
// origin/HEAD; one that names none has HEAD pointed at what arrived when it
// is settled, by whichever settles it first.
func TestPushedOriginsHeadAtTheirBranchOrWhatArrived(t *testing.T) {
	requirePOSIXHost(t)
	ctx := context.Background()
	runtime := deliveryTestRuntime(t)
	named := runtime.sandboxOriginPath(deliveryTestSandboxID, "named")
	if err := runtime.initGitOrigin(ctx, named, "feature", currentUser()); err != nil {
		t.Fatal(err)
	}
	if got := gitOutput(t, named, "symbolic-ref", "HEAD"); got != "refs/heads/feature" {
		t.Fatalf("a named branch's origin HEAD = %q before any push", got)
	}
	unnamed := runtime.sandboxOriginPath(deliveryTestSandboxID, "unnamed")
	if err := runtime.initGitOrigin(ctx, unnamed, "", currentUser()); err != nil {
		t.Fatal(err)
	}
	pushed := pushCommitToOrigin(t, unnamed, "discobox-source")
	sources := []sandboxconfig.RuntimeSource{{Slug: "named"}, {Slug: "unnamed"}, {Slug: "remote"}}
	if err := runtime.headPushedOrigins(ctx, deliveryTestSandboxID, sources); err != nil {
		t.Fatal(err)
	}
	if got := gitOutput(t, unnamed, "rev-parse", "HEAD"); got != pushed {
		t.Fatalf("an unnamed branch's origin HEAD = %q, want what was pushed %q", got, pushed)
	}
}

// The wait logs each source as the sandbox reports it somewhere new, not on
// every poll, and how long it waited in all, so a create slow to settle is
// read from the pool's journal (#2261).
func TestAwaitSourcesMaterializedLogsEachSourceStateOnce(t *testing.T) {
	r := runtimeConfigTestRuntime(t)
	_, stop := watchProgress(t, r)
	defer stop()
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	at := time.Now()
	_, dial := newFakeSourcesAgent(t, r, "",
		[]sourceState{{Slug: "primary", State: "waiting", WaitingOn: "origin", UpdatedAt: at}},
		// Text the sandbox changes, in the same state, is no new line.
		[]sourceState{{Slug: "primary", State: "waiting", WaitingOn: "origin", Error: "changed", UpdatedAt: at}},
		[]sourceState{{Slug: "primary", State: "failed", Error: strings.Repeat("x", 4096), UpdatedAt: at.Add(time.Second)}},
		[]sourceState{{Slug: "primary", State: strings.Repeat("s", 4096), WaitingOn: strings.Repeat("w", 4096), UpdatedAt: at.Add(time.Second)}},
		[]sourceState{{Slug: "primary", State: "cloning", UpdatedAt: at.Add(time.Second)}},
		[]sourceState{{Slug: "primary", State: "materialized", UpdatedAt: at.Add(2 * time.Second)}},
	)
	if err := r.awaitSourcesMaterialized(context.Background(), dial, "sbx_1", []sandboxconfig.RuntimeSource{{Slug: "primary"}}, nil); err != nil {
		t.Fatalf("await = %v", err)
	}
	var states []string
	ended := false
	for _, line := range strings.Split(strings.TrimSpace(logged.String()), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if record["sandboxId"] != "sbx_1" {
			continue
		}
		switch record["msg"] {
		case "sandbox source state":
			if record["slug"] != "primary" || record["waited"] == nil {
				t.Errorf("state line: %v", record)
			}
			// Every field the sandbox reports is cut to a bound before it is
			// logged.
			state, _ := record["state"].(string)
			waitingOn, _ := record["waitingOn"].(string)
			text, _ := record["error"].(string)
			if len(state) > sandboxLogWordLimit || len(waitingOn) > sandboxLogWordLimit || len(text) > sandboxLogErrorLimit {
				t.Errorf("logged %d, %d and %d bytes of the sandbox's state, waitingOn and error", len(state), len(waitingOn), len(text))
			}
			if strings.HasPrefix(state, "sss") {
				state = "<long>"
			}
			if strings.HasPrefix(waitingOn, "www") {
				waitingOn = "<long>"
			}
			states = append(states, state+"/"+waitingOn)
		case "sandbox materialized its sources":
			ended = record["waited"] != nil && record["sources"] == float64(1)
		}
	}
	if want := []string{"waiting/origin", "failed/", "<long>/<long>", "cloning/", "materialized/"}; !slices.Equal(states, want) {
		t.Errorf("logged states %v, want %v", states, want)
	}
	if !ended {
		t.Errorf("the end of the wait was not logged: %s", logged.String())
	}
}
