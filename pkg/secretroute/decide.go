package secretroute

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/discobox-ai/discobox/pkg/hostscope"
)

// Request is what a route is matched against. Body is called at most once,
// and only when a candidate route needs it: one with a protocol block, or one
// with methods on a POST whose body may carry a `_method` — a URL-encoded
// form, no Content-Type, or JSON (readBodyMethods). It returns the request
// body (decoded from gzip/deflate/identity) and true, or false when the body
// is past the capture limit, unreadable, in another encoding, or the request
// upgrades the connection. A nil Body is "no body available".
//
// Method-scoped routes require a readable body whenever it may carry an override.
//
// Header is read for the methods a request names besides its request line
// (methodOverrideHeaders) and for the Content-Type that says whether its body
// may name one; a nil Header names none.
//
// At is where in the request the credential is carried, each decided on its
// own and every one needing to be allowed: InHeaders for its headers or
// query, or a body place: the JSON pointer of a string in a JSON body, or
// the form place (FormPlace) of a field in a URL-encoded form body, that is
// exactly the credential's sentinel. None is InHeaders alone.
//
// Message is set for a credential carried in a message a client sent on the
// WebSocket connection the request upgraded (ADR 26-11-06-442): the request
// is the upgrade's, as the client sent it, and every At is then a JSON
// pointer into the message, at a string that is exactly the sentinel.
type Request struct {
	Method  string
	Host    string // without port, normalized as hostscope does
	URL     string // raw request URL; the path is read with RequestPaths
	Header  http.Header
	Body    func() ([]byte, bool)
	At      []string
	Message *Message
	SSH     bool
	Port    int // the destination port of an SSH request; unread otherwise
}

// InHeaders is a credential carried in a request's headers or query, as At
// names it.
const InHeaders = ""

// methodOverrideHeaders are the headers servers read a method from in place
// of the request line's (Google APIs, OData, Rack, Laravel and others). A
// request's method is what the upstream executes, so a request is held to
// every method it names.
var methodOverrideHeaders = []string{"X-Http-Method-Override", "X-Http-Method", "X-Method-Override"}

// methodOverrideParam is the query or form parameter servers read a method
// from (Rack::MethodOverride, Laravel, Rails).
const methodOverrideParam = "_method"

// RequestPaths are the paths a request's URL is matched on. The first is the
// path decoded. A request is held to every reading, and the proxy cannot tell
// how the upstream reads a path, so one is read the ways upstreams are known
// to read it that an ASCII path can take:
//
//   - An encoded "/" is data to a server that routes on the path as sent and a
//     separator to one that decodes it first, so a path holding one is also
//     read with it kept inside its segment: /mcp/x%2Freadonly is
//     /mcp/x/readonly decoded and /mcp/x%2Freadonly as sent.
//   - A ";" starts a segment's path parameters, which servlet containers
//     (Tomcat, Jetty) drop before routing, so a path holding one is also read
//     with each segment's parameters removed: /admin;x/a is /admin/a. They are
//     removed both at a ";" as sent, before decoding (Tomcat), and at one
//     decoded from %3B, for a server that decodes first.
//
// Each of those is also read through the steps servers take before routing
// (pathSteps): a second decoding (IIS), IIS's %uXXXX escapes, and each
// segment's ";" parameters removed. The steps are taken in every order, each
// on every reading the others made, until no step makes a reading not already
// read: one step makes what another reads (a second decoding turns %253B into
// a ";"), and one step moves where another cuts (a decoding that makes a "/"
// ends a ";" parameter sooner).
//
// What servers do beyond that differs from one to the next and cannot all be
// read, so a path whose readings hold any of it is not read at all: ambiguous
// says why, and a route that names a path does not match it (pathUnbounded).
// That is a path holding, in any reading, a byte outside ASCII (Windows'
// best-fit conversion under each code page, overlong UTF-8 under each kind of
// decoder, a double-byte character ending in a "\" byte), a control byte (a
// NUL a C string cuts at), any other byte a path carries only escaped
// (pathByte: outside RFC 3986 pchar, "/" and "%"; "\", a separator to IIS
// and ASP.NET, a "?" or "#" a server re-reading the decoded path as a URL
// ends it at, and space among them), a "(", a letter and a "(" (an ASP.NET
// cookieless token, "(S(x))", which ASP.NET removes before routing), a
// segment of dots, spaces and "+" alone, also before a ":" stream name ("."
// and ".." resolved by a proxy in front or not at all, "..." and ".. " as
// Windows reads them, ".+" where "+" is read as a space), or an empty segment
// but a trailing "/". A segment's other trailing dots and spaces are matched,
// not read away: a route's segment compares exactly (pathMatches), so a
// route never reaches a path its writer did not name, and one naming a
// segment that ends in a dot (a DNS zone, example.org.) still matches it.
// So /public/..%5Cadmin, /public/%252e%252e/admin, /public/%c0%ae%c0%ae and
// /public/..%C2%A5admin match no route naming a path, and a route naming
// none, or only /**, matches each. A path's NTFS streams (x::$DATA) and 8.3
// short names (ADMINI~1) are not read: each names a file in the directory a
// route's earlier segments already matched, so neither steps out of it, and
// a literal segment a route names compares exactly.
//
// A URL that does not parse has the root path, and is ambiguous: the proxy
// sends it on as it is, and the upstream reads it its own way (IIS reads
// %u0061 as "a"). A path longer than pathLimit,
// or one whose readings past its four base readings come to more than
// readingBytes in all, has no readings: the error says which, and Decide
// refuses the request with it under any route.
func RequestPaths(rawURL string) (paths []string, ambiguous string, err error) {
	escapedPath, ok := limitedPath(rawURL)
	if !ok {
		return nil, "", fmt.Errorf("the request's path is longer than %d KiB, which no credential is sent on", pathLimit>>10)
	}
	if _, err := url.Parse(rawURL); err != nil {
		ambiguous = "does not parse as a URL"
	}
	escaped := strings.Split(escapedPath, "/")
	// Readings are kept in sets: the sandbox writes the path, and comparing
	// each reading with every other would cost its length times their
	// number squared.
	cleaned := map[string]bool{}
	read := 0
	for _, paramsAsSent := range []bool{false, true} {
		for _, slashDecoded := range []bool{true, false} {
			base := baseReading(escaped, paramsAsSent, slashDecoded)
			readings := []string{base}
			seen := map[string]bool{base: true}
			// Every step on every reading, the ones it makes included, until
			// none makes a new one.
			for i := 0; i < len(readings); i++ {
				for _, step := range pathSteps {
					if next := step(readings[i]); !seen[next] {
						if read += len(next); read > readingBytes {
							return nil, "", errors.New("the request's path reads too many ways, which no credential is sent on")
						}
						seen[next] = true
						readings = append(readings, next)
					}
				}
			}
			for _, reading := range readings {
				if ambiguous == "" {
					ambiguous = pathAmbiguity(reading)
				}
				if p := cleanPath(reading); !cleaned[p] {
					cleaned[p] = true
					paths = append(paths, p)
				}
			}
		}
	}
	return paths, ambiguous, nil
}

// pathAmbiguity is why an upstream may read one of a path's readings in a
// way RequestPaths does not, or "" when none: see RequestPaths.
func pathAmbiguity(reading string) string {
	for i := 0; i < len(reading); i++ {
		switch c := reading[i]; {
		case c >= utf8.RuneSelf:
			return "holds a character outside ASCII, which servers convert in more ways than the proxy can read"
		case c < 0x20 || c == 0x7f:
			return "holds a control character, such as a NUL"
		case c == '\\':
			return `holds a "\", which some servers read as "/"`
		case c == '?' || c == '#':
			return fmt.Sprintf("holds a %q once decoded, which a server that reads the decoded path as a URL ends it at", c)
		case !pathByte[c]:
			return fmt.Sprintf("holds a %q once decoded, which a path carries only escaped", c)
		}
	}
	// ASP.NET strips cookieless tokens such as "(S(x))" from a path before
	// routing it, whether or not cookieless sessions are on.
	for i := 0; i+2 < len(reading); i++ {
		if reading[i] == '(' && reading[i+2] == '(' && isASCIILetter(reading[i+1]) {
			return `holds a "(" letter "(" (such as "(S(x))"), which ASP.NET removes from a path before routing it`
		}
	}
	segments := strings.Split(strings.TrimPrefix(reading, "/"), "/")
	for i, segment := range segments {
		if segment == "" {
			if i == len(segments)-1 {
				continue
			}
			return "holds an empty segment"
		}
		// Windows reads x:y as stream y of file x, and a server that reads
		// "+" as a space and Windows, which drops a segment's trailing
		// spaces, read ".+" as ".".
		name, _, _ := strings.Cut(segment, ":")
		if name != "" && strings.Trim(name, ". +") == "" {
			return "holds a segment of dots, spaces and \"+\" alone, such as \"..\""
		}
	}
	return ""
}

func isASCIILetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// pathByte holds the bytes a URL path may carry unescaped (RFC 3986 pchar,
// "/"), and "%", which a decoded path holds where it was escaped and which
// RequestPaths reads through a second decoding.
var pathByte = func() (set [utf8.RuneSelf]bool) {
	for _, c := range []byte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~!$&'()*+,;=:@/%") {
		set[c] = true
	}
	return set
}()

// baseReading is one of RequestPaths' four base readings of a request's
// escaped path, split at "/": each segment's ";" parameters removed as sent
// or not, and an encoded "/" decoded or kept in its segment. Every other
// escape is read as the server would, so an encoded dot segment (%2e%2e) or
// ";" (%3B) still counts.
func baseReading(escaped []string, paramsAsSent, slashDecoded bool) string {
	segments := make([]string, len(escaped))
	for i, segment := range escaped {
		if paramsAsSent {
			segment, _, _ = strings.Cut(segment, ";")
		}
		if slashDecoded {
			segments[i] = unescapeSegment(segment)
		} else {
			segments[i] = unescapeExceptSlash(segment)
		}
	}
	return strings.Join(segments, "/")
}

// pathLimit is the longest path a request may carry a credential on,
// measured as the URL's escaped path (url.URL.EscapedPath), which every
// reading is built from. RequestPaths reads a path many ways, each about
// its length, and a sandbox writes the path: the proxy decides every request
// carrying a credential, once for each sentinel and each WebSocket message,
// so a path without a bound is work without one. No API a route is written
// for routes on a path anywhere near it.
const pathLimit = 16 << 10

// readingBytes bounds the readings RequestPaths makes of one path past its
// four base readings, in bytes all told. Every ambiguity in a path adds
// readings, and the sandbox writes the path, so this bounds what one
// decision costs: each reading is taken through every step once and matched
// against every list. An ordinary path reads a few ways; one past the bound
// carries no credential. A long path reaches it in a few readings; a short
// one can read many ways, each as short as it.
const readingBytes = 256 << 10

// limitedPath is the escaped path every reading of a request's path is built
// from: "/" for a URL that does not parse or has none, and false past
// pathLimit.
func limitedPath(rawURL string) (string, bool) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Path == "" {
		return "/", true
	}
	escaped := u.EscapedPath()
	return escaped, len(escaped) <= pathLimit
}

// decodedPath is the first of RequestPaths' readings alone, the path decoded,
// or false past pathLimit: what BodyPlaces and WebSocketCandidate match on.
// They only say whether the proxy reads a body or a connection's messages
// for a credential, and Decide holds what it finds to every reading, so a
// request Decide allows is one whose decoded path an open route matches.
func decodedPath(rawURL string) (string, bool) {
	escaped, ok := limitedPath(rawURL)
	if !ok {
		return "", false
	}
	return cleanPath(baseReading(strings.Split(escaped, "/"), false, true)), true
}

// cleanPath is a reading rooted, with its dot segments resolved and its
// empty segments dropped, but a trailing "/" kept: an upstream may serve /a/
// and /a apart, so a route that names /a does not match /a/ (pathMatches).
// A reading with a dot or empty segment is ambiguous (pathAmbiguity), so
// this changes no reading of a path a route naming a path matches.
func cleanPath(reading string) string {
	p := path.Clean("/" + reading)
	if p != "/" && strings.HasSuffix(reading, "/") {
		p += "/"
	}
	return p
}

// pathSteps are the steps a server may take to normalize a decoded path
// before routing it. RequestPaths takes them in every order. Each returns
// its input at once, without allocating, on a path without what it reads,
// so a path without "%" or ";" reads one way.
var pathSteps = []func(string) string{
	decodedAgain,
	percentUDecoded,
	withoutPathParams,
}

// percentUDecoded decodes each IIS %uXXXX escape, four hex digits naming a
// UTF-16 code unit, as IIS does: /%u002e%u002e is /.. there. A high
// surrogate escape followed by a low one decodes to the character the pair
// names, as IIS and .NET's HttpUtility.UrlDecode decode it, and any other
// surrogate escape to U+FFFD. Either is outside ASCII, so pathAmbiguity
// refuses it: a pair names a character an upstream may fold to ASCII
// (U+1D41F to "f"), and leaving it as text would hide that folding.
func percentUDecoded(p string) string {
	if !strings.Contains(p, "%u") && !strings.Contains(p, "%U") {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		r, ok := percentUUnit(p, i)
		if !ok {
			b.WriteByte(p[i])
			continue
		}
		i += 5
		switch {
		case !utf16.IsSurrogate(r):
			b.WriteRune(r)
		case r < 0xDC00:
			if low, ok := percentUUnit(p, i+1); ok && low >= 0xDC00 && low <= 0xDFFF {
				b.WriteRune(utf16.DecodeRune(r, low))
				i += 6
				continue
			}
			b.WriteRune(utf8.RuneError)
		default:
			b.WriteRune(utf8.RuneError)
		}
	}
	return b.String()
}

// percentUUnit reads the %uXXXX escape at p[i], if one starts there, as the
// UTF-16 code unit it names.
func percentUUnit(p string, i int) (rune, bool) {
	if i+5 >= len(p) || p[i] != '%' || (p[i+1] != 'u' && p[i+1] != 'U') ||
		!isHex(p[i+2]) || !isHex(p[i+3]) || !isHex(p[i+4]) || !isHex(p[i+5]) {
		return 0, false
	}
	return rune(unhex(p[i+2]))<<12 | rune(unhex(p[i+3]))<<8 | rune(unhex(p[i+4]))<<4 | rune(unhex(p[i+5])), true
}

// decodedAgain decodes every valid escape in an already decoded path, and
// leaves any "%" that does not start one as it is, as a server decoding a
// second time would: /%252e%252e is /%2e%2e decoded once and /.. twice.
func decodedAgain(p string) string {
	if !strings.Contains(p, "%") {
		return p
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+2 < len(p) && isHex(p[i+1]) && isHex(p[i+2]) {
			b.WriteByte(unhex(p[i+1])<<4 | unhex(p[i+2]))
			i += 2
			continue
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

func isHex(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case c <= '9':
		return c - '0'
	case c <= 'F':
		return c - 'A' + 10
	default:
		return c - 'a' + 10
	}
}

// unescapeSegment decodes every escape in a path segment, or leaves it as
// sent when it does not decode.
func unescapeSegment(segment string) string {
	if unescaped, err := url.PathUnescape(segment); err == nil {
		return unescaped
	}
	return segment
}

// unescapeExceptSlash decodes every escape in a path segment but an encoded
// "/", which stays as %2F, so the segment keeps it as data.
func unescapeExceptSlash(segment string) string {
	parts := strings.Split(strings.ReplaceAll(segment, "%2f", "%2F"), "%2F")
	for i, part := range parts {
		parts[i] = unescapeSegment(part)
	}
	return strings.Join(parts, "%2F")
}

// withoutPathParams removes each segment's path parameters, from its first
// ";" to its end.
func withoutPathParams(p string) string {
	if !strings.Contains(p, ";") {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	inParams := false
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '/':
			inParams = false
		case ';':
			inParams = true
		}
		if !inParams {
			b.WriteByte(p[i])
		}
	}
	return b.String()
}

// Decide requires a positive match in every list, for every reading of the
// path and every credential placement. Constrained routes require readable
// effective methods, GraphQL operations and MCP calls.
func Decide(lists [][]Route, req Request) (allowed bool, reason string) {
	return newMatcher(req).decide(lists)
}

// decide is Decide for the matcher's request, which reads its path and body
// once however many grants and lists it is decided against.
func (m *matcher) decide(lists [][]Route) (allowed bool, reason string) {
	if len(lists) == 0 {
		return false, "this credential has no routes"
	}
	if m.req.SSH {
		return decideSSH(lists, m.req.Host, m.req.Port)
	}
	uses := m.req.At
	if len(uses) == 0 {
		if m.req.Message != nil {
			return false, "a message carries no credential to decide"
		}
		uses = []string{InHeaders}
	}
	if slices.ContainsFunc(lists, func(routes []Route) bool { return len(routes) == 0 }) {
		return false, "this credential has no routes"
	}
	if m.pathsErr != nil {
		return false, m.pathsErr.Error()
	}
	// One reading at a time, split once for every list and use, and never
	// every reading held split at once.
	for _, requestPath := range m.paths {
		segments := splitPath(requestPath)
		for _, routes := range lists {
			for _, at := range uses {
				if allowed, reason := m.decideReading(routes, requestPath, segments, at); !allowed {
					return false, reason
				}
			}
		}
	}
	return true, ""
}

// decideReading requires a match in one list, for one use of the credential,
// at one reading of the request's path split into segments. Specificity only
// selects the closest route to report when none matches.
func (m *matcher) decideReading(routes []Route, requestPath string, segments []string, at string) (allowed bool, reason string) {
	nearBest, nearReason := rank{}, ""
	for _, route := range routes {
		specificity, ok, near, why := m.route(route, segments, at)
		if ok {
			return true, ""
		}
		if near && (nearReason == "" || specificity.compare(nearBest) > 0) {
			nearBest, nearReason = specificity, "route "+Format(route)+" "+why
		}
	}
	if nearReason != "" {
		return false, nearReason
	}
	return false, fmt.Sprintf("this credential has no route to %s", m.where(requestPath, at))
}

// HostAllowed checks whether all required lists cover the host. Decide
// checks the remaining route constraints before the value can be sent.
func HostAllowed(lists [][]Route, host string) bool {
	if len(lists) == 0 {
		return false
	}
	host = hostscope.Normalize(host)
	for _, routes := range lists {
		if !hostOpen(routes, host) {
			return false
		}
	}
	return true
}

func hostOpen(routes []Route, host string) bool {
	return slices.ContainsFunc(routes, func(route Route) bool {
		if route.SSH != nil {
			return false
		}
		_, ok := hostScore(route.Hosts, host)
		return ok
	})
}

// rank is how specifically a route answers for a request: its host first,
// then its path. It decides nothing: it only picks which near-miss open route
// a refusal names.
type rank struct {
	host int
	path pathRank
}

func (r rank) compare(other rank) int {
	if r.host != other.host {
		return cmp.Compare(r.host, other.host)
	}
	return r.path.compare(other.path)
}

// pathRank is how specific a matching path pattern is: a route with no paths
// is least; otherwise more literal segments before the first wildcard, then
// more segments (a trailing `**` not counted), then without `**`.
type pathRank struct {
	any      bool // the route names no paths
	literal  int
	segments int
	rest     bool // the pattern ends in **
}

func (r pathRank) compare(other pathRank) int {
	switch {
	case r.any != other.any:
		if r.any {
			return -1
		}
		return 1
	case r.literal != other.literal:
		return cmp.Compare(r.literal, other.literal)
	case r.segments != other.segments:
		return cmp.Compare(r.segments, other.segments)
	case r.rest != other.rest:
		if r.rest {
			return -1
		}
		return 1
	}
	return 0
}

// hostScore is how specifically a route's hosts answer for host, and whether
// any covers it: its most specific matching pattern, ranked by label count
// (a `*.suffix` counts its suffix's), an exact name above a wildcard of as
// many labels, and `*` below every other.
func hostScore(patterns []string, host string) (int, bool) {
	best, found := 0, false
	for _, pattern := range patterns {
		score, ok := hostPatternScore(pattern, host)
		if ok && (!found || score > best) {
			best, found = score, true
		}
	}
	return best, found
}

func hostPatternScore(pattern, host string) (int, bool) {
	pattern = hostscope.Normalize(pattern)
	switch {
	case host == "":
		return 0, false
	case pattern == AnyHost:
		return 0, true
	case strings.HasPrefix(pattern, "*."):
		suffix := pattern[2:]
		if !strings.HasSuffix(host, "."+suffix) {
			return 0, false
		}
		return 2 * labels(suffix), true
	case pattern == host:
		return 2*labels(pattern) + 1, true
	}
	return 0, false
}

func labels(name string) int {
	return strings.Count(name, ".") + 1
}

// pathScore is how specifically a route's paths answer for a request path,
// and whether any matches it.
func pathScore(patterns []string, requestSegments []string) (pathRank, bool) {
	if len(patterns) == 0 {
		return pathRank{any: true}, true
	}
	best, found := pathRank{}, false
	for _, pattern := range patterns {
		segments := splitPath(pattern)
		if !pathMatches(segments, requestSegments) {
			continue
		}
		// A trailing ** matches zero segments, so it never makes a pattern
		// more specific than the same pattern without it: it counts only
		// through rest, which loses a tie.
		r := pathRank{rest: len(segments) > 0 && segments[len(segments)-1] == "**"}
		if r.rest {
			segments = segments[:len(segments)-1]
		}
		r.segments = len(segments)
		r.literal = slices.Index(segments, "*")
		if r.literal < 0 {
			r.literal = len(segments)
		}
		if !found || r.compare(best) > 0 {
			best, found = r, true
		}
	}
	return best, found
}

// pathUnbounded reports whether a route's paths match every path: it names
// none, or one is /** alone. Only such a route matches a path RequestPaths
// finds ambiguous, because every way an upstream reads it is one it allows.
func pathUnbounded(patterns []string) bool {
	return len(patterns) == 0 || slices.ContainsFunc(patterns, func(pattern string) bool {
		segments := splitPath(pattern)
		return len(segments) == 1 && segments[0] == "**"
	})
}

// PathMayMatch reports whether a request's path could fall on one of
// patterns as any upstream might read it: no patterns, a path RequestPaths
// finds ambiguous or cannot read, or any of its readings matching once case
// is ignored and ";" parameters, trailing dots and spaces, and empty segments
// are dropped from it and from the pattern. It is the lenient side of the
// reading Decide refuses on, for a caller that must not miss a request (a
// meter) rather than one that must not grant one: it never decides whether a
// credential is sent.
func PathMayMatch(patterns []string, rawURL string) bool {
	if len(patterns) == 0 {
		return true
	}
	readings, ambiguous, err := RequestPaths(rawURL)
	if err != nil || ambiguous != "" {
		return true
	}
	for _, reading := range readings {
		request := lenientSegments(reading)
		for _, pattern := range patterns {
			if pathMatches(lenientSegments(pattern), request) {
				return true
			}
		}
	}
	return false
}

// lenientSegments is a path's or pattern's segments, lower-cased, each
// without its ";" parameters and trailing dots and spaces, empty ones
// dropped.
func lenientSegments(p string) []string {
	var out []string
	for _, segment := range splitPath(strings.ToLower(p)) {
		segment, _, _ = strings.Cut(segment, ";")
		if segment = strings.TrimRight(segment, ". "); segment != "" {
			out = append(out, segment)
		}
	}
	return out
}

// splitPath is a path's segments: none for "/", and an empty last one for a
// path that ends in "/".
func splitPath(p string) []string {
	p = strings.TrimPrefix(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// pathMatches reports whether a pattern's segments match a request path's,
// whole: `*` is exactly one segment, not an empty one, a trailing `**` zero
// or more, and any other segment is literal and compares exactly, case
// included: an upstream that minds case serves /Admin apart from /admin, so
// a route naming /admin reaches only /admin. A request ending in "/" has an
// empty last segment, so only a `**` matches it.
func pathMatches(pattern, request []string) bool {
	for i, segment := range pattern {
		if segment == "**" {
			return true
		}
		if i >= len(request) {
			return false
		}
		// "*" is one non-empty segment; a trailing "" (a pattern ending in
		// "/") matches only a request path's trailing "/".
		if segment == "*" && request[i] == "" || segment != "*" && segment != request[i] {
			return false
		}
	}
	return len(pattern) == len(request)
}

// matcher matches routes against one request, reading its body at most once.
type matcher struct {
	req      Request
	method   string
	host     string
	paths    []string // RequestPaths, read once for every grant, list and use
	pathsErr error    // why RequestPaths read none

	// pathAmbiguity is why an upstream may read the path in a way none of
	// paths is, or "": no route that names a path matches it then.
	pathAmbiguity string

	bodyRead bool
	body     []byte
	bodyOK   bool

	graphQLRead *graphQLRequest
	mcpRead     *mcpRequest

	// The methods the request names: its request line's, its override
	// headers' and its URL's _method (methods, unknown when the URL does not
	// parse), and its body's _method, read only when a route with methods
	// asks (bodyMethods, bodyMethodsState).
	methods          []namedMethod
	methodsUnknown   bool
	bodyMethodsRead  bool
	bodyMethods      []string
	bodyMethodsState bodyState
	bodyNotRead      bool   // the body _method is unknown because Body returned false
	bodyUnparsed     string // why a body that was read names no known _method, for a reason
}

// namedMethod is a method a request names, and what named it: "" for the
// request line.
type namedMethod struct {
	method, by string
}

// bodyMethodParam is what names a body's _method, in a reason.
const bodyMethodParam = "_method in the body"

// unreadableBody is why a route that needs the body does not match one Body
// could not return, after "route X".
const unreadableBody = "needs the body, which could not be read (too large, of undeclared length, or in an encoding the proxy cannot decode)"

func newMatcher(req Request) *matcher {
	m := &matcher{req: req, method: strings.ToUpper(req.Method), host: hostscope.Normalize(req.Host)}
	m.paths, m.pathAmbiguity, m.pathsErr = RequestPaths(req.URL)
	m.methods = []namedMethod{{method: m.method}}
	for _, name := range methodOverrideHeaders {
		for _, value := range req.Header.Values(name) {
			for _, method := range overrideMethods(value) {
				m.methods = append(m.methods, namedMethod{method: method, by: displayHeader(name)})
			}
		}
	}
	if u, err := url.Parse(req.URL); err != nil {
		m.methodsUnknown = true
	} else if values, err := url.ParseQuery(u.RawQuery); err != nil {
		m.methodsUnknown = true
	} else {
		for _, value := range values[methodOverrideParam] {
			for _, method := range overrideMethods(value) {
				m.methods = append(m.methods, namedMethod{method: method, by: "_method in the URL"})
			}
		}
	}
	return m
}

// displayHeader is an override header's name as its documentation spells it.
func displayHeader(name string) string {
	return strings.ReplaceAll(name, "-Http-", "-HTTP-")
}

// named is a method and what named it, for a reason.
func (n namedMethod) named() string {
	if n.by == "" {
		return Safe(n.method)
	}
	return Safe(n.method) + ", named by " + n.by
}

// overrideMethods are the methods one override value names: each of its
// non-empty comma-separated items, upper-cased.
func overrideMethods(value string) []string {
	var out []string
	for item := range strings.SplitSeq(value, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, strings.ToUpper(item))
		}
	}
	return out
}

// methodsMatch requires every effective method to be known and allowed.
func (m *matcher) methodsMatch(methods []string) (bool, string) {
	in := func(method string) bool { return slices.Contains(methods, method) }
	if m.methodsUnknown {
		return false, "cannot read the request's query string for its _method"
	}
	if i := slices.IndexFunc(m.methods, func(n namedMethod) bool { return !in(n.method) }); i >= 0 {
		return false, "does not allow " + m.methods[i].named()
	}
	bodyMethods, state := m.readBodyMethods()
	if i := slices.IndexFunc(bodyMethods, func(method string) bool { return !in(method) }); i >= 0 {
		return false, "does not allow " + namedMethod{bodyMethods[i], bodyMethodParam}.named()
	}
	if state == bodyKnown {
		return true, ""
	}
	if state == bodyUnreadable && m.hasContentType("multipart/") {
		return false, "cannot read a multipart body's _method"
	}
	if m.bodyNotRead {
		return false, unreadableBody
	}
	return false, "cannot tell what method the body's _method names: " + m.bodyUnparsed
}

// bodyState is what is known of the _method a request's body carries.
type bodyState int

const (
	// bodyKnown: the body carries no _method, or the ones read.
	bodyKnown bodyState = iota
	// bodyUnreadable: the body could not be read for an override.
	bodyUnreadable
	// bodyUnknown: the body was read but its override could not be established.
	bodyUnknown
)

// readBodyMethods reads the _method a body may carry. Only a POST's body may
// carry one: Symfony (Laravel) and Rack apply a body override only to POST.
// On a POST it may when the body is a URL-encoded form; has no Content-Type,
// which Rack, Rails and Sinatra parse as a form; or is JSON (a Content-Type
// holding "/json" or "+json", as Laravel reads it), whose top-level object's
// _method is read; or is multipart, which is not parsed. Any other body
// names no method, and is not read. Every _method value read counts, even
// from a body that does not parse.
func (m *matcher) readBodyMethods() ([]string, bodyState) {
	if m.bodyMethodsRead {
		return m.bodyMethods, m.bodyMethodsState
	}
	m.bodyMethodsRead = true
	m.bodyMethods, m.bodyMethodsState = m.bodyMethodOverrides()
	return m.bodyMethods, m.bodyMethodsState
}

func (m *matcher) bodyMethodOverrides() ([]string, bodyState) {
	if m.method != http.MethodPost {
		return nil, bodyKnown
	}
	// Any multipart type, not only form-data: Rack parses multipart/mixed and
	// multipart/related too, and its method override reads `_method` from them.
	if m.hasContentType("multipart/") {
		return nil, bodyUnreadable
	}
	contentTypes := slices.DeleteFunc(slices.Clone(m.req.Header.Values("Content-Type")), func(v string) bool { return strings.TrimSpace(v) == "" })
	form := m.hasContentType("application/x-www-form-urlencoded") || len(contentTypes) == 0
	isJSON := m.hasContentType("/json") || m.hasContentType("+json")
	if !form && !isJSON {
		return nil, bodyKnown
	}
	body, ok := m.readBody()
	if !ok {
		m.bodyNotRead = true
		return nil, bodyUnreadable
	}
	var methods []string
	state := bodyKnown
	var failed []string
	if form {
		formMethods, ok := formMethodOverride(string(body))
		methods = append(methods, formMethods...)
		if !ok {
			failed = append(failed, "does not parse as a URL-encoded form")
		}
	}
	if isJSON {
		jsonMethods, ok := jsonMethodOverride(body)
		methods = append(methods, jsonMethods...)
		if !ok {
			failed = append(failed, "does not parse as JSON, names _method more than once, or gives it a value that is not a string")
		}
	}
	if len(failed) > 0 {
		state = bodyUnknown
		m.bodyUnparsed = describeContentType(contentTypes) + ", and the body " + strings.Join(failed, ", and ")
	}
	return methods, state
}

// describeContentType names the Content-Type a body was read for its _method
// by, as the request sent it, for a reason: a client whose form or JSON the
// proxy cannot read needs to know which it was taken for (#1746).
func describeContentType(contentTypes []string) string {
	if len(contentTypes) == 0 {
		return "it has no Content-Type, so it is read as a URL-encoded form"
	}
	return "its Content-Type is " + Safe(strings.Join(contentTypes, ", "))
}

// formMethodOverride reads every _method of a URL-encoded body, false when
// the body does not parse as url.ParseQuery reads it. Pairs are split on "&"
// and ";", as one server or another splits them, and a key or value that
// does not unescape is read as sent, so a pair a parser refuses still names
// its method.
func formMethodOverride(body string) ([]string, bool) {
	_, err := url.ParseQuery(body)
	var methods []string
	for pair := range strings.FieldsFuncSeq(body, func(r rune) bool { return r == '&' || r == ';' }) {
		key, value, _ := strings.Cut(pair, "=")
		if unescaped, err := url.QueryUnescape(key); err == nil {
			key = unescaped
		}
		if key != methodOverrideParam {
			continue
		}
		if unescaped, err := url.QueryUnescape(value); err == nil {
			value = unescaped
		}
		methods = append(methods, overrideMethods(value)...)
	}
	return methods, err == nil
}

// jsonMethodOverride reads every _method of a JSON body's top-level object —
// every key that folds to _method, as a case-insensitive decoder reads it,
// each value seen — false when the body does not parse, holds more than one
// such key, or one whose value is neither a string nor null. An empty body,
// one that is not an object, and a null _method name none.
func jsonMethodOverride(body []byte) ([]string, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil, true
	}
	if !utf8.Valid(trimmed) || !json.Valid(trimmed) {
		return nil, false
	}
	if trimmed[0] != '{' {
		return nil, true
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if _, err := decoder.Token(); err != nil {
		return nil, false
	}
	var methods []string
	ok, seen := true, 0
	want := foldKey(methodOverrideParam)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return methods, false
		}
		key, _ := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return methods, false
		}
		if foldKey(key) != want {
			continue
		}
		seen++
		var method string
		switch {
		case string(value) == "null":
		case json.Unmarshal(value, &method) == nil:
			methods = append(methods, overrideMethods(method)...)
		default:
			ok = false
		}
	}
	return methods, ok && seen <= 1
}

// hasContentType reports whether any Content-Type the request carries names
// mediaType, however it is spelled or parameterized.
func (m *matcher) hasContentType(mediaType string) bool {
	return slices.ContainsFunc(m.req.Header.Values("Content-Type"), func(value string) bool {
		return strings.Contains(strings.ToLower(value), mediaType)
	})
}

// route matches one reading of the path and one credential placement.
func (m *matcher) route(route Route, requestPath []string, at string) (r rank, candidate, near bool, reason string) {
	if route.SSH != nil {
		return rank{}, false, false, ""
	}
	host, ok := hostScore(route.Hosts, m.host)
	if !ok {
		return rank{}, false, false, ""
	}
	var gitOperation, gitMethod string
	if route.Git != nil {
		// A Git route's paths name a repository, which is the request's
		// path less its smart-HTTP suffix.
		repository, operation, method, isGit := m.gitRequest(requestPath)
		if !isGit {
			return rank{host: host}, false, true, "allows only Git's smart-HTTP requests for a repository, and this request is not one"
		}
		requestPath, gitOperation, gitMethod = repository, operation, method
	}
	pathRank, ok := pathScore(route.Paths, requestPath)
	if !ok {
		return rank{}, false, false, ""
	}
	r = rank{host: host, path: pathRank}
	// A Git route restricts the path whatever paths it names: the
	// smart-HTTP suffix is what keeps its credential off the rest of the
	// forge, its API included. So it is held to the refusal as a route that
	// names a path is.
	if m.pathAmbiguity != "" && (route.Git != nil || !pathUnbounded(route.Paths)) {
		return r, false, true, "names a path, so does not allow one an upstream may read another way: the request's path " + m.pathAmbiguity
	}
	if m.req.Message != nil {
		switch {
		case route.WebSocket != nil:
			if ok, why := route.WebSocket.messageAllowed(at, m.req.Message); !ok {
				return r, false, true, why
			}
		case route.Body != nil:
			return r, false, false, ""
		default:
			return r, false, true, "names no message place, so does not allow the credential at " + Safe(at) + " in a WebSocket message"
		}
		return m.routeRequest(route, r)
	}
	if route.Git != nil {
		if at != InHeaders {
			return r, false, true, "names no body place, so does not allow the credential at " + Safe(at) + " in the body"
		}
		if ok, why := m.gitAllows(route.Git, gitOperation, gitMethod); !ok {
			return r, false, true, why
		}
		return r, true, false, ""
	}
	switch {
	case route.WebSocket != nil:
		return r, false, false, ""
	case route.Body != nil && at == InHeaders:
		return r, false, false, ""
	case route.Body != nil && !slices.Contains(route.Body.Places, at):
		return r, false, true, "does not name the body place " + Safe(at)
	case route.Body == nil && at != InHeaders:
		return r, false, true, "names no body place, so does not allow the credential at " + Safe(at) + " in the body"
	}
	return m.routeRequest(route, r)
}

// routeRequest is route's match of what a route says of the request itself,
// its methods and protocol block, once its hosts, paths and use matched.
func (m *matcher) routeRequest(route Route, r rank) (rank, bool, bool, string) {
	if len(route.Methods) > 0 {
		ok, why := m.methodsMatch(route.Methods)
		if !ok {
			return r, false, true, why
		}
	}
	if route.GraphQL != nil {
		ok, why := m.graphQL(route.GraphQL)
		if !ok {
			return r, false, true, why
		}
	}
	if route.MCP != nil {
		ok, why := m.mcp(route.MCP)
		if !ok {
			return r, false, true, why
		}
	}
	return r, true, false, ""
}

// readBody calls the request's Body once, and is false for a nil one.
func (m *matcher) readBody() ([]byte, bool) {
	if !m.bodyRead {
		m.bodyRead = true
		if m.req.Body != nil {
			m.body, m.bodyOK = m.req.Body()
		}
	}
	return m.body, m.bodyOK
}

// describe names the request at one reading of its path, for a refusal.
func (m *matcher) describe(requestPath string) string {
	if m.method == "" {
		return Safe(m.host + requestPath)
	}
	return Safe(m.method) + " " + Safe(m.host+requestPath)
}

// where names one use of the credential at one reading of the request's
// path, for a refusal. It is built only for a refusal: it escapes the path,
// which the sandbox writes and may make long.
func (m *matcher) where(requestPath, at string) string {
	where := m.describe(requestPath)
	switch {
	case m.req.Message != nil:
		return "the message place " + Safe(at) + " on the WebSocket connection of " + where
	case at != InHeaders:
		return "the body place " + Safe(at) + " of " + where
	}
	return where
}

// Safe is text from a request as a reason may show it: as it is when it is
// printable and has no space, quoted with Go's escapes otherwise. A reason
// reaches a terminal, so nothing from a request may move it.
func Safe(text string) string {
	// A request names these, so a request bounds their length only by the
	// body limit: a megabyte tool name would become a megabyte reason in the
	// sandbox's answer, the audit row and every view of it.
	if runes := []rune(text); len(runes) > reasonNameLimit {
		text = string(runes[:reasonNameLimit]) + "…"
	}
	if quoted := strconv.Quote(text); quoted == `"`+text+`"` && !strings.ContainsAny(text, " \t") && text != "" {
		return text
	}
	return strconv.QuoteToASCII(text)
}

// reasonNameLimit is the most runes of a request-derived name (a tool, a root
// field, a method, a host and path) a reason carries before it is cut short.
const reasonNameLimit = 128

// nameMatches reports whether a name matches a pattern: the name itself, or,
// for a pattern ending in `*`, any name it prefixes.
func nameMatches(pattern, name string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return pattern == name
}

// anyNameMatches reports whether name matches a pattern of a list, an empty
// list matching every name.
func anyNameMatches(patterns []string, name string) bool {
	return len(patterns) == 0 || slices.ContainsFunc(patterns, func(p string) bool { return nameMatches(p, name) })
}
