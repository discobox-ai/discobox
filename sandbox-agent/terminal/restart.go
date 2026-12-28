package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// How a harness terminal is started again (ADR 26-12-12-338 §§3-4): the
// runner every harness terminal runs under, what a harness's image declares
// of its restart, and the terminal layer's side of a restore.

// The environment the runner reads. Its command line is the same in every
// box, so the harness's commands, a manifest's overrides included, reach it
// here.
const (
	// HarnessCommandEnv and HarnessRelaunchEnv are the harness's command and
	// relaunch command, each quoted for a POSIX shell.
	HarnessCommandEnv  = "DISCOBOX_HARNESS_COMMAND"
	HarnessRelaunchEnv = "DISCOBOX_HARNESS_RELAUNCH"
	// HarnessGateEnv is the primary source, whose pre-harness gate the
	// primary's runner runs and whose ending report it makes.
	HarnessGateEnv = "DISCOBOX_HARNESS_GATE"
)

// Runner is the runner every harness terminal's harness runs under on Linux.
const Runner = "discobox-primary-run"

// ResumeFlag makes the runner run the relaunch command.
const ResumeFlag = "--resume"

// detectRule restarts a harness that does not report through its runner: rex
// runs the runner again with --resume where it was the terminal's foreground
// program, and leaves a shell where the user had quit it.
const detectRule = `rex.set("resume.trust.discobox-runner", {
  command = { "` + Runner + `" },
  flags = { ["` + ResumeFlag + `"] = "drop" },
  run = { "` + Runner + `", "` + ResumeFlag + `" },
  detect = true,
})
`

// RexRules is rex's config for a box of the harness.
func (r Restart) RexRules() string {
	var rules strings.Builder
	rules.WriteString("-- Written by the sandbox agent before it starts rex.\n")
	if !r.Reports {
		rules.WriteString(detectRule)
	}
	rules.WriteString(r.Rules)
	return rules.String()
}

// RestartFile is where a harness's image or bundle declares how it is
// restarted: a root-owned file, never one the box can write or save back.
const RestartFile = "/usr/local/libexec/discobox/harness-restart.json"

// Restart is a harness's declaration. The zero value is a harness that does
// not report.
type Restart struct {
	// Reports is whether the harness's CLI reports how to resume it.
	Reports bool `json:"reports,omitempty"`
	// Prepare is every step the harness's launcher takes before it starts the
	// CLI that a resume skipping the launcher would lose.
	Prepare []string `json:"prepare,omitempty"`
	// Rules are rex rules of the harness's own, in Lua.
	Rules string `json:"rules,omitempty"`
}

// LoadRestart reads the declaration at path, which no file of the run user's
// stands in for.
func LoadRestart(path string) (Restart, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Restart{}, nil
	}
	if err != nil {
		return Restart{}, err
	}
	if !info.Mode().IsRegular() || !rootOwned(info) {
		return Restart{}, fmt.Errorf("%s is not a file only root can write", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Restart{}, err
	}
	var out Restart
	if err := json.Unmarshal(data, &out); err != nil {
		return Restart{}, fmt.Errorf("decode %s: %w", path, err)
	}
	return out, nil
}

func (s *Service) restart() Restart {
	declared, err := LoadRestart(s.restartFile)
	if err != nil {
		slog.Warn("read the harness's restart declaration", "error", err)
	}
	return declared
}

// runsHarness reports whether a terminal of the harness types one: the shell
// harness is the login shell itself.
func runsHarness(harness config.Harness, harnessID string) bool {
	return harnessID != ShellHarnessID && len(harness.Command) > 0
}

// startupCommand is the command a terminal's fresh login shell is typed, and
// the environment it reads. On Linux every harness runs under the runner,
// which runs the source's gate for the primary, then the harness as its
// child, and reports how it ended (ADR 26-12-01-895, ADR 26-12-12-338 §4). A
// primary that runs no harness has the runner only for a gate.
func (s *Service) startupCommand(harness config.Harness, harnessID string, primary, resume bool) ([]string, map[string]string, error) {
	runs := runsHarness(harness, harnessID)
	if runtime.GOOS != "linux" {
		switch {
		case !runs:
			return nil, nil, nil
		case resume:
			return resumeStartupCommand(harness), nil, nil
		}
		return append([]string{}, harness.Command...), nil, nil
	}
	env := map[string]string{}
	if runs {
		env[HarnessCommandEnv] = quoteCommand(harness.Command)
		env[HarnessRelaunchEnv] = quoteCommand(resumeStartupCommand(harness))
	}
	if primary {
		root, err := s.execs.SourceRoot()
		if err != nil {
			return nil, nil, err
		}
		if !runs {
			// Include invalid and unreadable entries: the runner reports the
			// failure in the terminal and leaves the login shell available.
			if _, err := os.Lstat(gatePath(root)); errors.Is(err, fs.ErrNotExist) {
				return nil, nil, nil
			}
		}
		env[HarnessGateEnv] = root
	} else if !runs {
		return nil, nil, nil
	}
	command := []string{Runner}
	if resume && runs {
		command = append(command, ResumeFlag)
	}
	return command, env, nil
}

func quoteCommand(argv []string) string {
	return strings.TrimSuffix(string(execs.QuoteShellCommand(argv)), "\n")
}

func gatePath(root string) string {
	return filepath.Join(root, ".discobox", "scripts", "pre-harness")
}

// Restores reports whether a restored shell of exec is taken back: a harness
// terminal revive would relaunch, and, for a primary rex would resume from a
// report, one whose source has no gate to pass first (ADR 26-11-05-719).
func (s *Service) Restores(exec execs.Exec, resumed bool) bool {
	id := HarnessID(exec)
	if id == "" || id == ShellHarnessID || exec.Stopped {
		return false
	}
	harness, harnessID, err := s.resolveHarness("")
	if err != nil || !runsHarness(harness, harnessID) {
		return false
	}
	// A run with no runner of its own is one rex resumed from a report.
	if resumed && IsPrimary(exec) && s.restart().Reports {
		root, err := s.execs.SourceRoot()
		if err != nil {
			return false
		}
		if _, err := os.Lstat(gatePath(root)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return true
}

// Resume is what a restored shell of exec is given: what revive would give it,
// and the preparation its harness declares.
func (s *Service) Resume(ctx context.Context, exec execs.Exec) (execs.RestoredShell, error) {
	if err := s.awaitProvisioned(ctx); err != nil {
		return execs.RestoredShell{}, err
	}
	harness, harnessID, err := s.resolveHarness("")
	if err != nil {
		return execs.RestoredShell{}, err
	}
	env, err := s.reviveEnv(ctx, exec, harness)
	if err != nil {
		return execs.RestoredShell{}, err
	}
	primary := IsPrimary(exec)
	_, runner, err := s.startupCommand(harness, harnessID, primary, true)
	if err != nil {
		return execs.RestoredShell{}, err
	}
	maps.Copy(env, runner)
	prompt, err := s.revivePrompt(exec.ID, primary, runsHarness(harness, harnessID))
	if err != nil {
		return execs.RestoredShell{}, err
	}
	maps.Copy(env, prompt)
	// What an earlier restore was given is not this one's to give back.
	s.restoreWake.Delete(exec.ID)
	if primary {
		if wake := s.takeWake(); wake != "" {
			env[WakeEnv] = wake
			s.restoreWake.Store(exec.ID, wake)
		}
	}
	declared := s.restart()
	return execs.RestoredShell{Env: env, Prepare: declared.Prepare, Runner: !declared.Reports}, nil
}

// restoreCaller is the agent, bringing a terminal back after a restore.
var restoreCaller = execcaller.Agent("rex restore")

// Failed revives a terminal whose restored shell could not be taken back.
func (s *Service) Failed(ctx context.Context, id string) {
	if wake, ok := s.restoreWake.LoadAndDelete(id); ok {
		if text, ok := wake.(string); ok {
			s.returnWake(text)
		}
	}
	if _, err := s.Revive(ctx, restoreCaller, id); err != nil {
		slog.Warn("revive a terminal that was not restored", "execID", id, "error", err)
	}
}

// Released relaunches the primary once a hold is over: one no restore brought
// back is relaunched as it is after a box start.
func (s *Service) Released(ctx context.Context) {
	for _, exec := range s.List(ctx) {
		if IsPrimary(exec) {
			if err := s.EnsurePrimary(ctx, s.bootPrompt); err != nil {
				slog.Warn("relaunch the primary after a restore", "error", err)
			}
			return
		}
	}
}

// PrepareRestore brings the box to where a terminal may be restored into it:
// everything a terminal's start waits for has happened, the harness's hooks
// and files are installed again, and the primary's prompt is written. It
// returns the harness's declaration, and the harness it is of.
func (s *Service) PrepareRestore(ctx context.Context) (Restart, string, error) {
	if err := s.awaitProvisioned(ctx); err != nil {
		return Restart{}, "", err
	}
	if s.awaitSources != nil {
		if err := s.awaitSources(ctx); err != nil {
			return Restart{}, "", fmt.Errorf("wait for the sandbox's source: %w", err)
		}
	}
	if s.loadBootSkills != nil {
		if err := s.loadBootSkills(ctx); err != nil && !errors.Is(err, errSkillsRolledBack) {
			return Restart{}, "", err
		}
	}
	if err := func() error {
		s.skillsMu.Lock()
		defer s.skillsMu.Unlock()
		if err := s.applyManagedSkillsLocked(); err != nil && !errors.Is(err, errSkillsRolledBack) {
			return err
		}
		return nil
	}(); err != nil {
		return Restart{}, "", err
	}
	harness, harnessID, err := s.resolveHarness("")
	if err != nil {
		return Restart{}, "", err
	}
	workdir, err := s.execs.SourceRoot()
	if err != nil {
		return Restart{}, "", err
	}
	env := s.execs.Environment(nil, s.defaultUser)
	if s.hookSocketPath != "" {
		env["DISCOBOX_HOOK_SOCKET"] = s.hookSocketPath
	}
	if err := s.installer.EnsureInstalled(ctx, harness, workdir, env); err != nil {
		return Restart{}, "", err
	}
	for _, exec := range s.List(ctx) {
		if IsPrimary(exec) {
			if _, err := s.revivePrompt(exec.ID, true, runsHarness(harness, harnessID)); err != nil {
				return Restart{}, "", err
			}
		}
	}
	if !runsHarness(harness, harnessID) {
		return Restart{}, harnessID, nil
	}
	declared, err := LoadRestart(s.restartFile)
	return declared, harnessID, err
}
