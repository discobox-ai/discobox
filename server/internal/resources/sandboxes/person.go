package sandboxes

import (
	"context"
	"net/http"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// Only a project_admin gives a discobox more access: its secrets, written in
// the request or bound, its calls on the discobox API, its own egress level,
// and its passthrough, even on a member's own discobox (ADR 26-12-14-049 §2).

// personBelowAdmin reports whether the request is a person's who is not the
// project's admin. A discobox calling the API is held to the sandbox role's
// own rules.
func personBelowAdmin(ctx context.Context) bool {
	principal, ok := auth.PrincipalFromContext(ctx)
	return ok && principal.Type == auth.PrincipalTypePerson && principal.Lacks(model.ProjectRoleAdmin)
}

// refuseMoreAccess refuses a person below project_admin who asks for any of
// what is named.
func refuseMoreAccess(ctx context.Context, asked ...accessAsked) error {
	if !personBelowAdmin(ctx) {
		return nil
	}
	for _, field := range asked {
		if field.set {
			return apperrors.NewStatusError(http.StatusForbidden, "only a project_admin sets a discobox's "+field.name)
		}
	}
	return nil
}

// accessAsked is one way a request asks for more access, and whether it does.
type accessAsked struct {
	name string
	set  bool
}

// refuseAnothers refuses a person below project_admin a discobox they did not
// create. Authorization has held the route to it already; this holds what a
// request names in its body to it too.
func (s *Service) refuseAnothers(ctx context.Context, projectID, sandboxID string) error {
	if !personBelowAdmin(ctx) {
		return nil
	}
	principal, _ := auth.PrincipalFromContext(ctx)
	box, err := s.store.GetSandbox(ctx, projectID, sandboxID)
	if err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	if box.CreatedByUserID != principal.UserID {
		return apperrors.NewStatusError(http.StatusForbidden, "only your own discoboxes: this one is not yours")
	}
	return nil
}

// ownSourceCaches gives a discobox whose creator is a person who is not the
// project's admin, or a discobox such a person created, source caches of the
// creator's own.
func ownSourceCaches(ctx context.Context, creator string, source *model.GitSource, refs model.SourceCodeReferences) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || !principal.Lacks(model.ProjectRoleAdmin) {
		return
	}
	for _, entry := range sandboxGitSources(source, refs) {
		if entry.source.CacheKey == nil {
			continue
		}
		key := sourcecache.CreatorKey(*entry.source.CacheKey, creator)
		entry.source.CacheKey = &key
		entry.store()
	}
}

// ownImportedCaches names the source caches of an imported discobox whose
// importer is below project_admin, from what the sources are rather than from
// the archive's cache keys: a key in an archive may name another discobox's
// cache.
func ownImportedCaches(ctx context.Context, sb *model.Sandbox) {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || !principal.Lacks(model.ProjectRoleAdmin) {
		return
	}
	for _, entry := range sandboxGitSources(sb.Source, sb.SourceCodeReferences) {
		if entry.source.CacheKey == nil && entry.source.Delivery != model.GitSourceDeliveryCache {
			continue
		}
		slug := ""
		if entry.source.Slug != nil {
			slug = *entry.source.Slug
		}
		key := sourcecache.CreatorKey(sourceCacheKey(sb.ID, slug, sb.Origin, entry.source), sb.CreatedByUserID)
		entry.source.CacheKey = &key
		entry.store()
	}
}
