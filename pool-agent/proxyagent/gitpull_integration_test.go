package proxyagent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
	"github.com/discobox-ai/discobox/proxy"
)

// A box's first source pull with a git route binding goes through the real
// pool proxy as the box (ADR 26-12-21-520 §2). Driven here with Git, the
// pool agent's GitProxy and its box's client certificate, the real proxy
// with this package's resolver and the policy SecretsFile holds, and a TLS
// forge that serves a private repository only for the binding's real value:
//
//   - the pull delivers, and the forge saw the real value where Git sent the
//     sentinel, never the sentinel;
//   - a repository the binding's git route does not name is blocked by the
//     proxy, never sent, and the pull says so;
//   - Close removes the GitProxy's CA file and its directory.
func TestABoundPullFetchesThroughThePoolsProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the git cache's pull runs on a Linux pool")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const sentinel = "ghp_SENTINELSENTINELSENTINELSENTINEL1"
	const realValue = "ghp_REALREALREALREALREALREALREALREAL12"

	work := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(work, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(work, "README"), []byte("private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git(work, "add", "README")
	git(work, "commit", "--quiet", "-m", "private")
	commit := git(work, "rev-parse", "HEAD")
	bare := filepath.Join(t.TempDir(), "repo.git")
	git(work, "clone", "--quiet", "--bare", work, bare)

	var mu sync.Mutex
	var seen []string
	forge := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		user, password, _ := r.BasicAuth()
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path+" "+user+":"+password)
		mu.Unlock()
		if user != "x-access-token" || password != realValue {
			out.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			out.WriteHeader(http.StatusUnauthorized)
			return
		}
		repository, suffix, ok := strings.Cut(r.URL.Path, ".git")
		if !ok || repository != "/acme/repo" {
			out.WriteHeader(http.StatusNotFound)
			return
		}
		githttp.ServeBackend(out, r, githttp.Repository{Path: bare, UID: -1, GID: -1}, suffix)
	}))
	defer forge.Close()
	forgeHost := mustHostname(t, forge.URL)

	controlPlane := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body resolveRequestBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Sentinel != sentinel || body.SandboxID != "sb-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		expiry := time.Now().Add(time.Hour)
		_ = json.NewEncoder(w).Encode(resolveResponseBody{Status: "approved", Value: realValue, ExpiresAt: &expiry})
	}))
	defer controlPlane.Close()

	root := withTestRoot(t)
	if err := WriteResolveContext(root, testProjectID, testPoolID, controlPlane.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	bundle, err := PrepareBundle(root, testProjectID, testPoolID)
	if err != nil {
		t.Fatal(err)
	}
	grant := []secretroute.Grant{{Lists: [][]secretroute.Route{gitTestRoutes(t, forgeHost+"/acme/repo git=fetch")}, Binding: "b-git"}}
	if err := UpdateSandboxPolicy(context.Background(), root, testProjectID, testPoolID, "sb-1", SandboxPolicy{Sentinels: &SandboxSentinels{Sentinels: []string{sentinel}, Grants: map[string][]secretroute.Grant{sentinel: grant}}}); err != nil {
		t.Fatal(err)
	}
	cfg := proxy.DefaultConfig()
	cfg.AllowLoopbackDestinations = true
	cfg.ListenAddress = "127.0.0.1:0"
	cfg.CertDir = bundle.Dir
	cfg.DatabaseDSN = filepath.Join(root.Dir(), "audit.db")
	cfg.Recording.Enabled = false
	resolver := newSecretResolver(root, testProjectID, testPoolID)
	server, err := proxy.NewServer(ctx, cfg, bundle, resolver)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.ListenAndServe() }()
	proxyAddr := waitForProxyAddr(t, server)
	policy := newPolicyPublisher(server, cfg, func(err error) { t.Errorf("apply proxy config: %v", err) })
	// The forge's certificate is no public CA's: the box trusts it by a pin,
	// as a person's approval would.
	policy.setTrusts([]proxy.HostTrust{{ClientID: "sb-1", Host: forge.Listener.Addr().String(), Pin: proxy.TrustPin{Kind: proxy.TrustPinLeafSPKI, SHA256: proxy.SPKISHA256(forge.Certificate())}}})
	if err := policy.loadFile(root.ProxySecretsFile(testProjectID, testPoolID), resolver); err != nil {
		t.Fatal(err)
	}

	pull := func(remote string) sourcecache.Delivery {
		t.Helper()
		u := mustURL(t, remote)
		through, err := openGitProxy(ctx, root, testProjectID, testPoolID, "sb-1", u, "https://"+proxyAddr)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Dir(through.Route.CAFile)
		result, err := gitcache.New(t.TempDir()).Pull(ctx, sourcecache.PullRequest{Key: sourcecache.RemoteKey(remote), Remote: remote, SandboxID: "sb-1", Slug: "primary", Commit: commit, Branch: "main", Credential: &sourcecache.Credential{Username: "x-access-token", Password: sentinel}}, &through.Route, nil)
		through.Close()
		if err != nil {
			t.Fatalf("pull %s: %v", remote, err)
		}
		if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("the GitProxy's CA directory outlived Close: %v", err)
		}
		return result
	}

	remote := forge.URL + "/acme/repo.git"
	found, err := GitRouteBindings(root, testProjectID, testPoolID, "sb-1", mustURL(t, remote))
	if err != nil || len(found) != 1 || found[0].Sentinel != sentinel || found[0].Binding.ID != "b-git" {
		t.Fatalf("git route bindings = %+v, %v; want b-git with its sentinel", found, err)
	}
	if result := pull(remote); result.Status != sourcecache.Delivered {
		t.Fatalf("bound pull = %+v, want delivered", result)
	}
	mu.Lock()
	for _, request := range seen {
		if strings.Contains(request, sentinel) {
			t.Fatalf("the forge saw the sentinel: %q", seen)
		}
	}
	if len(seen) == 0 || !strings.HasSuffix(seen[0], "x-access-token:"+realValue) {
		t.Fatalf("the forge saw %q, want the binding's real value", seen)
	}
	before := len(seen)
	mu.Unlock()

	other := forge.URL + "/acme/other.git"
	if result := pull(other); result.Status != sourcecache.Unreachable || result.Answer != sourcecache.AnswerBlocked {
		t.Fatalf("a pull the git route does not name = %+v, want blocked by the proxy", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != before {
		t.Fatalf("the forge saw %q for a repository the route does not name, want nothing sent", seen[before:])
	}
}
