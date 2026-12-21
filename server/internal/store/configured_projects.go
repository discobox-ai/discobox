package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// ResolveConfiguredProjects finds the project each of the server
// configuration file's handles names, for one kind of entry it keeps (what:
// "gateways", "providers"), and returns each project's entries. The handle
// rule is ADR 26-10-17-271 §2, which ADR 26-12-21-261 §1 applies to
// providers too, and it has this one owner:
//
//   - A project ID that names no project is skipped with a warning.
//   - defaults go to defaultUserID's default project, unless the file names
//     that project by its ID too: the entry under its ID applies, with a
//     warning.
//   - Each project in kept, those still holding an entry the file kept, is
//     there with no entries when the file no longer names it, so its apply
//     lets them go.
//
// Call it on the store of the transaction that applies the result, so the
// default project it reads is the one written in it.
func ResolveConfiguredProjects[T any](ctx context.Context, s *Store, what, defaultUserID string, byProject map[string][]T, defaults []T, kept []string) (map[string][]T, error) {
	targets := map[string][]T{}
	for projectID, entries := range byProject {
		if _, err := s.GetProject(ctx, projectID); errors.Is(err, ErrNotFound) {
			slog.WarnContext(ctx, "the server configuration file names a project that does not exist; its "+what+" are skipped", "project", projectID)
			continue
		} else if err != nil {
			return nil, fmt.Errorf("project %s: %w", projectID, err)
		}
		targets[projectID] = entries
	}
	if len(defaults) > 0 {
		project, err := s.GetDefaultProjectForUser(ctx, defaultUserID)
		switch {
		case errors.Is(err, ErrNotFound):
			slog.WarnContext(ctx, "the server configuration file names the default project, and there is none; its "+what+" are skipped")
		case err != nil:
			return nil, fmt.Errorf("the default project: %w", err)
		default:
			if _, byID := targets[project.ID]; byID {
				slog.WarnContext(ctx, "the server configuration file names the default project by its ID too; the entry under its ID applies", "project", project.ID)
			} else {
				targets[project.ID] = defaults
			}
		}
	}
	for _, projectID := range kept {
		if _, ok := targets[projectID]; !ok {
			targets[projectID] = nil
		}
	}
	return targets, nil
}
