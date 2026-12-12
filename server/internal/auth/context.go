package auth

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
)

type principalKey struct{}

// Principal identifies the authenticated caller.
type Principal struct {
	Type   string
	UserID string
	PoolID string
	// SandboxID and ProjectID name the sandbox a sandbox principal is, and the
	// project it may act in (ADR 0140 §3). UserID on a sandbox principal is the
	// user who created the sandbox, whose authority what it creates carries.
	SandboxID string
	ProjectID string
	// Issuer names who asserted a user principal, when someone did: discobot,
	// for the person a request is for (ADR 26-10-07-005 §2). Such a principal
	// acts only in ProjectID, which discobot signed, and is not checked
	// against member rows; discobox keeps no users of its own. Empty for the
	// default user and for pool and sandbox principals.
	Issuer string
	// IrohPeer is the enrolled iroh identity a user principal was
	// authenticated by (IrohPeerAuthenticator), when it was. Empty otherwise.
	IrohPeer string
	// Role is what a peer enrolled in a project may do there (ADR
	// 26-12-09-609 §3), as the user its enrollment names, in ProjectID. Empty
	// for every other principal, including a peer enrolled on the whole
	// server, which acts as the default user.
	Role   model.PeerRole
	Scopes []string
}

type irohPeerKey struct{}

// WithIrohPeer marks a connection's context with the iroh identity its peer
// proved at admission, for IrohPeerAuthenticator to check per request.
func WithIrohPeer(ctx context.Context, peer endpoint.IrohID) context.Context {
	return context.WithValue(ctx, irohPeerKey{}, peer)
}

func irohPeerFromContext(ctx context.Context) (endpoint.IrohID, bool) {
	peer, ok := ctx.Value(irohPeerKey{}).(endpoint.IrohID)
	return peer, ok
}

type carrierPoolKey struct{}

// WithCarrierPool marks a connection's context as a pool's control-plane
// stream: one its guest opened over a channel the server holds to it, pushed
// to the carrier hub (ADR 26-10-30-875 §3). Every request on it must be that
// pool's own, or a sandbox call that pool forwards.
func WithCarrierPool(ctx context.Context, poolID string) context.Context {
	return context.WithValue(ctx, carrierPoolKey{}, poolID)
}

func carrierPoolFromContext(ctx context.Context) (string, bool) {
	poolID, ok := ctx.Value(carrierPoolKey{}).(string)
	return poolID, ok
}

const (
	PrincipalTypeUser = "user"
	PrincipalTypePool = "pool"
	// PrincipalTypeSandbox is a sandbox's own call, forwarded by the pool that
	// hosts it. It holds the sandbox role and nothing else.
	PrincipalTypeSandbox = "sandbox"

	ScopeAll = "*"
)

// WithPrincipal returns a context carrying the authenticated principal.
func WithPrincipal(ctx context.Context, principal Principal) context.Context {
	principal.Type = strings.TrimSpace(principal.Type)
	principal.UserID = strings.TrimSpace(principal.UserID)
	principal.PoolID = strings.TrimSpace(principal.PoolID)
	principal.SandboxID = strings.TrimSpace(principal.SandboxID)
	principal.ProjectID = strings.TrimSpace(principal.ProjectID)
	principal.Issuer = strings.TrimSpace(principal.Issuer)
	principal.IrohPeer = strings.TrimSpace(principal.IrohPeer)
	principal.Role = model.PeerRole(strings.TrimSpace(string(principal.Role)))
	principal.Scopes = normalizeScopes(principal.Scopes)
	return context.WithValue(ctx, principalKey{}, principal)
}

// PrincipalFromContext returns the authenticated principal carried by ctx.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	if ctx == nil {
		return Principal{}, false
	}
	principal, ok := ctx.Value(principalKey{}).(Principal)
	return principal, ok
}

// UserID returns the authenticated user ID carried by ctx.
func UserID(ctx context.Context) (string, error) {
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.Type != PrincipalTypeUser || principal.UserID == "" {
		return "", fmt.Errorf("authenticated user is required")
	}
	return principal.UserID, nil
}

// ActingUserID is the user a call acts as: a user's own ID, or for a sandbox
// the user who created it. What a sandbox creates is created as that user
// (ADR 0140 §4); the sandbox is recorded as the one that did it.
func ActingUserID(ctx context.Context) (string, error) {
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.UserID == "" || (principal.Type != PrincipalTypeUser && principal.Type != PrincipalTypeSandbox) {
		return "", fmt.Errorf("authenticated user or sandbox is required")
	}
	return principal.UserID, nil
}

// Asserted reports whether the principal is a person another service vouched
// for (see Issuer), rather than one this server authenticated itself.
func (p Principal) Asserted() bool {
	return p.Type == PrincipalTypeUser && p.Issuer != ""
}

// NamedPeer reports whether the principal is a peer enrolled in a project,
// acting there as the user its enrollment names (ADR 26-12-09-609 §2): its
// project is decided by its enrollment, never by member rows.
func (p Principal) NamedPeer() bool {
	return p.Type == PrincipalTypeUser && p.Role != "" && strings.HasPrefix(p.UserID, model.PeerUserIDPrefix)
}

// ProjectBound reports whether the principal acts in one project its
// credential names, rather than in what its membership reaches: a person
// discobot asserted, or a peer enrolled in a project. Such a principal holds
// no part of the server beyond the read-only catalogs.
func (p Principal) ProjectBound() bool {
	return p.Asserted() || p.NamedPeer()
}

// Limited reports whether the principal holds a role narrower than its
// project: a viewer or a member peer (ADR 26-12-09-609 §3). What such a
// principal is sent is narrowed as a discobox's is.
func (p Principal) Limited() bool {
	return p.Type == PrincipalTypeUser && (p.Role == model.PeerRoleViewer || p.Role == model.PeerRoleMember)
}

// HasScope reports whether the principal carries the requested authorization
// scope. ScopeAll grants every scope, and suffix wildcards grant one prefix.
func (p Principal) HasScope(scope string) bool {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return true
	}
	for _, candidate := range p.Scopes {
		switch candidate {
		case ScopeAll, scope:
			return true
		default:
			prefix, ok := strings.CutSuffix(candidate, ":*")
			if ok && strings.HasPrefix(scope, prefix+":") {
				return true
			}
		}
	}
	return false
}

func normalizeScopes(scopes []string) []string {
	out := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		scope = strings.TrimSpace(scope)
		if scope == "" || slices.Contains(out, scope) {
			continue
		}
		out = append(out, scope)
	}
	return out
}

// Actor is who a change made by the principal is recorded as having made it,
// as a binding's history records it (ADR 26-10-27-880 §6). A sandbox acts as
// the user who created it but is recorded as itself: the change was its doing
// (ADR 0140 §4). A change no principal made is the system's.
func (p Principal) Actor() string {
	switch {
	case p.Type == PrincipalTypeSandbox && p.SandboxID != "":
		return p.SandboxID
	case p.UserID != "":
		return p.UserID
	case p.PoolID != "":
		return p.PoolID
	}
	return model.SecretBindingActorSystem
}

// ActorFromContext is the Actor of the request's principal, or the system's
// when there is none.
func ActorFromContext(ctx context.Context) string {
	principal, _ := PrincipalFromContext(ctx)
	return principal.Actor()
}

// DirectUser returns the person this server authenticated itself, holding
// the whole server: the default user, however it arrived. A pool agent, a
// sandbox, a person another service vouches for (Asserted), and a peer
// enrolled in one project (ADR 26-12-09-609 §4) are not one.
func DirectUser(ctx context.Context) (Principal, bool) {
	p, ok := PrincipalFromContext(ctx)
	return p, ok && p.Type == PrincipalTypeUser && p.UserID != "" && !p.ProjectBound() && !p.Limited()
}
