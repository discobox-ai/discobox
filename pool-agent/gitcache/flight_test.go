package gitcache

import (
	"encoding/pem"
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
}

func newSlowRemote(t *testing.T, remote string, delay time.Duration) (*slowRemote, *Store, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		// As every pull test here: the pool's HTTPS fetch is never made from
		// Windows, and there it answers unreachable.
		t.Skip("pool Git pull over HTTPS runs on a Linux pool only")
	}
	r := &slowRemote{delay: delay}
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
		// The refs are read now and answered after delay: a push meanwhile
		// is one this fetch was not told of.
		r.fetches.Add(1)
		advertised := httptest.NewRecorder()
		githttp.ServeBackend(advertised, req, repository, suffix)
		time.Sleep(r.delay)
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
	r, store, path := newSlowRemote(t, remote, 500*time.Millisecond)
	key := sourcecache.RemoteKey(r.url)

	const pulls = 5
	var wg sync.WaitGroup
	results := make([]sourcecache.Delivery, pulls)
	errs := make([]error, pulls)
	progress := make([]atomic.Int32, pulls)
	for i := range pulls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			report := func(gitprogress.Progress) { progress[i].Add(1) }
			results[i], errs[i] = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-" + string(rune('a'+i)), Slug: "primary", Commit: commit, Branch: "main"}, report)
		}()
		// Each joins while the first is still being told the remote's refs.
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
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
	r, store, path := newSlowRemote(t, remote, 700*time.Millisecond)
	key := sourcecache.RemoteKey(r.url)
	// Protocol v0 lists the refs in the advertisement newSlowRemote holds;
	// v2 lists them in a request after it.
	if _, err := git(t.Context(), path, nil, nil, "config", "protocol.version", "0"); err != nil {
		t.Fatal(err)
	}
	second := w.commit("two")

	var wg sync.WaitGroup
	wg.Add(1)
	var leader sourcecache.Delivery
	go func() {
		defer wg.Done()
		leader, _ = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: first, Branch: "main"}, nil)
	}()
	time.Sleep(200 * time.Millisecond)
	// The remote moves while the first fetch is held, before the second pull
	// joins it: what the first was told does not reach the second's commit.
	w.git("push", remote, "main")
	logs := captureLogs(t)
	result, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-b", Slug: "primary", Commit: second, Branch: "main"}, nil)
	wg.Wait()
	if leader.Status != sourcecache.Delivered || err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("leader %+v; joined pull %+v, %v", leader, result, err)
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

// A credentialed pull never shares a fetch: what it brings may be what no
// anonymous pull can, and an anonymous pull never reads it.
func TestACredentialedPullDoesNotShareItsFetch(t *testing.T) {
	w := newWork(t)
	commit := w.commit("private")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	r, store, _ := newSlowRemote(t, remote, 500*time.Millisecond)
	r.password = "password"
	key := sourcecache.RemoteKey(r.url)

	var wg sync.WaitGroup
	wg.Add(1)
	var lent sourcecache.Delivery
	var lentErr error
	go func() {
		defer wg.Done()
		lent, lentErr = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-a", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "reader", Password: "password"}}, nil)
	}()
	time.Sleep(100 * time.Millisecond)
	anonymous, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: r.url, SandboxID: "sbx-b", Slug: "primary", Commit: commit, Branch: "main"}, nil)
	wg.Wait()
	if lentErr != nil || lent.Status != sourcecache.Delivered {
		t.Fatalf("credentialed pull: %+v, %v", lent, lentErr)
	}
	if err != nil || anonymous.Status != sourcecache.NeedsCredential {
		t.Fatalf("anonymous pull beside a credentialed one = %+v, %v; want needs_credential, from its own fetch", anonymous, err)
	}
}
