package auth

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/pkg/execcaller"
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
	// Issuer identifies a principal’s external authority. For an asserted
	// user it is discobot (ADR 26-10-07-005 §2). For a workload it is the
	// configured OIDC issuer URL (ADR 26-12-02-549).
	Issuer string
	// IrohPeer is the enrolled iroh identity a user principal was
	// authenticated by (IrohPeerAuthenticator), when it was. Empty otherwise.
	IrohPeer string
	// SSHKey is the key a user principal's SSH connection was admitted by: a
	// project key's ID, or the fingerprint of a line of the server's
	// authorized_keys. Empty otherwise.
	SSHKey string
	// ProjectRole is the role a person holds in the project the request is
	// for (ADR 26-12-14-049 §2), and for a sandbox a person created, the role
	// that person holds in its project. Set by authorization, not
	// authentication; empty for everyone else.
	ProjectRole string
	Scopes      []string
	// Expires is when the credential the principal was authenticated by
	// stops vouching for it: a discobot assertion's or a person's token's expiry. Zero for one that
	// does not expire, or is checked again per request by its own means. What
	// the server does for the principal after its request, such as a
	// project's Rex endpoint acting for a client that outlives the request,
	// stops then.
	Expires time.Time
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
	PrincipalTypeUser     = "user"
	PrincipalTypePool     = "pool"
	PrincipalTypeWorkload = "workload"
	// PrincipalTypeSandbox is a sandbox's own call, forwarded by the pool that
	// hosts it. It holds the sandbox role and nothing else.
	PrincipalTypeSandbox = "sandbox"
	// PrincipalTypePerson is someone a people issuer's token names, held to
	// their role in each project (ADR 26-12-14-049 §1). It is a type of its
	// own so that whatever asks for a user, which is the operator, refuses a
	// person until it has been decided for them.
	PrincipalTypePerson = "person"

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
	principal.SSHKey = strings.TrimSpace(principal.SSHKey)
	principal.Scopes = normalizeScopes(principal.Scopes)
	if principal.HeldToRole() {
		ctx = model.WithPersonWrite(ctx)
	}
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

// PersonUserPrefix starts every person's user ID, and nothing else's.
const PersonUserPrefix = model.PersonUserPrefix

// PersonUserID is the ID of the person an issuer's subject names.
func PersonUserID(issuer, subject string) string {
	return PersonUserPrefix + url.QueryEscape(issuer) + ":" + url.QueryEscape(subject)
}

// IsPersonID reports whether userID is a person's.
func IsPersonID(userID string) bool { return model.IsPersonID(userID) }

// Lacks reports whether the principal is a person, or a sandbox a person
// created, holding less than need in the request's project. Everyone else is
// held to rules of their own and lacks nothing here (ADR 26-12-14-049 §2).
// A person with no role recorded on the principal lacks every role.
func (p Principal) Lacks(need string) bool {
	if !p.HeldToRole() {
		return false
	}
	return !model.ProjectRoleAllows(p.ProjectRole, need)
}

// HeldToRole reports whether a project role bounds what the principal may do:
// a person, or a sandbox a person created.
func (p Principal) HeldToRole() bool {
	return p.Type == PrincipalTypePerson || (p.Type == PrincipalTypeSandbox && IsPersonID(p.UserID))
}

// MayReadPrivate reports whether the principal may read what only a
// sandbox's creator and a project's admins do: the values of its environment
// variables, and its prompt (ADR 26-12-14-049 §2). creator is the sandbox's.
func (p Principal) MayReadPrivate(creator string) bool {
	return !p.Lacks(model.ProjectRoleAdmin) || (!p.Lacks(model.ProjectRoleMember) && creator == p.UserID)
}

// Person reports whether the principal is a person, or the operator: someone
// who answers what only a human does.
func (p Principal) Person() bool {
	return (p.Type == PrincipalTypeUser || p.Type == PrincipalTypePerson) && p.UserID != ""
}

// ActingUserID is the user a call acts as: a user's or person's own ID, or for a sandbox
// the user who created it. What a sandbox creates is created as that user
// (ADR 0140 §4); the sandbox is recorded as the one that did it.
func ActingUserID(ctx context.Context) (string, error) {
	principal, ok := PrincipalFromContext(ctx)
	if !ok || principal.UserID == "" || (principal.Type != PrincipalTypeUser && principal.Type != PrincipalTypeSandbox && principal.Type != PrincipalTypeWorkload && principal.Type != PrincipalTypePerson) {
		return "", fmt.Errorf("authenticated user, sandbox or workload is required")
	}
	return principal.UserID, nil
}

// Asserted reports whether the principal is a person another service vouched
// for (see Issuer), rather than one this server authenticated itself.
func (p Principal) Asserted() bool {
	return p.Type == PrincipalTypeUser && p.Issuer != ""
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

// ExecCaller is the principal as an exec in a box records who acted on it, for
// reason (ADR 26-12-21-903 §2). Like Actor, it names a sandbox as itself, with
// the user whose authority it carries beside it. A principal that has no way
// into a box, a pool's among them, is the zero Caller, which the box records
// as unknown.
func (p Principal) ExecCaller(reason string) execcaller.Caller {
	caller := execcaller.Caller{ID: p.UserID, Reason: reason}
	switch p.Type {
	case PrincipalTypeUser:
		caller.Kind = execcaller.KindUser
		// A person's SSH key authenticates its owner, whose ID is a person's.
		if IsPersonID(p.UserID) {
			caller.Kind = execcaller.KindPerson
		}
	case PrincipalTypePerson:
		caller.Kind = execcaller.KindPerson
	case PrincipalTypeWorkload:
		caller.Kind = execcaller.KindWorkload
	case PrincipalTypeSandbox:
		caller.Kind = execcaller.KindSandbox
		caller.ID, caller.User = p.SandboxID, p.UserID
	default:
		return execcaller.Caller{}
	}
	switch {
	case p.SSHKey != "":
		caller.Credential = execcaller.SSHKeyCredential(p.SSHKey)
	case p.IrohPeer != "":
		caller.Credential = execcaller.PeerCredential(p.IrohPeer)
	}
	return caller
}

// ActorFromContext is the Actor of the request's principal, or the system's
// when there is none.
func ActorFromContext(ctx context.Context) string {
	principal, _ := PrincipalFromContext(ctx)
	return principal.Actor()
}

// DirectUser returns the person this server authenticated itself. A pool
// agent, a sandbox, and a person another service vouches for (Asserted) are
// not one.
func DirectUser(ctx context.Context) (Principal, bool) {
	p, ok := PrincipalFromContext(ctx)
	return p, ok && p.Type == PrincipalTypeUser && p.UserID != "" && !p.Asserted()
}
