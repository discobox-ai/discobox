package terminal

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
)

// The primary's prompt reaches its harness as a file the agent writes and the
// environment names, never on the typed command line (ADR 26-12-01-209
// §§1–2), so a prompt over one argument's 128 KiB starts the harness. Every
// launch writes it again: the first, and the relaunch a restart makes.
func TestThePrimaryReadsItsPromptFromAFile(t *testing.T) {
	fx := newReviveService(t, config.Harness{
		ID:              "codex",
		Command:         []string{"discobox-harness-run"},
		RelaunchCommand: []string{"discobox-harness-run", "--resume"},
	})
	svc, units := fx.svc, fx.units
	words := []string{"fix", strings.Repeat("the failing test ", 12000)}
	want := strings.Join(words, " ")
	if len(want) <= 128<<10 {
		t.Fatalf("the prompt is %d bytes, want one over an argument's limit", len(want))
	}
	if err := svc.EnsurePrimary(context.Background(), words); err != nil {
		t.Fatalf("first launch: %v", err)
	}
	first, ok := svc.CurrentPrimary(context.Background())
	if !ok {
		t.Fatal("no primary")
	}
	if got := harnessArgv(units.starts[0].StartupCommand, units.envs[0]); !slices.Equal(got, []string{"discobox-harness-run"}) {
		t.Fatalf("typed %d words, want the run command alone", len(got))
	}
	path := units.envs[0][PromptFileEnv]
	if path != filepath.Join(fx.dir, "prompts", first.ID) {
		t.Fatalf("%s = %q, want the terminal's file beside the runtime directory", PromptFileEnv, path)
	}
	assertPromptFile(t, path, want)

	// A run user who changed the file, or a reboot that took it, gets the
	// prompt back on the next launch.
	if err := os.WriteFile(path, []byte("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc.bootPrompt = words
	markExited(t, svc, first.ID)
	if err := svc.EnsurePrimary(context.Background(), words); err != nil {
		t.Fatalf("relaunch: %v", err)
	}
	if got := harnessArgv(units.starts[1].StartupCommand, units.envs[1]); !slices.Equal(got, []string{"discobox-harness-run", "--resume"}) {
		t.Fatalf("relaunch typed %v, want the resume command alone", got)
	}
	if got := units.envs[1][PromptFileEnv]; got != path {
		t.Fatalf("relaunch %s = %q, want %q", PromptFileEnv, got, path)
	}
	assertPromptFile(t, path, want)
}

// A box created without a prompt gets neither the variable nor a file, and a
// relaunch after the prompt is gone removes the file an earlier one left.
func TestAPrimaryWithNoPromptHasNoPromptFile(t *testing.T) {
	fx := newReviveService(t, config.Harness{ID: "codex", Command: []string{"discobox-harness-run"}})
	if err := fx.svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("launch: %v", err)
	}
	if got, ok := fx.units.envs[0][PromptFileEnv]; ok {
		t.Fatalf("%s = %q, want it unset", PromptFileEnv, got)
	}
	primary, ok := fx.svc.CurrentPrimary(context.Background())
	if !ok {
		t.Fatal("no primary")
	}
	stale := filepath.Join(fx.dir, "prompts", primary.ID)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("prompt file: %v, want none", err)
	}
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("an old prompt"), 0o600); err != nil {
		t.Fatal(err)
	}
	markExited(t, fx.svc, primary.ID)
	if err := fx.svc.EnsurePrimary(context.Background(), nil); err != nil {
		t.Fatalf("relaunch: %v", err)
	}
	if got, ok := fx.units.envs[1][PromptFileEnv]; ok {
		t.Fatalf("relaunch %s = %q, want it unset", PromptFileEnv, got)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale prompt file: %v, want it removed", err)
	}
}

// A terminal other than the primary takes a prompt in its create request and
// nothing else (no arguments: a command with arguments is a plain exec). Its
// prompt is a file of its own, kept for a relaunch within the boot and
// removed with the terminal.
func TestATerminalsPromptIsAFileOfItsOwn(t *testing.T) {
	fx := newReviveService(t, config.Harness{
		ID:              "codex",
		Command:         []string{"discobox-harness-run"},
		RelaunchCommand: []string{"discobox-harness-run", "--resume"},
	})
	fx.svc.bootPrompt = []string{"the sandbox's prompt"}
	created, err := fx.svc.Create(context.Background(), testCaller, CreateRequest{Prompt: "-n review this"})
	if err != nil {
		t.Fatal(err)
	}
	if got := harnessArgv(fx.units.starts[0].StartupCommand, fx.units.envs[0]); !slices.Equal(got, []string{"discobox-harness-run"}) {
		t.Fatalf("typed %q, want the run command alone", got)
	}
	path := fx.units.envs[0][PromptFileEnv]
	if path != filepath.Join(fx.dir, "prompts", created.ID) {
		t.Fatalf("%s = %q, want the terminal's own file", PromptFileEnv, path)
	}
	assertPromptFile(t, path, "-n review this")

	markExited(t, fx.svc, created.ID)
	if _, err := fx.svc.Revive(context.Background(), testCaller, created.ID); err != nil {
		t.Fatalf("revive: %v", err)
	}
	if got := fx.units.envs[1][PromptFileEnv]; got != path {
		t.Fatalf("revive %s = %q, want %q", PromptFileEnv, got, path)
	}
	assertPromptFile(t, path, "-n review this")

	if err := fx.svc.Delete(context.Background(), testCaller, created.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("prompt file after delete: %v, want it removed", err)
	}
}

func assertPromptFile(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read prompt file: %v", err)
	}
	if string(data) != want {
		t.Fatalf("prompt file holds %d bytes, want the %d-byte prompt, exactly", len(data), len(want))
	}
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("prompt file mode = %v, want 0600: the prompt is the run user's alone", mode)
	}
}
