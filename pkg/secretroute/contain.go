package secretroute

import (
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
)

// ProveContained proves that every request allowed by grant under secret is
// allowed by limit under secret. It is deliberately incomplete: identical
// normalized lists and restrictions of allow lists
// are supported. Other expressions fail closed, rather than using samples.
// Inputs fit the credential-request route and byte bounds; pattern comparisons
// are bounded separately so large policy unions stay cheap to prove.
func ProveContained(secret, grant, limit []Route) error {
	normalize := func(in []Route) ([]Route, error) {
		if len(in) > agentcreds.MaxPartRoutes {
			return nil, fmt.Errorf("too many routes for containment proof")
		}
		out := make([]Route, 0, len(in))
		bytes, patterns := 0, 0
		for _, r := range in {
			bytes += len(Format(r))
			patterns += len(r.Hosts) + len(r.Methods) + len(r.Paths)
			if r.GraphQL != nil {
				patterns += len(r.GraphQL.Operations) + len(r.GraphQL.Fields)
			}
			if r.MCP != nil {
				patterns += len(r.MCP.Tools)
			}
			if r.Git != nil {
				patterns += len(r.Git.Operations)
			}
			if r.Body != nil {
				patterns += len(r.Body.Places)
			}
			if r.WebSocket != nil {
				for _, place := range r.WebSocket.Places {
					patterns += 1 + len(place.When)
				}
			}
			if bytes > agentcreds.MaxRequestRouteBytes || patterns > 16384 {
				return nil, fmt.Errorf("route containment proof input exceeds its limit")
			}
			n, err := Normalize(r)
			if err != nil {
				return nil, err
			}
			out = append(out, n)
		}
		slices.SortFunc(out, func(a, b Route) int { return strings.Compare(Format(a), Format(b)) })
		return slices.CompactFunc(out, func(a, b Route) bool { return reflect.DeepEqual(a, b) }), nil
	}
	s, err := normalize(secret)
	if err != nil {
		return fmt.Errorf("secret routes: %w", err)
	}
	g, err := normalize(grant)
	if err != nil {
		return fmt.Errorf("grant routes: %w", err)
	}
	d, err := normalize(limit)
	if err != nil {
		return fmt.Errorf("delegation routes: %w", err)
	}
	// An absent binding list inherits. Both effective grants include secret.
	if len(g) == 0 {
		g = s
	}
	if len(d) == 0 {
		d = s
	}
	if reflect.DeepEqual(g, d) || reflect.DeepEqual(s, d) {
		return nil
	}
	if containmentWork(g)*containmentWork(d) > 64<<20 {
		return fmt.Errorf("route containment proof exceeds its comparison limit")
	}
	for _, r := range g {
		if len(r.Hosts) == 0 {
			continue
		}
		fits := false
		for _, parent := range d {
			if openContained(r, parent) {
				fits = true
				break
			}
		}
		if !fits {
			return fmt.Errorf("grant route %s is not covered by the delegation; use a provably narrower list or ask a person", Safe(Format(r)))
		}
	}
	return nil
}

func openContained(g, d Route) bool {
	if (g.SSH == nil) != (d.SSH == nil) {
		return false
	}
	if g.SSH != nil && !portsContained(g.SSH.PortList(), d.SSH.PortList()) {
		return false
	}
	if g.Git != nil || d.Git != nil {
		return len(d.Hosts) > 0 && gitContained(g, d)
	}
	if len(d.Hosts) == 0 || !patternsContained(g.Hosts, d.Hosts, hostContained) || !patternsContained(g.Methods, d.Methods, func(a, b string) bool { return a == b }) || !patternsContained(g.Paths, d.Paths, pathContained) {
		return false
	}
	if d.GraphQL != nil {
		if g.GraphQL == nil || !patternsContained(g.GraphQL.Operations, d.GraphQL.Operations, func(a, b string) bool { return a == b }) || !patternsContained(g.GraphQL.Fields, d.GraphQL.Fields, nameContained) {
			return false
		}
	}
	if d.MCP != nil {
		if g.MCP == nil || !patternsContained(g.MCP.Tools, d.MCP.Tools, nameContained) {
			return false
		}
	}
	// A body block changes what a route grants, not only how narrowly: one
	// grants its body places and no header use, and a route without one the
	// headers and no body place. So the two sides must agree on having one,
	// and every place the grant names must be one the parent names.
	if (g.Body == nil) != (d.Body == nil) {
		return false
	}
	if d.Body != nil && !patternsContained(g.Body.Places, d.Body.Places, func(a, b string) bool { return a == b }) {
		return false
	}
	// A WebSocket block likewise grants message places and nothing else (ADR
	// 26-11-06-442 §2): the two sides agree on having one, and each place the
	// grant names fits one the parent names, at the same pointer and in no
	// message the parent's conditions leave out.
	if (g.WebSocket == nil) != (d.WebSocket == nil) {
		return false
	}
	if d.WebSocket != nil {
		for _, child := range g.WebSocket.Places {
			if !slices.ContainsFunc(d.WebSocket.Places, func(parent MessagePlace) bool { return placeContained(child, parent) }) {
				return false
			}
		}
	}
	return true
}

func patternsContained(g, d []string, contains func(string, string) bool) bool {
	if len(d) == 0 {
		return true
	}
	if len(g) == 0 {
		return false
	}
	for _, a := range g {
		if !slices.ContainsFunc(d, func(b string) bool { return contains(a, b) }) {
			return false
		}
	}
	return true
}

// HostsWithin is the part of a route's hosts that a set of other host
// entries reaches, written as route hosts: each route host an entry covers
// (within reports it, by the entries' own matcher), and each entry a wider
// route host covers (a route of `*` or `*.example.com` reaching
// `git.example.com`). An entry no route host can write (an egress `git.*`, a
// CIDR) keeps each wildcard route host that may overlap it, so the result
// errs wide, never narrow. A pool reads it to tell a box where a raw key's
// own SSH reaches a remote: its passthrough hosts (ADR 26-12-12-398 §§7, 8).
func HostsWithin(hosts, entries []string, within func(host string) bool) []string {
	var out []string
	for _, host := range hosts {
		if within(host) {
			out = append(out, host)
		}
	}
	for _, entry := range entries {
		name, err := normalizeHost(entry)
		for _, host := range hosts {
			switch {
			case err == nil && hostContained(name, host):
				out = append(out, name)
			case err != nil && (host == AnyHost || strings.HasPrefix(host, "*.")):
				out = append(out, host)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func hostContained(g, d string) bool {
	if d == "*" || g == d {
		return true
	}
	if strings.HasPrefix(d, "*.") {
		return strings.HasSuffix(g, strings.TrimPrefix(d, "*"))
	}
	return false
}
func nameContained(g, d string) bool {
	return g == d || strings.HasSuffix(d, "*") && strings.HasPrefix(g, strings.TrimSuffix(d, "*"))
}

// AnyPath is whether a route's paths reach every path below the root: no
// paths at all, or a pattern containing `/*/**` (`/**` and `/*/**` do; `/*`,
// one segment, does not). It reads patterns as matching does, so a summary
// of a route never takes its breadth from how a path is spelled.
func AnyPath(paths []string) bool {
	return len(paths) == 0 || slices.ContainsFunc(paths, func(p string) bool { return pathContained("/*/**", p) })
}

func pathContained(g, d string) bool {
	if g == d {
		return true
	}
	gs, ds := splitPath(g), splitPath(d)
	for i, p := range ds {
		if p == "**" {
			return true
		}
		if i >= len(gs) || gs[i] == "**" || p == "*" && gs[i] == "" || p != "*" && p != gs[i] {
			return false
		}
	}
	return len(gs) == len(ds)
}

// Weight every pattern by its bytes as well as counting each route. The
// product bounds pair traversal, string comparisons and repeated path splitting:
// a single long segmented path must not be split once per parent unbudgeted.
func containmentWork(routes []Route) int {
	n := len(routes)
	for _, r := range routes {
		groups := [][]string{r.Hosts, r.Methods, r.Paths}
		if r.GraphQL != nil {
			groups = append(groups, r.GraphQL.Operations, r.GraphQL.Fields)
		}
		if r.MCP != nil {
			groups = append(groups, r.MCP.Tools)
		}
		if r.Git != nil {
			groups = append(groups, r.Git.Operations)
		}
		if r.Body != nil {
			groups = append(groups, r.Body.Places)
		}
		for _, patterns := range groups {
			for _, pattern := range patterns {
				n += 1 + len(pattern)
			}
		}
		if r.WebSocket != nil {
			for _, place := range r.WebSocket.Places {
				n += 1 + len(place.At)
				for name, scalar := range place.When {
					n += 1 + len(name) + len(scalar)
				}
			}
		}
	}
	return n
}

// portsContained reports whether every port of g is one of d's.
func portsContained(g, d []int) bool {
	return !slices.ContainsFunc(g, func(port int) bool { return !slices.Contains(d, port) })
}
