package proxy

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/pkg/gitbackend"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
)

// gitRouteResolver refuses a request when refuse names it, with the reason a
// credential with no route to it is refused with, and allows every other.
type gitRouteResolver struct {
	stubResolver
	mu     sync.Mutex
	refuse func(method, url string) bool
}

func (r *gitRouteResolver) Authorize(_ context.Context, req secrets.AuthorizeRequest) (secrets.Verdict, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refuse != nil && r.refuse(req.Method, req.URL) {
		path, _, _ := strings.Cut(strings.TrimPrefix(req.URL, "http://"), "?")
		return secrets.Verdict{Reason: "this credential has no route to " + req.Method + " " + path}, nil
	}
	return secrets.Verdict{Allow: true}, nil
}

func (r *gitRouteResolver) refusing(refuse func(method, url string) bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refuse = refuse
}

// Git run through the proxy, with a credential whose routes refuse one step
// of a fetch or a push, prints the proxy's reason, never a bare 403
// (#2259): git shows no JSON body, and no body at all of a failed RPC, so
// each step is answered in the form git reads (gitRefusal).
func TestHTTPProxyRouteRefusalReachesGit(t *testing.T) {
	// Git for Windows asks a credential helper for the proxy client
	// certificate's passphrase, under a cert:// URL with no host, and fails
	// ("credential missing host field") before it sends a request. What the
	// proxy answers git does not depend on the OS.
	if runtime.GOOS == "windows" {
		t.Skip("git for Windows cannot present the proxy's client certificate without a prompt")
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	const sentinel = "SENTINEL-git-refusal-0000000000000000"
	const realValue = "credential-git-refusal-000000000000000"

	// The origin is git http-backend serving one bare repository with a
	// main branch, pushes allowed. It answers only a request that carries the
	// credential, never the sentinel.
	dir := t.TempDir()
	root := filepath.Join(dir, "srv")
	repo := filepath.Join(root, "r.git")
	work := filepath.Join(dir, "work")
	runGit(t, dir, "init", "--quiet", "--bare", repo)
	runGit(t, repo, "config", "http.receivepack", "true")
	runGit(t, dir, "init", "--quiet", "--initial-branch=main", work)
	runGit(t, work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "--allow-empty", "-m", "one")
	runGit(t, work, "push", "--quiet", repo, "HEAD:refs/heads/main")
	before := strings.TrimSpace(runGit(t, repo, "rev-parse", "refs/heads/main"))

	origin := newOrigin(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+realValue {
			http.Error(w, "no credential", http.StatusUnauthorized)
			return
		}
		gitbackend.Serve(w, r, gitbackend.Backend{Root: repo}, strings.TrimPrefix(r.URL.Path, "/r.git"))
	})
	defer origin.Close()

	prepared, err := PrepareCertificates(PrepareOptions{
		Dir:         filepath.Join(dir, "certs"),
		ProxyURL:    "https://127.0.0.1:0",
		ServerHosts: []string{"127.0.0.1", "localhost"},
		ClientIDs:   []string{"sandbox-1"},
	})
	if err != nil {
		t.Fatalf("PrepareCertificates() error = %v", err)
	}
	resolver := &gitRouteResolver{stubResolver: stubResolver{value: realValue}}
	dbPath := filepath.Join(dir, "audit.db")
	server, err := NewServer(ctx, Config{
		ListenAddress:             "127.0.0.1:0",
		AllowLoopbackDestinations: true,
		CertDir:                   prepared.Bundle.Dir,
		DatabaseDSN:               dbPath,
		Recording:                 RecordingConfig{Enabled: true, QueueSize: 64},
		Secrets: SecretsConfig{Clients: []SecretClient{{
			ClientID:  "sandbox-1",
			Sentinels: []string{sentinel},
		}}},
	}, prepared.Bundle, resolver)
	if err != nil {
		t.Fatalf("NewServer() error = %v", err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.ListenAndServe() }()
	t.Cleanup(closeProxyServer(t, server, errCh))
	addr := waitForAddr(t, server)
	material := prepared.Clients["sandbox-1"]

	// git sends the sentinel on every request through the sandbox's proxy,
	// as a credential helper or extraHeader in a sandbox does.
	throughProxy := func(dir string, protocol string, args ...string) (string, error) {
		t.Helper()
		full := append([]string{
			"-c", "http.proxy=https://" + addr.String(),
			"-c", "http.proxySSLCert=" + material.ClientCertPath,
			"-c", "http.proxySSLKey=" + material.ClientKeyPath,
			"-c", "http.proxySSLCAInfo=" + material.MTLSCAPath,
			"-c", "http.extraHeader=Authorization: Bearer " + sentinel,
			"-c", "protocol.version=" + protocol,
			"-c", "user.name=t", "-c", "user.email=t@t",
		}, args...)
		cmd := exec.CommandContext(ctx, gitPath, full...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir(), "NO_PROXY=", "no_proxy=")
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	remote := origin.URL + "/r.git"
	host := strings.TrimPrefix(origin.URL, "http://")

	// Unrefused, the same git fetches and pushes: the refusals below are the
	// proxy's, not a git that never got through.
	resolver.refusing(nil)
	if out, err := throughProxy(dir, "2", "ls-remote", remote, "main"); err != nil || !strings.Contains(out, before) {
		t.Fatalf("unrefused ls-remote = %v: %s, want main at %s", err, out, before)
	}

	refusesSuffix := func(method, suffix string) func(string, string) bool {
		return func(m, u string) bool { return m == method && strings.Contains(u, suffix) }
	}
	for _, tc := range []struct {
		name     string
		protocol string
		refuse   func(string, string) bool
		args     []string
		// want is the line git prints the refusal on.
		want string
	}{
		{
			name:     "ls-remote refused its advertisement, v0",
			protocol: "0",
			refuse:   refusesSuffix(http.MethodGet, "/info/refs?service=git-upload-pack"),
			args:     []string{"ls-remote", remote},
			want:     "remote: blocked by proxy: this credential has no route to GET " + host + "/r.git/info/refs",
		},
		{
			name:     "ls-remote refused its advertisement, v2",
			protocol: "2",
			refuse:   refusesSuffix(http.MethodGet, "/info/refs?service=git-upload-pack"),
			args:     []string{"ls-remote", remote},
			want:     "remote: blocked by proxy: this credential has no route to GET " + host + "/r.git/info/refs",
		},
		{
			name:     "fetch refused its RPC, v0",
			protocol: "0",
			refuse:   refusesSuffix(http.MethodPost, "/git-upload-pack"),
			args:     []string{"fetch", remote, "main"},
			want:     "fatal: remote error: blocked by proxy: this credential has no route to POST " + host + "/r.git/git-upload-pack",
		},
		{
			name:     "ls-remote refused its RPC, v2",
			protocol: "2",
			refuse:   refusesSuffix(http.MethodPost, "/git-upload-pack"),
			args:     []string{"ls-remote", remote},
			want:     "fatal: remote error: blocked by proxy: this credential has no route to POST " + host + "/r.git/git-upload-pack",
		},
		{
			name:     "push refused its advertisement",
			protocol: "2",
			refuse:   refusesSuffix(http.MethodGet, "/info/refs?service=git-receive-pack"),
			args:     []string{"push", remote, "HEAD:refs/heads/main"},
			want:     "remote: blocked by proxy: this credential has no route to GET " + host + "/r.git/info/refs",
		},
		{
			name:     "push refused its RPC",
			protocol: "2",
			refuse:   refusesSuffix(http.MethodPost, "/git-receive-pack"),
			args:     []string{"push", remote, "HEAD:refs/heads/main"},
			want:     "remote: blocked by proxy: this credential has no route to POST " + host + "/r.git/git-receive-pack",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver.refusing(tc.refuse)
			// An empty repository, so a fetch has something to ask for; a
			// push's holds main and one commit on it.
			clone := filepath.Join(t.TempDir(), "c")
			runGit(t, "", "init", "--quiet", "--initial-branch=main", clone)
			if tc.args[0] == "push" {
				runGit(t, clone, "pull", "--quiet", repo, "main")
				runGit(t, clone, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "--allow-empty", "-m", "two")
			}
			out, err := throughProxy(clone, tc.protocol, tc.args...)
			if err == nil {
				t.Fatalf("git %v succeeded through a refusal:\n%s", tc.args, out)
			}
			if !containsLine(out, tc.want) {
				t.Fatalf("git %v printed:\n%s\nwant the line %q", tc.args, out, tc.want)
			}
			if after := strings.TrimSpace(runGit(t, repo, "rev-parse", "refs/heads/main")); after != before {
				t.Fatalf("main moved to %s through a refused push", after)
			}
		})
	}

	// The audit keeps each refusal as blocked, with the status git was
	// answered with: 403 for an advertisement, 200 for an RPC.
	for _, want := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/r.git/info/refs?service=git-receive-pack", http.StatusForbidden},
		{http.MethodPost, "/r.git/git-receive-pack", http.StatusOK},
	} {
		row := waitForHTTPExchange(t, dbPath, "blocked = ? AND method = ? AND url LIKE ?", true, want.method, "%"+want.path)
		if row.Status != want.status || !strings.HasPrefix(row.BlockedReason, "route: this credential has no route to "+want.method) {
			t.Fatalf("audit row for %s %s = status %d reason %q, want status %d and the route refusal", want.method, want.path, row.Status, row.BlockedReason, want.status)
		}
	}
}

// The proxy answers in git's form only what git sends: a git-looking path in
// any other request is an API call, and gets the JSON refusal.
func TestGitSmartRequest(t *testing.T) {
	for _, tc := range []struct {
		method, url, contentType string
		service                  string
		advertisement            bool
	}{
		{http.MethodGet, "https://h/o/r/info/refs?service=git-upload-pack", "", gitUploadPack, true},
		{http.MethodGet, "https://h/o/r.git/info/refs?service=git-receive-pack", "", gitReceivePack, true},
		{http.MethodPost, "https://h/o/r/git-upload-pack", "application/x-git-upload-pack-request", gitUploadPack, false},
		{http.MethodPost, "https://h/o/r.git/git-receive-pack", "application/x-git-receive-pack-request; charset=binary", gitReceivePack, false},
		// Dumb HTTP, another service, and an API call are not git's RPCs.
		{http.MethodGet, "https://h/o/r/info/refs", "", "", false},
		{http.MethodGet, "https://h/o/r/info/refs?service=git-upload-archive", "", "", false},
		{http.MethodPost, "https://h/o/r/git-upload-pack", "application/json", "", false},
		{http.MethodPost, "https://h/o/r/git-receive-pack", "application/x-git-upload-pack-request", "", false},
		{http.MethodPut, "https://h/o/r/git-upload-pack", "application/x-git-upload-pack-request", "", false},
		{http.MethodGet, "https://h/repos/o/r/info/refs-and-more?service=git-upload-pack", "", "", false},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, tc.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		service, advertisement := gitSmartRequest(req)
		if service != tc.service || advertisement != tc.advertisement {
			t.Errorf("gitSmartRequest(%s %s %q) = %q, %v, want %q, %v", tc.method, tc.url, tc.contentType, service, advertisement, tc.service, tc.advertisement)
		}
	}
}

// A reason too long for one pkt-line is cut to fit, on a rune boundary.
func TestGitPacketLineFitsOnePacket(t *testing.T) {
	line := gitPacketLine("ERR ", strings.Repeat("é", gitPacketDataMax))
	size, err := strconv.ParseUint(line[:4], 16, 16)
	if err != nil || int(size) != len(line) || len(line) > gitPacketDataMax+4 {
		t.Fatalf("pkt-line of %d bytes says %q, want its own length, at most %d", len(line), line[:4], gitPacketDataMax+4)
	}
	if !strings.HasSuffix(line, "é\n") {
		t.Fatalf("pkt-line ends %q, want a whole rune then a newline", line[len(line)-4:])
	}
	if got := gitPacketLine("ERR ", "no"); got != "000bERR no\n" {
		t.Fatalf("gitPacketLine = %q, want 000bERR no\\n", got)
	}
}

func containsLine(out, want string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
