package auth

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/discobox-ai/discobox/server/internal/store"
)

// removedAssertionHeader carried the token Discobot, an archived front end,
// signed to name the user behind a request. Nothing accepts that token any
// more. The header is still looked for, and always will be: an old Discobot
// that is still running sends it, and DefaultUserAuthenticator would answer a
// request with an unknown header as the operator (ADR 26-12-29-690 §2).
const removedAssertionHeader = "X-Discobot-Assertion"

// Authentication authenticates requests by trying authenticators in order. It
// refuses a request carrying removedAssertionHeader before any of them, so no
// other credential on the request changes the answer.
func Authentication(authenticators ...Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if IsPublicPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			if len(r.Header.Values(removedAssertionHeader)) > 0 {
				http.Error(w, "Discobot sign-in was removed from this server; sign in with a token from an identity provider the server trusts", http.StatusUnauthorized)
				return
			}
			for _, authenticator := range authenticators {
				principal, ok, err := authenticator.Authenticate(r)
				if err != nil {
					http.Error(w, err.Error(), http.StatusUnauthorized)
					return
				}
				if ok {
					next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
					return
				}
			}
			http.Error(w, "authentication required", http.StatusUnauthorized)
		})
	}
}

// HoldIrohPeerRequests serves each request an enrolled iroh peer was
// authenticated as (IrohPeerAuthenticator) with a context its admission gate
// ends once the peer is no longer authorized (IrohAdmission.Hold). That is
// what ends an event stream, attach or tunnel the peer already has open when
// it is revoked, rather than only refusing its next request. A request
// another authenticator claimed is not the peer's access, and is served as
// it is.
func HoldIrohPeerRequests(admission IrohAdmission) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, authenticated := PrincipalFromContext(r.Context())
			peer, onIroh := irohPeerFromContext(r.Context())
			if admission == nil || !authenticated || !onIroh || principal.IrohPeer != peer.String() {
				next.ServeHTTP(w, r)
				return
			}
			ctx, release := admission.Hold(r.Context(), peer)
			defer release()
			serveHeld(next, w, r.WithContext(ctx))
		})
	}
}

// HoldPersonRequests serves each request a person, or a sandbox a person
// created, makes with a context that ends once their role no longer allows
// it (ADR 26-12-14-049 §9). It runs after Authorization, which decides what
// the request is held for.
func HoldPersonRequests(holds *Holds) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			subject, ok := heldSubjectFromContext(r.Context())
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			ctx, release := holds.Hold(r.Context(), subject)
			defer release()
			// A held request ends with the credential that opened it, as well
			// as with the role that allows it.
			if principal, ok := PrincipalFromContext(ctx); ok && !principal.Expires.IsZero() {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, principal.Expires)
				defer cancel()
			}
			serveHeld(next, w, r.WithContext(ctx))
		})
	}
}

// serveHeld serves a held request, closing its connection, if the handler
// takes it over, once the request's context ends: a hijacked connection
// whose handler does not watch the context would outlive what ended it.
func serveHeld(next http.Handler, w http.ResponseWriter, r *http.Request) {
	held := &heldWriter{ResponseWriter: w, ctx: r.Context()}
	// Stopped before the hold is released, which cancels the context too: a
	// request that ends on its own leaves its connection to its handler.
	defer held.stop()
	next.ServeHTTP(held, r)
}

type heldWriter struct {
	http.ResponseWriter
	// ctx is the held request's.
	ctx context.Context //nolint:containedctx // The writer lives only as long as the request.

	mu      sync.Mutex
	unwatch func() bool
}

// Unwrap lets http.ResponseController reach what else the writer does.
func (w *heldWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *heldWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (w *heldWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.unwatch = context.AfterFunc(w.ctx, func() { _ = conn.Close() })
	return conn, rw, nil
}

func (w *heldWriter) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unwatch != nil {
		w.unwatch()
	}
}

// Authorization authorizes requests by trying authorizers in order.
func Authorization(authorizers ...Authorizer) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if IsPublicPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			for _, authorizer := range authorizers {
				ok, err := authorizer.Authorize(r)
				if err != nil {
					status := http.StatusForbidden
					var statusErr interface{ StatusCode() int }
					if errors.As(err, &statusErr) {
						status = statusErr.StatusCode()
					} else if errors.Is(err, store.ErrNotFound) {
						status = http.StatusNotFound
					}
					http.Error(w, err.Error(), status)
					return
				}
				if ok {
					if resolvedProjectID := r.Context().Value(defaultProjectIDContextKey{}); resolvedProjectID != nil {
						if projectID, ok := resolvedProjectID.(string); ok && projectID != "" {
							if !replaceDefaultProjectInPath(r, projectID) {
								http.Error(w, "invalid default project path", http.StatusForbidden)
								return
							}
						}
					}
					next.ServeHTTP(w, r)
					return
				}
			}
			http.Error(w, "access denied", http.StatusForbidden)
		})
	}
}

// IsPublicPath reports whether a path can be served without authentication.
func IsPublicPath(path string) bool {
	// /api/ssh (ADR 0024) serves the SSH endpoint discovery document — only the
	// server's host *public* key, which is not a credential — and it must be
	// fetchable (discobox admin ssh-config) before any other credential exists,
	// the same rule that puts docs/openapi/health here. /api/ssh/connect, the SSH
	// connection itself, is not public: see SSHConnectAuthorizer.
	return path == "/healthz" || path == "/openapi.yaml" || path == "/docs" || strings.HasPrefix(path, "/docs/") || path == "/api/ssh"
}

type defaultProjectIDContextKey struct{}

// projectPrefixes lead the routes a project's ID comes next in: the API's,
// and the project's Rex endpoint (ADR 26-12-08-817 §9).
var projectPrefixes = []string{"/api/projects/", "/api/rex/"}

// projectPrefix is the project route prefix path starts with, if any.
func projectPrefix(path string) (string, bool) {
	for _, prefix := range projectPrefixes {
		if strings.HasPrefix(path, prefix) {
			return prefix, true
		}
	}
	return "", false
}

func projectIDFromPath(path string) (string, bool) {
	prefix, ok := projectPrefix(path)
	if !ok {
		return "", false
	}
	projectID, _, _ := strings.Cut(strings.TrimPrefix(path, prefix), "/")
	return projectID, projectID != ""
}

func replaceDefaultProjectInPath(r *http.Request, projectID string) bool {
	prefix, ok := projectPrefix(r.URL.EscapedPath())
	rest := strings.TrimPrefix(r.URL.EscapedPath(), prefix)
	segment, suffix, hasSuffix := strings.Cut(rest, "/")
	project, err := url.PathUnescape(segment)
	// Replace the same project segment the authorizer checked. A separator
	// embedded in the escaped segment can otherwise change the route.
	if !ok || err != nil || project != "default" {
		return false
	}
	escaped := prefix + url.PathEscape(projectID)
	if hasSuffix {
		escaped += "/" + suffix
	}
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return false
	}
	r.URL.Path = path
	r.URL.RawPath = escaped
	if escaped == (&url.URL{Path: path}).EscapedPath() {
		r.URL.RawPath = ""
	}
	r.RequestURI = r.URL.RequestURI()
	return true
}
