package sandboxes

import (
	"context"
	"net/http"
	"time"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// childRecheckInterval is how often open child requests are rechecked. No
// writer of what a child's authority reads asks for a recheck, so a revocation
// waits this long, plus the read. A read that hangs ends every child request
// once auth.Holds stops waiting for it, after 10 seconds.
const childRecheckInterval = 100 * time.Millisecond

// childHold is one open child request: the authority it uses, and the version
// it was admitted at.
type childHold struct {
	authority store.ChildAuthority
	version   string
}

var (
	errChildAuthorityChanged = apperrors.NewStatusError(http.StatusForbidden, "this discobox's authority over the discobox it was acting on changed")
	errChildAuthorityUnknown = apperrors.NewStatusError(http.StatusServiceUnavailable, "this discobox's authority over the discobox it was acting on could not be checked")
)

// childAuthorities is the auth.HoldSource of open child requests: the
// authority each depends on now, read together, so requests that share an
// authority cost no more than one.
type childAuthorities struct {
	store *store.Store
}

// Refused is auth.HoldSource. A check that cannot answer refuses every
// request (ADR 26-11-04-684 §5).
func (c childAuthorities) Refused(ctx context.Context, subjects []any) []error {
	out := make([]error, len(subjects))
	seen := map[store.ChildAuthority]bool{}
	var authorities []store.ChildAuthority
	for _, subject := range subjects {
		if hold, ok := subject.(childHold); ok && !seen[hold.authority] {
			seen[hold.authority] = true
			authorities = append(authorities, hold.authority)
		}
	}
	versions, err := c.store.ChildAuthorityVersions(ctx, authorities)
	for i, subject := range subjects {
		hold, ok := subject.(childHold)
		switch {
		case err != nil || !ok:
			out[i] = errChildAuthorityUnknown
		case versions[hold.authority] != hold.version:
			out[i] = errChildAuthorityChanged
		}
	}
	return out
}
