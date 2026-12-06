package desktop

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/discobox-ai/discobox/pkg/sandboxservices"
)

// TokenPath holds the desktop's access token: the secret every request to the
// viewer has to carry, because the desktop is a shell in the sandbox and its
// port is forwarded to the loopback of whatever machine is attached
// (discobox-ai/discobox#1582).
//
// It is under /run, so every boot of the sandbox makes a new one and nothing
// that outlives the machine — the home directory an export carries, a
// snapshot — holds it.
const TokenPath = "/run/discobox/desktop/token" //nolint:gosec // G101: a path, not a credential.

// InternalTCPPorts are the desktop stack's own listeners behind the viewer:
// x11vnc's socket (5900, no password), the X server's TCP listener (6000),
// and websockify's socket and the websockify it starts (6080, 6081, the last
// run as the sandbox user). Each is a way onto the desktop that skips the
// token, so the port watcher never reports one and nothing forwards it; the
// viewer's port is the only door. A program of the sandbox's own on one of
// these numbers is not listed either.
var InternalTCPPorts = []int{5900, 6000, 6080, 6081}

// cookiePrefix starts the cookie the token is kept in. A browser keeps cookies
// per host and not per port, so every desktop forwarded to localhost shares
// one jar; the name is completed with a digest of the token so that two
// desktops open side by side each keep their own.
const cookiePrefix = "discobox-desktop-"

// EnsureToken writes the desktop's access token at path, owned by the sandbox
// user the viewer runs as, unless one is already there. The agent calls it at
// every start; a token is kept when present because the agent can restart on
// a running machine, and a token replaced under an open viewer would lock it
// out.
func EnsureToken(path string, uid, gid int) error {
	if _, err := ReadToken(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(hex.EncodeToString(secret[:]) + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chown(tmp.Name(), uid, gid); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// ReadToken is the desktop's access token, or an error when there is none.
func ReadToken(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", fmt.Errorf("desktop: %s is empty", path)
	}
	return token, nil
}

// errNoToken is what a viewer with no token answers. It fails closed: a
// desktop nobody can be given a key to is a desktop nobody opens.
var errNoToken = errors.New("desktop: this desktop has no access token; restart the discobox")

// requireToken serves next only to a request that carries the desktop's
// token, in its cookie or, on a GET, in the link, and that names the viewer by
// a host a browser cannot be rebound onto.
//
// A link's token is traded for the cookie and the browser is sent back to the
// same URL without it. Everything after the page itself — its scripts, the
// voxl client, the API, the stream websocket — then carries the cookie, which
// the page's own requests do without being told.
func (s *Server) requireToken(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// First, because the cookie goes to every port on localhost: a box
		// serving another forwarded port sees it, and a page it serves could
		// rebind a name of its own onto this port and present it there, where
		// that name would be its own origin and pass checkViewerOrigin.
		if !s.access.allowedHost(r.Host) {
			s.fail(w, http.StatusForbidden, errors.New("desktop: open the viewer using localhost or the forwarded IP address"))
			return
		}
		token := s.accessToken()
		if token == "" {
			s.fail(w, http.StatusServiceUnavailable, errNoToken)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if given := r.URL.Query().Get(sandboxservices.DesktopTokenParam); given != "" {
				if !tokenMatches(given, token) {
					s.refuse(w)
					return
				}
				// Lax, not Strict: a link opened from another site's page
				// arrives cross-site, and a Strict cookie set there is not sent
				// on the redirect that follows, so the page would be refused.
				// Lax sends it only on a top-level GET; the websocket and every
				// write are checked against the viewer's origin below.
				// Not Secure: the viewer is plain HTTP on loopback, where a
				// Secure cookie would never be sent back.
				http.SetCookie(w, &http.Cookie{ //nolint:gosec // G124: Secure cannot be set on plain HTTP; HttpOnly and SameSite are.
					Name:     cookieName(token),
					Value:    cookieValue(token),
					Path:     "/",
					HttpOnly: true,
					SameSite: http.SameSiteLaxMode,
				})
				//nolint:gosec // G710: withoutToken keeps only a path on this host; see its test.
				http.Redirect(w, r, withoutToken(r.URL), http.StatusSeeOther)
				return
			}
		}
		if cookie, err := r.Cookie(cookieName(token)); err != nil || !tokenMatches(cookie.Value, cookieValue(token)) {
			s.refuse(w)
			return
		}
		// Every port forwarded to localhost is the same site, so a page
		// another box serves there has the cookie sent along. A browser names
		// the page a write came from, and only the viewer's own may write.
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !s.checkViewerOrigin(w, r) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

// accessToken is the token requests are checked against, read from the
// token file the first time one is there. Read once and kept: nothing
// replaces it while the machine runs (EnsureToken keeps it), and a new boot is
// a new viewer.
func (s *Server) accessToken() string {
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.token == "" {
		token, err := ReadToken(s.tokenPath)
		if err != nil {
			s.log.Warn("read the desktop access token", "path", s.tokenPath, "error", err)
			return ""
		}
		s.token = token
	}
	return s.token
}

func tokenMatches(given, token string) bool {
	return subtle.ConstantTimeCompare([]byte(given), []byte(token)) == 1
}

// cookieName is a desktop's cookie: the prefix and the start of its token's
// digest, which says nothing about the token itself.
func cookieName(token string) string {
	sum := sha256.Sum256([]byte(token))
	return cookiePrefix + hex.EncodeToString(sum[:8])
}

// cookieValue is what the cookie holds: a digest of the token, not the token.
// The browser sends the cookie to every port on localhost, and the token
// itself is the link, which the viewer would honor from any host it accepts.
func cookieValue(token string) string {
	sum := sha256.Sum256([]byte("discobox desktop cookie\x00" + token))
	return hex.EncodeToString(sum[:])
}

// HTTP through a TCP forward retains the browser's Host and Origin, including
// when the user binds the forward to a LAN address or uses a local DNS alias.
func (s *Server) checkViewerOrigin(w http.ResponseWriter, r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") &&
		strings.EqualFold(u.Host, r.Host) && u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == "" {
		return true
	}
	s.fail(w, http.StatusForbidden, errors.New("desktop: request must come from the viewer's own origin"))
	return false
}

// refuse is the answer to a request without the token. It is a page rather
// than the API's JSON because the one who sees it is a person who opened the
// port in a browser.
func (s *Server) refuse(w http.ResponseWriter) {
	s.log.Warn("desktop request refused", "reason", "no valid access token")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = fmt.Fprintln(w, "This desktop needs its access key. Open it from the Desktop link in discobox, which carries the key.")
}

// withoutToken is the request's own path and query, less the token. The path
// keeps one leading slash: a browser reads "//host" or "/\host" in a
// Location as another host, and the redirect stays on this one.
func withoutToken(u *url.URL) string {
	query := u.Query()
	query.Del(sandboxservices.DesktopTokenParam)
	out := url.URL{Path: "/" + strings.TrimLeft(u.Path, "/\\"), RawQuery: query.Encode()}
	return out.RequestURI()
}
