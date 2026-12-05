// Package cliinstall manages the Unix shell installer's on-disk state.
package cliinstall

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// Command is the private entry point invoked by a stamped shell installer.
const Command = "__install-release"

const manifestName = "cli-install.json"

var releaseName = regexp.MustCompile(`^v[0-9][0-9A-Za-z.+-]*$`)

type version struct {
	Tag    string
	Digest string
}

type profileEdit struct {
	Path      string
	Block     string
	Separator bool
	Created   bool
}

type manifest struct {
	Versions []version // most recent activation first
	Pending  *version
	Links    []string
	Profiles []profileEdit
}

func installRoot(home string, system bool) string {
	if system {
		return "/usr/local/lib/discobox"
	}
	return filepath.Join(home, ".local", "share", "discobox")
}

func activeCommand(root string) string {
	return filepath.Join(root, "bin", "discobox")
}

func versionBinary(root, tag string) string {
	return filepath.Join(root, "versions", tag, "discobox")
}

func versionTarget(tag string) string {
	return "../versions/" + tag + "/discobox"
}

// Run executes the installer helper. Its stdout is reserved for the path of
// the activated command, which the script uses in its final instructions.
func Run(args []string, out, messages io.Writer) error {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return errors.New("the versioned installer requires Linux or macOS")
	}
	if len(args) != 4 {
		return errors.New("expected release tag, SHA-256, command directory and staging preference")
	}
	system := os.Geteuid() == 0
	home, err := os.UserHomeDir()
	if err != nil && !system {
		return err
	}
	source, err := os.Executable()
	if err != nil {
		return err
	}
	command, err := install(source, home, system, version{args[0], args[1]}, args[2], args[3] != "", messages)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, command)
	return err
}

func install(source, home string, system bool, release version, externalDir string, stage bool, messages io.Writer) (string, error) {
	if !releaseName.MatchString(release.Tag) {
		return "", fmt.Errorf("invalid release tag %q", release.Tag)
	}
	if err := checkBinary(source, release.Digest); err != nil {
		return "", err
	}
	if !filepath.IsAbs(home) && !system {
		return "", errors.New("the home directory must be absolute")
	}
	root := installRoot(home, system)
	if err := ensureDirectory(root); err != nil {
		return "", err
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if err := trustedPath(root, true); err != nil {
		return "", err
	}
	// The shell may have just created these directories for its bootstrap.
	// Sync the entries that lead to the root before writing its manifest.
	parent := filepath.Dir(root)
	if err := fsdurable.SyncDir(parent); err != nil {
		return "", err
	}
	if err := fsdurable.SyncDir(filepath.Dir(parent)); err != nil {
		return "", err
	}
	if !system {
		if err := fsdurable.SyncDir(filepath.Dir(filepath.Dir(parent))); err != nil {
			return "", err
		}
	}
	lock, err := filelock.TryAcquire(filepath.Join(root, ".cli-install.lock"))
	if err != nil {
		return "", fmt.Errorf("lock the CLI installation: %w", err)
	}
	defer func() { _ = lock.Release() }()

	state, err := load(root)
	if err != nil {
		return "", err
	}
	active := activeCommand(root)
	for _, dir := range []string{filepath.Dir(active), filepath.Join(root, "versions")} {
		if err := ensureDirectory(dir); err != nil {
			return "", err
		}
		if err := trustedPath(dir, true); err != nil {
			return "", err
		}
	}
	previous, err := os.Readlink(active)
	if err == nil {
		if state.Pending != nil && versionTarget(state.Pending.Tag) == previous {
			state.Versions = append([]version{*state.Pending}, state.Versions...)
			state.Pending = nil
			if err := state.save(root); err != nil {
				return "", err
			}
		}
		idx := slices.IndexFunc(state.Versions, func(v version) bool { return versionTarget(v.Tag) == previous })
		if idx < 0 {
			return "", fmt.Errorf("%s points outside the managed releases", active)
		}
		// Recover activation if the preceding run stopped after the rename.
		state.touch(idx)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("inspect active command %s: %w", active, err)
	}

	external, err := externalCommand(home, system, externalDir, active)
	if err != nil {
		return "", err
	}
	if err := clearBootstraps(root); err != nil {
		return "", err
	}
	if err := state.clearStaging(root); err != nil {
		return "", err
	}
	if state.Pending != nil && *state.Pending != release {
		if state.Pending.Tag == release.Tag {
			return "", fmt.Errorf("release %s is recorded with a different digest", release.Tag)
		}
		if err := removeVersion(root, *state.Pending); err != nil {
			return "", err
		}
		state.Pending = nil
		if err := state.save(root); err != nil {
			return "", err
		}
	}
	linkExists := false
	if external != "" {
		linkExists, err = inspectExternal(external, active, source)
		if err != nil {
			return "", err
		}
	}

	binary := versionBinary(root, release.Tag)
	if err := ensureDirectory(filepath.Dir(binary)); err != nil {
		return "", err
	}
	if err := trustedPath(filepath.Dir(binary), true); err != nil {
		return "", err
	}
	idx := slices.IndexFunc(state.Versions, func(v version) bool { return v.Tag == release.Tag })
	if idx >= 0 && state.Versions[idx].Digest != release.Digest {
		return "", fmt.Errorf("%s is recorded with a different digest", binary)
	}
	binaryErr := checkBinary(binary, release.Digest)
	if binaryErr != nil && !errors.Is(binaryErr, os.ErrNotExist) {
		return "", binaryErr
	}
	if idx < 0 {
		// Pending publication is distinct from successful activation history.
		state.Pending = &release
		if err := state.save(root); err != nil {
			return "", err
		}
	}
	if errors.Is(binaryErr, os.ErrNotExist) {
		if err := atomicWrite(binary, 0o755, func(w io.Writer) error {
			f, err := os.Open(source)
			if err != nil {
				return err
			}
			defer f.Close()
			hash := sha256.New()
			if _, err := io.Copy(io.MultiWriter(w, hash), f); err != nil {
				return err
			}
			if hex.EncodeToString(hash.Sum(nil)) != release.Digest {
				return fmt.Errorf("%s changed while being copied", source)
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	if previous != versionTarget(release.Tag) {
		// A process interrupted after the rename can leave this version
		// active. Verify its identity before making it visible.
		if err := validateClient(binary, release.Tag); err != nil {
			return "", err
		}
		if err := fsdurable.Symlink(versionTarget(release.Tag), active); err != nil {
			return "", err
		}
	}
	// Verify the protected active link before publishing an external link or
	// changing retention. A validation failure restores the previous command.
	if err := validateClient(active, release.Tag); err != nil {
		switch {
		case previous == "":
			err = errors.Join(err, fsdurable.Remove(active))
		case previous != versionTarget(release.Tag):
			err = errors.Join(err, fsdurable.Symlink(previous, active))
		}
		return "", err
	}
	if external != "" && !slices.Contains(state.Links, external) {
		state.Links = append(state.Links, external)
		if err := state.save(root); err != nil {
			return "", err
		}
	}
	if external != "" && !linkExists {
		if err := fsdurable.Symlink(active, external); err != nil {
			return "", fmt.Errorf("discobox is installed at %s: %w", active, err)
		}
	}
	if idx < 0 {
		state.Versions = append([]version{release}, state.Versions...)
		state.Pending = nil
	} else {
		state.touch(idx)
	}
	if err := state.save(root); err != nil {
		return "", err
	}
	for len(state.Versions) > 3 {
		last := len(state.Versions) - 1
		if err := removeVersion(root, state.Versions[last]); err != nil {
			return "", err
		}
		state.Versions = state.Versions[:last]
		if err := state.save(root); err != nil {
			return "", err
		}
	}

	command := active
	if external != "" {
		command = external
	}
	if onPath(filepath.Dir(command)) || onPath(filepath.Dir(active)) {
		checkShadow(active, messages)
	} else if err := configurePath(root, home, system, active, &state, messages); err != nil {
		return "", fmt.Errorf("discobox is installed at %s: %w", command, err)
	} else {
		checkShadow(active, messages)
	}
	if stage {
		fmt.Fprintf(messages, "Staging the server discobox %s runs.\n", release.Tag)
		cmd := exec.CommandContext(context.Background(), active, "admin", "server", "stage") //nolint:gosec // The verified release in the protected install root.
		cmd.Stdout, cmd.Stderr = messages, messages
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("discobox %s is installed at %s, but staging its server failed: %w. Run %q admin server stage to try again", release.Tag, active, err, active)
		}
	}
	return active, nil
}

func validateClient(active, tag string) error {
	cmd := exec.CommandContext(context.Background(), active, "version", "--client") //nolint:gosec // The verified release in the protected install root.
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("could not run %s: %s: %w", active, strings.TrimSpace(string(output)), err)
	}
	if !strings.Contains(string(output), tag) {
		return fmt.Errorf("%s reports %q instead of %s", active, strings.TrimSpace(string(output)), tag)
	}
	return nil
}

func (m *manifest) touch(idx int) {
	item := m.Versions[idx]
	copy(m.Versions[1:idx+1], m.Versions[:idx])
	m.Versions[0] = item
}

func externalCommand(home string, system bool, dir, active string) (string, error) {
	localBin := filepath.Join(home, ".local", "bin")
	if dir == "" {
		dir = localBin
		if system {
			dir = "/usr/local/bin"
		}
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	// Resolve an existing alias of the default directory too.
	resolved, resolveErr := filepath.EvalSymlinks(dir)
	resolvedLocal, localErr := filepath.EvalSymlinks(localBin)
	if dir == localBin || (resolveErr == nil && localErr == nil && resolved == resolvedLocal) {
		info, err := os.Stat(localBin)
		if errors.Is(err, os.ErrNotExist) {
			return "", nil // The default user bin directory is optional.
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || !onPath(localBin) {
			return "", nil
		}
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		if err := ensureDirectory(dir); err != nil {
			return "", err
		}
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	if err := trustedPath(dir, false); err != nil {
		return "", err
	}
	command := filepath.Join(dir, "discobox")
	if command == active {
		return "", nil
	}
	if rel, err := filepath.Rel(filepath.Dir(filepath.Dir(active)), command); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("the external command directory %s is inside the managed install", dir)
	}
	return command, nil
}

func onPath(dir string) bool {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	for _, part := range strings.Split(os.Getenv("PATH"), ":") {
		if part == "" {
			part = "."
		}
		abs, err := filepath.Abs(part)
		if err == nil {
			if path, err := filepath.EvalSymlinks(abs); err == nil && path == resolved {
				return true
			}
		}
	}
	return false
}

func inspectExternal(path, active, source string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if target, err := os.Readlink(path); err == nil && target == active {
			return true, nil
		}
	} else if info.Mode().IsRegular() {
		// Read the legacy binary's identity without executing a file we
		// found at a destination chosen by the caller.
		current, err := buildinfo.ReadFile(source)
		if info, legacyErr := buildinfo.ReadFile(path); err == nil && legacyErr == nil && info.Path == current.Path {
			return false, nil
		}
	}
	return false, fmt.Errorf("%s is occupied by a file or link this installer cannot replace", path)
}

func checkShadow(active string, messages io.Writer) {
	first, err := exec.LookPath("discobox")
	if err != nil && !errors.Is(err, exec.ErrDot) {
		return
	}
	resolved, err := filepath.EvalSymlinks(first)
	if err != nil {
		return
	}
	target, err := filepath.EvalSymlinks(active)
	if err == nil && target != resolved {
		fmt.Fprintf(messages, "%s comes before this install on PATH. Run %q to use the installed release.\n", first, active)
	}
}

func load(root string) (manifest, error) {
	var state manifest
	path := filepath.Join(root, manifestName)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !info.Mode().IsRegular() {
		return state, fmt.Errorf("%s is not a regular file", path)
	}
	if err := trustedPath(path, true); err != nil {
		return state, err
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &state)
	}
	for _, v := range state.releases() {
		if !releaseName.MatchString(v.Tag) {
			return manifest{}, fmt.Errorf("invalid release tag in %s", path)
		}
	}
	for _, link := range state.Links {
		if !filepath.IsAbs(link) || filepath.Base(link) != "discobox" {
			return manifest{}, fmt.Errorf("invalid command path in %s", path)
		}
	}
	for _, edit := range state.Profiles {
		if !filepath.IsAbs(edit.Path) || !strings.HasPrefix(edit.Block, profileStart) || !strings.HasSuffix(edit.Block, profileEnd) {
			return manifest{}, fmt.Errorf("invalid profile edit in %s", path)
		}
	}
	return state, err
}

func (m manifest) save(root string) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return fsdurable.WriteFile(filepath.Join(root, manifestName), data, 0o600)
}

func checkBinary(path, digest string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != digest {
		return fmt.Errorf("%s has a different SHA-256 digest", path)
	}
	return nil
}

func ensureDirectory(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		parent := filepath.Dir(path)
		if _, err := os.Stat(parent); errors.Is(err, os.ErrNotExist) {
			if err := ensureDirectory(parent); err != nil {
				return err
			}
		}
		if err := os.Mkdir(path, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		info, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a directory", path)
	}
	return fsdurable.SyncDir(filepath.Dir(path))
}

func atomicWrite(path string, mode os.FileMode, write func(io.Writer) error) error {
	file, err := fsdurable.Create(path, mode)
	if err != nil {
		return err
	}
	defer func() { _ = file.Discard() }()
	if err := write(file); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	return file.Commit()
}

func (m manifest) releases() []version {
	if m.Pending == nil {
		return m.Versions
	}
	return append(slices.Clone(m.Versions), *m.Pending)
}

func (m manifest) clearStaging(root string) error {
	paths := []string{filepath.Join(root, manifestName), activeCommand(root)}
	for _, release := range m.releases() {
		paths = append(paths, versionBinary(root, release.Tag))
	}
	paths = append(paths, m.Links...)
	for _, edit := range m.Profiles {
		paths = append(paths, edit.Path)
	}
	var errs []error
	for _, path := range paths {
		errs = append(errs, clearStaging(path))
	}
	return errors.Join(errs...)
}

func clearStaging(path string) error {
	dir, base := filepath.Split(path)
	dir = filepath.Clean(dir)
	if err := trustedPath(dir, false); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), "."+base+".")
		if !ok || !fsdurable.IsStaged(entry.Name()) || len(suffix) != 20 {
			continue
		}
		if _, err := hex.DecodeString(strings.TrimSuffix(suffix, ".tmp")); err != nil {
			continue
		}
		if err := fsdurable.Remove(filepath.Join(dir, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func removeVersion(root string, release version) error {
	path := versionBinary(root, release.Tag)
	for _, dir := range []string{filepath.Join(root, "versions"), filepath.Dir(path)} {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("%s is no longer a managed directory", dir)
		}
		if err := trustedPath(dir, true); err != nil {
			return err
		}
	}
	if err := checkBinary(path, release.Digest); err == nil {
		if err := fsdurable.Remove(path); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// A user may have put files next to the binary.
	_ = os.Remove(filepath.Dir(path))
	return nil
}
