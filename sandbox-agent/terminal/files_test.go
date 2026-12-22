package terminal

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
)

func TestFileInstallerKeepsSettingsLiteral(t *testing.T) {
	home := t.TempDir()
	installer := FileInstaller{HomeDirectory: home}
	harness := config.Harness{ID: "literal", Files: []config.HarnessFile{{Path: "config", Content: `{{ .name }} ${NAME} {"$secret":"TOKEN"}`}}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, "config"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != harness.Files[0].Content {
		t.Fatalf("literal changed: %q", data)
	}
}

// A harness file that is not a credential document is written again only when
// it is missing or the harness config delivers other content than the agent
// last wrote there: an edit made in the box lasts through every launch, and an
// agent restart, until the config changes the file (the sponsor's decision
// on PR #2639).
func TestAnEditMadeInTheBoxLastsUntilTheConfigChangesTheFile(t *testing.T) {
	home := t.TempDir()
	record := filepath.Join(t.TempDir(), "harness-files.json")
	path := filepath.Join(home, ".claude", "settings.json")
	install := func(content string) {
		t.Helper()
		// Each launch is a new installer on the same record, as after a restart.
		installer := FileInstaller{HomeDirectory: home, Installed: loadInstalledFiles(t, record, false)}
		harness := config.Harness{ID: "claude", Files: []config.HarnessFile{{Path: ".claude/settings.json", Content: content}}}
		if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	install(`{"theme":"dark"}`)
	if got := read(); got != `{"theme":"dark"}` {
		t.Fatalf("first install wrote %q", got)
	}
	if err := os.WriteFile(path, []byte(`{"theme":"light"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	install(`{"theme":"dark"}`)
	if got := read(); got != `{"theme":"light"}` {
		t.Fatalf("a launch with the same delivered content wrote %q over the edit made in the box", got)
	}

	install(`{"theme":"solarized"}`)
	if got := read(); got != `{"theme":"solarized"}` {
		t.Fatalf("a launch after the config changed the file left %q", got)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	install(`{"theme":"solarized"}`)
	if got := read(); got != `{"theme":"solarized"}` {
		t.Fatalf("a launch with the file missing left %q", got)
	}
}

// loadInstalledFiles loads the record at path as the agent's start does.
func loadInstalledFiles(t *testing.T, path string, olderAgentRan bool) *InstalledFiles {
	t.Helper()
	installed, err := LoadInstalledFiles(path, olderAgentRan)
	if err != nil {
		t.Fatal(err)
	}
	return installed
}

// installedFile is a home with .claude/settings.json already holding
// content, and the path of an installed-files record beside it that does not
// exist yet.
func installedFile(t *testing.T, content string) (home, record, path string) {
	t.Helper()
	home = t.TempDir()
	record = filepath.Join(t.TempDir(), "harness-files.json")
	path = filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return home, record, path
}

// installSettings runs one launch's install of .claude/settings.json with
// content, on a new installer over record, and returns what the file holds
// after it.
func installSettings(t *testing.T, home, record string, olderAgentRan bool, content string) string {
	t.Helper()
	installer := FileInstaller{HomeDirectory: home, Installed: loadInstalledFiles(t, record, olderAgentRan)}
	harness := config.Harness{ID: "claude", Files: []config.HarnessFile{{Path: ".claude/settings.json", Content: content}}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A box an earlier agent ran, before the agent kept its record, already has
// the harness's files, written by that agent and maybe edited since. The
// first launch with no digest recorded keeps each file and records what it
// was delivered, so the edit lasts until the config changes the file.
func TestAFileAnEarlierAgentLeftIsKept(t *testing.T) {
	home, record, _ := installedFile(t, `{"theme":"light"}`)

	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"light"}` {
		t.Fatalf("the first launch after an earlier agent wrote %q over the edit made in the box", got)
	}
	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"light"}` {
		t.Fatalf("a later launch with the same delivered content wrote %q over the edit", got)
	}
	if got := installSettings(t, home, record, true, `{"theme":"solarized"}`); got != `{"theme":"solarized"}` {
		t.Fatalf("a launch after the config changed the file left %q", got)
	}
}

// Keeping existing files ends with each harness's first install after the
// upgrade. A file the box makes later, at a path the harness's config then
// adds, such as one a CLI writes, gets the config's content, as in any other
// box.
func TestKeepingExistingFilesEndsAfterTheHarnesssFirstInstall(t *testing.T) {
	home, record, _ := installedFile(t, `{"theme":"light"}`)
	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"light"}` {
		t.Fatalf("the first launch after an earlier agent wrote %q over the edit made in the box", got)
	}

	added := filepath.Join(home, ".claude", "keybindings.json")
	if err := os.WriteFile(added, []byte(`{"made":"by the CLI"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{HomeDirectory: home, Installed: loadInstalledFiles(t, record, true)}
	harness := config.Harness{ID: "claude", Files: []config.HarnessFile{
		{Path: ".claude/settings.json", Content: `{"theme":"dark"}`},
		{Path: ".claude/keybindings.json", Content: `{"from":"the config"}`},
	}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(added)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"from":"the config"}` {
		t.Fatalf("a file the config added after the first install holds %q, want the config's content", data)
	}
}

// Each harness a terminal ran with in a box an earlier agent ran keeps the
// files that agent left at its own first install, whichever harness is
// launched first after the upgrade.
func TestEachHarnessKeepsItsOwnFilesAtItsFirstInstall(t *testing.T) {
	home, record, _ := installedFile(t, `{"theme":"light"}`)
	codex := filepath.Join(home, ".codex", "config.toml")
	if err := os.MkdirAll(filepath.Dir(codex), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codex, []byte("model = \"edited\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"light"}` {
		t.Fatalf("claude's first launch wrote %q over the edit made in the box", got)
	}
	installer := FileInstaller{HomeDirectory: home, Installed: loadInstalledFiles(t, record, true)}
	harness := config.Harness{ID: "codex", Files: []config.HarnessFile{{Path: ".codex/config.toml", Content: "model = \"o3\"\n"}}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(codex)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "model = \"edited\"\n" {
		t.Fatalf("codex's first launch after claude's wrote %q over the edit made in the box", data)
	}
}

// A box no earlier agent ran gets the harness config's content even where
// its home already has the file, from an image's home or a source: only a
// box built before the record keeps such a file. The decision is the
// record's, made when it is first written, so a restart of the agent, which
// then finds its own database, decides the same way.
func TestAFreshBoxGetsTheConfigsFileOverOneAlreadyThere(t *testing.T) {
	home, record, path := installedFile(t, `{"theme":"from-the-image"}`)

	// The agent's first start writes the record before any launch.
	loadInstalledFiles(t, record, false)
	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"dark"}` {
		t.Fatalf("the first launch in a fresh box left %q, want the config's content", got)
	}
	if err := os.WriteFile(path, []byte(`{"theme":"light"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"light"}` {
		t.Fatalf("a later launch wrote %q over the edit made in the box", got)
	}
}

// A first record the agent cannot write fails its start. A start that went
// on without it would leave the next start to decide again, after this one's
// database had made a fresh box look like one an earlier agent ran.
func TestARecordThatCannotBeWrittenFailsTheStart(t *testing.T) {
	// A directory the agent can't write to, which root and Windows don't
	// refuse. The record's read must still find no file, so the directory
	// has to exist.
	if os.Getuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("a directory without write permission refuses writes only for a non-root user on Unix")
	}
	dir := filepath.Join(t.TempDir(), "readonly")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadInstalledFiles(filepath.Join(dir, "harness-files.json"), false); err == nil {
		t.Fatal("LoadInstalledFiles = nil error with no record written")
	}
}

// A record that does not read keeps nothing: each file is written once more,
// so a config change made since the last good record still lands.
func TestAnUnreadableRecordWritesEachFileOnce(t *testing.T) {
	home, record, _ := installedFile(t, `{"theme":"light"}`)
	if err := os.WriteFile(record, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := installSettings(t, home, record, true, `{"theme":"dark"}`); got != `{"theme":"dark"}` {
		t.Fatalf("a launch over an unreadable record left %q, want the config's content", got)
	}
}

// A harness with no files, no sentinel and no sign-in, the shell harness of a
// box with no credentials, installs without taking the credential lock, so a
// home whose .config the agent cannot use does not fail its terminals.
func TestAHarnessWithNothingToInstallTakesNoLock(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".config"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{HomeDirectory: home}
	if err := installer.EnsureInstalled(context.Background(), config.Harness{ID: ShellHarnessID}, "", nil); err != nil {
		t.Fatalf("install the shell harness = %v, want nothing to do", err)
	}
}
