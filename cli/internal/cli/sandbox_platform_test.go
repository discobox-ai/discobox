package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// platformPool is a pool hosting platform, as the API returns one.
func platformPool(id, name, platform string) string {
	return `{"id":"` + id + `","projectId":"project-1","name":"` + name + `","providerInstanceId":"provider-1","platform":"` + platform + `","cpuVcpus":0,"memoryBytes":0,"storageBytes":0,"health":"ready","ready":true,"schedulable":true,"degraded":false,"availableCpuVcpus":0,"availableMemoryBytes":0,"availableStorageBytes":0,"desiredState":"present","state":"active","generation":1,"observedGeneration":1,"createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`
}

// placementServer answers a create on a project whose default pool hosts
// linux and whose other pool, "win", hosts windows. It refuses everything
// else, the SSH sync among it, so a create ends at the post it records; and,
// when asDiscobox, the project's read too, as it refuses a discobox's.
func placementServer(t *testing.T, posted *map[string]any, asDiscobox bool) *httptest.Server {
	t.Helper()
	linux := platformPool("pool_default", "Default", "linux/amd64")
	windows := platformPool("pool_win", "win", "windows/amd64")
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/sandboxes":
			defer r.Body.Close()
			if err := json.NewDecoder(r.Body).Decode(posted); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"id":"sbx_9qk5n25t2hh2rv00","projectId":"project-1","createdByUserId":"user-1","displayName":"run-test","config":{"name":"run-test","image":""},"runtime":{"state":"pending","desiredState":"present","generation":1,"observedGeneration":0},"createdAt":"2026-06-17T00:00:00Z","updatedAt":"2026-06-17T00:00:01Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1" && !asDiscobox:
			_, _ = w.Write([]byte(`{"id":"project-1","name":"p","defaultPoolId":"pool_default","defaultHarnessConfigId":"hc_default","default":true,"ownerUserId":"user-1","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools":
			_, _ = w.Write([]byte(`{"pools":[` + linux + `,` + windows + `]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools/pool_default":
			_, _ = w.Write([]byte(linux))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools/pool_win":
			_, _ = w.Write([]byte(windows))
		default:
			http.Error(w, "not in the sandbox role", http.StatusForbidden)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func postedPrimaryDestination(t *testing.T, posted map[string]any) map[string]any {
	t.Helper()
	config, _ := posted["config"].(map[string]any)
	source, _ := config["source"].(map[string]any)
	destination, _ := source["destination"].(map[string]any)
	if destination == nil {
		t.Fatalf("posted no source destination: %#v", posted)
	}
	return destination
}

// A discobox lands on the platform its pool hosts, and the source the create
// places in it is spelled that platform's way (ADR 0145 §6). --pool names the
// pool, by name here, and the create asks for it by ID; without it the
// project's default pool is the one read.
func TestRunPlacesTheSourceByThePoolPlatform(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantPool any
		// wantDir is the exact destination, or "" for any POSIX absolute
		// path: where a Linux sandbox places the test repository depends on
		// the host — /workspace/source for a POSIX temporary directory, which
		// no sandbox may hold, and its /mnt/<drive> name for a Windows one.
		wantDir string
	}{
		{name: "named windows pool", args: []string{"--pool", "win"}, wantPool: "pool_win", wantDir: `C:\workspace\source`},
		{name: "default linux pool", wantPool: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setHome(t, t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			repo := newRunSourceTestRepo(t)
			t.Chdir(repo)
			var posted map[string]any
			server := placementServer(t, &posted, false)

			cmd := NewRootCommand()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			args := append([]string{"--server", server.URL, "--project", "project-1", "run", "-d", "."}, tc.args...)
			cmd.SetArgs(append(args, "-p", "fix it"))
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute new: %v\n%s", err, errOut.String())
			}
			if posted["poolId"] != tc.wantPool {
				t.Fatalf("poolId = %#v, want %#v", posted["poolId"], tc.wantPool)
			}
			destination := postedPrimaryDestination(t, posted)
			directory, _ := destination["directory"].(string)
			if tc.wantDir == "" {
				if !strings.HasPrefix(directory, "/") || destination["workingDirectory"] != directory {
					t.Fatalf("destination = %#v, want one POSIX absolute path", destination)
				}
				return
			}
			if directory != tc.wantDir || destination["workingDirectory"] != tc.wantDir {
				t.Fatalf("destination = %#v, want %s", destination, tc.wantDir)
			}
		})
	}
}

func TestRunWithoutDefaultPool(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pools string
		cause error
		want  []string
	}{
		{"no pools", "[]", sandboxcreate.ErrNoPools, []string{"no pools", "discobox admin provider ls", "discobox admin pool create", "--provider", "--pool", "discobox admin pool set-default"}},
		{"no default", "[" + platformPool("pool_win", "win", "windows/amd64") + "]", sandboxcreate.ErrNoDefaultPool, []string{"no default pool", "--pool", "discobox admin pool set-default"}},
		{"listing refused", "", sandboxcreate.ErrPoolsUnknown, []string{"no default pool", "--pool", "If there are no pools"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			serveSSH := preparePromptCreateSSHSync(t)
			server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1":
					_, _ = w.Write([]byte(`{"id":"project-1","name":"P","ownerUserId":"user-1","default":false,"defaultHarnessConfigId":"hc_default","createdAt":"2026-01-01T00:00:00Z","updatedAt":"2026-01-01T00:00:00Z"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/projects/project-1/pools":
					if tc.pools == "" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte(`{"pools":` + tc.pools + `}`))
				case r.Method == http.MethodPost && r.URL.Path == "/projects/project-1/sandboxes":
					t.Error("tried to create a box without a pool")
					http.Error(w, "sandbox pool is required", http.StatusBadRequest)
				default:
					if !serveSSH(w, r) {
						t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
						w.WriteHeader(http.StatusBadRequest)
					}
				}
			}))
			defer server.Close()
			cmd := NewRootCommand()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", "--no-source", "-p", "say hi"})
			err := cmd.Execute()
			if !errors.Is(err, tc.cause) {
				t.Fatalf("run error = %v, want %v", err, tc.cause)
			}
			for _, hint := range tc.want {
				if !strings.Contains(err.Error(), hint) {
					t.Fatalf("run error = %v, want %q", err, hint)
				}
			}
		})
	}
}

// A discobox creating another reads its project's pools but not the project
// (ADR 26-11-23-743 §1), so --pool resolves and places as a person's does: by
// name, short or full ID, on the platform that pool hosts.
func TestRunFromADiscoboxPlacesOnTheNamedPool(t *testing.T) {
	for _, pool := range []string{"win", "pool_win"} {
		t.Run(pool, func(t *testing.T) {
			setHome(t, t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			t.Chdir(newRunSourceTestRepo(t))
			var posted map[string]any
			server := placementServer(t, &posted, true)

			cmd := NewRootCommand()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", ".", "--pool", pool, "-p", "fix it"})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("execute new: %v\n%s", err, errOut.String())
			}
			if posted["poolId"] != "pool_win" {
				t.Fatalf("poolId = %#v, want pool_win", posted["poolId"])
			}
			if directory := postedPrimaryDestination(t, posted)["directory"]; directory != `C:\workspace\source` {
				t.Fatalf("destination directory = %#v, want the windows pool's spelling", directory)
			}
		})
	}
}

// A server that refuses a read of any pool — one from before a discobox could
// read them — leaves a pool the caller names a platform it cannot learn: the
// create is refused rather than placing paths for a guessed one, and nothing
// is posted.
func TestRunRefusesAPoolItCannotRead(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Chdir(newRunSourceTestRepo(t))
	server := httptest.NewServer(ignoringPortProbe(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		http.Error(w, "not in the sandbox role", http.StatusForbidden)
	}))
	t.Cleanup(server.Close)

	cmd := NewRootCommand()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "run", "-d", "--no-source", "--pool", "win", "-p", "fix it"})
	err := cmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "--pool win") {
		t.Fatalf("execute new = %v, want the named pool refused", err)
	}
}

// A discobox lists its project's pools though it is refused the project's
// read, with no pool marked the default (ADR 26-11-23-743 §1).
func TestPoolListFromADiscoboxListsWithoutTheDefault(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var posted map[string]any
	server := placementServer(t, &posted, true)

	cmd := NewRootCommand()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"--server", server.URL, "--project", "project-1", "admin", "pool", "ls", "-q"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("pool ls: %v\n%s", err, errOut.String())
	}
	if got := strings.Fields(out.String()); !slices.Equal(got, []string{"pool_default", "pool_win"}) {
		t.Fatalf("pool ls = %q, want both pools", out.String())
	}
}

// The top level's pool lists what `admin pool ls` lists, bare, as its plural
// and as `ls`, and makes nothing: creating a pool stays under `admin pool`
// (ADR 26-12-15-029 §§1-2).
func TestRootPoolOnlyListsThePools(t *testing.T) {
	setHome(t, t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var posted map[string]any
	server := placementServer(t, &posted, false)

	for _, args := range [][]string{{"pool", "-q"}, {"pools", "-q"}, {"pool", "ls", "-q"}, {"admin", "pool", "ls", "-q"}} {
		cmd := NewRootCommand()
		var out, errOut bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&errOut)
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
		if err := cmd.Execute(); err != nil {
			t.Fatalf("%q: %v\n%s", args, err, errOut.String())
		}
		if got := strings.Fields(out.String()); !slices.Equal(got, []string{"pool_default", "pool_win"}) {
			t.Fatalf("%q = %q, want both pools", args, out.String())
		}
	}
	for _, args := range [][]string{{"pool", "create", "gpu"}, {"pool", "rm", "pool_win"}} {
		cmd := NewRootCommand()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(append([]string{"--server", server.URL, "--project", "project-1"}, args...))
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown command") {
			t.Fatalf("%q: err = %v, want an unknown command", args, err)
		}
	}
	if posted != nil {
		t.Fatalf("the top level's pool wrote: %v", posted)
	}
}
