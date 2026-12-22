package terminal

import (
	"context"
	"encoding/json"
	"errors"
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

// seededBox is a home whose .claude/settings.json holds onDisk, beside an
// older agent's checkpoint whose baseline delivered delivered at that path,
// and the path of an installed-files record that does not exist yet.
func seededBox(t *testing.T, onDisk, delivered string) (home, record, checkpoint string) {
	t.Helper()
	home = t.TempDir()
	dir := t.TempDir()
	record = filepath.Join(dir, "harness-files.json")
	checkpoint = filepath.Join(dir, "harness-capture", "checkpoint.json")
	path := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(onDisk), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(checkpoint), 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"baseline": map[string]any{
		"harnessConfigId": "hc_1",
		"files":           []map[string]any{{"path": ".claude/settings.json", "content": delivered}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(checkpoint, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return home, record, checkpoint
}

// installSettings runs one launch's install of .claude/settings.json with
// content over record, and returns what the file holds after it.
func installSettings(t *testing.T, home, record, content string) string {
	t.Helper()
	installer := FileInstaller{HomeDirectory: home, Installed: LoadInstalledFiles(record)}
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

// A box an agent from before save-back removal ran has its harness files
// but no record. The record is seeded from what that agent last delivered,
// in its checkpoint's baseline: an edit made in the box lasts while the
// config delivers the same content, and a file the config changed since is
// written, as in any box.
func TestTheRecordIsSeededFromWhatAnOlderAgentDelivered(t *testing.T) {
	t.Run("the config did not change the file", func(t *testing.T) {
		home, record, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"dark"}`)
		if err := SeedInstalledFiles(record, checkpoint); err != nil {
			t.Fatal(err)
		}
		if got := installSettings(t, home, record, `{"theme":"dark"}`); got != `{"theme":"light"}` {
			t.Fatalf("the first launch after the upgrade wrote %q over the edit made in the box", got)
		}
	})
	t.Run("the config changed the file", func(t *testing.T) {
		home, record, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"dark"}`)
		if err := SeedInstalledFiles(record, checkpoint); err != nil {
			t.Fatal(err)
		}
		if got := installSettings(t, home, record, `{"theme":"solarized"}`); got != `{"theme":"solarized"}` {
			t.Fatalf("the first launch after the config changed the file left %q", got)
		}
	})
	t.Run("no checkpoint", func(t *testing.T) {
		// A harness with no save-back left none, and its older agent wrote
		// every file at each launch.
		home, record, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"dark"}`)
		if err := os.Remove(checkpoint); err != nil {
			t.Fatal(err)
		}
		if err := SeedInstalledFiles(record, checkpoint); err != nil {
			t.Fatal(err)
		}
		if got := installSettings(t, home, record, `{"theme":"dark"}`); got != `{"theme":"dark"}` {
			t.Fatalf("a launch with nothing seeded left %q, want the config's content", got)
		}
	})
	t.Run("a record already there", func(t *testing.T) {
		// This release's agent already keeps the record, which stays as it
		// is.
		home, record, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"light"}`)
		if err := os.WriteFile(record, []byte(`{"digests":{}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SeedInstalledFiles(record, checkpoint); err != nil {
			t.Fatal(err)
		}
		if got := installSettings(t, home, record, `{"theme":"dark"}`); got != `{"theme":"dark"}` {
			t.Fatalf("a seed over an existing record kept %q, want the config's content", got)
		}
	})
}

// A checkpoint that does not parse never will, so it seeds nothing and the
// start goes on. A record that cannot be made fails the seed, which fails the
// start: a launch never writes the files unseeded.
func TestASeedFailsOnlyWhenALaterStartCanSucceed(t *testing.T) {
	t.Run("a checkpoint that does not parse", func(t *testing.T) {
		_, record, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"dark"}`)
		if err := os.WriteFile(checkpoint, []byte("not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SeedInstalledFiles(record, checkpoint); err != nil {
			t.Fatalf("SeedInstalledFiles = %v over a checkpoint that does not parse, want nothing seeded", err)
		}
		if _, err := os.Lstat(record); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a checkpoint that does not parse left a record: %v", err)
		}
	})
	t.Run("a record that cannot be made", func(t *testing.T) {
		_, _, checkpoint := seededBox(t, `{"theme":"light"}`, `{"theme":"dark"}`)
		// A regular file where the record's directory belongs: the record's
		// path can't be read or made, for every user and on every system.
		parent := filepath.Join(t.TempDir(), "not-a-directory")
		if err := os.WriteFile(parent, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := SeedInstalledFiles(filepath.Join(parent, "harness-files.json"), checkpoint); err == nil {
			t.Fatal("SeedInstalledFiles = nil error with no record written")
		}
	})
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
