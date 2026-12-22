package terminal

import (
	"context"
	"os"
	"path/filepath"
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

// A launch whose record of installed files can't be written still installs
// the harness's files and goes on. A later launch may write a file again.
func TestALaunchGoesOnWhenItsRecordCannotBeWritten(t *testing.T) {
	home := t.TempDir()
	// The record's folder is a regular file, so the record can't be written,
	// whoever runs the test.
	blocker := filepath.Join(t.TempDir(), "not-a-folder")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	installer := FileInstaller{HomeDirectory: home, Installed: LoadInstalledFiles(filepath.Join(blocker, "harness-files.json"))}
	harness := config.Harness{ID: "claude", Files: []config.HarnessFile{{Path: ".claude/settings.json", Content: `{"theme":"dark"}`}}}
	if err := installer.EnsureInstalled(context.Background(), harness, "", nil); err != nil {
		t.Fatalf("EnsureInstalled = %v with a record it can't write, want the launch to go on", err)
	}
	data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"theme":"dark"}` {
		t.Fatalf("installed %q, want the delivered file", data)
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
		installer := FileInstaller{HomeDirectory: home, Installed: LoadInstalledFiles(record)}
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
