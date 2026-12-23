package gitcache

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/pool-agent/githttp"
)

// A pull is logged as it starts and as it ends, the end naming its status,
// each step's time and what it moved, so a slow source can be read from the
// pool's journal (#2261). A failed fetch, which the pull answers with a
// status rather than an error, is logged with why.
func TestPullLogsItsStartAndItsTimedSteps(t *testing.T) {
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
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(t.Context(), path, nil, nil, "config", "http.sslCAInfo", cert); err != nil {
		t.Fatal(err)
	}
	release()

	logs := captureLogs(t)
	result, err := store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-one", Slug: "primary", Commit: commit, Branch: "main"}, nil)
	if err != nil || result.Status != sourcecache.Delivered {
		t.Fatalf("pull: %+v, %v", result, err)
	}
	records := logs.records(t)
	if len(records) != 2 {
		t.Fatalf("pull logged %d lines, want 2: %v", len(records), records)
	}
	started, finished := records[0], records[1]
	if started["msg"] != "git cache pull started" || started["sandboxId"] != "sbx-one" || started["slug"] != "primary" || started["cacheKey"] != key {
		t.Fatalf("start line: %v", started)
	}
	if finished["msg"] != "git cache pull finished" || finished["level"] != "INFO" || finished["status"] != sourcecache.Delivered || finished["sandboxId"] != "sbx-one" || finished["slug"] != "primary" {
		t.Fatalf("end line: %v", finished)
	}
	steps, _ := finished["steps"].(map[string]any)
	for _, step := range []string{"cacheWait", "scratch", "fetch", "recordRemote", "readFetched", "namespaceWait", "writeNamespace", "delivered", "cleanup"} {
		if _, ok := steps[step]; !ok {
			t.Errorf("end line has no %s step: %v", step, steps)
		}
	}
	for _, field := range []string{"took", "sharedLockWait", "objectsReceived", "bytesReceived"} {
		if _, ok := finished[field]; !ok {
			t.Errorf("end line has no %s: %v", field, finished)
		}
	}
	// One branch and the remote's HEAD: the remote's record of each, and
	// the namespace's remote branch and default head beside the branch
	// created for the checkout.
	if finished["fetchedRefs"] != float64(2) || finished["namespaceRefs"] != float64(3) || finished["sharedFetch"] != false {
		t.Errorf("end line counts: fetchedRefs=%v namespaceRefs=%v sharedFetch=%v", finished["fetchedRefs"], finished["namespaceRefs"], finished["sharedFetch"])
	}
	if _, ok := finished["fetchError"]; ok {
		t.Errorf("a fetch that succeeded logged a fetch error: %v", finished)
	}

	server.Close()
	logs = captureLogs(t)
	result, err = store.Pull(t.Context(), sourcecache.PullRequest{Key: key, Remote: url, SandboxID: "sbx-two", Slug: "primary", Commit: commit, Branch: "main"}, nil)
	if err != nil || result.Status != sourcecache.Unreachable {
		t.Fatalf("pull from a remote that is gone: %+v, %v", result, err)
	}
	records = logs.records(t)
	if len(records) != 2 {
		t.Fatalf("failed pull logged %d lines, want 2: %v", len(records), records)
	}
	finished = records[1]
	if finished["status"] != sourcecache.Unreachable || finished["fetchError"] == nil || finished["fetchError"] == "" {
		t.Fatalf("failed pull's end line: %v", finished)
	}
}

type capturedLogs struct{ buf *bytes.Buffer }

// captureLogs sends the default logger to a buffer until the test ends. The
// package's tests do not run in parallel, so nothing else logs into it.
func captureLogs(t *testing.T) capturedLogs {
	t.Helper()
	buf := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return capturedLogs{buf: buf}
}

func (c capturedLogs) records(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(c.buf.String()), "\n") {
		if line == "" {
			continue
		}
		record := map[string]any{}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		out = append(out, record)
	}
	return out
}
