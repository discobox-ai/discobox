package sandboxes

import (
	"context"
	"net/http"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
)

// ProtectSandbox keeps the sandbox from being archived or purged, by anyone,
// until a person clears it (ADR 26-12-21-993). Which callers may protect it is
// the role tables' to say: whoever may archive it (§2). The store refuses an
// archived sandbox, or one being deleted, under the lock an archive takes.
func (s *Service) ProtectSandbox(ctx context.Context, projectID, sandboxID string) error {
	return apperrors.NotFound(s.store.SetSandboxProtected(ctx, projectID, sandboxID, true), "sandbox not found")
}

// UnprotectSandbox clears the sandbox's protection. Only a person clears it
// (ADR 26-12-21-993 §3): a discobox is refused whatever it leads, and a
// workload whatever it created. The role tables already keep both off the
// route; this holds whoever reaches the service.
func (s *Service) UnprotectSandbox(ctx context.Context, projectID, sandboxID string) error {
	if principal, ok := auth.PrincipalFromContext(ctx); !ok || !principal.Person() {
		return apperrors.NewStatusError(http.StatusForbidden, "only a person can clear a sandbox's protection")
	}
	return apperrors.NotFound(s.store.SetSandboxProtected(ctx, projectID, sandboxID, false), "sandbox not found")
}
