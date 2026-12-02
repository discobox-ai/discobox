package desktop

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxservices"
)

// serve sends one request to the viewer with exactly the cookies given.
func serve(t *testing.T, server *Server, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, viewerURL(target), nil)
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request)
	return recorder
}

// Anything that finds the port and has no token gets nothing: not the page,
// not the API, and above all not the VNC socket, which is a shell.
func TestTheViewerRefusesARequestWithoutTheToken(t *testing.T) {
	server, _ := newTestServer(t)
	other := &http.Cookie{Name: cookieName("another-desktop"), Value: "another-desktop"}
	// The token itself is not the cookie: the cookie holds a digest of it.
	forged := &http.Cookie{Name: cookieName(testToken), Value: testToken}
	for _, path := range []string{"/", "/app.js", "/websockify", "/api/session", "/api/feedback", "/shots/x.png", "/?" + sandboxservices.DesktopTokenParam + "=guess"} {
		for _, cookies := range [][]*http.Cookie{nil, {other}, {forged}} {
			if got := serve(t, server, http.MethodGet, path, cookies...); got.Code != http.StatusUnauthorized {
				t.Errorf("GET %s with %d cookies = %d, want 401", path, len(cookies), got.Code)
			} else if got.Header().Get("Set-Cookie") != "" {
				t.Errorf("GET %s was refused and still handed a cookie", path)
			}
		}
	}
}

// The link's token is traded for a cookie, and the browser is sent back to the
// same page without it, keeping the rest of the query.
func TestTheLinksTokenIsTradedForACookie(t *testing.T) {
	server, _ := newTestServer(t)
	link := serve(t, server, http.MethodGet, "/?view=1&"+sandboxservices.DesktopTokenParam+"="+testToken)
	if link.Code != http.StatusSeeOther {
		t.Fatalf("GET with the token = %d, want 303", link.Code)
	}
	if got := link.Header().Get("Location"); got != "/?view=1" {
		t.Errorf("redirected to %q, want /?view=1", got)
	}
	cookies := link.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("set %d cookies, want 1", len(cookies))
	}
	cookie := cookies[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
		t.Errorf("cookie = %+v, want HttpOnly, SameSite=Lax, Path=/", cookie)
	}
	// It holds a digest of the token, because the browser sends it to every
	// port on localhost.
	if cookie.Value == testToken || strings.Contains(cookie.Value, testToken) {
		t.Errorf("the cookie holds the token itself: %q", cookie.Value)
	}
	// The name says which desktop it is for and nothing about the token.
	if !regexp.MustCompile(`^discobox-desktop-[0-9a-f]{16}$`).MatchString(cookie.Name) || strings.Contains(cookie.Name, testToken) {
		t.Errorf("cookie name = %q", cookie.Name)
	}
	if got := serve(t, server, http.MethodGet, "/", cookie); got.Code != http.StatusOK {
		t.Errorf("GET / with the cookie = %d, want 200", got.Code)
	}
}

// The redirect after the trade stays on the viewer: a path a browser would
// read as another host is sent back to this one.
func TestTheLinksRedirectStaysOnTheViewer(t *testing.T) {
	server, _ := newTestServer(t)
	for path, want := range map[string]string{
		"//evil.example/":       "/evil.example/",
		"/\\evil.example/":      "/evil.example/",
		"///evil.example/x?a=b": "/evil.example/x?a=b",
		"/shots/x.png":          "/shots/x.png",
	} {
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		got := serve(t, server, http.MethodGet, path+sep+sandboxservices.DesktopTokenParam+"="+testToken)
		if got.Code != http.StatusSeeOther {
			t.Errorf("GET %s with the token = %d, want 303", path, got.Code)
			continue
		}
		if location := got.Header().Get("Location"); location != want {
			t.Errorf("GET %s redirected to %q, want %q", path, location, want)
		}
	}
}

// The cookie is sent with a request from any page on localhost, because every
// forwarded port there is the same site. A write is the viewer's own only.
func TestAWriteFromAnotherOriginIsRefusedWithTheCookie(t *testing.T) {
	server, _ := newTestServer(t)
	for origin, want := range map[string]int{
		"http://localhost:3000": http.StatusForbidden,
		"http://localhost:6900": http.StatusOK,
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://localhost:6900/api/feedback",
			strings.NewReader(`{"comment":"x","region":{"x":0,"y":0,"width":1,"height":1}}`))
		request.Header.Set("Origin", origin)
		request.AddCookie(&http.Cookie{Name: cookieName(testToken), Value: cookieValue(testToken)})
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request)
		if recorder.Code != want && (want != http.StatusOK || recorder.Code != http.StatusCreated) {
			t.Errorf("POST from %s = %d, want %d", origin, recorder.Code, want)
		}
	}
}

// A name a page on the web could rebind onto the forward is refused, token or
// not: that name would be the page's own origin, and pass the origin checks.
func TestTheViewerRefusesAHostNameItCannotTrust(t *testing.T) {
	server, _ := newTestServer(t)
	cookie := &http.Cookie{Name: cookieName(testToken), Value: cookieValue(testToken)}
	for _, target := range []string{"http://rebound.example:6900/", "http://rebound.example:6900/?" + sandboxservices.DesktopTokenParam + "=" + testToken} {
		if got := serve(t, server, http.MethodGet, target, cookie); got.Code != http.StatusForbidden {
			t.Errorf("GET %s = %d, want 403", target, got.Code)
		}
	}
	for _, target := range []string{"http://127.0.0.1:6901/", "http://[::1]:6901/", "http://LOCALHOST:6901/"} {
		if got := serve(t, server, http.MethodGet, target, cookie); got.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200", target, got.Code)
		}
	}
}

// A viewer with no token file refuses everything: fail closed.
func TestAViewerWithNoTokenRefusesEverything(t *testing.T) {
	server, err := New(slog.New(slog.DiscardHandler), Config{
		FeedbackDir: t.TempDir(),
		Display:     ":91",
		ScaleEnvDir: filepath.Join(t.TempDir(), "scale-env"),
		TokenPath:   filepath.Join(t.TempDir(), "missing"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, target := range []string{"/", "/?" + sandboxservices.DesktopTokenParam + "="} {
		if got := serve(t, server, http.MethodGet, target); got.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s = %d, want 503", target, got.Code)
		}
	}
}

func TestEnsureTokenMakesOneAndKeepsIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the token is a file owned by the sandbox user, made by the Linux agent only")
	}
	path := filepath.Join(t.TempDir(), "desktop", "token")
	if err := EnsureToken(path, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("EnsureToken: %v", err)
	}
	first, err := ReadToken(path)
	if err != nil {
		t.Fatalf("ReadToken: %v", err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(first) {
		t.Errorf("token = %q, want 32 random bytes in hex", first)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("token file mode = %o, want 600", mode)
	}
	if err := EnsureToken(path, os.Getuid(), os.Getgid()); err != nil {
		t.Fatalf("EnsureToken again: %v", err)
	}
	if again, _ := ReadToken(path); again != first {
		t.Errorf("a second EnsureToken replaced the token")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("left %d files beside the token, want none", len(entries)-1)
	}
}
