package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Authorizer authorizes an authenticated request. It returns ok=false when it
// does not apply to the request, allowing the next authorizer to try.
//
// Authorizers should assert that a request is in a positively identified scope,
// not that it is outside another scope. Negative assertions such as "not a
// pool-agent route" can unintentionally authorize new or misspelled routes.
type Authorizer interface {
	Authorize(*http.Request) (bool, error)
}

// Authorizers is the server's authorization chain, in the order it runs: the
// first to admit a request serves it. Its tests run this list, not a copy, so
// an order that breaks a role fails them.
func Authorizers(st *store.Store) []Authorizer {
	return []Authorizer{
		// First, so a sandbox is held to its role before any authorizer that
		// admits every authenticated principal.
		SandboxRoleAuthorizer{Store: st},
		// Next, and for the same reason: a viewer or member peer is held to
		// its role before membership or being authenticated admits it. The
		// authorizers after it refuse such a peer themselves too, so the
		// order is not the only thing holding it.
		PeerRoleAuthorizer{Store: st},
		ProjectAuthorizer{Store: st},
		PoolRouteAuthorizer{},
		SSHConnectAuthorizer{},
		AuthenticatedAuthorizer{},
	}
}

// ProjectAuthorizer authorizes user membership for project-scoped routes and
// resolves /projects/default for downstream handlers.
type ProjectAuthorizer struct {
	Store *store.Store
}

func (a ProjectAuthorizer) Authorize(r *http.Request) (bool, error) {
	projectID, ok := projectIDFromPath(r.URL.Path)
	if !ok {
		return false, nil
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type != PrincipalTypeUser || principal.UserID == "" {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("project access requires a user")}
	}
	// A viewer or member is answered by its role's routes alone
	// (PeerRoleAuthorizer); reaching here means its role does not hold this
	// route, whatever order the chain runs in.
	if principal.Limited() {
		return false, refuseLimitedPeer(principal, r)
	}
	// A person discobot vouches for acts in the one project discobot signed,
	// and "default" means that one. Who is in which project is discobot's to
	// know, so no member row is read (ADR 26-10-07-005 §2). A peer enrolled
	// in a project acts in that one alike: its enrollment, not membership,
	// says where (ADR 26-12-09-609 §4).
	if principal.ProjectBound() {
		grant := "the discobot assertion"
		if principal.NamedPeer() {
			grant = "this peer's enrollment"
		}
		if principal.ProjectID == "" {
			return false, authorizationError{status: http.StatusForbidden, err: errors.New(grant + " names no project")}
		}
		if projectID == "default" {
			*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, principal.ProjectID))
			return true, nil
		}
		if projectID != principal.ProjectID {
			return false, authorizationError{status: http.StatusForbidden, err: errors.New(grant + " is for another project")}
		}
		return true, nil
	}
	if projectID == "default" {
		project, err := a.Store.GetDefaultProjectForUser(r.Context(), principal.UserID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return false, authorizationError{status: http.StatusNotFound, err: errors.New("default project not found")}
			}
			return false, authorizationError{status: http.StatusInternalServerError, err: err}
		}
		projectID = project.ID
		*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, projectID))
	}
	member, err := a.Store.IsProjectMember(r.Context(), projectID, principal.UserID)
	if err != nil {
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if !member {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("project access denied")}
	}
	return true, nil
}

// SandboxRoleAuthorizer authorizes a sandbox's own calls against the sandbox
// role (ADR 0140 §4): a fixed list of routes, in the sandbox's own project, and
// nothing else, for a sandbox that may call the discobox API at all
// (Sandbox.DiscoboxAPI, ADR 26-10-27-880 §9). It is decided by the route, and
// for some routes by what the route names: a discobox, only one the caller
// created, and a secret request, only when a discobox the caller leads filed
// it (ADR 26-09-30-782 §2).
//
// It answers every request a sandbox principal makes, refusing what the role
// does not list, rather than stepping aside. The authorizers after it answer
// any authenticated principal on some routes — enrolling peers, registering a
// pool — which a sandbox must never reach by being authenticated.
type SandboxRoleAuthorizer struct {
	Store *store.Store
}

// sandboxRoleRoute is one route the sandbox role allows: a method, and the
// path under /projects/{projectId}/ with "*" standing for one segment and a
// final "**" for one or more.
type sandboxRoleRoute struct {
	// method is the route's method, or anyMethod.
	method string
	path   string
	// service, when set, is the only value the route's `service` query
	// parameter may have: Git's info/refs answers both push and fetch.
	service string
	// names is what the route's first "*" names, which is checked before the
	// call is let through. The zero value names nothing that is checked.
	names named
}

// anyMethod is a role route that allows every method: HTTP to a discobox's
// port carries whatever the service behind it answers.
const anyMethod = ""

// named is what a role route's first "*" names, and what that asks of it.
type named int

const (
	// The zero value asks nothing of what a route names.
	_ named = iota
	// childDiscobox: the path names a discobox the caller leads
	// (ADR 26-10-27-880 §9).
	childDiscobox
	// ownedRequest: the path names a secret request filed by a discobox the
	// caller created — the request's owner (ADR 26-09-30-782 §2).
	ownedRequest
	// ownAdoption is a request filed by the caller itself.
	ownAdoption
	ownAPIAccess
	// withinCaller: the path names a discobox the caller leads, as
	// childDiscobox does, that reaches nothing the caller cannot
	// (ADR 26-10-01-032 §4). It marks every route that writes to a discobox or
	// sends into it — typing into its terminals, HTTP to its ports, powering
	// it, running its services, writing its meta, delivering its source —
	// since each would let a restricted discobox reach the world through a
	// wider one; and archiving it, which sends nothing in but is a write, held
	// to the caller's reach as every other write is (ADR 26-11-03-724 §1). A
	// read brings data to the caller, never out of it, and stays
	// childDiscobox.
	withinCaller
)

// sandboxRole is the sandbox role. Adding a route here is widening what every
// sandbox that may call the discobox API may do. ADR 0140 §4 lists it; the
// routes ADR 26-10-14-320 §3 added stay, and ADR 26-10-27-880 §9 keeps them
// while holding every route that names a discobox to the ones the caller
// created. The pool forwards every sandbox's call to the API, so this role,
// behind authorizeDiscoboxAPI, is where a sandbox without DiscoboxAPI is
// refused.
var sandboxRole = []sandboxRoleRoute{
	{method: http.MethodGet, path: "sandboxes/*/sources/*/reset", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/sources/*/reset", names: withinCaller},
	{method: http.MethodGet, path: "sandboxes/*/skills", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/skills", names: withinCaller},
	{method: http.MethodGet, path: "sandboxes"},
	{method: http.MethodPost, path: "sandboxes"},
	// The project's sandbox event stream, whole, as the listing above is,
	// and a box narrows the stream to the boxes it watches itself (ADR
	// 26-11-01-560 §1). An event also carries each box's pending approval
	// IDs and kinds and its offered harness change, which the listing does
	// not; its refused credentials are withheld from a box's stream by the
	// sandboxes resource (ADR 26-12-02-358 §3).
	{method: http.MethodGet, path: "events"},
	{method: http.MethodGet, path: "sandboxes/*", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/secret-bindings", names: childDiscobox},
	// Delivering a source into a discobox: the push into its origin, and the
	// report that ends its wait (ADR 26-09-24-630 §2). Fetching from an origin
	// is not delivery, and is not here.
	{method: http.MethodGet, path: "sandboxes/*/git-origins/*/info/refs", service: "git-receive-pack", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/git-receive-pack", names: withinCaller},
	// The pin that precedes that push: the refs of the delivery the pool's
	// cache already holds, where the caller's own sources reach them (ADR
	// 26-10-10-545 §§3, 7). What a cache remembers of a remote is a project
	// member's to fetch, and is not here.
	{method: http.MethodPost, path: "sandboxes/*/git-origins/*/pin", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/complete-source-push", names: withinCaller},
	// Having the pool pull a source's remote, anonymously: a refresh of a
	// delivered source's record of its remote, as a pool already pulls any
	// public HTTPS remote for a create (ADR 26-11-24-142 §4). The service
	// refuses a credential from a sandbox; a box never lends.
	{method: http.MethodPost, path: "sandboxes/*/sources/*/pull", names: withinCaller},
	// Reading and typing into a discobox's terminals (ADR 26-10-01-397 §1),
	// and reading one's record, transcript, and events.
	{method: http.MethodGet, path: "sandboxes/*/agent/execs", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/logs", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/events", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/screen", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/wait", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/input", names: withinCaller},
	// Child commands and files (ADR 26-11-04-684). Attach is a write.
	{method: http.MethodPost, path: "sandboxes/*/agent/execs", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/start", names: withinCaller},
	{method: http.MethodGet, path: "sandboxes/*/agent/execs/*/attach", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/execs/*/attach", names: withinCaller},
	{method: http.MethodDelete, path: "sandboxes/*/agent/execs/*", names: withinCaller},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/stat", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/list", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/content", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/files/archive", names: childDiscobox},
	{method: http.MethodPut, path: "sandboxes/*/agent/files/content", names: withinCaller},
	{method: http.MethodPut, path: "sandboxes/*/agent/files/archive", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/mkdir", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/remove", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/move", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/copy", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/files/metadata", names: withinCaller},
	// Starting, stopping, and restarting a discobox (ADR 26-10-02-478 §1), and
	// repairing or upgrading it onto the image its harness config resolves to.
	{method: http.MethodPost, path: "sandboxes/*/start", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/stop", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/restart", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/repair", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/upgrade", names: withinCaller},
	// Running a discobox's failed provisioning again, in place (ADR
	// 26-11-11-560 §5). It applies only bundles the discobox is pinned to.
	{method: http.MethodPost, path: "sandboxes/*/agent/reprovision", names: withinCaller},
	// Reading a discobox's provisioning log, as its terminals' output is read.
	{method: http.MethodGet, path: "sandboxes/*/agent/provision/logs", names: childDiscobox},
	// Archiving a discobox, which keeps its data for the project's retention
	// (ADR 26-11-03-724 §1). Purge, which destroys the data at once, and
	// unarchive, how a person takes an archive back, stay a person's and are
	// not here (§§2, 4).
	{method: http.MethodDelete, path: "sandboxes/*", names: withinCaller},
	// Changing a discobox's name, description and tags (ADR 26-10-08-447 §1).
	{method: http.MethodPatch, path: "sandboxes/*/meta", names: withinCaller},
	// Setting a discobox's passthrough within the caller's own (ADR
	// 26-10-31-819 §5). The update service refuses every other field to the
	// sandbox role, and passthrough the caller does not hold.
	{method: http.MethodPatch, path: "sandboxes/*", names: withinCaller},
	// A discobox's services: reading them and their logs, and starting,
	// stopping, and restarting the commands it declares.
	{method: http.MethodGet, path: "sandboxes/*/agent/services", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/agent/services/*/logs", names: childDiscobox},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/start", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/stop", names: withinCaller},
	{method: http.MethodPost, path: "sandboxes/*/agent/services/*/restart", names: withinCaller},
	// HTTP to any port of a discobox, with any method.
	{method: anyMethod, path: "sandboxes/*/http/*", names: withinCaller},
	{method: anyMethod, path: "sandboxes/*/http/*/**", names: withinCaller},
	// The secrets it was delegated, and no others (ADR 26-09-30-782 §3): the
	// listing is filtered to them where it is served, so a discobox can name
	// what it may hand on and see nothing else of the project's credentials.
	// It carries names and bindings, never a value.
	{method: http.MethodGet, path: "secrets"},
	// The requests of the discoboxes it leads, and no others (ADR
	// 26-09-30-782 §2). The listing is filtered to them where it is served,
	// since a route cannot filter what it answers with.
	{method: http.MethodGet, path: "secret-requests"},
	{method: http.MethodGet, path: "secret-requests/*", names: ownedRequest},
	{method: http.MethodPost, path: "secret-requests/*/approve", names: ownedRequest},
	{method: http.MethodPost, path: "secret-requests/*/deny", names: ownedRequest},
	// The project's skills sources, which a discobox creating discoboxes
	// copies into each create as a person's client does (ADR 26-10-14-894
	// §1). Adding and removing them are a member's.
	{method: http.MethodGet, path: "skills-sources"},
	// The project's pools, so a create names one and is spelled for its
	// platform (ADR 26-11-23-743 §1). What a discobox is sent of one is
	// narrowed where it is served (§2); every other pool route is a person's.
	{method: http.MethodGet, path: "pools"},
	{method: http.MethodGet, path: "pools/*"},
	{method: http.MethodPost, path: "api-access-requests"},
	{method: http.MethodGet, path: "api-access-requests"},
	{method: http.MethodGet, path: "api-access-requests/*", names: ownAPIAccess},
	{method: http.MethodPost, path: "adoption-requests"},
	{method: http.MethodGet, path: "adoption-requests"},
	{method: http.MethodGet, path: "adoption-requests/*", names: ownAdoption},
	{method: http.MethodPost, path: "sandboxes/*/release", names: childDiscobox},
}

func (a SandboxRoleAuthorizer) Authorize(r *http.Request) (bool, error) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type != PrincipalTypeSandbox {
		return false, nil
	}
	denied := authorizationError{status: http.StatusForbidden, err: fmt.Errorf("sandbox role permission required for %s %s", r.Method, r.URL.Path)}
	projectID, rest, ok := projectRoute(r.URL.Path)
	if !ok {
		return false, denied
	}
	switch projectID {
	case principal.ProjectID:
	case "default":
		// A sandbox's default project is its own.
		*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, principal.ProjectID))
	default:
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("a sandbox may only act in its own project")}
	}
	if ok, err := a.authorizeDiscoboxAPI(r, principal); !ok || err != nil {
		return ok, err
	}
	for _, route := range sandboxRole {
		if (route.method != anyMethod && route.method != r.Method) || !matchRolePath(route.path, rest) {
			continue
		}
		if route.service != "" && r.URL.Query().Get("service") != route.service {
			continue
		}
		segment := strings.Split(rest, "/")[1:]
		switch route.names {
		case childDiscobox:
			return a.AuthorizeChild(r.Context(), principal, segment[0], false, r.Method+" "+route.path)
		case withinCaller:
			return a.AuthorizeChild(r.Context(), principal, segment[0], true, r.Method+" "+route.path)
		case ownAdoption:
			req, err := a.Store.GetAdoptionRequest(r.Context(), principal.ProjectID, segment[0])
			if err != nil {
				return false, err
			}
			if req.RequesterSandboxID != principal.SandboxID {
				return false, denied
			}
			return true, nil
		case ownAPIAccess:
			req, err := a.Store.GetAPIAccessRequest(r.Context(), principal.ProjectID, segment[0])
			if err != nil {
				return false, err
			}
			if req.RequesterSandboxID != principal.SandboxID {
				return false, denied
			}
			return true, nil
		case ownedRequest:
			return a.authorizeOwnedRequest(r, principal, segment[0])
		}
		return true, nil
	}
	return false, denied
}

// The refusals a sandbox caller is given, the same at the HTTP gate
// (authorizeDiscoboxAPI) and at service entry (AuthorizeChild). One without
// the API is told how to ask for it; one being deleted has nothing to ask.
var (
	errCallerDeleted = errors.New("the calling discobox has been deleted")
	errNoDiscoboxAPI = errors.New("this discobox may not call the discobox API; ask a person for it with `discobox api-access request --reason <why>`")
)

// authorizeDiscoboxAPI refuses every call from a sandbox that may not call
// the discobox API (ADR 26-10-27-880 §9). The pool forwards any sandbox's call
// to the API's host; this is where one without the flag is turned away.
func (a SandboxRoleAuthorizer) authorizeDiscoboxAPI(r *http.Request, principal Principal) (bool, error) {
	caller, err := a.Store.WithPrimaryRead().GetSandbox(r.Context(), principal.ProjectID, principal.SandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, authorizationError{status: http.StatusForbidden, err: errors.New("the calling discobox no longer exists")}
		}
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	_, rest, _ := projectRoute(r.URL.Path)
	requestAccess := (rest == "api-access-requests" && (r.Method == http.MethodPost || r.Method == http.MethodGet)) || (matchRolePath("api-access-requests/*", rest) && r.Method == http.MethodGet)
	if caller.DesiredState == model.DesiredStateDeleted {
		return false, authorizationError{status: http.StatusForbidden, err: errCallerDeleted}
	}
	if !caller.DiscoboxAPI && !requestAccess {
		return false, authorizationError{status: http.StatusForbidden,
			err: errNoDiscoboxAPI}
	}
	return true, nil
}

// AuthorizeChild enforces the live sandbox boundary at HTTP and service entry.
// Authority is current direct parenthood, regardless of immutable creator.
func (a SandboxRoleAuthorizer) AuthorizeChild(ctx context.Context, principal Principal, sandboxID string, write bool, operation string) (bool, error) {
	primary := a.Store.WithPrimaryRead()
	caller, err := primary.GetSandbox(ctx, principal.ProjectID, principal.SandboxID)
	if err != nil {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("the calling discobox no longer exists")}
	}
	if caller.DesiredState == model.DesiredStateDeleted {
		return false, authorizationError{status: http.StatusForbidden, err: errCallerDeleted}
	}
	if !caller.DiscoboxAPI {
		return false, authorizationError{status: http.StatusForbidden, err: errNoDiscoboxAPI}
	}
	target, err := primary.GetSandbox(ctx, principal.ProjectID, sandboxID)
	if err != nil {
		return false, authorizationError{status: http.StatusNotFound, err: errors.New("sandbox not found")}
	}
	if target.ID == caller.ID || target.ParentSandboxID == nil || *target.ParentSandboxID != caller.ID {
		refusal := fmt.Sprintf("direct parent permission required: discobox %s is not currently led by the caller, and creating it does not retain authority after release", target.ID)
		// Name the way to gain that authority, an adoption request a person
		// approves (ADR 26-11-03-970), only when the store's adoption rules
		// would accept one; otherwise say why they would not. The answer is
		// advice read without a lock, so any other error (an ancestor purged
		// mid-walk) leaves the refusal as it is rather than failing it.
		var notAdoptable apperrors.StatusError
		switch err := primary.CheckAdoption(ctx, principal.ProjectID, caller.ID, target.ID); {
		case err == nil:
			refusal += fmt.Sprintf("; to lead it, run `discobox adopt %s --reason '<why>'` from the calling discobox and have a person approve the request in the console's inbox", target.ID)
		case errors.As(err, &notAdoptable):
			refusal += "; it cannot be adopted: " + notAdoptable.Message
		}
		return false, authorizationError{status: http.StatusForbidden, err: errors.New(refusal)}
	}
	if write {
		outer, err := primary.EffectiveSandboxEgress(ctx, caller)
		if err != nil {
			return false, err
		}
		inner, err := primary.EffectiveSandboxEgress(ctx, target)
		if err != nil {
			return false, err
		}
		if !egress.Covers(outer, inner) {
			return false, authorizationError{status: http.StatusForbidden, err: fmt.Errorf("cannot %s: you lead this %s child, but its egress policy is wider than yours; egress coverage permission is required", operation, func() string {
				if target.CreatedBySandboxID != nil && *target.CreatedBySandboxID == caller.ID {
					return "created"
				}
				return "adopted"
			}())}
		}
	}
	return true, nil
}

// authorizeOwnedRequest allows a route on a secret request only when a
// discobox the calling sandbox leads filed it. A request a person or a pool
// opened has no discobox, and one whose discobox is gone has no owner left:
// both are a person's to answer.
func (a SandboxRoleAuthorizer) authorizeOwnedRequest(r *http.Request, principal Principal, requestID string) (bool, error) {
	notYours := authorizationError{status: http.StatusForbidden, err: errors.New("a discobox answers only the requests of discoboxes it leads")}
	req, err := a.Store.GetSecretRequest(r.Context(), principal.ProjectID, requestID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, authorizationError{status: http.StatusNotFound, err: errors.New("secret request not found")}
		}
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if req.SandboxID == "" {
		return false, notYours
	}
	requester, err := a.Store.GetSandbox(r.Context(), principal.ProjectID, req.SandboxID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, notYours
		}
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if requester.ParentSandboxID == nil || *requester.ParentSandboxID != principal.SandboxID {
		return false, notYours
	}
	return true, nil
}

// projectRoute splits a project-scoped path into its project and the rest.
func projectRoute(path string) (string, string, bool) {
	projectID, ok := projectIDFromPath(path)
	if !ok {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, "/projects/"+projectID)
	return projectID, strings.Trim(rest, "/"), true
}

// matchRolePath matches a role route's path, where "*" is exactly one segment
// and a final "**" one or more. No segment of the path may be empty, "." or
// "..": what a route names is where the path goes, and a dot segment resolved
// further along would go somewhere the route never named.
func matchRolePath(pattern, path string) bool {
	want, got := strings.Split(pattern, "/"), strings.Split(path, "/")
	for _, segment := range got {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	if rest := len(want) - 1; want[rest] == "**" {
		if len(got) <= rest {
			return false
		}
		want, got = want[:rest], got[:rest]
	}
	if len(want) != len(got) {
		return false
	}
	for i := range want {
		if want[i] != "*" && want[i] != got[i] {
			return false
		}
	}
	return true
}

// PoolRouteAuthorizer authorizes authenticated pool agents for pool-scoped
// API routes. Operation-specific handlers still verify resource identity, such
// as matching the authenticated pool principal to a path pool ID.
type PoolRouteAuthorizer struct{}

func (PoolRouteAuthorizer) Authorize(r *http.Request) (bool, error) {
	if !isPoolRuntimePath(r.URL.Path) {
		return false, nil
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type != PrincipalTypePool {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("pool agent access required")}
	}
	return true, nil
}

// SSHConnectPath carries an SSH connection over the API's own transport, the
// only way SSH reaches the server (ADR 0024, ADR 0057).
const SSHConnectPath = "/ssh/connect"

// SSHConnectAuthorizer admits SSHConnectPath for the CLI, its only client: the
// default user (DirectUser), directly or as a peer enrolled on the whole
// server, and never a principal bound to one project. SSH then authenticates
// its key inside its own protocol as before; this is the HTTP credential in
// front of it, so SSH is reached only by someone the server already
// authenticated. A pool agent, a sandbox, or a person discobot vouches for
// is refused. With authRequired no such user exists, so SSH is unreachable.
type SSHConnectAuthorizer struct{}

func (SSHConnectAuthorizer) Authorize(r *http.Request) (bool, error) {
	if r.URL.Path != SSHConnectPath {
		return false, nil
	}
	if _, ok := DirectUser(r.Context()); !ok {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("SSH is reached by the CLI's own user")}
	}
	return true, nil
}

// AuthenticatedAuthorizer authorizes explicitly listed routes for any
// authenticated principal. It is intentionally allow-list based; routes not
// listed here must be authorized by a more specific authorizer.
type AuthenticatedAuthorizer struct{}

func (AuthenticatedAuthorizer) Authorize(r *http.Request) (bool, error) {
	if !isAuthenticatedAllowedPath(r.URL.Path) {
		return false, nil
	}
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type == "" {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("authenticated access required")}
	}
	// A person discobot vouches for holds a project, not this server: of the
	// server-scoped routes they reach only listing and creating projects and
	// the read-only catalogs, never shutdown, peer enrollment, or pool
	// registration.
	if principal.Asserted() && !isAssertedAllowedPath(r.URL.Path) {
		return false, authorizationError{status: http.StatusForbidden, err: errors.New("a discobot assertion does not reach this route")}
	}
	if principal.Limited() {
		return false, refuseLimitedPeer(principal, r)
	}
	// A peer enrolled as one project's admin reaches what an asserted person
	// does, and what the server calls itself, as a viewer in its project does;
	// less creating a project it could not then reach (ADR 26-12-09-609 §3).
	// Enrolling peers is the whole server's (§5).
	if principal.NamedPeer() &&
		(!matchesAllowedPath(projectAdminAllowedPaths, r.URL.Path) || (r.URL.Path == "/projects" && r.Method != http.MethodGet)) {
		return false, authorizationError{status: http.StatusForbidden, err: fmt.Errorf("a peer enrolled in project %s does not reach this route; it is the whole server's", principal.ProjectID)}
	}
	return true, nil
}

// refuseLimitedPeer is the refusal of a route a viewer's or member's role does
// not list, as PeerRoleAuthorizer words it.
func refuseLimitedPeer(principal Principal, r *http.Request) error {
	return authorizationError{status: http.StatusForbidden, err: fmt.Errorf("a %s peer may not %s %s", principal.Role, r.Method, r.URL.Path)}
}

type authorizationError struct {
	status int
	err    error
}

func (e authorizationError) Error() string {
	return e.err.Error()
}

func (e authorizationError) Unwrap() error {
	return e.err
}

func (e authorizationError) StatusCode() int {
	return e.status
}

var authenticatedAllowedPaths = []string{
	"/harness-definitions",
	"/harness-definitions/",
	// Enrolling and revoking peers (ADR 0095 §1, enrolled iroh IDs). There is no
	// resource-specific authorizer for it: the resource is server-scoped, so
	// there is no project membership to check.
	//
	// It is the whole server's (ADR 26-12-09-609 §5): what reaches it here is
	// the default user, directly or as a peer enrolled on the whole server. A
	// viewer or member peer never gets this far (PeerRoleAuthorizer), and a
	// principal bound to a project is refused below, since this is not among
	// assertedAllowedPaths. A pool guest's carrier stream is refused at
	// authentication unless it is its pool's own request
	// (CarrierPoolAuthenticator, ADR 26-10-30-875 §3). ADR 0095 §1 accepts the
	// rest knowingly: such a caller already holds ScopeAll, so this grants no
	// new scope, but it does let transient reach become a durable external
	// credential, and it lets that caller revoke every enrollment.
	"/peers",
	"/peers/",
	// This server's own peer ID (ADR 0098). Server-scoped like /peers, and
	// for the same reason unauthorized by anything narrower: there is no
	// project membership to check and the value is one an authenticated caller
	// is entitled to know — it is the address they reached this server at, or
	// the one they would.
	"/server/peer",
	// What this server calls itself (ADR 0116 §2), for the same reason as
	// /server/peer: server-scoped, and nothing an authenticated caller is not
	// entitled to.
	"/server",
	"/projects",
	"/providers/catalog",
	"/shutdown",
}

// assertedAllowedPaths is the part of authenticatedAllowedPaths a person
// discobot vouches for may reach.
var assertedAllowedPaths = []string{
	"/harness-definitions",
	"/harness-definitions/",
	"/projects",
	"/providers/catalog",
}

// projectAdminAllowedPaths is the part of authenticatedAllowedPaths a peer
// enrolled as one project's admin may reach: an asserted person's, and what
// the server calls itself, which a viewer of the same project reads too.
var projectAdminAllowedPaths = append([]string{"/server", "/server/peer"}, assertedAllowedPaths...)

func isAuthenticatedAllowedPath(path string) bool {
	return matchesAllowedPath(authenticatedAllowedPaths, path)
}

func isAssertedAllowedPath(path string) bool {
	return matchesAllowedPath(assertedAllowedPaths, path)
}

// matchesAllowedPath reports whether path is in an allow-list, where an entry
// ending in "/" is a prefix and any other entry must match exactly.
func matchesAllowedPath(list []string, path string) bool {
	for _, allowed := range list {
		if strings.HasSuffix(allowed, "/") {
			if strings.HasPrefix(path, allowed) {
				return true
			}
			continue
		}
		if path == allowed {
			return true
		}
	}
	return false
}
