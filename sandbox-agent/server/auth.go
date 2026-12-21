package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"aidanwoods.dev/go-paseto"
	"github.com/ogen-go/ogen/uri"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/gitbackend"
	hc "github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
)

const (
	SandboxAgentAudience = "sandbox-agent"

	ScopeTerminalRead  = "terminal:read"
	ScopeTerminalWrite = "terminal:write"
	ScopeExecRead      = "exec:read"
	ScopeExecWrite     = "exec:write"
	// ScopeFilesRead and ScopeFilesWrite gate the files API (ADR 26-10-22-499
	// §3): stat, list and read, and everything else. They are granted with the
	// exec scopes, and apart from them, so a token may see a discobox's files
	// without running commands in it.
	ScopeFilesRead  = "files:read"
	ScopeFilesWrite = "files:write"
	// ScopeStatusRead authorizes only the sandbox-agent status route. Tokens
	// carrying it are minted server-side with this scope hardcoded, never
	// derived from a caller's request (see server's MintSandboxAgentStatusTokens).
	ScopeStatusRead = "status:read"
	// ScopeInventoryRead authorizes only the inventory route (ADR 26-10-11-657
	// §1). It is minted beside status:read, for the pool agent's poll, and is
	// its own scope because the inventory holds what status never did:
	// terminal content and exec records.
	ScopeInventoryRead = "inventory:read"
	// ScopeTCPConnect gates the direct-tcpip tunnel endpoint (ADR 0024 §3).
	ScopeTCPConnect = "tcp:connect"
	// ScopeUnixConnect gates SSH stream-local forwarding.
	ScopeUnixConnect = "unix:connect"
	// ScopeUDPConnect gates the UDP tunnel endpoint, its datagram twin
	// (ADR 0109 §4).
	ScopeUDPConnect = "udp:connect"
	// ScopeRuntimeConfig gates the runtime-config intake, reading and
	// delivering alike (ADR 0126 §3). It is the pool's alone: what a sandbox
	// is told to be is not something its users may tell it, so no wildcard
	// grants it and a token has to name it. The pool signs it with its own
	// key (ADR 26-10-08-127 §3).
	ScopeRuntimeConfig = sandboxconfig.RuntimeConfigScope
	// ScopeAutostopConfirm gates the confirmation a pool asks for under its
	// power lock before it powers the sandbox down (ADR 26-10-16-337 §5), and
	// the pool's word that it has thawed the sandbox (autostop/resumed, ADR
	// 26-10-16-420 §4) or booted it for a wake (autostop/woken, ADR
	// 26-12-05-903 §3). It is the pool's alone, like the intake: a confirmed
	// sleep consumes the sandbox's requests and a resume or a wake moves its
	// wakes, and only the party that holds its power may ask.
	ScopeAutostopConfirm = sandboxconfig.AutostopConfirmScope
	// ScopeCacheClear gates emptying the sandbox's caches in place, which a
	// machine pool asks of every running sandbox when its caches are cleared
	// (ADR 26-10-23-551 §3). It is the pool's alone, like the two above.
	ScopeCacheClear = sandboxconfig.CacheClearScope
	// ScopeSandboxRead and ScopeSandboxWrite gate the sandbox's own Git
	// repositories, as the pool's worktree route always has: a fetch reads,
	// a push writes (ADR 0126 §4).
	ScopeSandboxRead  = "sandbox:read"
	ScopeSandboxWrite = "sandbox:write"
)

// poolOnlyScopes are the scopes a "*" token does not carry.
var poolOnlyScopes = map[string]bool{ScopeRuntimeConfig: true, ScopeAutostopConfirm: true, ScopeCacheClear: true}

type SignedTokenClaims struct {
	ProjectID string
	SandboxID string
	PoolID    string
	Scopes    []string
	// Caller is who the server made the request for (ADR 26-12-21-903 §1).
	// Zero on a token from a server that names nobody.
	Caller execcaller.Caller
}

func (c SignedTokenClaims) HasScope(scope string) bool {
	for _, candidate := range c.Scopes {
		switch candidate {
		case scope:
			return true
		case "*":
			if !poolOnlyScopes[scope] && scope != hc.ScopeCapture && scope != hc.ScopeWrite {
				return true
			}
		case "sandbox:*":
			if strings.HasPrefix(scope, "sandbox:") {
				return true
			}
		case "terminal:*":
			if strings.HasPrefix(scope, "terminal:") {
				return true
			}
		case "exec:*":
			if strings.HasPrefix(scope, "exec:") {
				return true
			}
		case "files:*":
			if strings.HasPrefix(scope, "files:") {
				return true
			}
		case "tcp:*":
			if strings.HasPrefix(scope, "tcp:") {
				return true
			}
		case "unix:*":
			if strings.HasPrefix(scope, "unix:") {
				return true
			}
		case "udp:*":
			if strings.HasPrefix(scope, "udp:") {
				return true
			}
		}
	}
	return false
}

// SignedTokenAuthenticator verifies the tokens the sandbox agent is called
// with. Every token is the control plane's, except one kind: the pool signs
// the token that delivers a runtime-config document with its own key, and a
// token verified by that key may carry the runtime-config scope and nothing
// else (ADR 26-10-08-127 §3).
type SignedTokenAuthenticator struct {
	identity  Identity
	publicKey paseto.V4AsymmetricPublicKey
	// poolKey is the pool's key from the bootstrap, nil when none was placed.
	poolKey *paseto.V4AsymmetricPublicKey
}

func NewSignedTokenAuthenticator(identity Identity, publicKeyText, poolPublicKeyText string) (*SignedTokenAuthenticator, error) {
	if strings.TrimSpace(publicKeyText) == "" {
		return nil, errors.New("sandbox-agent control plane public key is required")
	}
	publicKey, err := parsePublicKey(publicKeyText)
	if err != nil {
		return nil, fmt.Errorf("sandbox-agent control plane public key: %w", err)
	}
	a := &SignedTokenAuthenticator{identity: identity, publicKey: publicKey}
	if strings.TrimSpace(poolPublicKeyText) != "" {
		poolKey, err := parsePublicKey(poolPublicKeyText)
		if err != nil {
			return nil, fmt.Errorf("sandbox-agent pool public key: %w", err)
		}
		a.poolKey = &poolKey
	}
	return a, nil
}

// parsePublicKey decodes a base64 Ed25519 public key.
func parsePublicKey(text string) (paseto.V4AsymmetricPublicKey, error) {
	keyBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return paseto.V4AsymmetricPublicKey{}, fmt.Errorf("decode: %w", err)
	}
	if len(keyBytes) != ed25519.PublicKeySize {
		return paseto.V4AsymmetricPublicKey{}, fmt.Errorf("length = %d, want %d", len(keyBytes), ed25519.PublicKeySize)
	}
	return paseto.NewV4AsymmetricPublicKeyFromEd25519(ed25519.PublicKey(keyBytes))
}

func (a *SignedTokenAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenText, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		token, fromPool, err := a.parseToken(tokenText)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		claims, err := signedTokenClaimsFromToken(token)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		if fromPool {
			err = a.authorizePoolToken(r, claims)
			// Only the server says who a caller is. The pool's routes run no
			// exec for anybody.
			claims.Caller = execcaller.Caller{}
		}
		if err == nil {
			err = a.authorizeRequest(r, claims)
		}
		if err != nil {
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r.WithContext(withRequestCaller(r.Context(), claims.Caller)))
	})
}

type requestCallerKey struct{}

func withRequestCaller(ctx context.Context, caller execcaller.Caller) context.Context {
	return context.WithValue(ctx, requestCallerKey{}, caller)
}

// requestCaller is who the request was made for, by its verified token and
// nothing else: no header, parameter or body field says it (ADR 26-12-21-903
// §1). Zero where the token names nobody. It is read where a request is
// handled, and passed on from there as an argument.
func requestCaller(ctx context.Context) execcaller.Caller {
	caller, _ := ctx.Value(requestCallerKey{}).(execcaller.Caller)
	return caller
}

// parseToken verifies tokenText against the control plane's key, then the
// pool's, and says which verified it.
func (a *SignedTokenAuthenticator) parseToken(tokenText string) (*paseto.Token, bool, error) {
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience(SandboxAgentAudience))
	token, err := parser.ParseV4Public(a.publicKey, tokenText, nil)
	if err == nil || a.poolKey == nil {
		return token, false, err
	}
	if token, poolErr := parser.ParseV4Public(*a.poolKey, tokenText, nil); poolErr == nil {
		return token, true, nil
	}
	return nil, false, err
}

// authorizePoolToken confines a pool-signed token to what the pool may sign
// for: exactly one pool-only scope — runtime-config, autostop-confirm or
// cache-clear — on a route whose required scope is that one, naming this
// sandbox's pool. Those routes are the pool's: the document itself and a
// source's project layer, which the pool reads to settle the spec, the
// confirmation it asks for before a power-down, and the clearing of the
// sandbox's caches. A route added under any of these scopes is reachable by
// the pool too, so putting one there is deciding that. The scope list is checked
// whole, so a pool token can never carry a wildcard or a second scope that a
// later check would honor.
func (a *SignedTokenAuthenticator) authorizePoolToken(r *http.Request, claims SignedTokenClaims) error {
	if len(claims.Scopes) != 1 || !poolOnlyScopes[claims.Scopes[0]] {
		return errors.New("a pool-signed token may carry only one pool-only scope")
	}
	if requiredRequestScope(r) != claims.Scopes[0] {
		return errors.New("a pool-signed token is accepted only on routes that require its scope")
	}
	if claims.PoolID == "" || claims.PoolID != a.identity.PoolID {
		return errors.New("a pool-signed token must name this sandbox's pool")
	}
	return nil
}

func signedTokenClaimsFromToken(token *paseto.Token) (SignedTokenClaims, error) {
	projectID, err := token.GetString("project_id")
	if err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read project_id claim: %w", err)
	}
	sandboxID, err := token.GetString("sandbox_id")
	if err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read sandbox_id claim: %w", err)
	}
	var workerID string
	_ = token.Get("pool_id", &workerID)
	var scopes []string
	if err := token.Get("scopes", &scopes); err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read scopes claim: %w", err)
	}
	// A server older than the claim signs none, and its requests name nobody.
	// One that is there and says nothing valid is not a request to guess
	// about.
	var caller execcaller.Caller
	if _, ok := token.Claims()[execcaller.Claim]; ok {
		if err := token.Get(execcaller.Claim, &caller); err != nil {
			return SignedTokenClaims{}, fmt.Errorf("read caller claim: %w", err)
		}
		if err := caller.ValidateClaim(); err != nil {
			return SignedTokenClaims{}, err
		}
	}
	return SignedTokenClaims{
		Caller:    caller,
		ProjectID: projectID,
		SandboxID: sandboxID,
		PoolID:    workerID,
		Scopes:    scopes,
	}, nil
}

func (a *SignedTokenAuthenticator) authorizeRequest(r *http.Request, claims SignedTokenClaims) error {
	if claims.ProjectID != a.identity.ProjectID || claims.SandboxID != a.identity.SandboxID {
		return errors.New("sandbox-agent token identity does not match this sandbox")
	}
	if claims.PoolID != "" && claims.PoolID != a.identity.PoolID {
		return errors.New("sandbox-agent token pool does not match this sandbox")
	}
	// Read from the escaped path, which is what the router matches and the
	// handlers read their ids from. The decoded path is a different string once
	// a segment carries an escaped slash: ".../sandboxes/s%2Fx/git-repositories/..."
	// decodes to a path whose sandbox is "s" and whose next segment is not the
	// route the router serves.
	projectID, sandboxID, ok := routeIdentity(r.URL.EscapedPath())
	if !ok {
		return errors.New("sandbox-agent route identity not found")
	}
	if projectID != claims.ProjectID || sandboxID != claims.SandboxID {
		return errors.New("sandbox-agent token identity does not match route")
	}
	if scope := requiredRequestScope(r); scope != "" && !claims.HasScope(scope) {
		return errors.New("sandbox-agent token missing required scope")
	}
	return nil
}

// inventoryRoute reports whether path is the sandbox's inventory route itself.
func inventoryRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 6 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "inventory"
}

// autostopPoolRoute is the confirm route or the resumed route, told by its
// whole route, like the inventory: their scope is the pool's alone, and
// nothing else may be reachable with it.
func autostopPoolRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 7 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "autostop" &&
		(segments[6] == "confirm" || segments[6] == "resumed" || segments[6] == "woken")
}

// cacheClearRoute is the cache-clear route, told by its whole route like the
// autostop routes: its scope is the pool's alone.
func cacheClearRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 7 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "cache" && segments[6] == "clear"
}

// reprovisionRoute is the reprovision route, told by its whole route like
// the cache-clear route, so an exec or a service named "reprovision" is not
// it. Its scope is exec:write.
func reprovisionRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 6 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "reprovision"
}

// rexRoute is the box's Rex route, its control or data connection (ADR
// 26-12-08-817 §9), told by its whole route.
func rexRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 8 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" &&
		segments[5] == "rex" && segments[6] == "api" && (segments[7] == "control" || segments[7] == "data")
}

// provisionLogsRoute is the provisioning log route, told by its whole route
// like the reprovision route. Its scope is exec:read: reading the log is
// reading a process's output (ADR 26-11-25-752 §5).
func provisionLogsRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 7 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "provision" && segments[6] == "logs"
}

// watchRoute reports whether path is the watch on the sandbox's execs and
// hooks, by its whole route.
func watchRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 6 && segments[0] == "api" && segments[1] == "projects" && segments[3] == "sandboxes" && segments[5] == "watch"
}

// routedPath is the path as ogen's router reads it: escapes decoded but an
// escaped slash's, so `cache/%63lear` is `cache/clear`, as the generated
// router dispatches it. A route the generated router serves is told by this,
// never by its raw escaped spelling.
func routedPath(r *http.Request) string {
	if raw := r.URL.RawPath; raw != "" {
		if normalized, ok := uri.NormalizeEscapedPath(raw); ok {
			return normalized
		}
	}
	return r.URL.Path
}

// filesRoute reports the operation of a files API route, told by its whole
// route like the inventory: an exec or a service named "files" is not one.
func filesRoute(path string) (string, bool) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) != 7 || segments[0] != "api" || segments[1] != "projects" || segments[3] != "sandboxes" || segments[5] != "files" {
		return "", false
	}
	return segments[6], true
}

// filesScope is the scope a files API operation needs: stat, list and a read
// of content read, and everything else writes (ADR 26-10-22-499 §3), a route
// the API does not have included: no route under files is reached with no
// scope at all.
func filesScope(method, op string) string {
	if method == http.MethodGet && (op == "stat" || op == "list" || op == "content" || op == "archive") {
		return ScopeFilesRead
	}
	return ScopeFilesWrite
}

func routeIdentity(path string) (string, string, bool) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 5 || segments[0] != "api" || segments[1] != "projects" || segments[3] != "sandboxes" {
		return "", "", false
	}
	return segments[2], segments[4], true
}

func requiredRequestScope(r *http.Request) string {
	if scope := captureRequestScope(r); scope != "" {
		return scope
	}
	// The Git route is told by its route segment, before any suffix test: a
	// repository is named by its source's slug, and a slug like "execs" or
	// "status" would otherwise be gated as something it is not. The segment is
	// read from the path as the router reads it (routedPath), which keeps an
	// escaped slash escaped, so none can make this miss a request the router
	// hands the Git route, and decodes every other escape, so none can either.
	if gitRepositoryRoute(routedPath(r)) {
		if gitbackend.IsReceivePack(r) {
			return ScopeSandboxWrite
		}
		return ScopeSandboxRead
	}
	// A source's state and project layer are read by the pool to settle the
	// sandbox's spec (ADR 0126 §4), on the same scope as the document that
	// names the source. Told by their route segments, like the Git route above
	// and for the same reason: the slug is a path segment and can spell what
	// the tests below look for — a source named "execs" is not an exec.
	if sourcesRoute(routedPath(r)) {
		return ScopeRuntimeConfig
	}
	if op, ok := filesRoute(routedPath(r)); ok {
		return filesScope(r.Method, op)
	}
	if r.Method == http.MethodPost && autostopPoolRoute(routedPath(r)) {
		return ScopeAutostopConfirm
	}
	if r.Method == http.MethodPost && cacheClearRoute(routedPath(r)) {
		return ScopeCacheClear
	}
	// The box's Rex route reads and types into the box's terminals, and is
	// gated as attaching to one is (ADR 26-12-08-817 §9).
	if r.Method == http.MethodGet && rexRoute(routedPath(r)) {
		return ScopeExecWrite
	}
	// Running the box's provisioning again acts in it as starting an exec
	// does, and is gated the same way (ADR 26-11-11-560 §5).
	if r.Method == http.MethodPost && reprovisionRoute(routedPath(r)) {
		return ScopeExecWrite
	}
	if provisionLogsRoute(routedPath(r)) {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	// The watch streams the execs' records and the harness hooks, which are
	// each read with exec:read; it is told by its whole route.
	if watchRoute(routedPath(r)) {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	// The status route reports git/session/connection telemetry and nothing
	// else, so it is gated on its own narrow scope rather than exec:read.
	// The wait on its ports belongs to it and is read with the same scope
	// (ADR 26-11-03-815 §2).
	if r.Method == http.MethodGet && (strings.HasSuffix(r.URL.Path, "/status") || strings.HasSuffix(r.URL.Path, "/status/wait")) {
		return ScopeStatusRead
	}
	// The inventory is told by its whole route, never by a suffix: it is read
	// with a scope of its own, and an exec or a service named "inventory" must
	// not be readable with it.
	if inventoryRoute(routedPath(r)) {
		if r.Method == http.MethodGet {
			return ScopeInventoryRead
		}
		return ""
	}
	// Exec events across a sandbox are read-only audit data, read like an exec.
	// Named before /execs, which this path does not contain: without its own
	// entry it would fall through to no scope at all.
	if strings.HasSuffix(r.URL.Path, "/exec-events") {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	// Harness hooks are read-only audit data tied to execs (harness terminals).
	if strings.Contains(r.URL.Path, "/harness-hooks") {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	if strings.Contains(r.URL.Path, "/execs") {
		if strings.HasSuffix(r.URL.Path, "/attach") {
			return ScopeExecWrite
		}
		// A wait is a POST only because it carries a body; it reads (ADR 0137).
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/wait") {
			return ScopeExecRead
		}
		switch r.Method {
		case http.MethodGet:
			return ScopeExecRead
		case http.MethodPost, http.MethodDelete:
			return ScopeExecWrite
		default:
			return ""
		}
	}
	// Tools and services are told below the exec block, so an exec named
	// "tools" or "services" is still gated as the exec it is.
	//
	// Listing tools reads declaration files, and what it says is how to start
	// an exec, so it is read like one (ADR 0125 §7).
	if strings.HasSuffix(r.URL.Path, "/tools") {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	// A service is an exec (ADR 0070), gated by the exec scopes as the pool
	// agent and the control plane gate it: reading one reads an exec record
	// and its transcript, and starting, stopping or restarting one creates or
	// ends an exec.
	if strings.Contains(r.URL.Path, "/services") {
		switch r.Method {
		case http.MethodGet:
			return ScopeExecRead
		case http.MethodPost:
			return ScopeExecWrite
		default:
			return ""
		}
	}
	// Writing the meta file is gated like starting an exec: it is a write into
	// the sandbox's filesystem, and exec:write already allows any such write.
	if strings.HasSuffix(r.URL.Path, "/meta") {
		if r.Method == http.MethodPatch {
			return ScopeExecWrite
		}
		return ""
	}
	// The runtime-config intake is the pool's, on a scope nothing else
	// carries, whatever the method: a route answering a method it does not
	// serve must not be the one that needs no token scope at all.
	if strings.HasSuffix(r.URL.Path, "/runtime-config") {
		return ScopeRuntimeConfig
	}
	if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/unix/attach") {
		return ScopeUnixConnect
	}
	if strings.Contains(r.URL.Path, "/tcp/attach") {
		if r.Method == http.MethodGet {
			return ScopeTCPConnect
		}
		return ""
	}
	if strings.Contains(r.URL.Path, "/udp/attach") {
		if r.Method == http.MethodGet {
			return ScopeUDPConnect
		}
		return ""
	}
	return ""
}

// gitRepositoryRoute reports whether path is under
// /api/projects/{projectId}/sandboxes/{sandboxId}/git-repositories/.
func gitRepositoryRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) > 6 && segments[5] == "git-repositories"
}

// sourcesRoute reports whether path is
// /api/projects/{projectId}/sandboxes/{sandboxId}/sources or
// /api/projects/{projectId}/sandboxes/{sandboxId}/sources/{slug}/project-layer.
func sourcesRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return (len(segments) == 6 && segments[5] == "sources") ||
		(len(segments) == 8 && segments[5] == "sources" && segments[7] == "project-layer")
}

func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func captureRequestScope(r *http.Request) string {
	parts := strings.Split(strings.Trim(routedPath(r), "/"), "/")
	if len(parts) < 6 || parts[0] != "api" || parts[1] != "projects" || parts[3] != "sandboxes" {
		return ""
	}
	switch parts[5] {
	case "harness-config-capture":
		if len(parts) == 6 {
			return hc.ScopeCapture
		}
	case "harness-config-ack", "harness-config-reconsider":
		if len(parts) == 6 {
			return hc.ScopeWrite
		}
	case "harness-config-changes":
		if len(parts) == 6 && r.Method == http.MethodGet {
			return hc.ScopeRead
		}
		if len(parts) == 7 && parts[6] == "discard" {
			return hc.ScopeWrite
		}
	}
	return ""
}
