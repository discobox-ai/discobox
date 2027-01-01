package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/rexrelay"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
)

const sandboxAgentAuthorizationHeader = "X-Discobox-Sandbox-Agent-Authorization"

func registerSandboxProxyRoutes(router chi.Router, service *sandboxService) {
	router.Handle("/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/http/{port}", service.onUse(needsSandbox, service.sandboxHTTPProxyHandler()))
	router.Handle("/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/http/{port}/*", service.onUse(needsSandbox, service.sandboxHTTPProxyHandler()))

	// Whether each route below starts a stopped sandbox is not said here: the
	// control plane marks every request's token with its use, and onUse obeys
	// it (ADR 26-10-12-711 §2). As it marks them today: the sandbox's own
	// audit data, its status, a terminal's screen and a wait on it are
	// observes; listing execs, services or tools, and reading one exec or
	// service, are inspects; the unbounded reads — logs, events, resource
	// samples — start the sandbox, as every action does.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/harness-hooks", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/exec-events", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	// The watch on the sandbox's execs and hooks, a stream the control plane
	// marks an observe: watching must not start what an idle stop put down.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/watch", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/status", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	// Reading a terminal's screen, or waiting on it, is not use (ADR 0137 §2):
	// an orchestrator polling its workers must not start one idle stop put
	// down, or keep one from ever stopping. Typing into it is use, and does.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/screen", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/wait", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodDelete, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/logs", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/input", service.onUse(needsSandbox, service.recordSend(service.sandboxAgentProxyHandler())))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/attach", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/attach", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/start", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/events", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/resources", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/resources/history", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/execs/{execId}/resources/stream", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))

	// A service is an exec (ADR 0070), reached the same way and gated by the
	// same scopes. It needs its own registrations because this router names
	// every sandbox-agent path it forwards rather than forwarding a prefix.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/tools", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services/{serviceId}", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services/{serviceId}/logs", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services/{serviceId}/start", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services/{serviceId}/stop", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/services/{serviceId}/restart", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))

	// Running the sandbox's failed provisioning again, in place (ADR
	// 26-11-11-560 §5). It acts in the sandbox, gated as starting an exec is,
	// but never starts one: there is no run to do in a stopped sandbox, whose
	// next start provisions anyway. The control plane marks it so.
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/reprovision", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	// Reading its provisioning log (ADR 26-11-25-752 §§4–5), gated as reading
	// an exec's output is, and like reprovisioning never starting a sandbox:
	// a start begins a run that writes the log being read. The control plane
	// marks it so.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/provision/logs", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))

	// The box's Rex route (ADR 26-12-08-817 §9): a Rex client's control and
	// data connections onto the box's rex-server, reached and gated as
	// attach is. The control plane marks them with attach's use.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}"+rexrelay.ControlPath, service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}"+rexrelay.DataPath, service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))

	// The files API (ADR 26-10-22-499). The control plane marks a stat, a
	// listing or a read with the read use, which starts a stopped sandbox and
	// repairs nothing, and every write with the action use.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/archive", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPut, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/archive", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/metadata", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/stat", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/list", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/content", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPut, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/content", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/mkdir", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/remove", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/move", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodPost, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/files/copy", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))

	// The meta file (ADR 0136). Writing it starts a stopped sandbox like any
	// other use: the sandbox is where its name, description and tags live, so a
	// change cannot be taken while it is down.
	router.Method(http.MethodPatch, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/meta", service.onUse(needsSandbox, service.reportMetaEdit(service.sandboxAgentProxyHandler())))

	// direct-tcpip tunnel (ADR 0024 §3). Reuses sandboxAgentProxyHandler and
	// onUse unchanged: the handler already generically forwards any
	// /api/project/.../sandboxes/{sandboxId}/* suffix to the sandbox-agent,
	// and sandboxAgentRequiredScope below already knows this path needs
	// tcp:connect — this registration is the entire start-on-use inheritance
	// the ADR asks for, achieved by literally reusing onUse rather than
	// reimplementing it.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/tcp/attach", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/unix/attach", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
	// Its datagram twin (ADR 0109 §4), registered the same way for the same
	// reasons, and gated by udp:connect below.
	router.Method(http.MethodGet, "/api/project/{projectId}/pool/{poolId}/sandboxes/{sandboxId}/udp/attach", service.onUse(needsSandbox, service.sandboxAgentProxyHandler()))
}

func (s *sandboxService) sandboxHTTPProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorize(chi.URLParam(r, "projectId"), chi.URLParam(r, "poolId")); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		if err := authorizeProxyScope(r, ScopeSandboxHTTP); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		port, ok := parsePort(chi.URLParam(r, "port"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		dial, err := s.runtime.SandboxDialer(r.Context(), chi.URLParam(r, "sandboxId"), port)
		if err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(mapRuntimeError(err)))
			return
		}
		path := ""
		if suffix := chi.URLParam(r, "*"); suffix != "" {
			path = "/" + suffix
		}
		// A box's own port is no API: what reaches it is a browser, curl or
		// git, and a failed dial is most often nothing listening there.
		unreachable := func(w http.ResponseWriter) {
			http.Error(w, fmt.Sprintf("port %d in the discobox could not be reached", port), http.StatusBadGateway)
		}
		serveSandboxProxy(w, r, dial, sandboxruntime.HTTPURL(port, path), "", unreachable)
	})
}

func (s *sandboxService) sandboxAgentProxyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := s.authorize(chi.URLParam(r, "projectId"), chi.URLParam(r, "poolId")); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		if err := authorizeProxyScope(r, sandboxAgentRequiredScope(r)); err != nil {
			http.Error(w, err.Error(), statusCodeForGitError(err))
			return
		}
		s.forwardToSandboxAgent(w, r)
	})
}

// maxSendBody bounds what recordSend reads of an input request to decide
// whether it is a send: the input route takes typed text, not files.
const maxSendBody = 1 << 20

// recordSend records, as the sandbox's last send, an input that types text
// into a terminal and that the sandbox's agent took (ADR 26-12-01-953 §6):
// the sandbox's model responses from then on are its current task. Keys alone
// (an Enter submitting what was sent, a C-c) start no task, and neither does
// what an attached person types, which never comes this way, nor an input the
// agent refused (an exec gone, its input closed), which typed nothing. The
// time is taken before the input is relayed, so the task's range starts
// before the first response to it. The record is the pool's, made as it
// relays the input; a failure to keep it costs the task figure, never the
// input.
func (s *sandboxService) recordSend(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at := time.Now().UTC()
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSendBody+1))
		// What was read goes back in front of what was not, so the agent is
		// relayed the request whole however large it is.
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
		if err != nil || len(body) > maxSendBody || !typesText(body) || s.runtime == nil {
			next.ServeHTTP(w, r)
			return
		}
		answered := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(answered, r)
		if answered.status < 200 || answered.status > 299 {
			return
		}
		if err := s.runtime.RecordSend(r.Context(), chi.URLParam(r, "sandboxId"), at); err != nil {
			slog.WarnContext(r.Context(), "record a discobox's last send", "sandboxId", chi.URLParam(r, "sandboxId"), "error", err)
		}
	})
}

// reportMetaEdit says that an edit of a sandbox's name, description or tags was
// relayed (Config.MetaEdited). It says so after the sandbox answered, and also
// when the answer was lost on its way, because the sandbox may have taken the
// edit.
func (s *sandboxService) reportMetaEdit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.metaEdited != nil {
			defer s.metaEdited(chi.URLParam(r, "sandboxId"))
		}
		next.ServeHTTP(w, r)
	})
}

// statusRecorder keeps the status a handler answered with.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (w *statusRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// typesText reports whether an input request's body, the sandbox API's
// input body, types any text.
func typesText(body []byte) bool {
	var input sandboxapi.SandboxExecInputBody
	if input.UnmarshalJSON(body) != nil {
		return false
	}
	for _, part := range input.Input {
		if text, ok := part.Text.Get(); ok && text != "" {
			return true
		}
	}
	return false
}

// forwardToSandboxAgent sends an authorized request on to the sandbox's agent,
// at the same path below the sandbox, carrying the sandbox-agent token the
// control plane forwarded. The agent checks that token itself: what the pool
// checked authorizes the hop to the pool, never what the sandbox serves.
func (s *sandboxService) forwardToSandboxAgent(w http.ResponseWriter, r *http.Request) {
	downstreamAuth := strings.TrimSpace(r.Header.Get(sandboxAgentAuthorizationHeader))
	if downstreamAuth == "" {
		http.Error(w, "sandbox-agent authorization is required", http.StatusUnauthorized)
		return
	}
	dial, err := s.runtime.SandboxDialer(r.Context(), chi.URLParam(r, "sandboxId"), sandboxruntime.SandboxAgentPort)
	if err != nil {
		if repair := (*sandboxruntime.GuestRepairError)(nil); errors.As(err, &repair) {
			writeGuestRepair(w, r, repair)
			return
		}
		http.Error(w, err.Error(), statusCodeForGitError(mapRuntimeError(err)))
		return
	}
	projectID, poolID, sandboxID := chi.URLParam(r, "projectId"), chi.URLParam(r, "poolId"), chi.URLParam(r, "sandboxId")
	prefix := fmt.Sprintf("/api/project/%s/pool/%s/sandboxes/%s", projectID, poolID, sandboxID)
	escapedSuffix, ok := strings.CutPrefix(r.URL.EscapedPath(), prefix)
	if !ok || !strings.HasPrefix(escapedSuffix, "/") {
		http.Error(w, "sandbox agent proxy path identity does not match route", http.StatusBadRequest)
		return
	}
	suffix, err := url.PathUnescape(escapedSuffix)
	if err != nil {
		http.Error(w, "invalid sandbox agent proxy path", http.StatusBadRequest)
		return
	}
	target := sandboxruntime.HTTPURL(sandboxruntime.SandboxAgentPort, fmt.Sprintf("/api/projects/%s/sandboxes/%s", projectID, sandboxID))
	target.RawPath = target.EscapedPath() + escapedSuffix
	target.Path += suffix
	serveSandboxProxy(w, r, dial, target, downstreamAuth, sandboxAgentUnreachable)
}

// sandboxAgentUnreachable answers a sandbox-agent API request whose dial
// failed in the API's error shape, which the control plane hands on as it is:
// a bare 502 is no answer a generated client can decode. The commonest cause
// is a sandbox restarting under the request.
func sandboxAgentUnreachable(w http.ResponseWriter) {
	writeAgentProxyError(w, http.StatusBadGateway, "the discobox could not be reached: it may be restarting; try again once it is running")
}

// isAgentAPIRoute reports a request on a route of the sandbox-agent API: one
// that reaches into the sandbox and is neither the worktree git route nor a
// port of the sandbox's own.
func isAgentAPIRoute(r *http.Request) bool {
	return !isWorktreeRoute(r) && !strings.Contains(chi.RouteContext(r.Context()).RoutePattern(), "/http/{port}")
}

// writeGuestRepair refuses a request on a sandbox that needs a repair, naming
// it, as the request's route is read: in the API's error shape for the
// sandbox-agent API, so that its client can decode it, and in plain text for
// git, which prints no other body. The route says which, not the sandbox-agent
// authorization header: the worktree git route carries that too.
func writeGuestRepair(w http.ResponseWriter, r *http.Request, repair *sandboxruntime.GuestRepairError) {
	if isWorktreeRoute(r) {
		http.Error(w, repair.Error(), http.StatusConflict)
		return
	}
	writeAgentProxyError(w, http.StatusConflict, repair.Error())
}

// writeAgentProxyError answers a sandbox-agent API request the pool could not
// forward, in the API's error shape.
func writeAgentProxyError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(map[string]string{"error": message}); err != nil {
		slog.Warn("answer a sandbox agent request the pool could not forward", "error", err)
	}
}

func authorizeProxyScope(r *http.Request, scope string) error {
	claims, ok := SignedTokenClaimsFromContext(r.Context())
	if !ok {
		return newStatusError(http.StatusUnauthorized, http.StatusText(http.StatusUnauthorized))
	}
	if scope != "" && !claims.HasScope(scope) {
		return newStatusError(http.StatusForbidden, http.StatusText(http.StatusForbidden))
	}
	return nil
}

func sandboxAgentRequiredScope(r *http.Request) string {
	// The files API is told by its whole route, before any test of a part of
	// the path: an exec or a service named "files" is not one.
	if op, ok := filesRoute(r.URL.EscapedPath()); ok {
		if r.Method == http.MethodGet && (op == "stat" || op == "list" || op == "content" || op == "archive") {
			return ScopeFilesRead
		}
		return ScopeFilesWrite
	}
	if strings.Contains(r.URL.Path, "/harness-hooks") {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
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
	if strings.HasSuffix(r.URL.Path, "/meta") {
		if r.Method == http.MethodPatch {
			return ScopeExecWrite
		}
		return ""
	}
	if strings.HasSuffix(r.URL.Path, "/tools") {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	// The box's Rex route reads and types into the box's terminals, as an
	// attach does, and is told by its whole route.
	if rexRoute(r.URL.EscapedPath()) {
		if r.Method == http.MethodGet {
			return ScopeExecWrite
		}
		return ""
	}
	if reprovisionRoute(r.URL.EscapedPath()) {
		if r.Method == http.MethodPost {
			return ScopeExecWrite
		}
		return ""
	}
	if provisionLogsRoute(r.URL.EscapedPath()) {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	if watchRoute(r.URL.EscapedPath()) {
		if r.Method == http.MethodGet {
			return ScopeExecRead
		}
		return ""
	}
	if statusRoute(r.URL.EscapedPath()) {
		if r.Method == http.MethodGet {
			return ScopeStatusRead
		}
		return ""
	}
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
	return ""
}

// filesRoute reports the operation of a files API route, by its whole route.
func filesRoute(path string) (string, bool) {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	if len(segments) != 9 || segments[0] != "api" || segments[1] != "project" || segments[3] != "pool" || segments[5] != "sandboxes" || segments[7] != "files" {
		return "", false
	}
	return segments[8], true
}

// reprovisionRoute reports whether path is the reprovision route, by its
// whole route: an exec or a service named "reprovision" is not it.
func reprovisionRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 8 && segments[0] == "api" && segments[1] == "project" && segments[3] == "pool" && segments[5] == "sandboxes" && segments[7] == "reprovision"
}

// rexRoute reports whether path is the box's Rex route, its control or data
// connection, by its whole route.
func rexRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 10 && segments[0] == "api" && segments[1] == "project" && segments[3] == "pool" && segments[5] == "sandboxes" &&
		segments[7] == "rex" && segments[8] == "api" && (segments[9] == "control" || segments[9] == "data")
}

// provisionLogsRoute reports whether path is the provisioning log route, by
// its whole route.
func provisionLogsRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 9 && segments[0] == "api" && segments[1] == "project" && segments[3] == "pool" && segments[5] == "sandboxes" && segments[7] == "provision" && segments[8] == "logs"
}

// watchRoute reports whether path is the watch on a sandbox's execs and
// hooks, by its whole route.
func watchRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 8 && segments[0] == "api" && segments[1] == "project" && segments[3] == "pool" && segments[5] == "sandboxes" && segments[7] == "watch"
}

// statusRoute reports whether path is the sandbox's status, by its whole
// route: an exec or a service named "status" is not it.
func statusRoute(path string) bool {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	return len(segments) == 8 && segments[0] == "api" && segments[1] == "project" && segments[3] == "pool" && segments[5] == "sandboxes" && segments[7] == "status"
}

func parsePort(value string) (int, bool) {
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, false
	}
	return port, true
}

// serveSandboxProxy forwards r to target over dial, the connection the
// runtime supplies (ADR 0126 §5); target names no address, only the path and
// the Host the sandbox sees. An upgrade — an exec attach, a tunnel — is
// forwarded on the same connection. A failed dial is answered by unreachable,
// which is the route's: each route answers in its own contract.
//
// Every line it logs names the exchange and says how far its request got
// (proxyExchange): a forwarded answer cut short says nothing of which request
// it was, or why its connection closed (#2416). That record is r's alone,
// which is why this serves r rather than handing back a proxy to serve more.
func serveSandboxProxy(w http.ResponseWriter, r *http.Request, dial *sandboxruntime.Dialer, target *url.URL, downstreamAuth string, unreachable func(http.ResponseWriter)) {
	exchange := &proxyExchange{}
	proxy := &httputil.ReverseProxy{
		Transport: dial.WithConn(exchange.watch).Transport(),
		ErrorLog:  log.New(exchange, "", 0),
		Rewrite: func(req *httputil.ProxyRequest) {
			rawQuery := req.In.URL.RawQuery
			req.SetURL(target)
			req.Out.URL.Path = target.Path
			req.Out.URL.RawPath = target.RawPath
			req.Out.URL.RawQuery = rawQuery
			req.Out.URL.ForceQuery = req.In.URL.ForceQuery
			req.Out.Host = target.Host
			// The token that authorized the hop to the pool is the control
			// plane's, never the sandbox's: what the sandbox serves is told
			// only the sandbox agent's own token, when it is the agent, and
			// otherwise none, so code in the sandbox cannot replay it at the
			// pool's URL.
			req.Out.Header.Del(sandboxAgentAuthorizationHeader)
			req.Out.Header.Del("Authorization")
			if strings.TrimSpace(downstreamAuth) != "" {
				req.Out.Header.Set("Authorization", downstreamAuth)
			}
			req.SetXForwarded()
			req.Out = exchange.follow(req.Out)
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			// The control plane cancels its request here whenever its own
			// client leaves, so that one is not a failure, and logging it
			// would print a line for every closed terminal and abandoned
			// fetch. The error itself, a dial on the way, is only the log's.
			if r.Context().Err() != nil {
				return
			}
			exchange.logf("http: proxy error: %v", err)
			unreachable(w)
		},
	}
	proxy.ServeHTTP(w, r)
}

// proxyExchange is what one forwarded exchange's failure lines say of it:
// which request it was, and how far that request got. ReverseProxy prints the
// error alone, and a response cut short by this side's own transport reads
// "use of closed network connection" whatever closed it. The transport closes
// a connection itself, without a cancel, when writing the request fails, and
// writing it goes on while its body is still being read from the control
// plane; so whether the body was read whole, and whether the request was
// sent, tell the causes apart. Writing ends with a flush the transport makes
// after its trace has reported the request written, so a failed write is
// also taken from the connection itself (watch).
type proxyExchange struct {
	mu     sync.Mutex
	method string
	route  string
	body   *proxyRequestBody
	// wrote is set once the transport has written the request, or failed to:
	// writeErr is then its error.
	wrote    bool
	writeErr error
	// connWriteErr is the first write to the sandbox's connection that
	// failed.
	connWriteErr error
}

// watch is the exchange's view of a connection the transport opened: every
// write to it whose failure the exchange keeps.
func (e *proxyExchange) watch(conn net.Conn) net.Conn {
	return &proxyConn{Conn: conn, exchange: e}
}

// proxyConn is a connection to the sandbox whose failed writes its exchange
// keeps.
type proxyConn struct {
	net.Conn
	exchange *proxyExchange
}

func (c *proxyConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.exchange.mu.Lock()
		if c.exchange.connWriteErr == nil {
			c.exchange.connWriteErr = err
		}
		c.exchange.mu.Unlock()
	}
	return n, err
}

// CloseWrite half-closes the connection to the sandbox, as the transport does
// when the client of an upgraded exchange — an attach, a tunnel — finishes
// sending: a wrapper that hid it would end the exchange at that point instead,
// with the sandbox's answer still to come.
func (c *proxyConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return errors.New("CloseWrite: not supported")
}

// follow records out as the exchange's request, and returns it with its body
// and its write followed.
func (e *proxyExchange) follow(out *http.Request) *http.Request {
	e.mu.Lock()
	// Escaped, as it went to the sandbox: decoded, a caller's %0A would start
	// a line of its own in the log.
	e.method, e.route = out.Method, out.URL.EscapedPath()
	if out.Body != nil && out.Body != http.NoBody {
		e.body = &proxyRequestBody{ReadCloser: out.Body}
		out.Body = e.body
	}
	e.mu.Unlock()
	trace := &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.wrote, e.writeErr = true, info.Err
	}}
	return out.WithContext(httptrace.WithClientTrace(out.Context(), trace))
}

// Write is ReverseProxy's error log: each line it prints, with the exchange.
func (e *proxyExchange) Write(line []byte) (int, error) {
	e.logf("%s", strings.TrimRight(string(line), "\n"))
	return len(line), nil
}

func (e *proxyExchange) logf(format string, args ...any) {
	log.Printf("sandbox proxy: %s: %s (%s)", e.request(), fmt.Sprintf(format, args...), e.progress())
}

func (e *proxyExchange) request() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.method == "" {
		return "request not yet forwarded"
	}
	return e.method + " " + e.route
}

// progress says how far the request got: its body, read from the control
// plane, and its write to the sandbox.
func (e *proxyExchange) progress() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	body := "request body: none"
	if e.body != nil {
		body = "request body: " + e.body.state()
	}
	write := "request write: not finished"
	switch {
	case e.wrote && e.writeErr != nil:
		write = "request write: failed: " + e.writeErr.Error()
	case e.connWriteErr != nil:
		write = "request write: failed: " + e.connWriteErr.Error()
	case e.wrote:
		write = "request write: sent"
	}
	return body + "; " + write
}

// proxyRequestBody is a forwarded request's body, keeping how its reads
// ended.
type proxyRequestBody struct {
	io.ReadCloser
	mu      sync.Mutex
	read    int64
	sawEOF  bool
	readErr error
}

func (b *proxyRequestBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	b.read += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		b.sawEOF = true
	case err != nil && b.readErr == nil:
		b.readErr = err
	}
	b.mu.Unlock()
	return n, err
}

func (b *proxyRequestBody) state() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.readErr != nil:
		return fmt.Sprintf("read failed after %d bytes: %v", b.read, b.readErr)
	case b.sawEOF:
		return fmt.Sprintf("read whole, %d bytes", b.read)
	default:
		return fmt.Sprintf("still being read, %d bytes so far", b.read)
	}
}
