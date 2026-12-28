package execs

import (
	"bytes"
	_ "embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// The hooks a restored shell runs (ADR 26-12-12-338 §3). The agent writes
// them, so they match the helper they call.

var (
	//go:embed restorehook/restore-hook.sh
	restoreHookSh []byte
	//go:embed restorehook/restore-hook.fish
	restoreHookFish []byte
)

const (
	restoreHookPath = "/usr/local/libexec/discobox/restore-hook.sh"
	// restoreHookLine is what a startup file gets as its first line, so no
	// other startup file starts a process before the shell is in its scope.
	restoreHookLine = "[ ! -r " + restoreHookPath + " ] || . " + restoreHookPath + " # discobox: restore a terminal\n"
)

// RestorableShell reports whether a restore hook is installed for a login
// shell. A restored shell of another kind would run outside every scope.
func RestorableShell(shell string) bool {
	return slices.Contains([]string{"bash", "zsh", "sh", "dash", "fish"}, filepath.Base(shell))
}

// installRestoreHooks puts the hook first in every system startup file a
// shell rex can restore into reads, under root. Every step can run again.
func installRestoreHooks(root string) error {
	if err := writeHook(filepath.Join(root, restoreHookPath), restoreHookSh); err != nil {
		return err
	}
	// /etc/profile is bash's and sh's; zsh reads its zshenv before anything.
	if err := prependHook(filepath.Join(root, "etc/profile")); err != nil {
		return err
	}
	if isDir(filepath.Join(root, "etc/zsh")) {
		if err := prependHook(filepath.Join(root, "etc/zsh/zshenv")); err != nil {
			return err
		}
	}
	if isDir(filepath.Join(root, "etc/fish")) {
		// fish runs conf.d in the order of the files' names.
		return writeHook(filepath.Join(root, "etc/fish/conf.d/00-discobox-restore.fish"), restoreHookFish)
	}
	return nil
}

func writeHook(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, content, 0o644)
}

func prependHook(path string) error {
	mode := fs.FileMode(0o644)
	content, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case bytes.HasPrefix(content, []byte(restoreHookLine)):
		return nil
	default:
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
	}
	content = bytes.ReplaceAll(content, []byte(restoreHookLine), nil)
	return fsdurable.WriteFile(path, append([]byte(restoreHookLine), content...), mode)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}
