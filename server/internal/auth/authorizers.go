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

// ProjectAuthorizer authorizes the operator, and a person discobot asserted,
// for project-scoped routes, and resolves /api/projects/default for downstream
// handlers.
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
	if projectID == "default" {
		// A person discobot vouches for acts in the one project discobot
		// signed, and "default" means that one.
		if principal.Asserted() {
			if principal.ProjectID == "" {
				return false, authorizationError{status: http.StatusForbidden, err: errors.New("the discobot assertion names no project")}
			}
			projectID = principal.ProjectID
		} else {
			project, err := a.Store.GetDefaultProjectForUser(r.Context(), principal.UserID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return false, authorizationError{status: http.StatusNotFound, err: errors.New("default project not found")}
				}
				return false, authorizationError{status: http.StatusInternalServerError, err: err}
			}
			projectID = project.ID
		}
		*r = *r.WithContext(context.WithValue(r.Context(), defaultProjectIDContextKey{}, projectID))
	}
	if err := a.Member(r.Context(), projectID, principal); err != nil {
		return false, err
	}
	return true, nil
}

// Holds is what principal holds in projectID, which need not be the request's
// own project: whether they are in it at all, and whether their role there
// allows need. The operator needs no membership.
func (a ProjectAuthorizer) Holds(ctx context.Context, projectID string, principal Principal, need string) (in, allowed bool, err error) {
	if principal.Type == PrincipalTypeUser {
		return true, true, nil
	}
	role, err := a.Store.ProjectRole(ctx, projectID, principal.UserID)
	if err != nil {
		return false, false, err
	}
	return role != "", model.ProjectRoleAllows(role, need), nil
}

// Member is whether a principal may act in projectID, a project's own ID,
// never "default": nil if it may, else the authorizationError Authorize
// refuses a request with. It is Authorize's decision, asked again by what
// acts for the principal after its request was admitted, such as a
// project's Rex endpoint for a client that outlives its request. A person
// may while they hold the role they were admitted with, so a changed role
// ends what was filtered by it (ADR 26-12-14-049 §9).
func (a ProjectAuthorizer) Member(ctx context.Context, projectID string, principal Principal) error {
	if principal.Type == PrincipalTypePerson && principal.UserID != "" {
		role, err := a.Store.ProjectRole(ctx, projectID, principal.UserID)
		if err != nil {
			return authorizationError{status: http.StatusInternalServerError, err: err}
		}
		if role == "" || role != principal.ProjectRole || !model.ProjectRoleAllows(role, model.ProjectRoleMember) {
			return authorizationError{status: http.StatusForbidden, err: errors.New("project access denied")}
		}
		return nil
	}
	if principal.Type != PrincipalTypeUser || principal.UserID == "" {
		return authorizationError{status: http.StatusForbidden, err: errors.New("project access requires a user")}
	}
	// A person discobot vouches for acts in the one project discobot signed.
	// Who is in which project is discobot's to know, so no member row is
	// read (ADR 26-10-07-005 §2).
	if principal.Asserted() {
		if principal.ProjectID == "" {
			return authorizationError{status: http.StatusForbidden, err: errors.New("the discobot assertion names no project")}
		}
		if projectID != principal.ProjectID {
			return authorizationError{status: http.StatusForbidden, err: errors.New("the discobot assertion is for another project")}
		}
		return nil
	}
	// The operator counts as project_admin in every project, whether or not
	// it has a row there (ADR 26-12-14-049 §§2, 5). A project that is gone is
	// nobody's, so what outlives its request ends.
	if err := a.Store.ProjectExists(ctx, projectID); errors.Is(err, store.ErrNotFound) {
		return authorizationError{status: http.StatusForbidden, err: errors.New("project access denied")}
	} else if err != nil {
		return authorizationError{status: http.StatusInternalServerError, err: err}
	}
	return nil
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
// path under /api/projects/{projectId}/ with "*" standing for one segment and a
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
	// Reading what a discobox's pool recorded when a power operation on it
	// failed or stalled, the end of its journal included, as its other logs
	// are read (ADR 26-12-12-243 §5).
	{method: http.MethodGet, path: "sandboxes/*/diagnostics", names: childDiscobox},
	{method: http.MethodGet, path: "sandboxes/*/diagnostics/*", names: childDiscobox},
	// Archiving a discobox, which keeps its data for the project's retention
	// (ADR 26-11-03-724 §1). Purge, which destroys the data at once, and
	// unarchive, how a person takes an archive back, stay a person's and are
	// not here (§§2, 4).
	{method: http.MethodDelete, path: "sandboxes/*", names: withinCaller},
	// Protecting a discobox from archive and purge, which whoever may archive
	// it may do (ADR 26-12-21-993 §2). Clearing protection is a person's
	// alone, and is not here (§3).
	{method: http.MethodPost, path: "sandboxes/*/protect", names: withinCaller},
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
	role, err := a.creatorRole(r.Context(), principal)
	if err != nil {
		return false, err
	}
	principal.ProjectRole = role
	if ok, err := a.authorizeDiscoboxAPI(r, principal); !ok || err != nil {
		return ok, err
	}
	for _, route := range sandboxRole {
		if (route.method != anyMethod && route.method != r.Method) || !matchRolePath(route.path, rest, false) {
			continue
		}
		if route.service != "" && r.URL.Query().Get("service") != route.service {
			continue
		}
		if principal.HeldToRole() {
			// What this holds open follows its creator, and the project's
			// event stream was filtered by their role (§§3, 9).
			subject := PersonHold{UserID: principal.UserID, ProjectID: principal.ProjectID, Need: model.ProjectRoleMember}
			if route.path == "events" {
				subject.FilteredBy = role
			}
			*r = *r.WithContext(WithHeldSubject(WithPrincipal(r.Context(), principal), subject))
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

// errCreatorRemoved refuses every call of a sandbox whose creator is a person
// with no role of project_member or above (ADR 26-12-14-049 §3).
var errCreatorRemoved = errors.New("the person who created this discobox no longer holds project_member in its project")

// creatorRole is the role the person who created a calling sandbox holds in
// its project, refusing one below project_member, or "" for a sandbox no
// person created, which is held to none.
func (a SandboxRoleAuthorizer) creatorRole(ctx context.Context, principal Principal) (string, error) {
	if !IsPersonID(principal.UserID) {
		return "", nil
	}
	role, err := a.Store.WithPrimaryRead().ProjectRole(ctx, principal.ProjectID, principal.UserID)
	if err != nil {
		return "", authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if !model.ProjectRoleAllows(role, model.ProjectRoleMember) {
		return "", authorizationError{status: http.StatusForbidden, err: errCreatorRemoved}
	}
	return role, nil
}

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
	requestAccess := (rest == "api-access-requests" && (r.Method == http.MethodPost || r.Method == http.MethodGet)) || (matchRolePath("api-access-requests/*", rest, false) && r.Method == http.MethodGet)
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
	if _, err := a.creatorRole(ctx, principal); err != nil {
		return false, err
	}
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

// projectRoute splits a path under /api/projects/ into its project and the rest.
// A project's Rex endpoint is no role route.
func projectRoute(path string) (string, string, bool) {
	projectID, ok := projectIDFromPath(path)
	if !ok || !strings.HasPrefix(path, "/api/projects/") {
		return "", "", false
	}
	rest := strings.TrimPrefix(path, "/api/projects/"+projectID)
	return projectID, strings.Trim(rest, "/"), true
}

// matchRolePath matches a role route's path, where "*" is exactly one segment
// and a final "**" one or more. No segment of the path may be empty, "." or
// "..": what a route names is where the path goes, and a dot segment resolved
// further along would go somewhere the route never named. A trailing slash is
// an empty last segment: with trailingSlash, a pattern ending in "**" takes it
// as the root of what it proxies, and no other pattern does.
func matchRolePath(pattern, path string, trailingSlash bool) bool {
	want, got := strings.Split(pattern, "/"), strings.Split(path, "/")
	rest := len(want) - 1
	// A trailing slash is an empty last segment. Where the caller allows it, a
	// pattern ending in ** takes it as the root of what the route proxies; no
	// other pattern does.
	rooted := trailingSlash && want[rest] == "**" && got[len(got)-1] == ""
	if rooted {
		got = got[:len(got)-1]
	}
	for _, segment := range got {
		if segment == "" || segment == "." || segment == ".." {
			return false
		}
	}
	if want[rest] == "**" {
		if len(got) < rest || (len(got) == rest && !rooted) {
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
const SSHConnectPath = "/api/ssh/connect"

// SSHConnectAuthorizer admits SSHConnectPath for the CLI, its only client: a
// user principal that is not one discobot asserted. SSH then authenticates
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
	return true, nil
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
	"/api/oidc-issuers",
	"/api/oidc-issuers/",
	"/api/oidc-rules",
	"/api/oidc-rules/",
	"/api/harness-definitions",
	"/api/harness-definitions/",
	// Enrolling and revoking peers (ADR 0095 §1, enrolled iroh IDs). There is no
	// resource-specific authorizer for it: the resource is server-scoped, so
	// there is no project membership to check, and an enrolled peer
	// authenticates as the default user rather than as a principal of its own.
	//
	// This authorizes any authenticated principal, which today is every caller
	// the pipeline sees as a user, on every listener the router serves. A pool
	// guest's carrier stream is not one: it is refused at authentication
	// unless it is its pool's own request (CarrierPoolAuthenticator, ADR
	// 26-10-30-875 §3). ADR 0095 §1 (enrolled iroh IDs) accepts the rest
	// knowingly and says why: such a caller already holds ScopeAll, so this
	// grants no new scope, but it does let transient reach become a durable
	// external credential, and it lets that caller revoke every enrollment.
	// Narrow this if a user principal ever needs to be told apart by the
	// connection it arrived on.
	"/api/peers",
	"/api/peers/",
	// This server's own peer ID (ADR 0098). Server-scoped like /api/peers, and
	// for the same reason unauthorized by anything narrower: there is no
	// project membership to check and the value is one an authenticated caller
	// is entitled to know — it is the address they reached this server at, or
	// the one they would.
	"/api/server/peer",
	// What this server calls itself (ADR 0116 §2), for the same reason as
	// /api/server/peer: server-scoped, and nothing an authenticated caller is not
	// entitled to.
	"/api/server",
	"/api/projects",
	"/api/providers/catalog",
	"/shutdown",
	// Who the caller is, which a user or a person may ask of itself. A
	// sandbox, a workload, and a pool are refused by their own authorizers.
	"/api/whoami",
}

// assertedAllowedPaths is the part of authenticatedAllowedPaths a person
// discobot vouches for may reach.
var assertedAllowedPaths = []string{
	"/api/harness-definitions",
	"/api/harness-definitions/",
	"/api/projects",
	"/api/providers/catalog",
	"/api/whoami",
}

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
