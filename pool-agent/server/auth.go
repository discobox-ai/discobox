package server

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"aidanwoods.dev/go-paseto"

	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	"github.com/discobox-ai/discobox/pool-agent/sandboxtoken"
	"github.com/discobox-ai/discobox/proxy"
)

const (
	PoolAgentAudience = "pool-agent"

	ScopeSandboxRead   = "sandbox:read"
	ScopeSandboxWrite  = "sandbox:write"
	ScopeSandboxHTTP   = "sandbox:http"
	ScopeTerminalRead  = "terminal:read"
	ScopeTerminalWrite = "terminal:write"
	ScopeExecRead      = "exec:read"
	ScopeExecWrite     = "exec:write"
	ScopeStatusRead    = "status:read"
	// ScopeFilesRead and ScopeFilesWrite gate the files API the sandbox agent
	// serves (ADR 26-10-22-499 §3), checked here as the exec scopes are.
	ScopeFilesRead  = "files:read"
	ScopeFilesWrite = "files:write"
	// ScopeTCPConnect gates the direct-tcpip tunnel endpoint (ADR 0024 §3):
	// dialing an arbitrary host:port from inside the sandbox's own network
	// namespace, distinct from ScopeSandboxHTTP's container-IP-only reach.
	ScopeTCPConnect = "tcp:connect"
	// ScopeUnixConnect gates SSH stream-local forwarding.
	ScopeUnixConnect = "unix:connect"
	// ScopeUDPConnect gates the UDP tunnel endpoint, the same reach as
	// ScopeTCPConnect for datagrams (ADR 0109 §4).
	ScopeUDPConnect = "udp:connect"
	// ScopePoolSync authorizes host-wide pool reconciliation (reaping pools not
	// in the known set). Only the control-plane provider driver carries it.
	ScopePoolSync = "pool:sync"
	// ScopeAuditRead authorizes reading the pool proxy's audit trail (ADR 0130
	// §4). A token that also names a sandbox reads only that sandbox's rows.
	ScopeAuditRead = "audit:read"
	// ScopePoolCacheClear authorizes stopping every sandbox on the pool and
	// emptying its cache.
	ScopePoolCacheClear = "pool:cache-clear"
	// ScopeSnapshotBuildRead authorizes reading a snapshot build's feature
	// logs, and ScopeSnapshotBuildExec running a command in its box, which
	// keeps the build from being committed (ADR 26-11-23-004 §§4-5).
	ScopeSnapshotBuildRead = "snapshot-build:read"
	ScopeSnapshotBuildExec = "snapshot-build:exec"
	// ScopeSnapshotRead authorizes listing the pool's snapshots, and
	// ScopeProcessRead reading its sandboxes' ranked processes, whose command
	// lines can hold a secret (ADR 27-01-01-163 §§2-4).
	ScopeSnapshotRead = "snapshot:read"
	ScopeProcessRead  = "process:read"
	// ScopePoolControlPlaneChannel authorizes opening the control-plane
	// channel the server holds to a pool that does not dial it (ADR
	// 26-10-30-875 §1).
	ScopePoolControlPlaneChannel = "pool:control-plane-channel"
	// ScopePoolPprof authorizes fetching a profile from one of the pool's
	// processes through the agent's relay (ADR 26-11-24-418 §3). Nothing
	// else carries it.
	ScopePoolPprof = "pool:pprof"
)

type signedTokenClaimsContextKey struct{}

type SignedTokenClaims struct {
	ProjectID string
	PoolID    string
	SandboxID string
	Scopes    []string
	// Use is what the control plane says the request is for (ADR 26-10-12-711
	// §2): it decides whether a sandbox-directed route starts a stopped
	// sandbox. Empty on a token the control plane did not mark, which is a
	// sandbox's own.
	Use string
}

// The uses a control-plane token may carry. An action and a read both start a
// stopped sandbox; the control plane tells them apart, because only an action
// may repair, and here they are the same. An inspect and an observe never
// start one, and are refused while it is not running: an inspect waits out a
// boot something else began, and an observe answers now.
const (
	UseAction  = "action"
	UseRead    = "read"
	UseInspect = "inspect"
	UseObserve = "observe"
)

func (c SignedTokenClaims) HasScope(scope string) bool {
	for _, candidate := range c.Scopes {
		switch candidate {
		case scope, "*":
			return true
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

func SignedTokenClaimsFromContext(ctx context.Context) (SignedTokenClaims, bool) {
	claims, ok := ctx.Value(signedTokenClaimsContextKey{}).(SignedTokenClaims)
	return claims, ok
}

func withSignedTokenClaims(ctx context.Context, claims SignedTokenClaims) context.Context {
	return context.WithValue(ctx, signedTokenClaimsContextKey{}, claims)
}

type SignedTokenAuthenticator struct {
	identity  Identity
	publicKey paseto.V4AsymmetricPublicKey
}

func NewSignedTokenAuthenticator(identity Identity, publicKeyText string) (*SignedTokenAuthenticator, error) {
	publicKeyText = strings.TrimSpace(publicKeyText)
	if publicKeyText == "" {
		return nil, errors.New("pool-agent control plane public key is required")
	}
	publicKeyBytes, err := base64.StdEncoding.DecodeString(publicKeyText)
	if err != nil {
		return nil, fmt.Errorf("decode pool-agent control plane public key: %w", err)
	}
	if len(publicKeyBytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("pool-agent control plane public key length = %d, want %d", len(publicKeyBytes), ed25519.PublicKeySize)
	}
	publicKey, err := paseto.NewV4AsymmetricPublicKeyFromEd25519(ed25519.PublicKey(publicKeyBytes))
	if err != nil {
		return nil, fmt.Errorf("load pool-agent control plane public key: %w", err)
	}
	return &SignedTokenAuthenticator{identity: identity, publicKey: publicKey}, nil
}

func (a *SignedTokenAuthenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Every rejection below answers in the declared error shape with a
		// coarse reason, because a caller that failed to authenticate can
		// otherwise tell nothing apart: three unrelated failures collapse into
		// one opaque 401 that no amount of reading the control plane's side can
		// diagnose. The underlying cause stays in this agent's log.
		tokenText, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			a.reject(r, w, http.StatusUnauthorized, reasonMissingToken, nil)
			return
		}
		token, err := a.parseToken(tokenText)
		if err != nil {
			// The token did not verify. Which way it failed is the whole
			// diagnosis -- an expired one means clocks, a bad signature means
			// this agent holds a different control-plane key than the caller
			// signs with -- and the two are indistinguishable from the outside.
			a.reject(r, w, http.StatusUnauthorized, reasonInvalidToken, err)
			return
		}
		claims, err := signedTokenClaimsFromToken(token)
		if err != nil {
			a.reject(r, w, http.StatusUnauthorized, reasonMissingClaims, err)
			return
		}
		if err := a.authorizeRequestPath(r.URL.Path, claims); err != nil {
			a.reject(r, w, http.StatusForbidden, reasonForbidden, err)
			return
		}
		next.ServeHTTP(w, r.WithContext(withSignedTokenClaims(r.Context(), claims)))
	})
}

// OriginMiddleware authenticates the git-origins route, the one route a
// sandbox's own token reaches (ADR 0126 §4). A token this pool issued to a
// sandbox (sandboxtoken) is accepted for that sandbox's path and no other;
// anything else is a control-plane token, authenticated exactly as Middleware
// does. A nil verifier accepts control-plane tokens alone.
//
// Accepting the sandbox token here rather than in Middleware is what confines
// it: routes behind Middleware rely on its tokens coming from the control
// plane, and several require no scope at all.
func (a *SignedTokenAuthenticator) OriginMiddleware(sandboxTokens *sandboxtoken.Verifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		controlPlane := a.Middleware(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenText, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok || sandboxTokens == nil {
				controlPlane.ServeHTTP(w, r)
				return
			}
			sandbox, err := sandboxTokens.Verify(tokenText)
			if err != nil {
				controlPlane.ServeHTTP(w, r)
				return
			}
			claims := SignedTokenClaims{
				ProjectID: sandbox.ProjectID,
				PoolID:    sandbox.PoolID,
				SandboxID: sandbox.SandboxID,
				Scopes:    sandbox.Scopes,
			}
			// Checked against the escaped path, which is what the router
			// matches and every handler after this reads its ids from. The
			// decoded path is a different string once a segment carries an
			// escaped slash: a project id of "p%2Fpool%2Fx%2Fsandboxes%2Fmine"
			// decodes to a path whose first sandbox is the token's own while
			// the router serves, and onUse starts, the one named after it.
			if err := a.authorizeRequestPath(r.URL.EscapedPath(), claims); err != nil {
				a.reject(r, w, http.StatusForbidden, reasonForbidden, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(withSignedTokenClaims(r.Context(), claims)))
		})
	}
}

// SandboxOriginMiddleware authenticates the origin listener, which a sandbox
// reaches through the pool proxy alone (ADR 26-10-08-561). It takes a token
// this pool issued to a sandbox and nothing else, for that sandbox's path, and
// only when the proxy says the request came from that same sandbox: the
// header is the proxy's word on the client certificate, so a token copied out
// of one sandbox fetches nothing from another.
func (a *SignedTokenAuthenticator) SandboxOriginMiddleware(sandboxTokens *sandboxtoken.Verifier) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tokenText, ok := bearerToken(r.Header.Get("Authorization"))
			if !ok {
				a.reject(r, w, http.StatusUnauthorized, reasonMissingToken, errors.New("no sandbox token"))
				return
			}
			sandbox, err := sandboxTokens.Verify(tokenText)
			if err != nil {
				a.reject(r, w, http.StatusUnauthorized, reasonInvalidToken, err)
				return
			}
			claims := SignedTokenClaims{
				ProjectID: sandbox.ProjectID,
				PoolID:    sandbox.PoolID,
				SandboxID: sandbox.SandboxID,
				Scopes:    sandbox.Scopes,
			}
			if client := r.Header.Get(proxy.PoolClientHeader); client != claims.SandboxID {
				a.reject(r, w, http.StatusForbidden, reasonForbidden, fmt.Errorf("the proxy names sandbox %q, the token %q", client, claims.SandboxID))
				return
			}
			// The escaped path, for the reason OriginMiddleware gives.
			if err := a.authorizeRequestPath(r.URL.EscapedPath(), claims); err != nil {
				a.reject(r, w, http.StatusForbidden, reasonForbidden, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(withSignedTokenClaims(r.Context(), claims)))
		})
	}
}

// Reasons a request was refused. They are coarse on purpose: enough to tell a
// clock problem from a key problem without answering finer questions for
// whoever is asking.
const (
	reasonMissingToken  = "missing_token"
	reasonInvalidToken  = "invalid_token"
	reasonMissingClaims = "missing_claims"
	reasonForbidden     = "insufficient_scope"
)

// reject refuses a request in the shape the API says it will, and records why.
//
// Two things were wrong with http.Error here. It writes text/plain, and the
// spec declares application/problem+json for every error, so the generated client could
// not decode the response at all: a 401 reached the control plane as
// "unexpected Content-Type: text/plain" wrapped in decoder frames, with the
// status buried and the cause absent. And all four refusals looked identical,
// so neither end could say which one happened.
//
// The reason goes in the body because the agent's own log lives inside a pool
// guest, where whoever is reading the control plane's log cannot get at it. The
// cause is logged rather than sent: it is the detailed one, and the control
// plane already learns what it needs from the reason.
func (a *SignedTokenAuthenticator) reject(r *http.Request, w http.ResponseWriter, status int, reason string, cause error) {
	slog.WarnContext(r.Context(), "rejected a control-plane request",
		"status", status,
		"reason", reason,
		"method", r.Method,
		"path", r.URL.Path,
		"pool_id", a.identity.PoolID,
		"error", cause)

	writeProblem(w, status, reason)
}

// writeProblem answers in the shape the API says every error takes. A
// hand-wired route has to write it itself, and it matters beyond decodability:
// the router's own 404 for a route an older agent does not have is text/plain,
// so answering a real "no such thing" in problem+json is what lets the control
// plane tell "this pool never recorded that" from "this agent predates the
// route" (ADR 0130).
func writeProblem(w http.ResponseWriter, status int, detail string) {
	body, err := json.Marshal(map[string]any{
		"status": status,
		"title":  http.StatusText(status),
		"detail": detail,
	})
	if err != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (a *SignedTokenAuthenticator) parseToken(tokenText string) (*paseto.Token, error) {
	parser := paseto.NewParserForValidNow()
	parser.AddRule(paseto.ForAudience(PoolAgentAudience))
	return parser.ParseV4Public(a.publicKey, tokenText, nil)
}

func signedTokenClaimsFromToken(token *paseto.Token) (SignedTokenClaims, error) {
	projectID, err := token.GetString("project_id")
	if err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read project_id claim: %w", err)
	}
	poolID, err := token.GetString("pool_id")
	if err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read pool_id claim: %w", err)
	}
	var sandboxID string
	_ = token.Get("sandbox_id", &sandboxID)
	var scopes []string
	if err := token.Get("scopes", &scopes); err != nil {
		return SignedTokenClaims{}, fmt.Errorf("read scopes claim: %w", err)
	}
	// Optional: a token minted for something other than a route into a
	// sandbox carries none.
	var use string
	_ = token.Get("use", &use)
	return SignedTokenClaims{
		ProjectID: projectID,
		PoolID:    poolID,
		SandboxID: sandboxID,
		Scopes:    scopes,
		Use:       use,
	}, nil
}

func (a *SignedTokenAuthenticator) authorizeRequestPath(path string, claims SignedTokenClaims) error {
	if claims.ProjectID == "" || claims.PoolID == "" {
		return errors.New("missing pool-agent token identity")
	}
	if claims.ProjectID != a.identity.ProjectID || claims.PoolID != a.identity.PoolID {
		return errors.New("pool-agent token identity does not match this pool")
	}
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) < 4 || segments[0] != "api" || segments[1] != "project" || segments[3] != "pool" {
		return errors.New("pool-agent route identity not found")
	}
	if segments[2] != claims.ProjectID || len(segments) < 5 || segments[4] != claims.PoolID {
		return errors.New("pool-agent token identity does not match route")
	}
	if claims.SandboxID != "" {
		if sandboxID, ok := sandboxIDFromPathSegments(segments); ok && sandboxID != claims.SandboxID {
			return errors.New("pool-agent token sandbox does not match route")
		}
	}
	return nil
}

func sandboxIDFromPathSegments(segments []string) (string, bool) {
	for i := 0; i < len(segments)-1; i++ {
		if segments[i] == "sandboxes" {
			return segments[i+1], true
		}
	}
	return "", false
}

func bearerToken(header string) (string, bool) {
	scheme, token, ok := strings.Cut(strings.TrimSpace(header), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(token) == "" {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func requiredPoolOperationScope(operation workerapi.OperationName) string {
	switch operation {
	case workerapi.PoolListSandboxesOperation, workerapi.PoolGetSandboxOperation:
		return ScopeSandboxRead
	case workerapi.PoolDiscoverCreateProtocolOperation, workerapi.PoolPullSandboxSourceOperation, workerapi.PoolRefreshSandboxSourceOperation, workerapi.PoolCreateSandboxOperation,
		workerapi.PoolUpdateSandboxOperation,
		workerapi.PoolArchiveSandboxOperation,
		workerapi.PoolDeleteSandboxOperation,
		workerapi.PoolStartSandboxOperation,
		workerapi.PoolStartAdmittedSandboxOperation,
		workerapi.PoolRestartSandboxOperation,
		workerapi.PoolEnsureSandboxRunningOperation,
		workerapi.PoolStopSandboxOperation,
		workerapi.PoolSuspendSandboxOperation,
		workerapi.PoolPowerDownSandboxOperation:
		return ScopeSandboxWrite
	case workerapi.PoolSyncOperation:
		return ScopePoolSync
	case workerapi.PoolClearCacheOperation:
		return ScopePoolCacheClear
	case workerapi.PoolListHTTPAuditOperation, workerapi.PoolGetHTTPAuditOperation, workerapi.PoolListDNSAuditOperation, workerapi.PoolListSocksAuditOperation:
		return ScopeAuditRead
	case workerapi.PoolListSnapshotsOperation:
		return ScopeSnapshotRead
	case workerapi.PoolListProcessesOperation:
		return ScopeProcessRead
	default:
		return ""
	}
}
