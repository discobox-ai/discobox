package server

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

// bindingRuntime answers BindSourcePull with binding, and pulls into cache.
type bindingRuntime struct {
	sandboxruntime.Runtime
	cache   *gitcache.Store
	binding sandboxruntime.SourcePullBinding
	asked   atomic.Int32
}

func (b *bindingRuntime) BindSourcePull(context.Context, string, *url.URL) (sandboxruntime.SourcePullBinding, error) {
	b.asked.Add(1)
	return b.binding, nil
}

func (b *bindingRuntime) GitCache() *gitcache.Store { return b.cache }

func (b *bindingRuntime) PublishSandboxProgress(context.Context, sandboxruntime.SandboxProgressObservation) {
}

// Two git route bindings for one remote are an error, not a choice: the pool
// pulls nothing and names both (ADR 26-12-21-520 §3).
func TestAPullWithTwoGitRouteBindingsPullsNothing(t *testing.T) {
	bindings := []sourcecache.Binding{{ID: "b-1", Env: []string{"GH_TOKEN"}}, {ID: "b-2", Env: []string{"ACME_TOKEN"}}}
	runtime := &bindingRuntime{binding: sandboxruntime.SourcePullBinding{Bindings: bindings}}
	service := &sandboxService{identity: Identity{ProjectID: "proj_1", PoolID: "pool_1"}, runtime: runtime}
	remote := "https://github.com/acme/web"
	got, err := service.PoolPullSandboxSource(context.Background(), &workerapimodel.PoolSourcePullRequest{Key: sourcecache.RemoteKey(remote), Remote: remote, Commit: strings.Repeat("a", 40), Branch: "main", Credential: workerapi.NewOptGitCredential(workerapimodel.GitCredential{Username: "u", Password: "lent"})}, workerapi.PoolPullSandboxSourceParams{ProjectId: "proj_1", PoolId: "pool_1", SandboxId: "sbx_1", Slug: "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != sourcecache.BindingConflict {
		t.Fatalf("status = %q, want %q", got.Status, sourcecache.BindingConflict)
	}
	want := []workerapimodel.SourceBinding{{ID: "b-1", Env: []string{"GH_TOKEN"}}, {ID: "b-2", Env: []string{"ACME_TOKEN"}}}
	if !reflect.DeepEqual(got.Bindings, want) {
		t.Fatalf("bindings = %#v, want %#v", got.Bindings, want)
	}
}

// A bound pull uses the binding's credential and never a lent one, and its
// outcome names the binding (ADR 26-12-21-520 §§2 and 4).
func TestABoundPullIgnoresALentCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("pool Git credential helper requires POSIX shell")
	}
	work := t.TempDir()
	gitRun := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	gitRun(work, "init", "--quiet", "--initial-branch=main")
	gitRun(work, "commit", "--quiet", "--allow-empty", "-m", "private")
	commit := gitRun(work, "rev-parse", "HEAD")
	remote := filepath.Join(t.TempDir(), "remote.git")
	gitRun(work, "clone", "--quiet", "--bare", work, remote)
	var seen atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(out http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if ok {
			seen.Store(u + ":" + p)
		}
		if !ok || u != "x-access-token" || p != "sentinel" {
			out.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			out.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, suffix, _ := strings.Cut(r.URL.Path, ".git")
		githttp.ServeBackend(out, r, githttp.Repository{Path: remote, UID: -1, GID: -1}, suffix)
	}))
	defer server.Close()
	url := server.URL + "/repo.git"
	cache := gitcache.New(t.TempDir())
	path, release, err := cache.Use(t.Context(), sourcecache.RemoteKey(url))
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	gitRun(path, "--git-dir=.", "config", "http.sslCAInfo", ca)
	release()

	binding := sourcecache.Binding{ID: "b-1", Env: []string{"GH_TOKEN"}}
	rt := &bindingRuntime{cache: cache, binding: sandboxruntime.SourcePullBinding{Bindings: []sourcecache.Binding{binding}, Credential: &sourcecache.Credential{Username: "x-access-token", Password: "sentinel"}}}
	service := &sandboxService{identity: Identity{ProjectID: "proj_1", PoolID: "pool_1"}, runtime: rt}
	got, err := service.PoolPullSandboxSource(t.Context(), &workerapimodel.PoolSourcePullRequest{Key: sourcecache.RemoteKey(url), Remote: url, Commit: commit, Branch: "main", Credential: workerapi.NewOptGitCredential(workerapimodel.GitCredential{Username: "reader", Password: "lent"})}, workerapi.PoolPullSandboxSourceParams{ProjectId: "proj_1", PoolId: "pool_1", SandboxId: "sbx_1", Slug: "primary"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != sourcecache.Delivered {
		t.Fatalf("status = %q, want delivered (the remote saw %v)", got.Status, seen.Load())
	}
	if !reflect.DeepEqual(got.Bindings, []workerapimodel.SourceBinding{{ID: "b-1", Env: []string{"GH_TOKEN"}}}) {
		t.Fatalf("bindings = %#v, want the one binding", got.Bindings)
	}
	if v, _ := seen.Load().(string); strings.Contains(v, "lent") {
		t.Fatalf("the remote saw the lent credential: %q", v)
	}
}

// A create's pull asks for a binding only when its bindings carry a Git
// route: the rest run beside the image pull without waiting for the create
// to stage the box's policy.
func TestACreateWithoutAGitRouteDoesNotBindItsPull(t *testing.T) {
	route := func(git bool) workerapimodel.SentinelRoute {
		r := workerapimodel.SentinelRoute{Hosts: []string{"github.com"}}
		if git {
			r.Paths = []string{"/acme/web"}
			r.Git = workerapi.NewOptSentinelRouteGit(workerapimodel.SentinelRouteGit{Operations: []workerapi.SentinelRouteGitOperationsItem{"fetch"}})
		}
		return r
	}
	plain := &workerapimodel.PoolSandboxCreateRequest{SentinelGrants: workerapi.NewOptNilPoolSandboxCreateRequestSentinelGrants(workerapi.PoolSandboxCreateRequestSentinelGrants{"S": {{Lists: [][]workerapimodel.SentinelRoute{{route(false)}}}}})}
	if createHasGitRoute(plain) {
		t.Fatal("a create with no Git route binds its pull")
	}
	withGit := &workerapimodel.PoolSandboxCreateRequest{SentinelGrants: workerapi.NewOptNilPoolSandboxCreateRequestSentinelGrants(workerapi.PoolSandboxCreateRequestSentinelGrants{"S": {{Lists: [][]workerapimodel.SentinelRoute{{route(false)}, {route(true)}}}}})}
	if !createHasGitRoute(withGit) {
		t.Fatal("a create with a Git route does not bind its pull")
	}
	legacy := &workerapimodel.PoolSandboxCreateRequest{SentinelRoutes: workerapi.NewOptNilPoolSandboxCreateRequestSentinelRoutes(workerapi.PoolSandboxCreateRequestSentinelRoutes{"S": {{route(true)}}})}
	if !createHasGitRoute(legacy) {
		t.Fatal("a create with a Git route in sentinelRoutes does not bind its pull")
	}
}

// A bound pull's answer reaches the pool's API, and an empty one is left
// unset, so a delivery with no answer reads as it did before the field.
func TestASourcesAnswerReachesThePoolsAPI(t *testing.T) {
	out := sourceDeliveryOutput(sourcecache.Delivery{Status: sourcecache.Unreachable, Bindings: []sourcecache.Binding{{ID: "sbd_1"}}, Answer: sourcecache.AnswerNotFound})
	if got, ok := out.Answer.Get(); !ok || got != sourcecache.AnswerNotFound {
		t.Fatalf("answer = %q, %v; want %q", got, ok, sourcecache.AnswerNotFound)
	}
	if out := sourceDeliveryOutput(sourcecache.Delivery{Status: sourcecache.Unreachable}); out.Answer.IsSet() {
		t.Fatalf("a delivery with no answer set one: %+v", out.Answer)
	}
}
