package gitcache

import (
	"context"
	"encoding/pem"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
)

// slowRemote serves remote over HTTPS, holding each ref advertisement for
// delay so pulls started together overlap, and counts the advertisements: one
// per fetch.
type slowRemote struct {
	url      string
	fetches  atomic.Int32
	delay    time.Duration
	password string
	// refsRead is closed once the first advertisement has been read from the
	// remote. The advertisement lists the refs only under protocol v0, so a
	// test that pushes after refsRead sets protocol.version to 0 in the
	// cache. The first fetch is then not told of the push. Under v2, git's
	// default, the refs are listed in a later request, which is not held.
	refsRead     chan struct{}
	refsReadOnce sync.Once
	// hold, when a test sets it (holdFetches), holds each advertisement until
	// it is closed, in place of delay.
	hold chan struct{}
}

// holdFetches holds every fetch of the remote at its ref advertisement until
// release is called. A test calls holdFetches before its first pull, and
// defers release: the server's cleanup waits for its requests, so a test that
// fails early must not leave one held.
func (r *slowRemote) holdFetches() (release func()) {
	r.hold = make(chan struct{})
	return sync.OnceFunc(func() { close(r.hold) })
}

func newSlowRemote(t *testing.T, remote string, delay time.Duration) (*slowRemote, *Store, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// As every pull test here: the pool's HTTPS fetch is never made from
		// Windows, and there it answers unreachable.
		t.Skip("pool Git pull over HTTPS runs on a Linux pool only")
	}
	r := &slowRemote{delay: delay, refsRead: make(chan struct{})}
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		if r.password != "" {
			if _, p, ok := req.BasicAuth(); !ok || p != r.password {
				out.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				out.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		_, suffix, _ := strings.Cut(req.URL.Path, ".git")
		repository := githttp.Repository{Path: remote, UID: -1, GID: -1}
		if suffix != "/info/refs" {
			githttp.ServeBackend(out, req, repository, suffix)
			return
		}
		// The refs are read now and answered after the hold: a push meanwhile
		// is one this fetch was not told of.
		r.fetches.Add(1)
		advertised := httptest.NewRecorder()
		githttp.ServeBackend(advertised, req, repository, suffix)
		r.refsReadOnce.Do(func() { close(r.refsRead) })
		if r.hold != nil {
			<-r.hold
		} else {
			time.Sleep(r.delay)
		}
		maps.Copy(out.Header(), advertised.Header())
		out.WriteHeader(advertised.Code)
		_, _ = out.Write(advertised.Body.Bytes())
	}))
	t.Cleanup(server.Close)
	r.url = server.URL + "/repo.git"
	key := sourcecache.RemoteKey(r.url)
	store := New(t.TempDir())
	path, release, err := store.Use(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), path, nil, nil, "config", "http.sslCAInfo", cert); err != nil {
		t.Fatal(err)
	}
	return r, store, path
}

// Anonymous pulls of one cache that run together share one fetch of the
// remote, each pinning its own namespace from it, and none leaves its scratch
// refs behind (#2275).
func TestConcurrentAnonymousPullsShareOneFetch(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	key := sourcecache.RemoteKey(r.url)

	const pulls = 5
	ended := make(chan int, pulls)
	results := make([]sourcecache.Delivery, pulls)
	errs := make([]error, pulls)
	progress := make([]atomic.Int32, pulls)
	for i := range pulls {
		go func() {
			defer func() { ended <- i }()
			report := func(gitprogress.Progress) { progress[i].Add(1) }
			results[i], errs[i] = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-" + string(rune('a'+i)), Slug: "primary", Commit: commit, Branch: "main"}, report)
		}()
	}
	// The fetch is released only once every pull waits on it. A pull that
	// does not join it is held in a fetch of its own, or ends.
	for !sharedFetchHasPulls(store, path, pulls) {
		select {
		case i := <-ended:
			t.Fatalf("pull %d ended while the shared fetch was held: %+v, %v", i, results[i], errs[i])
		case <-time.After(time.Millisecond):
		}
		if got := r.fetches.Load(); got > 1 {
			t.Fatalf("the remote was fetched %d times while the shared fetch was held, want once", got)
		}
	}
	release()
	for range pulls {
		<-ended
	}
	for i := range pulls {
		if errs[i] != nil || results[i].Status != sourcecache.Delivered {
			t.Fatalf("pull %d: %+v, %v", i, results[i], errs[i])
		}
		if got := resolve(t.Context(), path, namespaceRef(Namespace("sbx-"+string(rune('a'+i)), "primary"), "refs/remotes/origin/main")); got != commit {
			t.Errorf("pull %d's namespace has origin/main at %q, want %s", i, got, commit)
		}
		// A box whose pull joined sees the shared fetch's progress.
		if progress[i].Load() == 0 {
			t.Errorf("pull %d was told no progress", i)
		}
	}
	if got := r.fetches.Load(); got != 1 {
		t.Errorf("%d pulls fetched the remote %d times, want once", pulls, got)
	}
	if refs, err := git(t.Context(), path, nil, nil, "for-each-ref", "--format=%(refname)", pullRefPrefix); err != nil || refs != "" {
		t.Errorf("pulls left scratch refs behind: %q, %v", refs, err)
	}
}

// A delivery packs the cache's refs: a namespace's refs are not left loose,
// one file each, for every later git in the cache to read.
func TestAPullPacksTheCachesRefs(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	result, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("pull: %+v, %v", result, err)
	}
	var loose []string
	_ = filepath.WalkDir(filepath.Join(path, "refs"), func(file string, entry os.DirEntry, _ error) error {
		// A namespace's HEAD is a symbolic ref, which git never packs.
		if entry != nil && !entry.IsDir() && entry.Name() != "HEAD" {
			loose = append(loose, file)
		}
		return nil
	})
	if len(loose) != 0 {
		t.Errorf("refs left loose after the pull packed: %v", loose)
	}
}

// A pull that joined a fetch begun before its commit was on the remote
// fetches again, rather than answering that the remote lacks it, or fetching
// the commit's whole history into an empty repository.
func TestAPullThatJoinedAnOlderFetchFetchesAgain(t *testing.T) {
	w := newWork(t)
	first := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	key := sourcecache.RemoteKey(r.url)
	// Protocol v0 lists the refs in the advertisement newSlowRemote holds;
	// v2 lists them in a request after it.
	if _, err := git(t.Context(), path, nil, nil, "config", "protocol.version", "0"); err != nil {
		t.Fatal(err)
	}
	second := w.commit("two")

	var leader sourcecache.Delivery
	var leaderErr error
	leaderDone := make(chan struct{})
	go func() {
		defer close(leaderDone)
		leader, leaderErr = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: first, Branch: "main"}, nil)
	}()
	select {
	case <-r.refsRead:
	case <-leaderDone:
		t.Fatalf("the first pull ended before it read the remote's refs: %+v, %v", leader, leaderErr)
	}
	// The remote moves while the first fetch is held, before the second pull
	// joins it: what the first was told does not reach the second's commit.
	w.git("push", remote, "main")
	logs := captureLogs(t)
	var result sourcecache.Delivery
	var err error
	joinedDone := make(chan struct{})
	go func() {
		defer close(joinedDone)
		result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-b", Slug: "primary", Commit: second, Branch: "main"}, nil)
	}()
	// The first fetch is released only once the second pull waits on it. A
	// second pull that never joins is held in a fetch of its own, or ends.
	for !sharedFetchHasPulls(store, path, 2) {
		select {
		case <-joinedDone:
			t.Fatalf("the second pull ended without joining the held fetch: %+v, %v", result, err)
		case <-time.After(time.Millisecond):
		}
		if got := r.fetches.Load(); got != 1 {
			t.Fatalf("the remote was fetched %d times while the first fetch was held, want once: the second pull did not join it", got)
		}
	}
	release()
	<-leaderDone
	<-joinedDone
	if leaderErr != nil || leader.Status != sourcecache.Delivered || err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("leader %+v, %v; joined pull %+v, %v", leader, leaderErr, result, err)
	}
	if got := r.fetches.Load(); got != 2 {
		t.Errorf("the remote was fetched %d times, want twice: the shared fetch and the joined pull's own", got)
	}
	var joined map[string]any
	for _, record := range logs.records(t) {
		if record["msg"] == "git cache pull finished" && record["sandboxId"] == "sbx-b" {
			joined = record
		}
	}
	steps, _ := joined["steps"].(map[string]any)
	if joined["sharedFetch"] != true || steps["fetchWait"] == nil || steps["fetch"] == nil || steps["fetchCommit"] != nil {
		t.Errorf("the second pull did not wait on the shared fetch and then fetch again, without a probe: %v", joined)
	}
}

// sharedFetchHasPulls reports whether the cache at path has a shared fetch
// running that exactly pulls pulls wait on, each of them told its progress. A
// pull is counted in users just before it watches the progress.
func sharedFetchHasPulls(store *Store, path string, pulls int) bool {
	locks := store.lock(path)
	store.mu.Lock()
	flight := locks.flight
	joined := flight != nil && flight.users == pulls
	store.mu.Unlock()
	if !joined {
		return false
	}
	flight.mu.Lock()
	defer flight.mu.Unlock()
	return len(flight.watchers) == pulls
}

// A credentialed pull never shares a fetch: what it brings may be what no
// anonymous pull can, and an anonymous pull never reads it.
func TestACredentialedPullDoesNotShareItsFetch(t *testing.T) {
	w := newWork(t)
	commit := w.commit("private")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	r.password = "password"
	release := r.holdFetches()
	defer release()
	key := sourcecache.RemoteKey(r.url)

	var lent sourcecache.Delivery
	var lentErr error
	lentDone := make(chan struct{})
	go func() {
		defer close(lentDone)
		lent, lentErr = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "reader", Password: "password"}}, nil)
	}()
	select {
	case <-r.refsRead:
	case <-lentDone:
		t.Fatalf("the credentialed pull ended before it read the remote's refs: %+v, %v", lent, lentErr)
	}
	// The anonymous pull starts and ends while the credentialed fetch is held.
	// The remote refuses its own fetch before the hold, so it is held only if
	// it joined the credentialed one.
	var anonymous sourcecache.Delivery
	var err error
	anonymousDone := make(chan struct{})
	go func() {
		defer close(anonymousDone)
		anonymous, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-b", Slug: "primary", Commit: commit, Branch: "main"}, nil)
	}()
	for running := true; running; {
		select {
		case <-anonymousDone:
			running = false
		case <-time.After(time.Millisecond):
			if sharedFetchHasPulls(store, path, 2) {
				t.Fatal("the anonymous pull joined the credentialed pull's fetch")
			}
		}
	}
	release()
	<-lentDone
	if lentErr != nil || lent.Status != sourcecache.Delivered {
		t.Fatalf("credentialed pull: %+v, %v", lent, lentErr)
	}
	if err != nil || anonymous.Status != sourcecache.NeedsCredential {
		t.Fatalf("anonymous pull beside a credentialed one = %+v, %v; want needs_credential, from its own fetch", anonymous, err)
	}
}

// cutPull starts a pull and cancels it once its fetch has read the remote's
// refs. It must be the remote's first pull, and the test must hold the
// remote's fetches (holdFetches), so that the fetch is still running when the
// pull is canceled.
func (r *slowRemote) cutPull(t *testing.T, store *Store, request sourcecache.PullRequest) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	pulled := make(chan error, 1)
	go func() {
		_, err := store.Pull(ctx, request, nil)
		pulled <- err
	}()
	select {
	case <-r.refsRead:
	case err := <-pulled:
		t.Fatalf("the pull ended before it read the remote's refs: %v", err)
	}
	cancel()
	if err := <-pulled; !errors.Is(err, context.Canceled) {
		t.Fatalf("a pull cut while it fetched = %v, want its cancellation", err)
	}
}

// retryCutPull pulls again after cutPull, and releases the held fetch once the
// retry waits on it. It fails the test unless the retry joins that fetch and
// is delivered.
func (r *slowRemote) retryCutPull(t *testing.T, store *Store, path string, request sourcecache.PullRequest, release func()) {
	t.Helper()
	var result sourcecache.Delivery
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, err = store.Pull(t.Context(), request, nil)
	}()
	// A retry that does not join is held in a fetch of its own, or ends.
	for !sharedFetchHasPulls(store, path, 1) {
		select {
		case <-done:
			t.Fatalf("the retry ended without joining the held fetch: %+v, %v", result, err)
		case <-time.After(time.Millisecond):
		}
		if got := r.fetches.Load(); got != 1 {
			t.Fatalf("the remote was fetched %d times while the first fetch was held, want once: the retry did not join it", got)
		}
	}
	release()
	<-done
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("retry: %+v, %v", result, err)
	}
	if got := r.fetches.Load(); got != 1 {
		t.Errorf("the cut pull and its retry fetched the remote %d times, want once", got)
	}
}

// A create the server cut while its pull fetched, and the retry that follows
// it, meet one fetch: the shared fetch runs on past the pull that started it,
// and the retry joins it rather than starting another that the next cut
// would kill (#2275).
func TestASharedFetchOutlivesThePullThatStartedIt(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	key := sourcecache.RemoteKey(r.url)
	request := sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}

	r.cutPull(t, store, request)
	logs := captureLogs(t)
	r.retryCutPull(t, store, path, request, release)
	var retry map[string]any
	for _, record := range logs.records(t) {
		if record["msg"] == "git cache pull finished" {
			retry = record
		}
	}
	if retry["sharedFetch"] != true {
		t.Errorf("the retry did not join the fetch the cut pull started: %v", retry)
	}
	if refs, err := git(t.Context(), path, nil, nil, "for-each-ref", "--format=%(refname)", pullRefPrefix); err != nil || refs != "" {
		t.Errorf("scratch refs left behind: %q, %v", refs, err)
	}
}

// A shared fetch every pull gave up on still ends, filling the cache and its
// record of the remote, removes its own scratch, and logs its own end: the
// next pull's fetch is only what moved since.
func TestASharedFetchNobodyWaitsForStillFillsTheCache(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	key := sourcecache.RemoteKey(r.url)
	// Indexed, not unpacked, as any fetch of a real remote's history is:
	// git then reports the objects it received.
	if _, err := git(t.Context(), path, nil, nil, "config", "fetch.unpackLimit", "1"); err != nil {
		t.Fatal(err)
	}
	logs := captureLogs(t)

	r.cutPull(t, store, sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"})
	release()
	// The cut pull holds the cache until its fetch ends: the sweep's hold
	// waits for exactly that.
	waitForFetches(store, path)
	if got := resolve(t.Context(), path, RemoteRefPrefix+"heads/main"); got != commit {
		t.Errorf("the shared fetch recorded the remote's main at %q, want %s", got, commit)
	}
	if refs, err := git(t.Context(), path, nil, nil, "for-each-ref", "--format=%(refname)", pullRefPrefix); err != nil || refs != "" {
		t.Errorf("the shared fetch left its scratch refs: %q, %v", refs, err)
	}
	if dirs, _ := filepath.Glob(filepath.Join(path, "pull-*")); len(dirs) != 0 {
		t.Errorf("the shared fetch left its scratch directories: %v", dirs)
	}
	if got := r.fetches.Load(); got != 1 {
		t.Errorf("the remote was fetched %d times, want once", got)
	}
	var fetched map[string]any
	for _, record := range logs.records(t) {
		if record["msg"] == "git cache fetch finished" {
			fetched = record
		}
	}
	steps, _ := fetched["steps"].(map[string]any)
	if fetched["status"] != "fetched" || fetched["cacheKey"] != key || steps["fetch"] == nil || fetched["fetchedRefs"] == nil || fetched["objectsReceived"] == float64(0) {
		t.Errorf("a fetch no pull read did not log its own end: %v", fetched)
	}
}

// A stopping agent stops the fetches that run past their requests, and they
// remove their scratch before it exits; a fetch asked after that is refused.
func TestStopFetchesStopsASharedFetchAndRefusesMore(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	// Held throughout: the fetch ends only if it is stopped.
	defer r.holdFetches()()
	request := sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}

	r.cutPull(t, store, request)
	ctx, cancel := context.WithTimeout(t.Context(), stopLimit)
	defer cancel()
	if err := store.StopFetches(ctx); err != nil {
		t.Fatalf("StopFetches: %v", err)
	}
	waitForStoppedFetches(t, store, path)
	if dirs, _ := filepath.Glob(filepath.Join(path, "pull-*")); len(dirs) != 0 {
		t.Errorf("a stopped fetch left its scratch directories: %v", dirs)
	}
	if _, err := store.Pull(t.Context(), request, nil); !errors.Is(err, ErrStopped) {
		t.Errorf("a pull after StopFetches = %v, want ErrStopped", err)
	}
}

// waitForFetches waits, as the sweep does, until no pull holds the cache at
// path: a fetch a pull gave up on holds it until the fetch has ended.
func waitForFetches(store *Store, path string) {
	lock := &store.lock(path).use
	lock.Lock()
	lock.Unlock() //nolint:staticcheck // Taken only to wait for every holder.
}

// stopLimit is how long a test waits for a held fetch that the store should
// have stopped. It is below the two times after which such a fetch ends without
// a proper stop: gitStopGrace, when a git that ignored SIGTERM is killed, and
// the 60 seconds of silence from the remote after which git itself gives up
// (pullArgs sets http.lowSpeedTime). A limit above those passes a store that
// stops nothing.
const stopLimit = gitStopGrace - 5*time.Second

// waitForStoppedFetches is waitForFetches for a fetch the store should have
// stopped while the remote held it. It fails the test if the fetch runs on.
func waitForStoppedFetches(t *testing.T, store *Store, path string) {
	t.Helper()
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		waitForFetches(store, path)
	}()
	select {
	case <-ended:
	case <-time.After(stopLimit):
		t.Fatal("the fetch ran on: nothing stopped it")
	}
}

// sweepBesideFetch sweeps the store while the remote holds a fetch, and fails
// the test if the sweep waits for the cache the fetch runs in. A sweep that
// queues for the cache does not return while the fetch is held, and one that
// polls for it takes at least sweepLockWait. One that skips the cache runs no
// git.
func sweepBesideFetch(t *testing.T, store *Store, held Held, opts SweepOptions) {
	t.Helper()
	limit := time.After(sweepLockWait)
	swept := make(chan struct{})
	go func() {
		defer close(swept)
		store.Sweep(t.Context(), held, opts, time.Now(), slog.New(slog.DiscardHandler))
	}()
	select {
	case <-swept:
	case <-limit:
		t.Fatal("the sweep waited for a fetch running in the cache")
	}
}

// A draining agent stops a shared fetch no pull waits for: nothing can read
// it, and the next agent fetches for the creates' retries.
func TestDrainFetchesStopsAFetchNoPullWaitsFor(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	// Held throughout: the fetch ends only if it is stopped.
	defer r.holdFetches()()
	r.cutPull(t, store, sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"})
	store.DrainFetches()
	waitForStoppedFetches(t, store, path)
	if got := resolve(t.Context(), path, RemoteRefPrefix+"heads/main"); got != "" {
		t.Errorf("a fetch stopped at the drain recorded the remote at %q", got)
	}
}

// A sweep never queues behind a fetch a pull gave up on: that fetch holds the
// cache until it ends, and a sweep waiting on the hold would hold back every
// pull of the cache after it, the retry the fetch runs on for among them. It
// leaves the cache to its next pass.
func TestTheSweepSkipsACacheAFetchRunsIn(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	request := sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}

	r.cutPull(t, store, request)
	held := func(context.Context) ([]string, error) { return []string{"sbx-a"}, nil }
	opts := SweepOptions{NamespaceRetention: time.Hour, CacheRetention: time.Hour}
	sweepBesideFetch(t, store, held, opts)
	// A retry is held back by nothing: it joins the fetch and is delivered.
	r.retryCutPull(t, store, path, request, release)
	// The skipped cache is swept on the next tick, not the next interval.
	waitForFetches(store, path)
	if _, skipped := store.skipped[path]; !skipped {
		t.Fatal("the sweep did not record the cache it skipped")
	}
	logger := slog.New(slog.DiscardHandler)
	store.SweepIfDue(t.Context(), 24*time.Hour, held, opts, time.Now(), logger) // starts the clock
	store.SweepIfDue(t.Context(), 24*time.Hour, held, opts, time.Now(), logger)
	if _, skipped := store.skipped[path]; skipped {
		t.Error("a skipped cache was not retried on the next tick")
	}
}

// A credentialed pull's fetch is its own and ends with it: the credential was
// lent for that request alone.
func TestACredentialedFetchStopsWithItsPull(t *testing.T) {
	w := newWork(t)
	commit := w.commit("private")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	// Held throughout: the fetch ends only if it is stopped.
	defer r.holdFetches()()
	r.password = "password"
	r.cutPull(t, store, sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "reader", Password: "password"}})
	waitForStoppedFetches(t, store, path)
	if got := resolve(t.Context(), path, RemoteRefPrefix+"heads/main"); got != "" {
		t.Errorf("a credentialed fetch stopped with its pull recorded the remote at %q", got)
	}
}

// A fetch a pull still waits for runs on into the drain, for that request;
// once its last pull leaves, the drain stops it rather than letting it run
// beside the next agent's.
func TestDrainFetchesStopsAFetchOnceItsLastPullLeaves(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	// Held throughout: the fetch ends only if it is stopped.
	defer r.holdFetches()()
	cut, cancel := context.WithCancel(t.Context())
	defer cancel()
	pulled := make(chan error, 1)
	go func() {
		_, err := store.Pull(cut, sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}, nil)
		pulled <- err
	}()
	select {
	case <-r.refsRead:
	case err := <-pulled:
		t.Fatalf("the pull ended before it read the remote's refs: %v", err)
	}
	store.DrainFetches()
	select {
	case err := <-pulled:
		t.Fatalf("the drain ended a fetch a pull waited for: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	cancel()
	if err := <-pulled; err == nil {
		t.Fatal("a pull cut while it fetched succeeded")
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		waitForFetches(store, path)
	}()
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		t.Fatal("a fetch its last pull left ran on into the drain")
	}
	if got := resolve(t.Context(), path, RemoteRefPrefix+"heads/main"); got != "" {
		t.Errorf("a fetch stopped at the drain recorded the remote at %q", got)
	}
}

// A sweep that has skipped a cache for sweepSkipLimit queues for it, but never
// behind a fetch that outlives its request: it still skips the cache while
// one runs, and queues once none does.
func TestAWaitingSweepDoesNotQueueBehindAFetch(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	release := r.holdFetches()
	defer release()
	request := sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"}
	held := func(context.Context) ([]string, error) { return []string{"sbx-a"}, nil }
	opts := SweepOptions{NamespaceRetention: time.Hour, CacheRetention: time.Hour}

	r.cutPull(t, store, request)
	since := time.Now().Add(-sweepSkipLimit - time.Minute)
	store.mu.Lock()
	store.skipped = map[string]time.Time{path: since}
	store.mu.Unlock()
	sweepBesideFetch(t, store, held, opts)
	if got, ok := store.skipped[path]; !ok || !got.Equal(since) {
		t.Fatalf("the skipped cache's record = %v, %v; want it kept from %v", got, ok, since)
	}
	release()
	waitForFetches(store, path)
	store.Sweep(t.Context(), held, opts, time.Now(), slog.New(slog.DiscardHandler))
	if _, ok := store.skipped[path]; ok {
		t.Error("a waiting sweep did not take the cache once no fetch ran in it")
	}
}

// A fetch that starts while a sweep is queued for the cache ends with its
// pull: the sweep waits on request-bound holds only.
func TestAFetchBehindAQueuedSweepEndsWithItsPull(t *testing.T) {
	w := newWork(t)
	commit := w.commit("one")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, path := newSlowRemote(t, remote, 0)
	// Held throughout: the fetch ends only if it is stopped.
	defer r.holdFetches()()
	locks := store.lock(path)
	store.mu.Lock()
	locks.sweepQueued = true
	store.mu.Unlock()
	r.cutPull(t, store, sourcecache.PullRequest{Key: sourcecache.RemoteKey(r.url), Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main"})
	waitForStoppedFetches(t, store, path)
}
