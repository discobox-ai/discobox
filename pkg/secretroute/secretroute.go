// Package secretroute answers where a secret may be sent (ADR 26-10-02-924,
// ADR 26-10-27-880 §4): which of the routes a secret carries a request falls
// on, if any, and whether that route refuses it.
//
// A route names hosts — exact names, `*.suffix` for the hosts strictly beneath
// a suffix, or `*` alone for any host (ADR 26-10-27-939) — and, optionally,
// the methods, the paths (segment globs) and the GraphQL operations or MCP
// tools it allows, or the places in a JSON or URL-encoded form request body a
// credential is swapped at (a body block, #1012, #1577; ADR 26-11-11-080 §9),
// or the places in the
// messages a client sends on the WebSocket connection it upgrades (a
// WebSocket block, ADR 26-11-06-442). A blocked route refuses what it is the most specific
// candidate for: it is a carve-out inside a wider route of the same list, and
// what a route a judge used to read became, so that removing the judge sent
// nothing on it unjudged. A credential is held to several lists at once — its
// secret's, its binding's and each parent's — and every one must allow a
// request.
//
// Matching is asymmetric on purpose, so a carve-out cannot be stepped around.
// An open route matches a request only when every item of what it constrains
// is readable and matches: every method the request names (its request line,
// its method-override headers, `_method` in its URL, and on a POST `_method`
// in a URL-encoded form, untyped or JSON body), every GraphQL operation and
// root field, every MCP message. A blocked route matches when any one item
// does, or when what it constrains cannot be read — a body past the capture
// limit, in an encoding the proxy cannot decode, or one that does not parse.
// One exception keeps large requests working, and it is "unreadable, never
// unparsable": an open method route ignores a POST body that could not be
// read at all when it is JSON, or multipart, so a `_method` hidden there is
// caught only by a blocked method route. A form or untyped body that could
// not be read, and any body read that does not parse, refuses an open
// method route like every other unknown.
//
// The control plane normalizes the routes a person, an agent or a
// harness image writes, and the pool proxy decides every request a secret is
// swapped into against them. Both go through this package so the route a
// person wrote is the route that is enforced.
package secretroute

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/hostscope"
)

// Route is where a secret may be sent. Every part but Hosts is optional, and
// an absent part allows anything: no methods is any method, no paths is any
// path, and no protocol block is any body. The one exception is a WebSocket
// message: only a route with a WebSocket block names a place in one, so no
// WebSocket block is no message place (ADR 26-11-06-442 §2). A blocked route
// refuses the requests it is the most specific candidate for.
type Route struct {
	Hosts     []string   `json:"hosts"`
	Methods   []string   `json:"methods,omitempty"`
	Paths     []string   `json:"paths,omitempty"`
	GraphQL   *GraphQL   `json:"graphql,omitempty"`
	MCP       *MCP       `json:"mcp,omitempty"`
	Body      *Body      `json:"body,omitempty"`
	WebSocket *WebSocket `json:"websocket,omitempty"`
	Blocked   bool       `json:"blocked,omitempty"`
}

// Body holds a route to places in a request body: the credential is carried
// there, and swapped there, instead of in the request's headers or query. A
// route with a body block grants those places and nothing else: it is no
// route for a credential in the headers, and a route without one is no route
// for a credential in the body. An open body route allows a credential at a
// place it names, and only as the whole of the value there — the JSON string
// at a pointer, or the form field's value; a blocked one refuses it there.
type Body struct {
	// Places are RFC 6901 JSON pointers into a JSON body, such as
	// "/api_key", and form fields of a URL-encoded form body, each
	// FormPlacePrefix and the field's decoded name, such as
	// "form:client_secret" (FormPlace). None is refused: a body block names
	// where.
	Places []string `json:"places"`
}

// FormPlacePrefix starts a body place that names a field of a URL-encoded
// form body (application/x-www-form-urlencoded) rather than a JSON pointer.
// A pointer is "" or starts with "/", so the two never read as each other.
const FormPlacePrefix = "form:"

// FormPlace is the form field a body place names, decoded, and whether it
// names one at all: false is a JSON pointer.
func FormPlace(place string) (string, bool) {
	return strings.CutPrefix(place, FormPlacePrefix)
}

// GraphQL holds a route to the GraphQL documents a request executes: the
// operation types and the root fields each operation selects. None of either
// is any.
type GraphQL struct {
	Operations []string `json:"operations,omitempty"` // query|mutation|subscription; none = any
	Fields     []string `json:"fields,omitempty"`     // root fields, trailing * allowed; none = any
}

// MCP holds a route to the MCP tools a request calls. None is any tool. An
// open MCP route also allows what calls no tool: the protocol's own methods
// (initialize, ping, tools/list, notifications/*), responses to the server's
// requests, and the streamable HTTP transport's GET of the server's stream and
// DELETE of the session, each with an empty body. A blocked one refuses only
// calls of the tools it names, and whatever body it cannot read.
type MCP struct {
	Tools []string `json:"tools,omitempty"` // tools/call params.name, trailing * allowed; none = any tool
}

// HostWide reports whether a route says nothing of a request but its host:
// no methods, no paths and no protocol block. Anything a route narrows a
// request by is a part a person approving it must see, so every view that
// shows such a route by its hosts alone asks this, and a new block is added
// here once.
func (r Route) HostWide() bool {
	return len(r.Methods) == 0 && len(r.Paths) == 0 && r.GraphQL == nil && r.MCP == nil && r.Body == nil && r.WebSocket == nil
}

// AnyHost is the route host that covers every host (ADR 26-10-27-939). It is
// the least specific host there is: a route naming any host is more specific
// than it, so within a list a narrower route still answers for what it covers.
const AnyHost = "*"

// BlockedSuffix marks a blocked route in the form a person types.
const BlockedSuffix = "=blocked"

// Syntax is the typed form of a route, as Parse reads it and Format writes it,
// for help text and errors to show.
const Syntax = "[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][" + BlockedSuffix + "]"

// The GraphQL operation types a route may name.
var graphqlOperations = []string{"query", "mutation", "subscription"}

// Normalize is the one reading of a route: it validates every part, lower-cases
// hosts and operation types, upper-cases methods, and sorts and dedupes every
// list. A `*` among a block's fields or tools is every one, so the list is
// dropped. A route without hosts, or with more than one of a GraphQL, an MCP,
// a body and a WebSocket block, is refused: no body is both GraphQL and MCP,
// and a body or WebSocket block names where a credential goes, not what a
// request does.
func Normalize(r Route) (Route, error) {
	out := Route{Blocked: r.Blocked}
	if len(r.Hosts) == 0 {
		return Route{}, fmt.Errorf("a route must name a host")
	}
	for _, host := range r.Hosts {
		normalized, err := normalizeHost(host)
		if err != nil {
			return Route{}, err
		}
		out.Hosts = append(out.Hosts, normalized)
	}
	for _, method := range r.Methods {
		normalized, err := normalizeMethod(method)
		if err != nil {
			return Route{}, err
		}
		out.Methods = append(out.Methods, normalized)
	}
	for _, routePath := range r.Paths {
		normalized, err := normalizePath(routePath)
		if err != nil {
			return Route{}, err
		}
		out.Paths = append(out.Paths, normalized)
	}
	if r.GraphQL != nil && r.MCP != nil {
		return Route{}, fmt.Errorf("a route matches GraphQL or MCP, not both: no request body is both")
	}
	if r.Body != nil && (r.GraphQL != nil || r.MCP != nil) {
		return Route{}, fmt.Errorf("a route with body places has no GraphQL or MCP block: it names where a credential goes in the body, not what the request does")
	}
	if r.WebSocket != nil && (r.GraphQL != nil || r.MCP != nil || r.Body != nil) {
		return Route{}, fmt.Errorf("a route with WebSocket message places has no GraphQL, MCP or body block: it names where a credential goes in a message, not what the request does")
	}
	if r.WebSocket != nil {
		ws, err := normalizeWebSocket(r.WebSocket)
		if err != nil {
			return Route{}, err
		}
		out.WebSocket = ws
	}
	if r.Body != nil {
		if len(r.Body.Places) == 0 {
			return Route{}, fmt.Errorf("a route's body block must name at least one place")
		}
		body := &Body{}
		for _, place := range r.Body.Places {
			if err := validatePlace(place); err != nil {
				return Route{}, err
			}
			body.Places = append(body.Places, place)
		}
		body.Places = sortedSet(body.Places)
		out.Body = body
	}
	if r.GraphQL != nil {
		graphql := &GraphQL{}
		for _, operation := range r.GraphQL.Operations {
			operation = strings.ToLower(strings.TrimSpace(operation))
			if !slices.Contains(graphqlOperations, operation) {
				return Route{}, fmt.Errorf("route GraphQL operation %q is not one of query, mutation or subscription", operation)
			}
			graphql.Operations = append(graphql.Operations, operation)
		}
		fields, err := normalizeNames("GraphQL field", r.GraphQL.Fields, isGraphQLNameRune)
		if err != nil {
			return Route{}, err
		}
		graphql.Fields = fields
		graphql.Operations = sortedSet(graphql.Operations)
		out.GraphQL = graphql
	}
	if r.MCP != nil {
		tools, err := normalizeNames("MCP tool", r.MCP.Tools, isToolNameRune)
		if err != nil {
			return Route{}, err
		}
		out.MCP = &MCP{Tools: tools}
	}
	out.Hosts = sortedSet(out.Hosts)
	out.Methods = sortedSet(out.Methods)
	out.Paths = sortedSet(out.Paths)
	return out, nil
}

// normalizeHost reads one host pattern: an exact name, `*.suffix`, or `*`.
func normalizeHost(host string) (string, error) {
	// Before hostscope.Normalize, which reads "https://h" as host "https" and
	// port "//h".
	if trimmed := strings.TrimSpace(host); isURL(trimmed) {
		name, _, _ := strings.Cut(urlRoute(trimmed), "/")
		return "", fmt.Errorf("route host %q is a URL: a route names a host, %q", host, name)
	}
	host = hostscope.Normalize(host)
	if host == AnyHost {
		return host, nil
	}
	name := strings.TrimPrefix(host, "*.")
	if name == "" {
		return "", fmt.Errorf("a route must name a host")
	}
	if strings.ContainsAny(name, "/?#@:=, \t*") || hasControl(name) {
		if strings.Contains(name, "*") {
			return "", fmt.Errorf("route host %q may hold * only as `*` alone or a leading `*.`", host)
		}
		return "", fmt.Errorf("route host %q is not a host name", host)
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, "..") {
		return "", fmt.Errorf("route host %q has an empty label", host)
	}
	return host, nil
}

// normalizeMethod reads one HTTP method, upper-cased: a token of letters,
// digits, `-` and `_`.
func normalizeMethod(method string) (string, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" || strings.ContainsFunc(method, func(r rune) bool {
		return (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
	}) {
		return "", fmt.Errorf("route method %q is not an HTTP method", method)
	}
	return method, nil
}

// normalizePath reads one path pattern: it starts with "/", loses a trailing
// "/", and its segments are literal but for `*`, exactly one segment, and
// `**`, any number of segments and only last. It holds no query, fragment,
// space, "=" (the blocked suffix) or ",/" (the separator between paths).
func normalizePath(routePath string) (string, error) {
	routePath = strings.TrimSpace(routePath)
	if !strings.HasPrefix(routePath, "/") {
		return "", fmt.Errorf("route path %q must start with /", routePath)
	}
	if strings.ContainsAny(routePath, "?#= \t") || strings.Contains(routePath, ",/") || hasControl(routePath) {
		return "", fmt.Errorf("route path %q must be a plain path, without a query, fragment, spaces, = or ,/", routePath)
	}
	if routePath == "/" {
		return routePath, nil
	}
	trimmed := strings.TrimSuffix(routePath, "/")
	segments := strings.Split(trimmed, "/")[1:]
	for i, segment := range segments {
		switch {
		case segment == "":
			return "", fmt.Errorf("route path %q has an empty segment", routePath)
		case segment == "." || segment == "..":
			return "", fmt.Errorf("route path %q has a %q segment", routePath, segment)
		case segment == "**" && i != len(segments)-1:
			return "", fmt.Errorf("route path %q has ** before its last segment", routePath)
		case segment != "*" && segment != "**" && strings.Contains(segment, "*"):
			return "", fmt.Errorf("route path %q has * inside a segment: * is a whole segment, ** the rest", routePath)
		}
	}
	return trimmed, nil
}

// validatePlace checks one body place. A form place is FormPlacePrefix and a
// field name of at least one rune, with no space or control character, no
// "=" (the blocked suffix and the form's own separator) and no "," (the
// separator between places). Any other is an RFC 6901 JSON pointer to a
// member or element, so it starts with "/", and every "~" in it is "~0" or
// "~1". It holds no space or control character, no "=", and no ",/" or
// ",form:" (where the next place starts), so its typed form reads back as
// itself. Either is taken as written: a place names one exact place.
func validatePlace(place string) error {
	if name, ok := FormPlace(place); ok {
		if name == "" || strings.ContainsAny(name, "=, \t") || hasControl(name) || !utf8.ValidString(name) {
			return fmt.Errorf("route body place %s must name a form field without spaces, = or ,", Safe(place))
		}
		return nil
	}
	if !strings.HasPrefix(place, "/") {
		return fmt.Errorf("route body place %q must be a JSON pointer starting with /, or form:NAME", place)
	}
	if strings.ContainsAny(place, "= \t") || strings.Contains(place, ",/") || strings.Contains(place, ","+FormPlacePrefix) || hasControl(place) || !utf8.ValidString(place) {
		return fmt.Errorf("route body place %q must be a JSON pointer with no spaces, =, ,/ or ,form: in it", place)
	}
	for i := 0; i < len(place); i++ {
		if place[i] == '~' && (i+1 >= len(place) || (place[i+1] != '0' && place[i+1] != '1')) {
			return fmt.Errorf("route body place %q has a ~ that is not ~0 or ~1", place)
		}
	}
	return nil
}

// normalizeNames reads a list of GraphQL fields or MCP tools: names of
// allowed runes, each optionally ending in one `*`. A `*` alone is every
// name, so it drops the list.
func normalizeNames(what string, names []string, allowed func(rune) bool) ([]string, error) {
	var out []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "*" {
			return nil, nil
		}
		base := strings.TrimSuffix(name, "*")
		if base == "" || strings.ContainsFunc(base, func(r rune) bool { return !allowed(r) }) {
			return nil, fmt.Errorf("route %s %q is not a name, optionally ending in *", what, name)
		}
		out = append(out, name)
	}
	return sortedSet(out), nil
}

func isGraphQLNameRune(r rune) bool {
	return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

func isToolNameRune(r rune) bool {
	return isGraphQLNameRune(r) || r == '-' || r == '.' || r == '/'
}

// sortedSet sorts and dedupes a list, and is nil for an empty one.
func sortedSet(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	list = slices.Clone(list)
	slices.Sort(list)
	return slices.Compact(list)
}

// Parse reads a route as a person types it (Syntax):
//
//	[METHODS ]HOSTS[PATHS][ graphql=OPS[:FIELDS]][ mcp=TOOLS][ body=PLACES][ ws=PLACES][=blocked]
//
// METHODS is an optional first word of upper-case methods joined by commas.
// HOSTS is a comma list up to the first "/", and PATHS from it, several
// joined by a "," immediately followed by "/". OPS is a comma list of
// operation types, or `*` for any, and FIELDS a comma list of root fields;
// TOOLS is a comma list of tool names, or `*` for any. PLACES is one or more
// body places joined by commas: JSON pointers into a JSON body, each starting
// with "/", and form fields of a URL-encoded form body, each form:NAME. A
// comma followed by anything else is part of the pointer before it. The ws= PLACES
// are one JSON array of message places, {"at": POINTER, "when": {NAME:
// SCALAR}}, read as one JSON value whatever whitespace is inside it. The `=blocked` suffix
// on the whole text blocks the route. The route is normalized. Any other word
// is refused: an "=" anywhere else is the use a route once carried, which
// nothing reads any more.
func Parse(text string) (Route, error) {
	text = strings.TrimSpace(text)
	if meant, ok := urlTyped(text); ok {
		return Route{}, fmt.Errorf("route %q: a route takes a host and path, not a URL: %q", text, meant)
	}
	if rest, ok := strings.CutSuffix(text, "blocked"); ok {
		if rest, ok := strings.CutSuffix(strings.TrimSpace(rest), "="); ok {
			route, err := parseOpen(rest)
			if err == nil {
				route.Blocked = true
				return route, nil
			}
			// A route whose last tool is named "blocked" reads as written:
			// stripping the suffix left a bare `mcp`, which is not a route.
			if again, againErr := parseOpen(text); againErr == nil {
				return again, nil
			}
			return Route{}, fmt.Errorf("route %q: %w", text, err)
		}
	}
	route, err := parseOpen(text)
	if err != nil {
		return Route{}, fmt.Errorf("route %q: %w", text, err)
	}
	return route, nil
}

// parseOpen reads a route without its blocked suffix.
func parseOpen(text string) (Route, error) {
	text, ws, err := cutWebSocket(text)
	if err != nil {
		return Route{}, err
	}
	route, err := parseWords(text)
	if err != nil {
		return Route{}, err
	}
	route.WebSocket = ws
	return Normalize(route)
}

// parseWords reads a route's words but its ws= word, without normalizing it.
func parseWords(text string) (Route, error) {
	words := strings.Fields(text)
	if len(words) == 0 {
		return Route{}, fmt.Errorf("a route must name a host")
	}
	// A lone word of nothing but methods (`GET`, `GET,POST`) is methods
	// missing their host, not hosts that happen to be spelled like methods.
	if len(words) == 1 && allMethods(words[0]) {
		methods := strings.ToUpper(words[0])
		verb := "is a method"
		if strings.Contains(methods, ",") {
			verb = "are methods"
		}
		return Route{}, fmt.Errorf("%s %s; a route needs a host: `%s api.example.com/...`", methods, verb, methods)
	}
	if len(words) > 1 && !isMethodsWord(words[0]) && allMethods(words[0]) {
		return Route{}, fmt.Errorf("methods are upper case: %s", strings.ToUpper(words[0]))
	}
	var route Route
	if len(words) > 1 && isMethodsWord(words[0]) {
		route.Methods = strings.Split(words[0], ",")
		words = words[1:]
	}
	where := words[0]
	hosts, paths := where, ""
	if i := strings.Index(where, "/"); i >= 0 {
		hosts, paths = where[:i], where[i:]
	}
	if strings.Contains(hosts, "=") {
		return Route{}, fmt.Errorf("a route is %s; a route no longer carries a use", Syntax)
	}
	route.Hosts = strings.Split(hosts, ",")
	if paths != "" {
		for i, routePath := range strings.Split(paths, ",/") {
			if i > 0 {
				routePath = "/" + routePath
			}
			route.Paths = append(route.Paths, routePath)
		}
	}
	for _, word := range words[1:] {
		key, value, _ := strings.Cut(word, "=")
		switch key {
		case "graphql":
			if route.GraphQL != nil {
				return Route{}, fmt.Errorf("a route has one graphql=")
			}
			graphql, err := parseGraphQL(value)
			if err != nil {
				return Route{}, err
			}
			route.GraphQL = graphql
		case "mcp":
			if route.MCP != nil {
				return Route{}, fmt.Errorf("a route has one mcp=")
			}
			tools, err := splitList("mcp=TOOLS", value)
			if err != nil {
				return Route{}, err
			}
			route.MCP = &MCP{Tools: tools}
		case "body":
			if route.Body != nil {
				return Route{}, fmt.Errorf("a route has one body=")
			}
			starts := func(piece string) bool {
				return strings.HasPrefix(piece, "/") || strings.HasPrefix(piece, FormPlacePrefix)
			}
			if !starts(value) {
				return Route{}, fmt.Errorf("body=PLACES needs JSON pointers, each starting with /, or form fields, each form:NAME")
			}
			route.Body = &Body{}
			for _, piece := range strings.Split(value, ",") {
				if last := len(route.Body.Places) - 1; !starts(piece) {
					route.Body.Places[last] += "," + piece
					continue
				}
				route.Body.Places = append(route.Body.Places, piece)
			}
		default:
			return Route{}, fmt.Errorf("%q is not part of a route: a route is %s", word, Syntax)
		}
	}
	return route, nil
}

// knownMethods are the HTTP methods a word is read as, whatever its case, to
// tell a person who typed one where a host belongs that it is not one.
var knownMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"}

func knownMethod(word string) bool {
	return slices.Contains(knownMethods, strings.ToUpper(word))
}

// registeredMethods are the method names of the IANA HTTP Method Registry
// (https://www.iana.org/assignments/http-methods), sorted, leaving out `*`,
// which is reserved and no method. It is copied by hand: a method the
// registry gains is added here by an ordinary change. A route may name any
// method token (ADR 26-12-02-140 §1); this list only says which ones a person
// is warned of, so it is never read on the path that decides a request.
var registeredMethods = []string{
	"ACL", "BASELINE-CONTROL", "BIND", "CHECKIN", "CHECKOUT", "CONNECT", "COPY",
	"DELETE", "GET", "HEAD", "LABEL", "LINK", "LOCK", "MERGE", "MKACTIVITY",
	"MKCALENDAR", "MKCOL", "MKREDIRECTREF", "MKWORKSPACE", "MOVE", "OPTIONS",
	"ORDERPATCH", "PATCH", "POST", "PRI", "PROPFIND", "PROPPATCH", "PUT",
	"QUERY", "REBIND", "REPORT", "SEARCH", "TRACE", "UNBIND", "UNCHECKOUT",
	"UNLINK", "UNLOCK", "UPDATE", "UPDATEREDIRECTREF", "VERSION-CONTROL",
}

func registeredMethod(method string) bool {
	_, found := slices.BinarySearch(registeredMethods, method)
	return found
}

// UnregisteredMethods are the methods a route names that the HTTP Method
// Registry does not, in the route's order, each once. Such a route is valid
// and matches only requests that use the method; this is advice for the
// person who typed or approves it, and never refuses anything.
func UnregisteredMethods(r Route) []string {
	var out []string
	for _, method := range r.Methods {
		if !registeredMethod(method) && !slices.Contains(out, method) {
			out = append(out, method)
		}
	}
	return out
}

// MethodWarning is what a person is told of a route naming a method the
// registry does not, or "" for a route that names none: the methods, and that
// the route stands and matches only requests that use them.
func MethodWarning(r Route) string {
	methods := UnregisteredMethods(r)
	switch len(methods) {
	case 0:
		return ""
	case 1:
		return methods[0] + " is not a registered HTTP method; the route matches only requests that use it"
	}
	list := strings.Join(methods[:len(methods)-1], ", ") + " and " + methods[len(methods)-1]
	return list + " are not registered HTTP methods; the route matches only requests that use them"
}

// allMethods reports whether a word is a comma list of nothing but known
// methods, in any case.
func allMethods(word string) bool {
	return !slices.ContainsFunc(strings.Split(word, ","), func(w string) bool { return !knownMethod(w) })
}

// isMethodsWord reports whether a route's first word is its methods: upper
// case, without anything a host or path holds.
func isMethodsWord(word string) bool {
	return word == strings.ToUpper(word) && !strings.ContainsAny(word, "./*=:") &&
		strings.ContainsFunc(word, func(r rune) bool { return r >= 'A' && r <= 'Z' })
}

// parseGraphQL reads the value of a graphql= word: OPS[:FIELDS].
func parseGraphQL(value string) (*GraphQL, error) {
	ops, fields, hasFields := strings.Cut(value, ":")
	operations, err := splitList("graphql=OPS", ops)
	if err != nil {
		return nil, err
	}
	graphql := &GraphQL{}
	if !slices.Contains(operations, "*") {
		graphql.Operations = operations
	}
	if hasFields {
		if graphql.Fields, err = splitList("graphql=OPS:FIELDS", fields); err != nil {
			return nil, err
		}
	}
	return graphql, nil
}

// splitList reads a comma list that must name at least one item.
func splitList(what, value string) ([]string, error) {
	items := strings.Split(value, ",")
	if slices.Contains(items, "") {
		return nil, fmt.Errorf("%s needs a comma list without empty items (`*` for any)", what)
	}
	return items, nil
}

// Format is a route as Parse reads it, canonical when the route is normalized.
func Format(r Route) string {
	var b strings.Builder
	if len(r.Methods) > 0 {
		b.WriteString(strings.Join(r.Methods, ","))
		b.WriteByte(' ')
	}
	b.WriteString(strings.Join(r.Hosts, ","))
	b.WriteString(strings.Join(r.Paths, ","))
	if r.GraphQL != nil {
		b.WriteString(" graphql=")
		if len(r.GraphQL.Operations) == 0 {
			b.WriteString("*")
		}
		b.WriteString(strings.Join(r.GraphQL.Operations, ","))
		if len(r.GraphQL.Fields) > 0 {
			b.WriteByte(':')
			b.WriteString(strings.Join(r.GraphQL.Fields, ","))
		}
	}
	if r.MCP != nil {
		b.WriteString(" mcp=")
		if len(r.MCP.Tools) == 0 {
			b.WriteString("*")
		}
		b.WriteString(strings.Join(r.MCP.Tools, ","))
	}
	if r.Body != nil {
		b.WriteString(" body=")
		b.WriteString(strings.Join(r.Body.Places, ","))
	}
	if r.WebSocket != nil {
		b.WriteString(" ws=")
		b.Write(marshalPlaces(r.WebSocket.Places))
	}
	if r.Blocked {
		b.WriteString(BlockedSuffix)
	}
	return b.String()
}

// FromLegacy converts a route stored before routes named host patterns
// (ADR 26-10-27-880 §8) without narrowing or widening it: a host covered
// itself and every host beneath it, so h becomes [h, *.h], and `*` stays `*`;
// a path was a prefix on whole segments, so p becomes p/**, and no path (or
// "/") stays no path. A legacy path holding `*` was literal and would now be
// a glob, so it is refused rather than widened.
func FromLegacy(host, path string, blocked bool) (Route, error) {
	host = hostscope.Normalize(host)
	route := Route{Hosts: []string{host}, Blocked: blocked}
	if host != AnyHost {
		if strings.Contains(host, "*") {
			return Route{}, fmt.Errorf("legacy route host %q is not a host name", host)
		}
		route.Hosts = append(route.Hosts, "*."+host)
	}
	path = strings.TrimSuffix(strings.TrimSpace(path), "/")
	if path != "" {
		if strings.Contains(path, "*") {
			return Route{}, fmt.Errorf("legacy route path %q holds *, which a route now reads as a glob", path)
		}
		route.Paths = []string{path + "/**"}
	}
	return Normalize(route)
}

// isURL reports whether a word starts with a URL scheme and "://": a
// "://" after a "/" is in a path, not a scheme.
func isURL(word string) bool {
	scheme, _, ok := strings.Cut(word, "://")
	if !ok || scheme == "" || !unicode.IsLetter(rune(scheme[0])) {
		return false
	}
	return !strings.ContainsFunc(scheme, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '+' && r != '-' && r != '.'
	})
}

// urlTyped reports whether a typed route's host word is a URL, and if so the
// route it meant: the typed text with only that word changed (urlRoute), so
// its methods, its blocks and its =blocked all stand. A suggestion never
// allows more than what was typed.
func urlTyped(text string) (string, bool) {
	words := strings.Fields(text)
	if len(words) > 1 && isMethodsWord(words[0]) {
		words = words[1:]
	}
	if len(words) == 0 || !isURL(words[0]) {
		return "", false
	}
	word := words[0]
	return strings.Replace(text, word, urlRoute(word), 1), true
}

// urlRoute is the route a URL typed in a route's place meant: its scheme
// and any user and password removed, its query and fragment dropped, and its
// host lower-cased. A =blocked the word ends in is kept.
func urlRoute(url string) string {
	url, blocked := strings.CutSuffix(url, BlockedSuffix)
	_, rest, _ := strings.Cut(url, "://")
	if i := strings.IndexAny(rest, "?#"); i >= 0 {
		rest = rest[:i]
	}
	host, path, _ := strings.Cut(rest, "/")
	if i := strings.LastIndex(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	if path != "" {
		path = "/" + path
	}
	if blocked {
		path += BlockedSuffix
	}
	return strings.ToLower(host) + path
}

// hasControl reports whether text holds a control character. A route is
// shown to the person who approves or reads it, so nothing in it may move
// their terminal; no host or path needs one.
func hasControl(text string) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) })
}

// OpenRouteHosts are the host patterns the open routes of a list name, in
// order, each once: where a credential held to the list may be sent, as the
// agent credentials protocol speaks of it.
func OpenRouteHosts(routes []Route) []string {
	var out []string
	for _, route := range routes {
		if route.Blocked {
			continue
		}
		for _, host := range route.Hosts {
			if !slices.Contains(out, host) {
				out = append(out, host)
			}
		}
	}
	return out
}
