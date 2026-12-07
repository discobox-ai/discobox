package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrg/xdg"

	"github.com/discobox-ai/discobox/cli/internal/hostskill"
	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/health"
	"github.com/discobox-ai/discobox/pkg/teardown"
)

// uninstallHome points every directory the uninstall resolves into a temporary
// home, so a test never sees — or deletes — the machine's own.
func uninstallHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for name, value := range map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"LOCALAPPDATA":    filepath.Join(home, "AppData", "Local"),
		"APPDATA":         filepath.Join(home, "AppData", "Roaming"),
		"XDG_STATE_HOME":  filepath.Join(home, ".local", "state"),
		"XDG_DATA_HOME":   filepath.Join(home, ".local", "share"),
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_CACHE_HOME":  filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR": filepath.Join(home, "run"),
		// The temporary directory too: the uninstall looks through it, and the
		// developer's own is not this test's to clear.
		"TMPDIR": filepath.Join(home, "tmp"),
		"TMP":    filepath.Join(home, "tmp"),
		"TEMP":   filepath.Join(home, "tmp"),
	} {
		t.Setenv(name, value)
	}
	for _, name := range []string{"DISCOBOX_INSTALL_DIR", "DISCOBOX_DATA_DIR", "DISCOBOX_CONFIG_DIR", "DISCOBOX_CACHE_DIR", "DISCOBOX_STATE_DIR", "DISCOBOX_CONFIG_FILE", ImageCacheEnv} {
		t.Setenv(name, "")
	}
	// Nix pins the default socket independently of XDG_RUNTIME_DIR. Clear that
	// override on Unix; Windows has no home-relative default, so give it a
	// private pipe derived from this test's unique home instead.
	t.Setenv(endpoint.AddressEnv, "")
	if runtime.GOOS == "windows" {
		t.Setenv(endpoint.AddressEnv, fmt.Sprintf("npipe:////./pipe/discobox-test-%x", sha256.Sum256([]byte(home))))
	}
	xdg.Reload()
	t.Cleanup(xdg.Reload)
	return home
}

// A shell may pin the local server independently of HOME and XDG_RUNTIME_DIR.
// The test setup must replace that pin before uninstall probes either endpoint.
func TestUninstallHomeIsolatesLocalEndpoint(t *testing.T) {
	t.Setenv(endpoint.AddressEnv, "npipe:////./pipe/discobox-outside-test")
	home := uninstallHome(t)
	parsed, err := endpoint.Parse(endpoint.DefaultEndpoint())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if !strings.HasSuffix(parsed.Value, fmt.Sprintf("discobox-test-%x", sha256.Sum256([]byte(home)))) {
			t.Fatalf("local endpoint is outside the test: %+v", parsed)
		}
	} else if parsed.Value != filepath.Join(home, "run", "discobox", "server.sock") {
		t.Fatalf("local endpoint is outside the test: %+v", parsed)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func runUninstall(t *testing.T, stdin string, args ...string) (string, error) {
	t.Helper()
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(append(args, "admin", "uninstall"))
	err := cmd.Execute()
	return out.String(), err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Nested locations fold into the one holding them, missing ones are not
// listed, and a location that holds this command or a directory that is not
// Discobox's is kept however it came to be named.
func TestUninstallEntriesFoldAndProtect(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state", "discobox")
	home := filepath.Join(root, "home")
	bin := filepath.Join(root, "bin", "discobox")
	checkout := filepath.Join(root, "checkout")
	named := filepath.Join(root, "var", "lib", "discobox")
	for _, dir := range []string{filepath.Join(state, "cli"), filepath.Join(state, "images"), home, bin, checkout, named} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, filepath.Join(state, "images", "blob"), "12345")
	executable := filepath.Join(bin, "discobox")

	entries, kept := uninstallEntries([]uninstallLocation{
		{path: filepath.Join(state, "images"), what: "downloaded images"},
		{path: filepath.Join(state, "cli"), what: "CLI state"},
		{path: state},
		{path: filepath.Join(root, "missing", "discobox"), what: "server cache"},
		{path: home, what: "server data"},
		{path: bin, what: "tool configuration"},
		{path: filepath.Join(root, "checkout"), what: "server state and logs", env: "DISCOBOX_STATE_DIR"},
		{path: filepath.Join(root, "var", "lib", "discobox"), what: "server data", env: "DISCOBOX_DATA_DIR"},
	}, []string{executable}, []string{home})

	if len(entries) != 2 || entries[0].path != state || entries[1].path != named {
		t.Fatalf("entries = %+v, want the state directory and the discobox directory a variable named", entries)
	}
	if got, want := strings.Join(entries[0].what, "; "), "CLI state; downloaded images"; got != want {
		t.Fatalf("what = %q, want %q", got, want)
	}
	if entries[0].size != 5 {
		t.Fatalf("size = %d, want 5", entries[0].size)
	}
	if len(kept) != 3 {
		t.Fatalf("kept = %+v, want the home directory, the executable's, and the checkout a variable named", kept)
	}
	for _, k := range kept {
		if k.path != home && k.path != bin && k.path != checkout {
			t.Fatalf("kept %s, which is neither protected, holds the command, nor was named by a variable", k.path)
		}
	}
}

// Declining, or giving no answer at all, deletes nothing.
func TestUninstallWithoutYesDeletesNothing(t *testing.T) {
	home := uninstallHome(t)
	stagedServer := filepath.Join(home, ".local", "state", "discobox", "server", "v1", "discobox-server")
	mustWriteFile(t, stagedServer, "server")

	out, err := runUninstall(t, "n\n", "--server", "unix://"+filepath.Join(home, "none.sock"))
	if err != nil {
		t.Fatalf("decline: %v\n%s", err, out)
	}
	if !strings.Contains(out, filepath.Join(home, ".local", "state", "discobox")) || !strings.Contains(out, "downloaded servers") {
		t.Fatalf("the plan does not list the staged server:\n%s", out)
	}
	if !strings.Contains(out, "Nothing was deleted.") {
		t.Fatalf("declining does not say so:\n%s", out)
	}

	if out, err := runUninstall(t, "", "--server", "unix://"+filepath.Join(home, "none.sock")); err == nil {
		t.Fatalf("no answer on stdin succeeded:\n%s", out)
	}
	if !exists(stagedServer) {
		t.Fatal("a staged server was deleted without a yes")
	}
}

// A yes removes every listed location and the Include lines naming them,
// leaving the rest of the home directory and the user's own ssh_config alone.
func TestUninstallRemovesWhatItListed(t *testing.T) {
	home := uninstallHome(t)
	managed := filepath.Join(home, ".local", "state", "discobox", "cli", "ssh", "proj_1", "config")
	mustWriteFile(t, managed, "Host box\n")
	mustWriteFile(t, filepath.Join(home, ".local", "state", "discobox", "images", "blobs", "sha256", "a"), "layer")
	mustWriteFile(t, filepath.Join(home, ".local", "share", "discobox", "discobox.db"), "db")
	mustWriteFile(t, filepath.Join(home, ".config", "discobox", "servers.json"), "{}")
	mustWriteFile(t, filepath.Join(home, ".cache", "discobox", "images", "x"), "x")
	mustWriteFile(t, filepath.Join(home, ".config", "other", "keep"), "keep")
	sshConfig := filepath.Join(home, ".ssh", "config")
	const original = "\r\n\r\nHost mine\r\n  User me  "
	mustWriteFile(t, sshConfig, "Include "+sshConfigPath(managed)+"\n"+original)

	skill := filepath.Join(home, ".claude", "skills", hostskill.Name, "SKILL.md")
	otherSkill := filepath.Join(home, ".agents", "skills", hostskill.Name, "SKILL.md")
	mustWriteFile(t, skill, hostskill.Content())
	mustWriteFile(t, otherSkill, "User-maintained skill")
	// The plan resolves aliases, including Windows short paths, before listing.
	listedSkill, err := filepath.EvalSymlinks(filepath.Dir(skill))
	if err != nil {
		t.Fatal(err)
	}

	out, err := runUninstall(t, "y\n", "--server", "unix://"+filepath.Join(home, "none.sock"))
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	for _, path := range []string{
		filepath.Join(home, ".local", "state", "discobox"),
		filepath.Join(home, ".local", "share", "discobox"),
		filepath.Join(home, ".config", "discobox"),
		filepath.Join(home, ".cache", "discobox"),
	} {
		if exists(path) {
			t.Errorf("%s is still there:\n%s", path, out)
		}
	}
	if !exists(filepath.Join(home, ".config", "other", "keep")) {
		t.Fatal("the uninstall removed something that is not Discobox's")
	}
	if !strings.Contains(out, terminalSafe(listedSkill)) || exists(skill) || !exists(otherSkill) {
		t.Fatalf("expected uninstall to list and remove the managed skill and preserve the unmanaged copy:\n%s", out)
	}
	data, err := os.ReadFile(sshConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), original; got != want {
		t.Fatalf("ssh_config = %q, want %q", got, want)
	}
}

// editAtPrompt is the user's answer to the uninstall's prompt, read only once
// edit has run: whatever happens between the plan being shown and the answer.
type editAtPrompt struct {
	edit   func()
	answer io.Reader
}

func (r *editAtPrompt) Read(p []byte) (int, error) {
	if r.edit != nil {
		r.edit()
		r.edit = nil
	}
	return r.answer.Read(p)
}

// Another install that adds its Include while the uninstall waits for its yes
// keeps it: the uninstall reads ssh_config again when it edits it, rather than
// writing back the copy it planned from. And it cuts only the lines it listed:
// one added meanwhile stays even when it names a file this run removes.
func TestUninstallKeepsAnIncludeAddedAfterThePlan(t *testing.T) {
	home := uninstallHome(t)
	managed := filepath.Join(home, ".local", "state", "discobox", "cli", "ssh", "proj_1", "config")
	mustWriteFile(t, managed, "Host box\n")
	other := filepath.Join(home, "dev-state", "discobox", "cli", "ssh", "proj_2", "config")
	mustWriteFile(t, other, "Host dev\n")
	late := filepath.Join(home, ".local", "state", "discobox", "cli", "ssh", "proj_3", "config")
	sshConfig := filepath.Join(home, ".ssh", "config")
	mustWriteFile(t, sshConfig, "Include "+sshConfigPath(managed)+"\n\nHost mine\n  User me\n")

	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(&editAtPrompt{
		edit: func() {
			mustWriteFile(t, sshConfig, "Include "+sshConfigPath(other)+"\n"+"Include "+sshConfigPath(late)+"\n\n"+readFile(t, sshConfig))
		},
		answer: strings.NewReader("y\n"),
	})
	cmd.SetArgs([]string{"--server", "unix://" + filepath.Join(home, "none.sock"), "admin", "uninstall"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out.String())
	}
	want := "Include " + sshConfigPath(other) + "\n" + "Include " + sshConfigPath(late) + "\n\n\nHost mine\n  User me\n"
	if got := readFile(t, sshConfig); got != want {
		t.Fatalf("ssh_config = %q, want %q", got, want)
	}
}

// What the install scripts leave beside the command goes; the command, and
// anything else in its directory, stays.
func TestUninstallRemovesInstallerLeftovers(t *testing.T) {
	home := uninstallHome(t)
	bin := filepath.Join(home, "AppData", "Local", "Programs", "Discobox")
	t.Setenv("DISCOBOX_INSTALL_DIR", bin)
	temp := filepath.Join(home, "tmp")

	leftovers := []string{
		filepath.Join(bin, "discobox.exe.old"),
		filepath.Join(bin, "discobox.exe.0123456789abcdef0123456789abcdef.old"),
		filepath.Join(bin, ".discobox.exe.new"),
		filepath.Join(home, ".local", "bin", ".discobox.4242"),
		filepath.Join(home, ".local", "bin", ".discobox.new"),
		filepath.Join(temp, "discobox-install-0123456789abcdef", "discobox.exe"),
		filepath.Join(temp, serverStartupLockName),
	}
	for _, path := range leftovers {
		mustWriteFile(t, path, "old")
	}
	keep := []string{
		filepath.Join(bin, "discobox.exe"),
		filepath.Join(home, ".local", "bin", "discobox"),
		filepath.Join(home, ".local", "bin", ".discobox.notes"),
		filepath.Join(home, ".local", "bin", "discobox-other.old"),
	}
	for _, path := range keep {
		mustWriteFile(t, path, "keep")
	}

	out, err := runUninstall(t, "y\n", "--server", "unix://"+filepath.Join(home, "none.sock"))
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	for _, path := range leftovers {
		if exists(path) {
			t.Errorf("%s is still there:\n%s", path, out)
		}
	}
	for _, path := range keep {
		if !exists(path) {
			t.Errorf("%s was removed:\n%s", path, out)
		}
	}
}

// A local server that is running is asked to stop before its files are
// removed, and the files stay when it will not.
func TestUninstallStopsTheLocalServerFirst(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the local server listens on a named pipe on Windows")
	}
	// A short path, made before the home redirects the temporary directory: a
	// unix socket's path is bounded, and a test's temporary directory can be
	// longer than that bound.
	dir, err := os.MkdirTemp("", "dbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	home := uninstallHome(t)
	data := filepath.Join(home, ".local", "share", "discobox", "discobox.db")
	mustWriteFile(t, data, "db")
	// The server holds its data directory's lock until it has finished
	// stopping, well after it stopped answering.
	lock, err := filelock.TryAcquire(filepath.Join(filepath.Dir(data), serverSingletonLockName))
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "s.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var stopped atomic.Bool
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second}
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case health.Path:
			if err := json.NewEncoder(w).Encode(health.Status{Status: health.StatusReady}); err != nil {
				t.Error(err)
			}
		case "/shutdown":
			if !exists(data) {
				t.Error("the server's files were removed before it was asked to stop")
			}
			stopped.Store(true)
			w.WriteHeader(http.StatusAccepted)
			go func() {
				_ = listener.Close()
				time.Sleep(300 * time.Millisecond)
				if !exists(data) {
					t.Error("the server's files were removed while it was still draining")
				}
				_ = lock.Release()
			}()
		default:
			http.NotFound(w, r)
		}
	})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })

	out, err := runUninstall(t, "yes\n", "--server", "unix://"+socket)
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	if !stopped.Load() {
		t.Fatalf("the running server was never asked to stop:\n%s", out)
	}
	if !strings.Contains(out, "Stop the running server at unix://"+socket) {
		t.Fatalf("the plan does not say the server will be stopped:\n%s", out)
	}
	if exists(data) {
		t.Fatalf("the server's data is still there:\n%s", out)
	}
}

func TestUninstallManagedShellInstall(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("managed shell installations are Unix-only")
	}
	home, err := filepath.EvalSymlinks(uninstallHome(t))
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(home, ".local", "share", "discobox")
	tag := "v1.2.3"
	binary := filepath.Join(root, "versions", tag, "discobox")
	mustWriteFile(t, binary, "test CLI")
	if err := os.Chmod(binary, 0o755); err != nil {
		t.Fatal(err)
	}
	active := filepath.Join(root, "bin", "discobox")
	external := filepath.Join(home, "custom-bin", "discobox")
	for name, target := range map[string]string{active: "../versions/" + tag + "/discobox", external: active} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, name); err != nil {
			t.Fatal(err)
		}
	}
	profile := filepath.Join(home, ".bashrc")
	const original = "# keep the missing final newline"
	const block = "# >>> discobox >>>\nexport PATH=/usr/bin\n# <<< discobox <<<\n"
	mustWriteFile(t, profile, original+"\n"+block)
	database := filepath.Join(root, "discobox.db")
	extra := filepath.Join(root, "user-file")
	mustWriteFile(t, database, "old server data")
	mustWriteFile(t, extra, "user-owned data")
	mustWriteFile(t, filepath.Join(root, "cli-install.json"), fmt.Sprintf(
		`{"Versions":[{"Tag":%q,"Digest":"%x"}],"Links":[%q],"Profiles":[{"Path":%q,"Block":%q,"Separator":true}]}`,
		tag, sha256.Sum256([]byte("test CLI")), external, profile, block))

	out, err := runUninstall(t, "no\n")
	if err != nil || !strings.Contains(out, external) || !exists(binary) {
		t.Fatalf("declining the plan: %v\n%s", err, out)
	}
	out, err = runUninstall(t, "yes\n")
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	for _, path := range []string{active, external, binary, database} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Errorf("owned path survived uninstall: %s (%v)", path, err)
		}
	}
	if got, err := os.ReadFile(profile); err != nil || string(got) != original {
		t.Errorf("uninstall profile = %q, %v", got, err)
	}
	if !exists(extra) {
		t.Error("uninstall removed data it did not own")
	}
}

func TestUninstallConfirmsDockerPoolsBeforeRemovingDatabase(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the staged-server fixture is a shell script")
	}
	home := uninstallHome(t)
	fixture := t.TempDir()
	binary := filepath.Join(fixture, "discobox-server")
	t.Setenv(ServerBinaryEnv, binary)
	t.Setenv("TEARDOWN_TEST_FIXTURE", fixture)
	mustWriteFile(t, binary, `#!/bin/sh
case "$1 $2" in
  "--version --capabilities") echo teardown-v1 ;;
  "teardown --dry-run") cat "$TEARDOWN_TEST_FIXTURE/plan" ;;
  "teardown ")
    test -f "$TEARDOWN_TEST_DATABASE" || exit 5
    cat >"$TEARDOWN_TEST_FIXTURE/confirmed"
    test "$TEARDOWN_TEST_FAIL" != yes || exit 6
    echo '{"removed":[{"name":"Default","id":"pool_test"}]}'
    ;;
  *) exit 7 ;;
esac
`)
	if err := os.Chmod(binary, 0o700); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(home, ".local", "share", "discobox", "discobox.db")
	mustWriteFile(t, db, "database")
	t.Setenv("TEARDOWN_TEST_DATABASE", db)
	writePlan := func(path string) {
		t.Helper()
		data, err := json.Marshal(teardown.Plan{
			DataDir: filepath.Dir(db), Database: path,
			Pools: []teardown.Pool{
				{ID: "pool_test", Name: "Default", Provider: "docker", Daemon: "unix:///var/run/docker.sock", Boxes: 2},
				{ID: "pool_remote", Name: "Remote", Provider: "exec"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(fixture, "plan"), string(data))
	}

	external := filepath.Join(fixture, "external.db")
	mustWriteFile(t, external, "other server's database")
	writePlan(external)
	out, err := runUninstall(t, "no\n")
	if err != nil || !strings.Contains(out, "the server database is outside the files being deleted") ||
		!strings.Contains(out, "docker rm -fv CONTAINER") {
		t.Fatalf("external database plan: %v\n%s", err, out)
	}

	writePlan(db)
	out, err = runUninstall(t, "no\n")
	if err != nil || !strings.Contains(out, `Docker pool "Default" (pool_test)`) ||
		!strings.Contains(out, "2 boxes recorded") || !strings.Contains(out, "incurring costs") {
		t.Fatalf("declined plan: %v\n%s", err, out)
	}
	confirmed := filepath.Join(fixture, "confirmed")
	if _, err := os.Stat(confirmed); !os.IsNotExist(err) {
		t.Fatalf("declining ran teardown: %v", err)
	}

	t.Setenv("TEARDOWN_TEST_FAIL", "yes")
	out, err = runUninstall(t, "yes\n")
	if err == nil || !strings.Contains(err.Error(), "uninstall files were kept") {
		t.Fatalf("teardown failure: %v\n%s", err, out)
	}
	if _, err := os.Stat(db); err != nil {
		t.Fatalf("database missing after failed teardown: %v", err)
	}
	t.Setenv("TEARDOWN_TEST_FAIL", "")
	out, err = runUninstall(t, "yes\n")
	if err != nil || !strings.Contains(out, `Removed Docker pool "Default" (pool_test)`) {
		t.Fatalf("successful teardown: %v\n%s", err, out)
	}
	got, err := os.ReadFile(confirmed)
	if err != nil || !bytes.Contains(got, []byte(`"id":"pool_test"`)) {
		t.Fatalf("confirmed plan: %v\n%s", err, got)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Fatalf("database left after successful teardown: %v", err)
	}
}

func TestUninstallDeletesDatabasePlannedAsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "discobox.db")
	mustWriteFile(t, path, "database")
	if !uninstallDeletesDatabase([]uninstallEntry{{path: path}}, path) {
		t.Fatal("a database listed for removal as its own entry was treated as kept")
	}
	if runtime.GOOS == "windows" {
		return // Creating symlinks may require privileges on Windows.
	}
	link := filepath.Join(dir, "link.db")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if uninstallDeletesDatabase([]uninstallEntry{{path: link}}, link) {
		t.Fatal("removing a symlink was treated as deleting its database")
	}
}
