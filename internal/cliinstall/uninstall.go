package cliinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// Removal is a snapshot of one managed installation for the uninstall prompt.
type Removal struct {
	Root  string
	state manifest
}

// Removals discovers managed shell installations without modifying them.
func Removals(executables []string) ([]Removal, error) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		return nil, nil
	}
	var roots []string
	if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		roots = append(roots, installRoot(home, false))
	}
	if os.Geteuid() == 0 {
		roots = append(roots, installRoot("", true))
	}
	for _, path := range executables {
		if filepath.Base(path) != "discobox" {
			continue
		}
		versionDir := filepath.Dir(path)
		versionsDir := filepath.Dir(versionDir)
		if filepath.Base(versionsDir) == "versions" && releaseName.MatchString(filepath.Base(versionDir)) {
			root := filepath.Dir(versionsDir)
			if filepath.Base(root) == "discobox" {
				roots = append(roots, root)
			}
		}
	}
	var plans []Removal
	var errs []error
	seen := map[string]bool{}
	for _, root := range roots {
		physical, err := filepath.EvalSymlinks(root)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if seen[physical] {
			continue
		}
		seen[physical] = true
		if _, err := os.Lstat(filepath.Join(physical, manifestName)); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := trustedPath(physical, true); err != nil {
			errs = append(errs, err)
			continue
		}
		state, err := load(physical)
		if err != nil {
			errs = append(errs, fmt.Errorf("read installation in %s: %w", physical, err))
		} else if len(state.releases())+len(state.Links)+len(state.Profiles) > 0 {
			plans = append(plans, Removal{physical, state})
		}
	}
	return plans, errors.Join(errs...)
}

// Paths lists the intended managed removals for confirmation.
func (r Removal) Paths() []string {
	paths := []string{activeCommand(r.Root)}
	for _, v := range r.state.releases() {
		paths = append(paths, versionBinary(r.Root, v.Tag))
	}
	paths = append(paths, r.state.Links...)
	for _, edit := range r.state.Profiles {
		paths = append(paths, edit.Path+" (Discobox PATH block)")
	}
	return paths
}

// Remove revalidates the confirmed plan under the same lock as activation.
func (r Removal) Remove() error {
	if err := trustedPath(r.Root, true); err != nil {
		return err
	}
	lock, err := filelock.TryAcquire(filepath.Join(r.Root, ".cli-install.lock"))
	if err != nil {
		return fmt.Errorf("lock the CLI installation: %w", err)
	}
	defer func() { _ = lock.Release() }()
	state, err := load(r.Root)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(state, r.state) {
		return fmt.Errorf("installation in %s changed since confirmation; run uninstall again", r.Root)
	}

	var errs []error
	errs = append(errs, clearBootstraps(r.Root), state.clearStaging(r.Root))
	for _, edit := range state.Profiles {
		errs = append(errs, edit.remove())
	}
	active := activeCommand(r.Root)
	for _, path := range state.Links {
		errs = append(errs, removeLink(path, func(target string) bool { return target == active }))
	}
	if info, err := os.Lstat(filepath.Dir(active)); err == nil && info.IsDir() {
		errs = append(errs, removeLink(active, func(target string) bool {
			return slices.ContainsFunc(state.releases(), func(v version) bool { return versionTarget(v.Tag) == target })
		}))
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, fmt.Errorf("preserved %s because its directory changed", active))
	}
	for _, release := range state.releases() {
		errs = append(errs, removeVersion(r.Root, release))
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(r.Root, "bin"))
	_ = os.Remove(filepath.Join(r.Root, "versions"))
	return fsdurable.Remove(filepath.Join(r.Root, manifestName))
}

func removeLink(path string, owns func(string) bool) error {
	parent := filepath.Dir(path)
	resolved, err := filepath.EvalSymlinks(parent)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || resolved != parent {
		return fmt.Errorf("preserved %s because its directory changed", path)
	}
	if err := trustedPath(parent, false); err != nil {
		return err
	}
	target, err := os.Readlink(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !owns(target) {
		return fmt.Errorf("preserved %s because it is no longer an installer-owned link", path)
	}
	return fsdurable.Remove(path)
}
