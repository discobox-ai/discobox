package sandboxes

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// The cache keys in an archive are whatever its maker wrote, so an import
// below project_admin is given the importer's own.
func TestAnImportBelowAdminReadsOnlyTheImportersCaches(t *testing.T) {
	creator := model.PersonUserPrefix + "a:member"
	for role, kept := range map[string]bool{model.ProjectRoleAdmin: true, model.ProjectRoleMember: false} {
		key := "somebody-elses"
		sb := &model.Sandbox{ID: "sbx-1", CreatedByUserID: creator}
		sb.Source = &model.GitSource{CacheKey: &key}
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: creator, ProjectRole: role})

		ownImportedCaches(ctx, sb)

		got := *sb.Source.CacheKey
		if (got == key) != kept {
			t.Errorf("%s: cache key = %q", role, got)
		}
		if !kept && got != sourcecache.CreatorKey(sourcecache.SharedKey(got), creator) {
			t.Errorf("%s: cache key %q is not the creator's own", role, got)
		}
	}
}
