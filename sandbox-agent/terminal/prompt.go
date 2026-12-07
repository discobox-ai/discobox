package terminal

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/sandbox-agent/sharedfile"
)

// PromptFileEnv names, in a harness terminal's environment, the file that
// holds the prompt it starts on (ADR 26-12-01-209 §1): the sandbox's for the
// primary, a terminal create request's for any other. A harness's wrapper
// reads it, through discobox-harness-prompt, instead of taking the prompt as
// arguments: one argument is capped at 128 KiB, and a prompt is whatever a
// person pasted. It is an environment variable for the reason WakeEnv is: a
// program that does not know it ignores it.
const PromptFileEnv = "DISCOBOX_PROMPT_FILE"

// promptsDirName is the directory of prompt files beside the terminals'
// runtime directory: on Linux /run/discobox/prompts, on tmpfs. Each terminal's
// is named by its id. The path is the agent's to choose; a wrapper reads
// PromptFileEnv and never names it.
const promptsDirName = "prompts"

// promptsDir is where the prompt files go for a terminals' runtime directory,
// beside it as the hook and credential sockets are.
func promptsDir(runtimeDir string) string {
	if strings.TrimSpace(runtimeDir) == "" {
		runtimeDir = "/run/discobox/harness-terminals"
	}
	return filepath.Join(filepath.Dir(filepath.Clean(runtimeDir)), promptsDirName)
}

// promptPath is the prompt file of the terminal id.
func (s *Service) promptPath(id string) string {
	return filepath.Join(s.promptsDir, id)
}

// writePrompt writes the prompt terminal id starts on and returns the
// environment that names it, or nil when there is none. The primary's runs
// before every launch, the first and each relaunch (ADR 26-12-01-209 §1), so
// a file a reboot took or a run left behind is the prompt again.
//
// The file is the run user's alone, mode 0600, so the prompt is not on the
// shim's or the login shell's command line for every user in the box to read
// through /proc/<pid>/cmdline. A prompt that fits in one argument is still on
// its CLI's, which a wrapper hands it as before. No prompt removes any file a
// previous one left, rather than write an empty one.
//
// The file is renamed into place, or removed, while a harness of an earlier
// launch may hold it open, so both go through sharedfile.Retry: on Windows
// that handle refuses either for a moment.
func (s *Service) writePrompt(id, prompt string) (map[string]string, error) {
	if prompt == "" {
		return nil, s.removePrompt(id)
	}
	// Traversable, not listable, by the run user, who reads the one file it
	// owns there.
	if err := os.MkdirAll(s.promptsDir, 0o711); err != nil {
		return nil, err
	}
	path := s.promptPath(id)
	temp, err := fsdurable.Create(path, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() { _ = temp.Discard() }()
	if _, err := temp.WriteString(prompt); err != nil {
		return nil, err
	}
	if user := s.defaultUser; user != nil && user.UID != nil && user.GID != nil {
		if err := temp.Chown(int(*user.UID), int(*user.GID)); err != nil {
			return nil, err
		}
	}
	// A rename the handle refused leaves the staged file to rename again.
	if err := sharedfile.Retry(temp.Commit, 0); err != nil {
		return nil, err
	}
	return map[string]string{PromptFileEnv: path}, nil
}

// keptPrompt is the environment naming terminal id's prompt file when one is
// still there. A terminal other than the primary has its prompt only from its
// create request, which nothing keeps: a relaunch within the boot finds the
// file, and one after a reboot, which took it, starts without.
func (s *Service) keptPrompt(id string) (map[string]string, error) {
	path := s.promptPath(id)
	switch _, err := os.Stat(path); {
	case err == nil:
		return map[string]string{PromptFileEnv: path}, nil
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	default:
		return nil, err
	}
}

// removePrompt removes terminal id's prompt file, if it has one.
func (s *Service) removePrompt(id string) error {
	return sharedfile.Retry(func() error { return fsdurable.Remove(s.promptPath(id)) }, 0)
}
