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

	"golang.org/x/text/unicode/norm"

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

// RequestPaths are the paths a request's URL is matched on, each with its dot
// segments resolved, so a request cannot step out of the path it names
// (/mcp/readonly/../write is /mcp/write). The first is the path decoded. A
// request is held to every reading, and the proxy cannot tell how the
// upstream reads a path, so one is read the ways upstreams are known to:
//
//   - An encoded "/" is data to a server that routes on the path as sent and a
//     separator to one that decodes it first, so a path holding one is also
//     read with it kept inside its segment: /mcp/x%2F..%2Freadonly is
//     /mcp/readonly decoded and /mcp/x%2F..%2Freadonly as sent.
//   - A ";" starts a segment's path parameters, which servlet containers
//     (Tomcat, Jetty) drop before routing, so a path holding one is also read
//     with each segment's parameters removed before its dot segments
//     resolve: /admin;x/a is /admin/a, and /public/..;/admin is /admin. They
//     are removed both at a ";" as sent, before decoding (Tomcat), and at one
//     decoded from %3B, for a server that decodes first.
//
// Each of those is also read as servers that normalize a path further
// before routing it would (pathSteps): a second decoding (IIS), IIS's %uXXXX
// escapes, overlong UTF-8 for an ASCII byte read as that byte (old IIS and
// Tomcat), Windows' best-fit conversion under any code page (bestFitASCII:
// "．", "／", "％２ｆ", "¥", "%φ2"), "\" read as a separator (IIS, ASP.NET), each
// segment's ";" parameters removed (servlet containers), the path cut at its
// first NUL (C strings), a segment of dots and spaces alone read as Windows
// reads it (".. " is "..", "..." is dropped), and dot segments resolved (a
// proxy or CDN in front of the upstream, which then reads what is left:
// /public/a%5Cb/../..%5Cadmin is /public/..\admin there, and /admin past
// it). A segment's other trailing dots and spaces, which
// Windows drops too, are not read away: a route's segment compares exactly
// (pathMatches), so a route never reaches a path its writer did not name,
// and one naming a segment that ends in a dot (a DNS zone, example.org.)
// still matches it.
//
// The steps are taken in every order, each on every reading the others
// made, until no step makes a reading not already read: one step makes what
// another reads (a second decoding turns %2500 into a NUL and %253B into a
// ";"), and one step moves where another cuts (a decoding that makes a "/"
// ends a ";" parameter sooner, so dropping parameters before it reads a path
// that dropping them after does not). So /public/..%5Cadmin and
// /public/%252e%252e/admin step out to /admin, /admin%253Bx/y is /admin/y,
// /admin/x/... and /admin/x/.%20. are /admin/x, /admin%2500/x is /admin, and
// /public/a%3B%5Cb/..%5C..%5Cadmin and /public/a%2Fb/../..%2Fadmin are
// /admin. A second decoding is taken
// again on what it made, so a path encoded three times is read decoded too.
// Not read: NTFS alternate streams (::$DATA) and 8.3 short names (ADMINI~1),
// which name a file only the upstream's disk can resolve; a segment of three
// or more dots as "..", which Windows drops instead: no server is known to
// make either; a best-fit mapping to a hex digit or "u" outside an escape,
// or to any other ASCII, which cannot move a path; and a path with its dot
// segments left as sent, for an upstream that routes without resolving
// them.
//
// A URL that does not parse has the root path. A path longer than pathLimit,
// or one whose readings past its base readings (four, each as read and with
// its dot segments resolved) come to more than readingBytes in all, has no
// readings: the error says which, and Decide
// refuses the request with it.
func RequestPaths(rawURL string) ([]string, error) {
	escapedPath, ok := limitedPath(rawURL)
	if !ok {
		return nil, fmt.Errorf("the request's path is longer than %d KiB, which no credential is sent on", pathLimit>>10)
	}
	escaped := strings.Split(escapedPath, "/")
	// Readings are kept in sets: the sandbox writes the path, and comparing
	// each reading with every other would cost its length times their
	// number squared.
	var paths []string
	cleaned := map[string]bool{}
	read := 0
	for _, paramsAsSent := range []bool{false, true} {
		for _, slashDecoded := range []bool{true, false} {
			// Each base reading is read as sent and with its dot segments
			// resolved, neither charged against readingBytes: a step taken
			// before the resolving and one taken after it read different
			// paths, and a long ordinary path is both.
			base := baseReading(escaped, paramsAsSent, slashDecoded)
			readings := []string{base}
			seen := map[string]bool{base: true}
			if resolved := dotsResolved(base); !seen[resolved] {
				seen[resolved] = true
				readings = append(readings, resolved)
			}
			// Every step on every reading, the ones it makes included, until
			// none makes a new one.
			for i := 0; i < len(readings); i++ {
				for _, step := range pathSteps {
					if next := step(readings[i]); !seen[next] {
						if read += len(next); read > readingBytes {
							return nil, errors.New("the request's path reads too many ways, which no credential is sent on")
						}
						seen[next] = true
						readings = append(readings, next)
					}
				}
			}
			for _, reading := range readings {
				if p := path.Clean("/" + reading); !cleaned[p] {
					cleaned[p] = true
					paths = append(paths, p)
				}
			}
		}
	}
	return paths, nil
}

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
// base readings (four, each as read and with its dot segments resolved), in
// bytes all told. Every ambiguity in a path adds
// readings, and the sandbox writes the path, so this bounds what one
// decision costs: each reading is taken through every step once and matched
// against every list. An ordinary path reads a few ways; one past the bound
// carries no credential. A long path reaches it in a few readings; a short
// one can read thousands of ways, each as short as it.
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
	return path.Clean("/" + baseReading(strings.Split(escaped, "/"), false, true)), true
}

// pathSteps are the steps a server may take to normalize a decoded path
// before routing it. RequestPaths takes them in every order. Each returns
// its input at once, without allocating, on a path without what it reads,
// so a path without ";", "\", "%", a byte past ASCII, a NUL, a dot segment
// or a segment of dots and spaces reads one way, for little more than it
// cost before these steps.
var pathSteps = []func(string) string{
	decodedAgain,
	percentUDecoded,
	overlongASCII,
	func(p string) string { return bestFitASCII(p, false) },
	func(p string) string { return bestFitASCII(p, true) },
	backslashSeparated,
	withoutPathParams,
	cutAtNUL,
	dotSegmentsTrimmed,
	dotsResolved,
}

// dotsResolved resolves a path's dot segments, as a proxy or CDN in front of
// the upstream does before passing on what is left.
func dotsResolved(p string) string {
	// Already clean: rooted, no empty segment, no segment starting with a
	// dot (which takes in "." and ".."), and no trailing "/".
	if strings.HasPrefix(p, "/") && !strings.Contains(p, "//") && !strings.Contains(p, "/.") &&
		(len(p) == 1 || !strings.HasSuffix(p, "/")) {
		return p
	}
	return path.Clean("/" + p)
}

// percentUDecoded decodes each IIS %uXXXX escape, four hex digits naming a
// UTF-16 code unit, as IIS does: /%u002e%u002e is /.. there. A surrogate is
// left as it is.
func percentUDecoded(p string) string {
	if !strings.Contains(p, "%u") && !strings.Contains(p, "%U") {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	for i := 0; i < len(p); i++ {
		if p[i] == '%' && i+5 < len(p) && (p[i+1] == 'u' || p[i+1] == 'U') &&
			isHex(p[i+2]) && isHex(p[i+3]) && isHex(p[i+4]) && isHex(p[i+5]) {
			r := rune(unhex(p[i+2]))<<12 | rune(unhex(p[i+3]))<<8 | rune(unhex(p[i+4]))<<4 | rune(unhex(p[i+5]))
			if !utf16.IsSurrogate(r) {
				b.WriteRune(r)
				i += 5
				continue
			}
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// bestFitASCII reads a path as an upstream that converts it to its code
// page before routing it does, with Windows' best-fit conversion: each
// fullwidth form (U+FF01 to U+FF5E) as the ASCII it is the wide form of, so
// "．．／" is "../" and "％２ｆ" an escape a second decoding reads as "/", and
// each character in bestFitMoves or bestFitObserved as the separator, dot,
// ";", "%" or space it becomes. Which of them a server makes depends on its
// code page (¥ is "\" under cp932 only), so all are read: reading one the
// upstream's code page does not make refuses a path, never lets one out.
//
// Best-fit also turns other characters into an ASCII letter or digit (φ is
// f under cp1252, ٢ is 2 under cp1256), which moves a path only where it
// finishes an escape: after a "%", the two hex digits, or a "u" and four, are
// each read as bestFitEscapes has it or, for a character the published
// tables leave out, as the ASCII its compatibility decomposition starts with
// (escapeASCII: ② is 2, Ⓐ is A). Where code pages disagree (₁ is 1 under
// cp1252 and 0 under cp1254), alternate picks the second: the generator
// splits the code pages into two groups, one making every first choice and
// the other every second, and refuses tables it cannot split, so the
// reading of a path converted with any one code page is one of the two. Elsewhere they
// are left as they are, so a route naming /docs/café still matches its own
// requests. Bytes that are not UTF-8 are kept as they are.
func bestFitASCII(p string, alternate bool) string {
	if !hasNonASCII(p) {
		return p
	}
	var b strings.Builder
	copied := 0    // p[:copied] is in b once anything maps
	escape := -1   // characters of an escape still to come after a "%", or -1
	chose := false // whether alternate picked a second choice
	for i := 0; i < len(p); {
		r, size := rune(p[i]), 1
		if r >= utf8.RuneSelf {
			r, size = utf8.DecodeRuneInString(p[i:])
		}
		var ascii byte
		var ok bool
		if r >= utf8.RuneSelf {
			if ascii, ok = bestFitMoves[r]; !ok {
				ascii, ok = bestFitObserved[r]
			}
		}
		if 0xFF01 <= r && r <= 0xFF5E {
			ascii, ok = byte(r-0xFF01+'!'), true
		}
		if !ok && escape > 0 && r >= utf8.RuneSelf {
			if choices := bestFitEscapes[r]; choices != "" {
				ascii, ok = choices[0], true
				if alternate && len(choices) > 1 {
					ascii, chose = choices[1], true
				}
			} else {
				ascii, ok = escapeASCII(r)
			}
		}
		c := ascii
		if !ok && r < utf8.RuneSelf {
			c = byte(r)
		}
		switch {
		case (ok || r < utf8.RuneSelf) && c == '%':
			escape = 2
		case escape == 2 && (ok || r < utf8.RuneSelf) && (c == 'u' || c == 'U'):
			escape = 4
		case escape > 0 && (ok || r < utf8.RuneSelf) && isHex(c):
			escape--
		default:
			escape = -1
		}
		if ok && r >= utf8.RuneSelf {
			b.WriteString(p[copied:i])
			b.WriteByte(ascii)
			copied = i + size
		}
		i += size
	}
	if copied == 0 || alternate && !chose {
		return p
	}
	b.WriteString(p[copied:])
	return b.String()
}

func hasNonASCII(p string) bool {
	for i := 0; i < len(p); i++ {
		if p[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// escapeASCII is the ASCII hex digit or "u" a character's compatibility
// decomposition starts with (② is 2, Ⓐ is A), for one the published tables
// leave out, or false.
func escapeASCII(r rune) (byte, bool) {
	var buf [utf8.UTFMax]byte
	n := utf8.EncodeRune(buf[:], r)
	decomposed := norm.NFKD.Bytes(buf[:n])
	if len(decomposed) == 0 {
		return 0, false
	}
	if c := decomposed[0]; c < utf8.RuneSelf && (isHex(c) || c == 'u' || c == 'U') {
		return c, true
	}
	return 0, false
}

// bestFitObserved are characters best-fit conversions are known to turn
// into a path separator, a dot, a ";", a "%" or a space that the tables
// bestFitMoves is generated from leave out (Orange Tsai and splitline's
// WorstFit, 2025), with the ASCII each becomes. A space counts because
// Windows drops a segment's trailing spaces, so ".. " is "..".
var bestFitObserved = map[rune]byte{
	'\uFE68': '\\',                                             // ﹨ small reverse solidus
	'\u2024': '.',                                              // ․ one dot leader
	'\uFE52': '.',                                              // ﹒ small full stop
	'\uFE54': ';',                                              // ﹔ small semicolon
	'\uFE6A': '%',                                              // ﹪ small percent sign
	'\u00A0': ' ',                                              // no-break space
	'\u2007': ' ', '\u2008': ' ', '\u2009': ' ', '\u200A': ' ', // figure space to hair space
	'\u202F': ' ', // narrow no-break space
	'\u205F': ' ', // medium mathematical space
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

// overlongASCII reads each overlong UTF-8 sequence for an ASCII byte — a lead
// byte and up to five more bytes whose value is below 0x80, such as C0 AE
// for "." and E0 80 AF for "/" — as that byte, as a decoder that does not
// refuse overlong forms does.
func overlongASCII(p string) string {
	if utf8.ValidString(p) {
		return p
	}
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if c, n := overlongByte(p[i:]); n > 0 {
			b.WriteByte(c)
			i += n - 1
			continue
		}
		b.WriteByte(p[i])
	}
	return b.String()
}

// overlongByte is the ASCII byte an overlong sequence at the start of s
// encodes and the sequence's length, or a length of 0 when none starts there.
func overlongByte(s string) (byte, int) {
	lead := s[0]
	var n int
	switch {
	case lead&0xE0 == 0xC0:
		n = 2
	case lead&0xF0 == 0xE0:
		n = 3
	case lead&0xF8 == 0xF0:
		n = 4
	case lead&0xFC == 0xF8:
		n = 5
	case lead&0xFE == 0xFC:
		n = 6
	default:
		return 0, 0
	}
	if len(s) < n {
		return 0, 0
	}
	// A continuation byte's top two bits are not checked, as old IIS did
	// not check them: C0 2F and C1 1C are "/" and "\" there. Valid UTF-8
	// never has an overlong form, so this reads only text that is not.
	value := uint32(lead) & (0x7F >> n)
	for _, c := range []byte(s[1:n]) {
		value = value<<6 | uint32(c&0x3F)
	}
	if value >= 0x80 {
		return 0, 0
	}
	return byte(value), n
}

// backslashSeparated reads every "\" as a "/".
func backslashSeparated(p string) string {
	return strings.ReplaceAll(p, `\`, "/")
}

// dotSegmentsTrimmed reads each segment of dots and spaces alone as Windows
// does, dropping its trailing dots and spaces but for the dot segments "."
// and "..": ".. " is "..", and "..." and ". ." are dropped whole. Other
// segments are left as they are: a route compares them exactly
// (pathMatches).
func dotSegmentsTrimmed(p string) string {
	trimmed := func(segment string) (string, bool) {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsFunc(segment, func(r rune) bool { return r != '.' && r != ' ' }) {
			return segment, false
		}
		if dots := strings.TrimRight(segment, " "); dots == "." || dots == ".." {
			return dots, true
		}
		return "", true
	}
	changes := false
	for segment := range strings.SplitSeq(p, "/") {
		if _, changed := trimmed(segment); changed {
			changes = true
			break
		}
	}
	if !changes {
		return p
	}
	var b strings.Builder
	b.Grow(len(p))
	first := true
	for segment := range strings.SplitSeq(p, "/") {
		if !first {
			b.WriteByte('/')
		}
		first = false
		segment, _ = trimmed(segment)
		b.WriteString(segment)
	}
	return b.String()
}

// cutAtNUL is the path before its first NUL, as a server holding it in a C
// string reads it.
func cutAtNUL(p string) string {
	before, _, _ := strings.Cut(p, "\x00")
	return before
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

// splitPath is a path's segments: none for "/".
func splitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// pathMatches reports whether a pattern's segments match a request path's,
// whole: `*` is exactly one segment, a trailing `**` zero or more, and any
// other segment is literal. Case is ignored, so a server that does not mind
// case cannot be reached around a constrained path by changing it.
func pathMatches(pattern, request []string) bool {
	for i, segment := range pattern {
		if segment == "**" {
			return true
		}
		if i >= len(request) || (segment != "*" && !strings.EqualFold(segment, request[i])) {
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
	m.paths, m.pathsErr = RequestPaths(req.URL)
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
	host, ok := hostScore(route.Hosts, m.host)
	if !ok {
		return rank{}, false, false, ""
	}
	pathRank, ok := pathScore(route.Paths, requestPath)
	if !ok {
		return rank{}, false, false, ""
	}
	r = rank{host: host, path: pathRank}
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
