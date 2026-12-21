package secretroute

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// Git holds a route to Git's smart-HTTP requests for a repository (ADR
// 26-12-21-520 §1). A fetch is a GET of <repo>/info/refs?service=git-upload-pack
// and a POST of <repo>/git-upload-pack; a push is the same pair with
// git-receive-pack. The route's paths name repositories, without ".git", and
// are matched against the request's path with the smart-HTTP suffix and one
// trailing ".git" removed. A route with a Git block matches no other request.
type Git struct {
	// Operations are GitFetch, GitPush or both. None is refused: a Git
	// block names what it allows.
	Operations []string `json:"operations"`
}

// The operations a Git block may name.
const (
	GitFetch = "fetch"
	GitPush  = "push"
)

// gitServices are the smart-HTTP service each Git operation runs.
var gitServices = map[string]string{GitFetch: "git-upload-pack", GitPush: "git-receive-pack"}

// normalizeGit validates a route's Git block, and the parts of the route a Git
// block rules out: methods, any other block, and a path no Git request's
// repository path can match.
func normalizeGit(r Route, paths []string) (*Git, error) {
	if len(r.Methods) > 0 {
		return nil, fmt.Errorf("a route with a Git block names no methods: git=fetch and git=push say which requests it matches")
	}
	if r.GraphQL != nil || r.MCP != nil || r.Body != nil || r.WebSocket != nil {
		return nil, fmt.Errorf("a route with a Git block has no GraphQL, MCP, body or WebSocket block")
	}
	if len(r.Git.Operations) == 0 {
		return nil, fmt.Errorf("a route's Git block must name fetch, push, or both")
	}
	out := &Git{}
	for _, operation := range r.Git.Operations {
		operation = strings.ToLower(strings.TrimSpace(operation))
		if _, ok := gitServices[operation]; !ok {
			return nil, fmt.Errorf("route Git operation %q is not fetch or push", operation)
		}
		out.Operations = append(out.Operations, operation)
	}
	out.Operations = sortedSet(out.Operations)
	for _, routePath := range paths {
		if strings.HasSuffix(routePath, "/") && routePath != "/" {
			return nil, fmt.Errorf("route path %q ends in /, and a Git route's path names a repository, which never does", routePath)
		}
		if strings.HasSuffix(routePath, ".git") {
			return nil, fmt.Errorf("route path %q ends in .git: a Git route names the repository without it, and matches it with or without .git", routePath)
		}
	}
	return out, nil
}

// gitRequest reads one reading of a request's path, split into segments, as
// a Git smart-HTTP request: the repository's segments, the operation, and the
// method the request must use. ok is false for a path that is not one. An
// info/refs request's operation is read from its query, which must name
// exactly one service.
func (m *matcher) gitRequest(segments []string) (repository []string, operation, method string, ok bool) {
	n := len(segments)
	switch {
	case n >= 1 && segments[n-1] == gitServices[GitFetch]:
		repository, operation, method = segments[:n-1], GitFetch, http.MethodPost
	case n >= 1 && segments[n-1] == gitServices[GitPush]:
		repository, operation, method = segments[:n-1], GitPush, http.MethodPost
	case n >= 2 && segments[n-2] == "info" && segments[n-1] == "refs":
		repository, method = segments[:n-2], http.MethodGet
		u, err := url.Parse(m.req.URL)
		if err != nil {
			return nil, "", "", false
		}
		values, err := url.ParseQuery(u.RawQuery)
		if err != nil || len(values["service"]) != 1 {
			return nil, "", "", false
		}
		for name, service := range gitServices {
			if values["service"][0] == service {
				operation = name
			}
		}
		if operation == "" {
			return nil, "", "", false
		}
	default:
		return nil, "", "", false
	}
	if last := len(repository) - 1; last >= 0 {
		if name, cut := strings.CutSuffix(repository[last], ".git"); cut && name != "" {
			repository = append(slices.Clone(repository[:last]), name)
		}
	}
	return repository, operation, method, true
}

// gitAllows matches the part of a Git route that says what a request does,
// once its hosts and repository paths matched: its operation, and every
// method the request names being the one that operation's request uses.
func (m *matcher) gitAllows(block *Git, operation, method string) (bool, string) {
	if !slices.Contains(block.Operations, operation) {
		return false, "does not allow a Git " + operation
	}
	if ok, why := m.methodsMatch([]string{method}); !ok {
		return false, why
	}
	return true, ""
}

// gitContained reports whether every request child allows is one parent
// allows, where either has a Git block (ADR 26-12-21-520, open details): a
// parent with a Git block holds a child with the same or fewer operations on
// hosts and repository paths it covers; a parent with no protocol block holds
// a child whose requests, the repository's path and its smart-HTTP suffixes,
// fall on its hosts, paths and methods. A parent with a Git block holds no
// route without one.
func gitContained(child, parent Route) bool {
	if child.Git == nil {
		return false
	}
	if !patternsContained(child.Hosts, parent.Hosts, hostContained) {
		return false
	}
	if parent.Git != nil {
		return patternsContained(child.Git.Operations, parent.Git.Operations, func(a, b string) bool { return a == b }) &&
			patternsContained(child.Paths, parent.Paths, pathContained)
	}
	if parent.GraphQL != nil || parent.MCP != nil || parent.Body != nil || parent.WebSocket != nil {
		return false
	}
	if !patternsContained([]string{http.MethodGet, http.MethodPost}, parent.Methods, func(a, b string) bool { return a == b }) {
		return false
	}
	if len(parent.Paths) == 0 {
		return true
	}
	if len(child.Paths) == 0 {
		return false
	}
	return !slices.ContainsFunc(gitRequestPatterns(child.Paths), func(p string) bool {
		return !slices.ContainsFunc(parent.Paths, func(d string) bool { return pathContained(p, d) })
	})
}

// gitRequestPatterns are path patterns covering every request a Git route's
// repository paths match: each path with /** after it, and, when its last
// segment is literal, the same with .git appended. A path ending in ** covers
// its own requests.
func gitRequestPatterns(paths []string) []string {
	var out []string
	for _, p := range paths {
		segments := splitPath(p)
		last := ""
		if len(segments) > 0 {
			last = segments[len(segments)-1]
		}
		switch last {
		case "**":
			out = append(out, p)
		case "", "*":
			out = append(out, strings.TrimSuffix(p, "/")+"/**")
		default:
			out = append(out, p+"/**", p+".git/**")
		}
	}
	return out
}
