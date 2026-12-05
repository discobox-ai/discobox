package cliinstall

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

const (
	profileStart = "# >>> discobox >>>\n"
	profileEnd   = "# <<< discobox <<<\n"
)

func shellProfile(home, shell string) ([]string, bool, error) {
	switch shell {
	case "bash":
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			path := filepath.Join(home, name)
			if name == ".profile" {
				return []string{filepath.Join(home, ".bashrc"), path}, false, nil
			}
			if _, err := os.Stat(path); err == nil {
				return []string{filepath.Join(home, ".bashrc"), path}, false, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return nil, false, err
			}
		}
	case "sh", "dash", "ash", "ksh":
		return []string{filepath.Join(home, ".profile")}, false, nil
	case "zsh":
		dir := os.Getenv("ZDOTDIR")
		if dir == "" {
			dir = home
		}
		return []string{filepath.Join(dir, ".zshrc"), filepath.Join(dir, ".zprofile")}, false, nil
	case "fish":
		dir := os.Getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(home, ".config")
		}
		return []string{filepath.Join(dir, "fish", "conf.d", "discobox.fish")}, true, nil
	}
	return nil, false, nil
}

func profileCode(shell, dir string) (string, string) {
	if shell == "fish" {
		quoted := "'" + strings.NewReplacer("\\", "\\\\", "'", "\\'").Replace(dir) + "'"
		line := "fish_add_path --path " + quoted
		return line, line + "\n"
	}
	quoted := "'" + strings.ReplaceAll(dir, "'", "'\"'\"'") + "'"
	line := "export PATH=" + quoted + "\"${PATH:+:$PATH}\""
	code := "case \":${PATH-}:\" in\n  *:" + quoted + ":*) ;;\n  *) " + line + " ;;\nesac\n"
	return line, code
}

func configurePath(root, home string, system bool, active string, state *manifest, out io.Writer) error {
	shell := filepath.Base(os.Getenv("SHELL"))
	dir := filepath.Dir(active)
	line, code := profileCode(shell, dir)
	switch shell {
	case "bash", "sh", "dash", "ash", "ksh", "zsh", "fish":
	default:
		system = true // Unsupported shells receive manual instructions.
	}
	if system || os.Getenv("DISCOBOX_NO_MODIFY_PATH") != "" || !askPath(dir) {
		fmt.Fprintf(out, "%s is not on PATH. To add it, run:\n  %s\nRun %q to use Discobox now.\n", dir, line, active)
		return nil
	}
	files, fish, err := shellProfile(home, shell)
	if err != nil {
		return err
	}
	block := profileStart + code + profileEnd
	for _, file := range files {
		path, err := filepath.Abs(file)
		if err != nil {
			return err
		}
		if fish {
			if _, err := os.Stat(filepath.Dir(path)); errors.Is(err, os.ErrNotExist) {
				if err := ensureDirectory(filepath.Dir(path)); err != nil {
					return err
				}
			}
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return err
		}
		path = filepath.Join(parent, filepath.Base(path))
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		old, mode, err := readProfile(path)
		created := errors.Is(err, os.ErrNotExist)
		if err != nil && !created {
			return err
		}
		idx := slices.IndexFunc(state.Profiles, func(edit profileEdit) bool { return edit.Path == path })
		edit := profileEdit{Path: path, Block: block, Created: created, Separator: old != "" && !strings.HasSuffix(old, "\n")}
		if idx >= 0 {
			edit = state.Profiles[idx]
			if edit.Block != block {
				return fmt.Errorf("%s already has a different Discobox PATH configuration", path)
			}
			if strings.Contains(old, block) {
				continue
			}
		}
		if strings.Contains(old, strings.TrimSpace(profileStart)) || strings.Contains(old, strings.TrimSpace(profileEnd)) {
			return fmt.Errorf("%s already has a Discobox PATH marker", path)
		}
		if idx < 0 {
			state.Profiles = append(state.Profiles, edit)
		} else {
			edit.Separator = old != "" && !strings.HasSuffix(old, "\n")
			edit.Created = edit.Created && created
			state.Profiles[idx] = edit
		}
		if err := state.save(root); err != nil {
			return err
		}
		if err := writeProfile(path, old+edit.text(), mode); err != nil {
			return err
		}
		fmt.Fprintf(out, "Added Discobox to PATH in %q.\n", path)
	}
	fmt.Fprintf(out, "Open a new %s shell to pick up PATH. Run %q to use Discobox now.\n", shell, active)
	return nil
}

func askPath(dir string) bool {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer tty.Close()
	fmt.Fprintf(tty, "Add %q to PATH in your shell profile? [y/N] ", dir)
	answer, err := bufio.NewReader(tty).ReadString('\n')
	return err == nil && (strings.EqualFold(strings.TrimSpace(answer), "y") || strings.EqualFold(strings.TrimSpace(answer), "yes"))
}

func (e profileEdit) text() string {
	if e.Separator {
		return "\n" + e.Block
	}
	return e.Block
}

func readProfile(path string) (string, os.FileMode, error) {
	if err := trustedPath(filepath.Dir(path), false); err != nil {
		return "", 0o644, err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0o644, err
	}
	if err := trustedPath(path, true); err != nil {
		return "", 0, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, fmt.Errorf("%s is not a regular profile file", path)
	}
	raw, err := os.ReadFile(path)
	return string(raw), info.Mode().Perm(), err
}

func writeProfile(path, contents string, mode os.FileMode) error {
	return atomicWrite(path, mode, func(w io.Writer) error {
		_, err := io.WriteString(w, contents)
		return err
	})
}

func (e profileEdit) remove() error {
	old, mode, err := readProfile(e.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	at := strings.Index(old, e.text())
	if at < 0 || strings.Count(old, e.Block) != 1 || (at > 0 && !e.Separator && old[at-1] != '\n') {
		// A missing block with no markers can also be an interrupted edit
		// whose intent was recorded before the profile changed.
		if !strings.Contains(old, strings.TrimSpace(profileStart)) && !strings.Contains(old, strings.TrimSpace(profileEnd)) {
			return nil
		}
		return fmt.Errorf("preserved %s because its Discobox PATH block changed", e.Path)
	}
	next := old[:at] + old[at+len(e.text()):]
	if next == "" && e.Created {
		return fsdurable.Remove(e.Path)
	}
	return writeProfile(e.Path, next, mode)
}
