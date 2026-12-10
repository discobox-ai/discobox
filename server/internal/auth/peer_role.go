package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// PeerRoleAuthorizer authorizes the calls of a peer enrolled as a viewer or a
// member (ADR 26-12-09-609 §3): a fixed list of routes, in the peer's own
// project, decided by the route and, for a member's writes, by who created
// the box the route names. No grant is read, as the sandbox role reads none
// (ADR 0140 §4).
//
// It answers every request such a peer makes, refusing what the role does not
// list, rather than stepping aside: the authorizers after it admit a user by
// membership or by being authenticated, on routes — enrolling peers, SSH,
// shutting the server down, every project route — the role must never reach
// that way. An admin peer is not its to answer.
type PeerRoleAuthorizer struct {
	Store *store.Store
}

// peerRoleRoute is one route a peer role allows: a method, and the path under
// /projects/{projectId}/ with "*" standing for one segment and a final "**"
// for one or more, as the sandbox role spells them.
type peerRoleRoute struct {
	// method is the route's method, or anyMethod.
	method string
	path   string
	// service, when set, is the only value the route's `service` query
	// parameter may have: Git's info/refs answers both push and fetch.
	service string
	// role is the least role that holds the route.
	role model.PeerRole
	// own marks a route whose first "*" names a box, which must be one the
	// caller created (Sandbox.CreatedByUserID): a member uses only its own
	// boxes.
	own bool
}

// peerRole is both roles' routes. A viewer holds the viewer routes; a member
// holds every route here. Adding a route is widening what every such peer may
// do: ADR 26-12-09-609 §3 lists them.
var peerRole = []peerRoleRoute{
	// The project, its boxes and its sandbox event stream.
	{method: http.MethodGet, path: "", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "events", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*", role: model.PeerRoleViewer},
	// Any box's terminals, read: their listing, records, transcript, screen,
	// events and resource use. A wait is a POST only because it carries a
	// body; it reads (ADR 0137).
	{method: http.MethodGet, path: "sandboxes/*/agent/execs", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/logs", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/screen", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/events", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/resources", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/resources/history", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/resources/stream", role: model.PeerRoleViewer},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/wait", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/exec-events", role: model.PeerRoleViewer},
	// Any box's services and their logs, its provisioning log, and its files,
	// read.
	{method: http.MethodGet, path: "sandboxes/*/agent/services", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*/logs", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/provision/logs", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/stat", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/list", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/content", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/archive", role: model.PeerRoleViewer},
	// The project's pools, narrowed to what a discobox is sent of one (ADR
	// 26-11-23-743, services.PoolToAPI), its skills sources and its harness
	// configurations, which a create is spelled from.
	{method: http.MethodGet, path: "pools", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "pools/*", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "skills-sources", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "harness-configs", role: model.PeerRoleViewer},
	{method: http.MethodGet, path: "harness-configs/*", role: model.PeerRoleViewer},

	// A member creates boxes; the sandboxes service refuses it the fields
	// that would give one authority it does not hold.
	{method: http.MethodPost, path: "sandboxes", role: model.PeerRoleMember},
	// On a box it created: its terminals.
	{method: http.MethodPost, path: "sandboxes/*/agent/execs", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/start", role: model.PeerRoleMember, own: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/attach", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/attach", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/input", role: model.PeerRoleMember, own: true},
	{method: http.MethodDelete, path: "sandboxes/*/agent/execs/*", role: model.PeerRoleMember, own: true},
	// Its files.
	{method: http.MethodPut, path: "sandboxes/*/agent/files/content", role: model.PeerRoleMember, own: true},
	{method: http.MethodPut, path: "sandboxes/*/agent/files/archive", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/mkdir", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/remove", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/move", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/copy", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/metadata", role: model.PeerRoleMember, own: true},
	// Its power, and running its provisioning again.
	{method: http.MethodPost, path: "sandboxes/*/start", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/stop", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/restart", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/suspend", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/repair", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/upgrade", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/reprovision", role: model.PeerRoleMember, own: true},
	// Archiving it, and its name, description and tags. Purge and unarchive
	// stay an admin's, as they are a person's and not a discobox's (ADR
	// 26-11-03-724 §§2, 4).
	{method: http.MethodDelete, path: "sandboxes/*", role: model.PeerRoleMember, own: true},
	{method: http.MethodPatch, path: "sandboxes/*/meta", role: model.PeerRoleMember, own: true},
	// Its services.
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/start", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/stop", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/restart", role: model.PeerRoleMember, own: true},
	// HTTP to its ports, with any method, and its TCP and UDP tunnels.
	{method: anyMethod, path: "sandboxes/*/http/*", role: model.PeerRoleMember, own: true},
	{method: anyMethod, path: "sandboxes/*/http/*/**", role: model.PeerRoleMember, own: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/tcp/attach", role: model.PeerRoleMember, own: true},
	{method: http.MethodGet, path: "sandboxes/*/agent/udp/attach", role: model.PeerRoleMember, own: true},
	// Delivering its source: the pin, the push into its origin, the report
	// that ends the wait (ADR 26-09-24-630 §2), and the pool's anonymous pull
	// of a source's remote (ADR 26-11-24-142 §4). Fetching from an origin or
	// a pool's cache is not delivery, and is not here.
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/pin", role: model.PeerRoleMember, own: true},
	{method: http.MethodGet, path: "sandboxes/*/git-origins/*/info/refs", service: "git-receive-pack", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/git-receive-pack", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/complete-source-push", role: model.PeerRoleMember, own: true},
	{method: http.MethodPost, path: "sandboxes/*/sources/*/pull", role: model.PeerRoleMember, own: true},
}

// peerRoleServerPaths are the server-scoped routes a viewer or a member
// reaches, and only by GET: the read-only catalogs, what the server calls
// itself, and the project listing, which answers its one project.
var peerRoleServerPaths = []string{
	"/harness-definitions",
	"/harness-definitions/",
	"/providers/catalog",
	"/server",
	"/server/peer",
	"/projects",
}

func (a PeerRoleAuthorizer) Authorize(r *http.Request) (bool, error) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || !principal.Limited() {
		return false, nil
	}
	denied := authorizationError{status: http.StatusForbidden, err: fmt.Errorf("a %s peer may not %s %s", principal.Role, r.Method, r.URL.Path)}
	projectID, rest, ok := projectRoute(r.URL.Path)
	if !ok {
		if r.Method == http.MethodGet && matchesAllowedPath(peerRoleServerPaths, r.URL.Path) {
			return true, nil
		}
		return false, denied
	}
	switch projectID {
	case principal.ProjectID:
	case "default":
		// A peer's default project is the one it is enrolled in.
		*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, principal.ProjectID))
	default:
		return false, authorizationError{status: http.StatusForbidden, err: fmt.Errorf("this peer is enrolled in project %s and acts in no other", principal.ProjectID)}
	}
	for _, route := range peerRole {
		if (route.method != anyMethod && route.method != r.Method) || !matchPeerRolePath(route.path, rest) {
			continue
		}
		if route.service != "" && r.URL.Query().Get("service") != route.service {
			continue
		}
		if route.role == model.PeerRoleMember && principal.Role != model.PeerRoleMember {
			return false, denied
		}
		if route.own {
			return a.authorizeOwn(r.Context(), principal, strings.Split(rest, "/")[1])
		}
		return true, nil
	}
	return false, denied
}

// authorizeOwn allows a member's route on a box only when the member created
// it: its user is the box's creator. Another user's box, and one a person
// discobot asserted or the operator created, is theirs.
func (a PeerRoleAuthorizer) authorizeOwn(ctx context.Context, principal Principal, sandboxID string) (bool, error) {
	sandbox, err := a.Store.WithPrimaryRead().GetSandbox(ctx, principal.ProjectID, sandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, authorizationError{status: http.StatusNotFound, err: errors.New("sandbox not found")}
		}
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if sandbox.CreatedByUserID != principal.UserID {
		return false, authorizationError{status: http.StatusForbidden, err: fmt.Errorf("discobox %s was created by another user; a member uses only the discoboxes it created", sandbox.ID)}
	}
	return true, nil
}

// matchPeerRolePath is matchRolePath, with the empty pattern standing for the
// project itself.
func matchPeerRolePath(pattern, path string) bool {
	if pattern == "" {
		return path == ""
	}
	return matchRolePath(pattern, path)
}
