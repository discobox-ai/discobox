package gitcache

import (
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
)

func TestPullPinsOnlyTheRemoteAndLendsForOneRequest(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pool Git credential helper requires POSIX shell")
	}
	w := newWork(t)
	commit := w.commit("public")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	secret := w.commit("private")
	w.git("--git-dir="+remote, "update-ref", "refs/heads/main", commit)
	var requireCredential atomic.Bool
	var authStatus atomic.Int32
	authStatus.Store(http.StatusUnauthorized)
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.UserAgent() == "discobox-sandbox-agent (port probe)" {
			out.WriteHeader(200)
			return
		}
		if requireCredential.Load() {
			u, p, ok := r.BasicAuth()
			if !ok || u != "reader" || p != "password" {
				out.Header().Set("WWW-Authenticate", `Basic realm="git"`)
				out.WriteHeader(int(authStatus.Load()))
				return
			}
		}
		_, suffix, _ := strings.Cut(r.URL.Path, ".git")
		githttp.ServeBackend(out, r, githttp.Repository{Path: remote, UID: -1, GID: -1}, suffix)
	}))
	defer server.Close()
	url := server.URL + "/repo.git"
	key := sourcecache.RemoteKey(url)
	store := New(t.TempDir())
	path, release, err := store.Use(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), path, nil, nil, "config", "http.sslCAInfo", cert); err != nil {
		t.Fatal(err)
	}
	// An unrelated namespace already holds the private commit. An anonymous pull
	// may not pin it unless the remote actually serves it.
	w.git("push", path, secret+":refs/namespaces/sbx-other-primary/refs/heads/main")
	release()
	result, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-one", Slug: "primary", Commit: commit, Branch: "main", Snapshot: false, Credential: nil}, nil, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("public pull: %+v, %v", result, err)
	}
	if got := resolve(t.Context(), path, namespaceRef(Namespace("sbx-one", "primary"), "refs/heads/main")); got != commit {
		t.Fatalf("branch=%s", got)
	}
	if refs, err := git(t.Context(), path, nil, nil, "for-each-ref", "--format=%(refname)", "refs/discobox-pulls/"); err != nil || refs != "" {
		t.Fatalf("pull left its own refs behind: %q, %v", refs, err)
	}
	if _, err := git(t.Context(), path, nil, nil, "update-ref", "-d", RemoteRefPrefix+"heads/main"); err != nil {
		t.Fatal(err)
	}
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-missing", Slug: "primary", Commit: secret, Branch: "main", Snapshot: false, Credential: nil}, nil, nil)
	if err != nil || result.Status != sourcecache.MissingCommit {
		t.Fatalf("private cached object leaked to anonymous source: %+v, %v", result, err)
	}
	if got := resolve(t.Context(), path, RemoteRefPrefix+"heads/main"); got != commit {
		t.Fatal("failed pin discarded fetched remote history")
	}
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-dirty", Slug: "primary", Commit: commit, Branch: "main", Snapshot: true, Credential: nil}, nil, nil)
	if err != nil || result.Status != sourcecache.MissingCommit {
		t.Fatalf("dirty workspace delivered without client snapshot: %+v, %v", result, err)
	}
	if got := resolve(t.Context(), path, namespaceRef(Namespace("sbx-dirty", "primary"), "refs/heads/main")); got != "" {
		t.Fatal("dirty namespace was pinned")
	}
	dirtyPath := sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-dirty-path", Slug: "primary", Commit: commit, Branch: "main", WorkingPath: "snapshot-only-dir", Snapshot: true}
	if result, err := store.Pull(t.Context(), dirtyPath, nil, nil); err != nil || result.Status != sourcecache.MissingCommit {
		t.Fatalf("snapshot path incorrectly checked against base: %+v %v", result, err)
	}
	invalid := sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-bad-path", Slug: "primary", Commit: commit, Branch: "main", WorkingPath: "missing-dir"}
	if _, err := store.Pull(t.Context(), invalid, nil, nil); err == nil {
		t.Fatal("pool delivered a source with no requested working path")
	}
	// Stop the remote from serving arbitrary object IDs.
	w.git("--git-dir="+remote, "config", "uploadpack.hideRefs", "refs/namespaces")
	requireCredential.Store(true)
	authStatus.Store(http.StatusForbidden)
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-forbidden", Slug: "primary", Commit: commit, Branch: "main"}, nil, nil)
	if err != nil || result.Status != sourcecache.NeedsCredential {
		t.Fatalf("403 challenge: %+v, %v", result, err)
	}
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-forbidden", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "reader", Password: "password"}}, nil, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("lent credential after403: %+v, %v", result, err)
	}
	authStatus.Store(http.StatusUnauthorized)
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-two", Slug: "primary", Commit: commit, Branch: "main", Snapshot: false, Credential: nil}, nil, nil)
	if err != nil || result.Status != sourcecache.NeedsCredential {
		t.Fatalf("private pull: %+v, %v", result, err)
	}
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-two", Slug: "primary", Commit: commit, Branch: "main", Snapshot: false, Credential: &sourcecache.Credential{Username: "reader", Password: "password"}}, nil, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("lent pull: %+v, %v", result, err)
	}
	data, err := os.ReadFile(filepath.Join(path, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "password") || strings.Contains(string(data), "reader") {
		t.Fatal("credential persisted in git config")
	}
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-three", Slug: "primary", Commit: commit, Branch: "main", Snapshot: false, Credential: nil}, nil, nil)
	if err != nil || result.Status != sourcecache.NeedsCredential {
		t.Fatalf("later anonymous pull retained credential: %+v, %v", result, err)
	}
}

// A retried or repaired launch delivers a box's source again, possibly while
// the first delivery still runs. Every delivery of the commit the namespace's
// branch holds succeeds; one of another commit is still refused.
func TestConcurrentPullsOfOneDeliveryAllSucceed(t *testing.T) {
	if runtime.GOOS == "windows" {
		// As every pull test here: the pool's HTTPS fetch is never made from
		// Windows, and there it answers unreachable.
		t.Skip("pool Git pull over HTTPS runs on a Linux pool only")
	}
	w := newWork(t)
	commit := w.commit("public")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		_, suffix, _ := strings.Cut(r.URL.Path, ".git")
		githttp.ServeBackend(out, r, githttp.Repository{Path: remote, UID: -1, GID: -1}, suffix)
	}))
	defer server.Close()
	url := server.URL + "/repo.git"
	key := sourcecache.RemoteKey(url)
	store := New(t.TempDir())
	path, release, err := store.Use(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), path, nil, nil, "config", "http.sslCAInfo", cert); err != nil {
		t.Fatal(err)
	}
	release()
	pull := func(sandboxID, commit string) (sourcecache.Delivery, error) {
		return store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: sandboxID, Slug: "primary", Commit: commit, Branch: "main"}, nil, nil)
	}
	const deliveries = 6
	for round := range 4 {
		sandboxID := fmt.Sprintf("sbx-%d", round)
		errs := make(chan error, deliveries)
		for range deliveries {
			go func() {
				result, err := pull(sandboxID, commit)
				if err == nil && result.Status != sourcecache.Delivered {
					err = fmt.Errorf("status %s", result.Status)
				}
				errs <- err
			}()
		}
		for range deliveries {
			if err := <-errs; err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
		if got := resolve(t.Context(), path, namespaceRef(Namespace(sandboxID, "primary"), "refs/heads/main")); got != commit {
			t.Fatalf("round %d: branch = %q", round, got)
		}
	}

	other := w.commit("later")
	w.git("push", remote, "HEAD:refs/heads/main")
	if result, err := pull("sbx-0", other); err != nil || result.Status != sourcecache.MissingCommit {
		t.Fatalf("delivery of another commit: %+v, %v", result, err)
	}
	if got := resolve(t.Context(), path, namespaceRef(Namespace("sbx-0", "primary"), "refs/heads/main")); got != commit {
		t.Fatalf("branch moved to %q", got)
	}

	// A push is not serialized with a pull: whichever creates the branch
	// first holds it, and the pull says which. The push starts later each
	// round, so that some land between the pull's read of the branch and its
	// write, past the fetch.
	for round := range 40 {
		sandboxID := fmt.Sprintf("sbx-race-%d", round)
		branch := namespaceRef(Namespace(sandboxID, "primary"), "refs/heads/main")
		pushed := make(chan struct{})
		go func() {
			defer close(pushed)
			time.Sleep(time.Duration(round) * time.Millisecond)
			_, _ = git(t.Context(), path, []byte("create "+branch+" "+other+"\n"), nil, "update-ref", "--stdin")
		}()
		result, err := pull(sandboxID, commit)
		<-pushed
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		switch got := resolve(t.Context(), path, branch); got {
		case commit:
			if result.Status != sourcecache.Delivered {
				t.Fatalf("round %d: pull won but reported %s", round, result.Status)
			}
		case other:
			if result.Status != sourcecache.MissingCommit {
				t.Fatalf("round %d: push won but pull reported %s", round, result.Status)
			}
		default:
			t.Fatalf("round %d: branch = %q", round, got)
		}
	}
}

// A creator's own cache of a remote (sourcecache.CreatorKey) is pulled from
// that remote, and from no other.
func TestACreatorsOwnCachePullsFromItsRemote(t *testing.T) {
	const remote = "https://git.example.com/team/repo.git"
	key := sourcecache.CreatorKey(sourcecache.RemoteKey(remote), "usr_a")
	if u, _, ok := remoteURL(key, remote); !ok || u.String() != remote {
		t.Fatalf("remoteURL(%q) = %v, %t", key, u, ok)
	}
	// A remote that is not the key's is replaced by the key's own.
	u, _, ok := remoteURL(key, "https://git.example.com/team/other.git")
	if ok && u.Path == "/team/other.git" {
		t.Fatalf("a creator's cache pulls from another remote: %v", u)
	}
}

func TestAuthChallengeTraceIsBoundedAndRequires403(t *testing.T) {
	for _, test := range []struct {
		trace     string
		challenge bool
	}{
		{"<= Recv header: HTTP/2 403\n<= Recv header: WWW-Authenticate: Basic realm=git\n", true},
		{"<= Recv header: HTTP/2 403\n", false},
		{"<= Recv header: HTTP/2 500\n<= Recv header: WWW-Authenticate: Basic realm=git\n", false},
		{strings.Repeat("x", 1<<20), false},
	} {
		if got := authChallenge(strings.NewReader(test.trace)); got != test.challenge {
			t.Fatalf("challenge=%v want%v", got, test.challenge)
		}
	}
}

// A failed fetch's message names the remote's URL, so a 401 is a credential
// refusal only in Git's own words, never as digits of a port or path.
func TestNeedsCredentialReadsGitsWordsNotAPort(t *testing.T) {
	for message, want := range map[string]bool{
		"fatal: unable to access 'https://127.0.0.1:40107/repo.git/': Failed to connect to 127.0.0.1 port 40107 after 0 ms: Couldn't connect to server": false,
		"fatal: unable to access 'https://h.example/team-401/repo.git/': Could not resolve host: h.example":                                             false,
		"error: RPC failed; HTTP 401 curl 22 The requested URL returned error: 401":                                                                     true,
		"fatal: could not read Username for 'https://h.example': terminal prompts disabled":                                                             true,
		"remote: HTTP Basic: Access denied\nfatal: Authentication failed for 'https://h.example/repo.git/'":                                             true,
	} {
		if got := needsCredential(false, errors.New(message)); got != want {
			t.Errorf("needsCredential(%q) = %v, want %v", message, got, want)
		}
	}
}

// A bound pull reaches the remote through the proxy its credential names,
// trusting the CA it names, and sends its credential to the remote, not to
// the proxy (ADR 26-12-21-520 §2).
func TestBoundPullGoesThroughItsProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pool Git credential helper requires POSIX shell")
	}
	w := newWork(t)
	commit := w.commit("private")
	remote := filepath.Join(t.TempDir(), "remote.git")
	w.git("clone", "--bare", w.dir, remote)
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "x-access-token" || p != "sentinel" {
			out.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			out.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, suffix, _ := strings.Cut(r.URL.Path, ".git")
		githttp.ServeBackend(out, r, githttp.Repository{Path: remote, UID: -1, GID: -1}, suffix)
	}))
	defer server.Close()
	var connects atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") == "" {
			out.Header().Set("Proxy-Authenticate", `Basic realm="pull"`)
			out.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		if r.Method != http.MethodConnect || r.Host != strings.TrimPrefix(server.URL, "https://") {
			out.WriteHeader(http.StatusForbidden)
			return
		}
		connects.Add(1)
		upstream, err := (&net.Dialer{}).DialContext(r.Context(), "tcp", r.Host)
		if err != nil {
			out.WriteHeader(http.StatusBadGateway)
			return
		}
		defer upstream.Close()
		out.WriteHeader(http.StatusOK)
		conn, buffered, err := http.NewResponseController(out).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		go func() { _, _ = io.Copy(upstream, buffered) }()
		_, _ = io.Copy(conn, upstream)
	}))
	defer proxy.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	url := server.URL + "/repo.git"
	store := New(t.TempDir())
	via := &ProxyRoute{URL: "http://pull:token@" + strings.TrimPrefix(proxy.URL, "http://"), CAFile: ca}
	result, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: sourcecache.RemoteKey(url), Remote: url, SandboxID: "sbx-bound", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "x-access-token", Password: "sentinel"}}, via, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("bound pull: %+v, %v", result, err)
	}
	if connects.Load() == 0 {
		t.Fatal("the bound pull did not go through its proxy")
	}
}
