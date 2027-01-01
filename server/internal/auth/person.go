package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// personOwn is what a route asks of a member, beyond their role, about the
// discobox it reaches. A project_admin is asked nothing.
type personOwn int

const (
	ownNothing personOwn = iota
	// ownSandbox: the path's first "*" names a discobox the person created.
	ownSandbox
	// ownSandboxQuery: the route reads what many discoboxes did, so below
	// project_admin its sandboxId query parameter names one the person
	// created.
	ownSandboxQuery
)

// PersonRoute is one route a person may reach, with the role it takes
// (ADR 26-12-14-049 §2).
type PersonRoute struct {
	// Method is the route's method, or "" for every method.
	Method string
	// Path is under /api/projects/{projectId}/, or under /api/rex/{projectId}/ for
	// Rex, with "*" one segment and a final "**" one or more. Empty is the
	// project itself.
	Path string
	// Need is the least role that reaches it: a project role, or
	// OperatorOnly.
	Need string
	// Rex is a route of the project's Rex endpoint.
	Rex bool
	own personOwn
	// filtered marks what is filtered by the role it was opened with, so it
	// ends on any change to it, not only one that would refuse it.
	filtered bool
}

// OperatorOnly is what a route needs that no project role grants: it reaches
// what the server itself holds (ADR 26-12-14-049 §5).
const OperatorOnly = "operator"

const (
	view     = model.ProjectRoleView
	member   = model.ProjectRoleMember
	admin    = model.ProjectRoleAdmin
	operator = OperatorOnly
)

// PersonRoutes is every project route and the role it takes. A route that is
// not here is refused to people; a test walks the server's routes and fails
// for one that is missing.
//
// view reads the project, but no secret value, sandbox output, environment
// variable value, recorded traffic or source. member also creates
// discoboxes, and does anything in the ones they created. admin does
// everything else in the project.
var PersonRoutes = []PersonRoute{
	{Method: "GET", Path: "", Need: view},
	{Method: "PATCH", Path: "", Need: admin},
	{Method: "DELETE", Path: "", Need: admin},
	// The default is a flag on the project, and can be no one person's
	// without being everyone's (§7).
	{Method: "PUT", Path: "default", Need: operator},

	{Method: "GET", Path: "members", Need: view},
	{Method: "PUT", Path: "members", Need: admin},
	{Method: "DELETE", Path: "members", Need: admin},

	{Method: "GET", Path: "events", Need: view, filtered: true},
	{Method: "GET", Path: "jobs", Need: admin},
	{Method: "GET", Path: "jobs/*", Need: admin},
	{Method: "POST", Path: "jobs/*/force", Need: admin},

	{Method: "GET", Path: "harness-configs", Need: view},
	{Method: "POST", Path: "harness-configs", Need: admin},
	{Method: "GET", Path: "harness-sign-in-states", Need: view},
	{Method: "GET", Path: "harness-configs/*", Need: view},
	{Method: "PATCH", Path: "harness-configs/*", Need: admin},
	{Method: "DELETE", Path: "harness-configs/*", Need: admin},
	{Method: "POST", Path: "harness-configs/*/reset", Need: admin},
	{Method: "POST", Path: "harness-configs/*/sign-ins", Need: admin},
	{Method: "DELETE", Path: "harness-configs/*/sign-ins/*", Need: admin},
	{Method: "POST", Path: "harness-configs/*/refresh-image", Need: admin},
	{Method: "PUT", Path: "harness-configs/*/default", Need: admin},
	{Method: "DELETE", Path: "harness-configs/*/default", Need: admin},

	// Writing a provider instance names what the server dials and runs, so
	// it is the operator's (§5).
	{Method: "GET", Path: "providers", Need: view},
	{Method: "POST", Path: "providers", Need: operator},
	{Method: "GET", Path: "providers/*", Need: view},
	{Method: "PATCH", Path: "providers/*", Need: operator},
	{Method: "DELETE", Path: "providers/*", Need: operator},
	{Method: "POST", Path: "providers/*/check", Need: operator},

	{Method: "GET", Path: "pools", Need: view},
	{Method: "POST", Path: "pools", Need: admin},
	{Method: "GET", Path: "pools/*", Need: view},
	{Method: "PATCH", Path: "pools/*", Need: admin},
	{Method: "DELETE", Path: "pools/*", Need: admin},
	{Method: "PUT", Path: "pools/*/default", Need: admin},
	{Method: "DELETE", Path: "pools/*/default", Need: admin},
	{Method: "POST", Path: "pools/*/clear-cache", Need: admin},
	{Method: "POST", Path: "pools/*/reconcile", Need: admin},
	// What a pool answers when asked (ADR 27-01-01-163 §4). A process's
	// command line can hold a secret, so a pool's are an admin's, and one
	// discobox's its creator's too.
	{Method: "GET", Path: "pools/*/snapshots", Need: view},
	{Method: "GET", Path: "pools/*/processes", Need: admin},
	// A pool's machine: its console, host logs, profiling, image rebuild and
	// snapshot builds (§5).
	{Method: "GET", Path: "pools/*/console", Need: operator},
	{Method: "GET", Path: "pools/*/logs", Need: operator},
	{Method: "GET", Path: "pools/*/pprof/*/*", Need: operator},
	{Method: "POST", Path: "pools/*/guest-image", Need: operator},
	{Method: "GET", Path: "pools/*/snapshot-builds/*/logs", Need: operator},
	{Method: "GET", Path: "pools/*/snapshot-builds/*/exec", Need: operator},

	// Recorded traffic.
	{Method: "GET", Path: "audit/dns", Need: member, own: ownSandboxQuery},
	{Method: "GET", Path: "audit/http", Need: member, own: ownSandboxQuery},
	{Method: "GET", Path: "audit/socks", Need: member, own: ownSandboxQuery},
	{Method: "GET", Path: "pools/*/audit/http/*", Need: member, own: ownSandboxQuery},
	{Method: "GET", Path: "pools/*/audit/http/*/*", Need: member, own: ownSandboxQuery},

	{Method: "GET", Path: "sandboxes", Need: view},
	{Method: "POST", Path: "sandboxes", Need: member},
	{Method: "POST", Path: "sandboxes/import", Need: member},
	{Method: "GET", Path: "sandboxes/*", Need: view},
	{Method: "PATCH", Path: "sandboxes/*", Need: member, own: ownSandbox},
	{Method: "DELETE", Path: "sandboxes/*", Need: member, own: ownSandbox},
	{Method: "PATCH", Path: "sandboxes/*/meta", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/processes", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/unarchive", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/purge", Need: member, own: ownSandbox},
	// Protection follows archive: a member's on their own discobox, an
	// admin's on any (ADR 26-12-21-993 §§2-3).
	{Method: "POST", Path: "sandboxes/*/protect", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/unprotect", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/start", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/stop", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/suspend", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/restart", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/repair", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/upgrade", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/reconcile", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/release", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/complete-source-push", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/sources/*/reset", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/sources/*/reset", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/sources/*/pull", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/export", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/skills", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/skills", Need: member, own: ownSandbox},
	// Giving a discobox a secret gives it more access.
	{Method: "POST", Path: "sandboxes/*/harness-secrets", Need: admin},
	{Method: "POST", Path: "sandboxes/*/secret-bindings", Need: admin},
	{Method: "GET", Path: "sandboxes/*/host-trusts", Need: view},
	{Method: "DELETE", Path: "sandboxes/*/host-trusts/*", Need: member, own: ownSandbox},

	// Inside a discobox: its output, files, commands, ports and source.
	{Method: "", Path: "sandboxes/*/http/*", Need: member, own: ownSandbox},
	{Method: "", Path: "sandboxes/*/http/*/**", Need: member, own: ownSandbox},
	{Method: "", Path: "sandboxes/*/git-repositories/**", Need: member, own: ownSandbox},
	{Method: "", Path: "sandboxes/*/git-origins/**", Need: member, own: ownSandbox},
	// What a pool's cache remembers of a source is read across discoboxes
	// (§2).
	{Method: "", Path: "sandboxes/*/git-caches/**", Need: admin},
	{Method: "GET", Path: "sandboxes/*/agent/harness-hooks", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/exec-events", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/status", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/watch", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/reprovision", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/provision/logs", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/execs", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*", Need: member, own: ownSandbox},
	{Method: "DELETE", Path: "sandboxes/*/agent/execs/*", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/logs", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/screen", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/execs/*/input", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/execs/*/wait", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/attach", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/execs/*/attach", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/execs/*/start", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/events", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/resources", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/resources/history", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/execs/*/resources/stream", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/services", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/tools", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/services/*", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/services/*/logs", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/services/*/start", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/services/*/stop", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/services/*/restart", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/files/archive", Need: member, own: ownSandbox},
	{Method: "PUT", Path: "sandboxes/*/agent/files/archive", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/files/metadata", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/files/stat", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/files/list", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/files/content", Need: member, own: ownSandbox},
	{Method: "PUT", Path: "sandboxes/*/agent/files/content", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/files/mkdir", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/files/remove", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/files/move", Need: member, own: ownSandbox},
	{Method: "POST", Path: "sandboxes/*/agent/files/copy", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/tcp/attach", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/udp/attach", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/rex/api/control", Need: member, own: ownSandbox},
	{Method: "GET", Path: "sandboxes/*/agent/rex/api/data", Need: member, own: ownSandbox},

	// The project's Rex endpoint, which lists and reaches only the caller's
	// discoboxes below project_admin.
	{Method: "GET", Path: "api/control", Need: member, Rex: true, filtered: true},
	{Method: "GET", Path: "api/data", Need: member, Rex: true, filtered: true},

	// Secrets: names and bindings are read, values never leave the server.
	{Method: "GET", Path: "secrets", Need: view},
	{Method: "POST", Path: "secrets", Need: admin},
	{Method: "GET", Path: "secrets/*", Need: view},
	{Method: "PUT", Path: "secrets/*", Need: admin},
	{Method: "DELETE", Path: "secrets/*", Need: admin},
	{Method: "POST", Path: "secrets/*/refresh", Need: admin},
	{Method: "GET", Path: "bound-secrets", Need: view},
	{Method: "GET", Path: "secret-bindings", Need: view},
	{Method: "POST", Path: "secret-bindings", Need: admin},
	{Method: "GET", Path: "secret-bindings/*", Need: view},
	{Method: "PATCH", Path: "secret-bindings/*", Need: admin},
	{Method: "DELETE", Path: "secret-bindings/*", Need: admin},
	{Method: "GET", Path: "secret-binding-events", Need: view},
	{Method: "GET", Path: "secret-refreshes", Need: view},
	{Method: "GET", Path: "secret-refresh-requests", Need: view},
	{Method: "POST", Path: "secret-refresh-requests/*/dismiss", Need: admin},
	{Method: "GET", Path: "secret-rejections", Need: view},

	// Requests for more access are answered by an admin alone.
	{Method: "GET", Path: "approval-requests", Need: view},
	{Method: "GET", Path: "secret-requests", Need: view},
	{Method: "GET", Path: "secret-requests/*", Need: view},
	{Method: "POST", Path: "secret-requests/*/approve", Need: admin},
	{Method: "POST", Path: "secret-requests/*/deny", Need: admin},
	{Method: "GET", Path: "trust-requests", Need: view},
	{Method: "GET", Path: "trust-requests/*", Need: view},
	{Method: "POST", Path: "trust-requests/*/approve", Need: admin},
	{Method: "POST", Path: "trust-requests/*/deny", Need: admin},
	{Method: "GET", Path: "adoption-requests", Need: view},
	{Method: "POST", Path: "adoption-requests", Need: operator},
	{Method: "GET", Path: "adoption-requests/*", Need: view},
	{Method: "POST", Path: "adoption-requests/*/approve", Need: admin},
	{Method: "POST", Path: "adoption-requests/*/deny", Need: admin},
	{Method: "GET", Path: "api-access-requests", Need: view},
	{Method: "POST", Path: "api-access-requests", Need: operator},
	{Method: "GET", Path: "api-access-requests/*", Need: view},
	{Method: "POST", Path: "api-access-requests/*/approve", Need: admin},
	{Method: "POST", Path: "api-access-requests/*/deny", Need: admin},

	{Method: "GET", Path: "skills-sources", Need: view},
	{Method: "POST", Path: "skills-sources", Need: admin},
	{Method: "DELETE", Path: "skills-sources/*", Need: admin},
	{Method: "GET", Path: "gateways", Need: view},
	{Method: "GET", Path: "gateways/*", Need: view},
	{Method: "PUT", Path: "gateways/*", Need: admin},
	{Method: "DELETE", Path: "gateways/*", Need: admin},

	// SSH is the operator's (§5).
	{Method: "GET", Path: "ssh-keys", Need: operator},
	{Method: "POST", Path: "ssh-keys", Need: operator},
	{Method: "DELETE", Path: "ssh-keys/*", Need: operator},
}

// personServerPaths is the part of authenticatedAllowedPaths a person reaches:
// listing and creating projects, the read-only catalogs, and their own ID. The
// other server routes, such as shutdown and peer enrollment, are the
// operator's.
var personServerPaths = []string{
	"/api/harness-definitions",
	"/api/harness-definitions/",
	"/api/projects",
	"/api/providers/catalog",
	"/api/whoami",
}

// MatchPersonRoute is the table's route for a method and a path under a
// project, or under its Rex endpoint.
func MatchPersonRoute(method, rest string, rex bool) (PersonRoute, bool) {
	for _, route := range PersonRoutes {
		if route.Rex != rex || (route.Method != "" && route.Method != method) {
			continue
		}
		if route.Path == "" {
			if rest == "" {
				return route, true
			}
			continue
		}
		if matchRolePath(route.Path, rest, true) {
			return route, true
		}
	}
	return PersonRoute{}, false
}

// PersonAuthorizer authorizes a person against their role in the project a
// route names (ADR 26-12-14-049 §2). It answers every request a person
// makes, refusing what it does not list, rather than stepping aside: the
// authorizers after it answer for the operator or anyone authenticated.
type PersonAuthorizer struct {
	Store *store.Store
}

func (a PersonAuthorizer) Authorize(r *http.Request) (bool, error) {
	principal, ok := PrincipalFromContext(r.Context())
	if !ok || principal.Type != PrincipalTypePerson {
		return false, nil
	}
	denied := func(format string, args ...any) error {
		return authorizationError{status: http.StatusForbidden, err: fmt.Errorf(format, args...)}
	}
	if !IsPersonID(principal.UserID) {
		return false, denied("a person's identity is required")
	}
	path := r.URL.Path
	projectID, inProject := projectIDFromPath(path)
	if !inProject {
		if !matchesAllowedPath(personServerPaths, path) {
			return false, denied("%s %s is the operator's", r.Method, path)
		}
		return true, nil
	}
	prefix, _ := projectPrefix(path)
	rex := prefix == "/api/rex/"
	rest := strings.TrimPrefix(path, prefix+projectID)
	// A trailing slash names another route to the router, and none of these
	// but one that proxies the rest of its path (MatchPersonRoute).
	if rest != "" && (rest == "/" || !strings.HasPrefix(rest, "/")) {
		return false, denied("%s %s is not a route a person reaches", r.Method, path)
	}
	rest = strings.TrimPrefix(rest, "/")
	if projectID == "default" {
		return false, denied("the default project is the operator's; name your project by its ID")
	}
	route, found := MatchPersonRoute(r.Method, rest, rex)
	// The router matches the path as it was escaped, so a route is one only
	// when both readings agree on the segments that name it
	// (ADR 26-12-12-118).
	if !found || !readsOneWay(r.URL, route) {
		return false, denied("%s %s is not a route a person reaches", r.Method, path)
	}
	role, err := a.Store.WithPrimaryRead().ProjectRole(r.Context(), projectID, principal.UserID)
	if err != nil {
		return false, authorizationError{status: http.StatusInternalServerError, err: err}
	}
	if role == "" {
		// A person with no role cannot see that the project exists.
		return false, authorizationError{status: http.StatusNotFound, err: errors.New("project not found")}
	}
	if route.Need == OperatorOnly {
		return false, denied("%s %s is the operator's", r.Method, path)
	}
	if !model.ProjectRoleAllows(role, route.Need) {
		return false, denied("this needs the %s role in the project; you hold %s", route.Need, role)
	}
	subject := PersonHold{UserID: principal.UserID, ProjectID: projectID, Need: route.Need}
	if route.filtered {
		subject.FilteredBy = role
	}
	if route.own != ownNothing {
		sandboxID := ""
		if route.own == ownSandbox {
			sandboxID = strings.Split(rest, "/")[1]
		} else if values := r.URL.Query()["sandboxId"]; len(values) == 1 {
			sandboxID = values[0]
		}
		owned, err := a.owns(r.Context(), projectID, sandboxID, principal.UserID)
		if err != nil {
			return false, authorizationError{status: http.StatusInternalServerError, err: err}
		}
		if !owned && role != model.ProjectRoleAdmin {
			if route.own == ownSandboxQuery {
				return false, denied("below project_admin, name one of your own discoboxes with sandboxId")
			}
			return false, denied("only your own discoboxes: this one is not yours")
		}
		// What a member holds open on their own discobox stays theirs, and
		// what an admin holds on another's ends when they stop being one.
		subject.AdminOnly = !owned
	}
	principal.ProjectRole = role
	*r = *r.WithContext(WithHeldSubject(WithPrincipal(r.Context(), principal), subject))
	return true, nil
}

// owns reports whether sandboxID, by its own ID, is a discobox of the
// project the person created.
func (a PersonAuthorizer) owns(ctx context.Context, projectID, sandboxID, userID string) (bool, error) {
	if sandboxID == "" {
		return false, nil
	}
	creator, err := a.Store.WithPrimaryRead().SandboxCreator(ctx, projectID, sandboxID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return creator == userID, nil
}

// readsOneWay reports whether the escaped path splits into the same segments
// as the decoded one, up to where the route stops naming them.
func readsOneWay(u *url.URL, route PersonRoute) bool {
	escaped, decoded := strings.Split(u.EscapedPath(), "/"), strings.Split(u.Path, "/")
	named := 0
	if route.Path != "" {
		named = len(strings.Split(strings.TrimSuffix(route.Path, "/**"), "/"))
	}
	// The empty segment before the first slash, "api", "projects" or "rex", and
	// the project's ID.
	named += 4
	if len(escaped) < named || len(decoded) < named {
		return false
	}
	for i := range named {
		segment, err := url.PathUnescape(escaped[i])
		if err != nil || segment != decoded[i] {
			return false
		}
	}
	return true
}

// PersonHold is what a request a person, or a sandbox a person created, holds
// open was admitted for, checked again while it is open (ADR 26-12-14-049 §9).
type PersonHold struct {
	UserID    string
	ProjectID string
	// Need is the role its route takes.
	Need string
	// AdminOnly is a route on what is not the person's own, which only a
	// project_admin holds.
	AdminOnly bool
	// FilteredBy is the role what is sent was filtered by. Any change to it
	// ends the request, and the client opens it again for the new filter.
	FilteredBy string
}

type heldSubjectKey struct{}

// WithHeldSubject carries what a request is to be held for.
func WithHeldSubject(ctx context.Context, subject PersonHold) context.Context {
	return context.WithValue(ctx, heldSubjectKey{}, subject)
}

func heldSubjectFromContext(ctx context.Context) (PersonHold, bool) {
	subject, ok := ctx.Value(heldSubjectKey{}).(PersonHold)
	return subject, ok
}

// PersonRoles is the HoldSource of what people hold open: their roles now,
// all read in one query.
type PersonRoles struct {
	Store *store.Store
}

// errRoleChanged ends what a person holds open once their role no longer
// allows it.
var errRoleChanged = errors.New("the role this was opened under was removed or changed")

// errIssuerRemoved ends what a person holds open once the identity provider
// that signed them in is removed.
var errIssuerRemoved = errors.New("the identity provider this was opened under was removed")

// Refused is HoldSource.
func (p PersonRoles) Refused(ctx context.Context, subjects []any) []error {
	out := make([]error, len(subjects))
	seen := map[string]bool{}
	var users []string
	for _, subject := range subjects {
		if hold, ok := subject.(PersonHold); ok && !seen[hold.UserID] {
			seen[hold.UserID] = true
			users = append(users, hold.UserID)
		}
	}
	if len(users) == 0 {
		return out
	}
	roles, err := p.Store.WithPrimaryRead().ProjectRolesOfUsers(ctx, users)
	if err != nil {
		// A check that cannot answer ends nothing (ADR 26-12-10-585 §3).
		return out
	}
	issuers, err := p.Store.WithPrimaryRead().ListOIDCIssuers(ctx)
	if err != nil {
		return out
	}
	// A person's ID starts with their issuer's, so removing the issuer
	// signs out everyone it named.
	var peopleIDs []string
	for i := range issuers {
		if issuers[i].People() {
			peopleIDs = append(peopleIDs, PersonUserID(issuers[i].URL, ""))
		}
	}
	for i, subject := range subjects {
		hold, ok := subject.(PersonHold)
		if !ok {
			continue
		}
		role := roles[hold.UserID][hold.ProjectID]
		switch {
		case !slices.ContainsFunc(peopleIDs, func(prefix string) bool { return strings.HasPrefix(hold.UserID, prefix) }):
			out[i] = errIssuerRemoved
		case !model.ProjectRoleAllows(role, hold.Need),
			hold.AdminOnly && role != model.ProjectRoleAdmin,
			hold.FilteredBy != "" && role != hold.FilteredBy:
			out[i] = errRoleChanged
		}
	}
	return out
}
