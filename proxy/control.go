package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/cache"
	"gorm.io/gorm"
)

// ControlHandler returns the proxy control API: reads of the audit, under
// ScopeAuditRead, and the one write, a purge of one client's audit, under
// ScopeAuditPurge (ADR 26-11-14-896 §5).
func (s *Server) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /audit/http", s.handleControlListHTTP)
	mux.HandleFunc("GET /audit/socks", s.handleControlListSOCKS)
	mux.HandleFunc("GET /audit/dns", s.handleControlListDNS)
	mux.HandleFunc("GET /audit/dropped", s.handleControlDropped)
	mux.HandleFunc("GET /audit/http/", s.handleControlHTTPArtifact)
	mux.HandleFunc("GET /usage", s.handleControlUsage)
	mux.HandleFunc("DELETE "+controlPurgePath+"{client}", s.handleControlPurgeClient)
	return s.controlAuth.Middleware(mux)
}

// controlPurgePath is where a purge of one client's audit is asked for, its
// client ID following.
const controlPurgePath = "/audit/clients/"

// handleControlPurgeClient removes one client's audit: its rows and its body
// and stream spools. A token may purge only the client it names, which the
// authenticator has already checked against the path; with no authenticator
// configured, which a pool never runs, the path alone decides.
func (s *Server) handleControlPurgeClient(w http.ResponseWriter, r *http.Request) {
	result, err := s.audit.PurgeClient(r.Context(), r.PathValue("client"))
	writeControlJSON(w, result, err)
}

// ListenAndServeControl starts the optional control API listener: audit reads
// and the one write, a purge of one client's audit.
func (s *Server) ListenAndServeControl(ctx context.Context) error {
	if s.cfg.Control.ListenAddress == "" {
		return nil
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", s.cfg.Control.ListenAddress)
	if err != nil {
		return err
	}
	return s.ServeControl(ctx, listener)
}

// ServeControl serves the control API on listener until ctx ends, or the
// listener is closed, which a drain does: the requests it accepted are still
// answered, each a read or one purge.
func (s *Server) ServeControl(ctx context.Context, listener net.Listener) error {
	server := &http.Server{
		Handler:           s.ControlHandler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return contextOrBackground(ctx)
		},
	}
	go func() {
		<-ctx.Done()
		_ = listener.Close()
		_ = server.Close()
	}()
	err := server.Serve(listener)
	if errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
		// A drain closed the listener: answer what was accepted. A ctx
		// that ends meanwhile closes the server, which is a stop, not an
		// error.
		if err := server.Shutdown(ctx); err != nil && ctx.Err() == nil {
			return err
		}
		return nil
	}
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (s *Server) handleControlListHTTP(w http.ResponseWriter, r *http.Request) {
	opts, err := controlQueryOptions(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rows, err := s.audit.ListHTTP(r.Context(), opts)
	writeControlJSON(w, rows, err)
}

func (s *Server) handleControlListSOCKS(w http.ResponseWriter, r *http.Request) {
	// A SOCKS or SSH event has no HTTP status. A filter on one is refused
	// rather than ignored, because answering 200 with every row reads as "all
	// of these matched" to whoever asked.
	for _, param := range []string{"min_status", "max_status"} {
		if r.URL.Query().Has(param) {
			http.Error(w, param+" does not apply to SOCKS events", http.StatusBadRequest)
			return
		}
	}
	query := r.URL.Query()
	since, until, ascending, limit, err := controlWindow(query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts := audit.SOCKSQueryOptions{
		ClientID:  query.Get("client_id"),
		Host:      query.Get("host"),
		Since:     since,
		Until:     until,
		Ascending: ascending,
		Limit:     limit,
	}
	// The cursor and ID are spelled socks_<row>, so another trail's is refused
	// rather than read as a row of this table.
	for param, field := range map[string]*auditid.SOCKSEventID{"after_id": &opts.AfterID, "id": &opts.ID} {
		if raw := query.Get(param); raw != "" {
			id, err := auditid.ParseSOCKSEvent(raw)
			if err != nil {
				http.Error(w, fmt.Sprintf("%s %q: %v", param, raw, err), http.StatusBadRequest)
				return
			}
			*field = id
		}
	}
	if raw := query.Get("blocked"); raw != "" {
		blocked, err := strconv.ParseBool(raw)
		if err != nil {
			http.Error(w, fmt.Sprintf("blocked %q is not true or false", raw), http.StatusBadRequest)
			return
		}
		opts.Blocked = &blocked
	}
	rows, err := s.audit.ListSOCKS(r.Context(), opts)
	writeControlJSON(w, rows, err)
}

func (s *Server) handleControlListDNS(w http.ResponseWriter, r *http.Request) {
	// A DNS query has a name, not a host, and none of an exchange's status,
	// policy verdict or credential use; a filter on those is refused rather
	// than ignored, for the reason the SOCKS read gives.
	for _, param := range []string{"host", "min_status", "max_status", "blocked"} {
		if r.URL.Query().Has(param) {
			http.Error(w, param+" does not apply to DNS queries", http.StatusBadRequest)
			return
		}
	}
	query := r.URL.Query()
	since, until, ascending, limit, err := controlWindow(query)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	opts := audit.DNSQueryOptions{
		ClientID:  query.Get("client_id"),
		Name:      query.Get("name"),
		Since:     since,
		Until:     until,
		Ascending: ascending,
		Limit:     limit,
	}
	for param, field := range map[string]*auditid.DNSQueryID{"after_id": &opts.AfterID, "id": &opts.ID} {
		if raw := query.Get(param); raw != "" {
			id, err := auditid.ParseDNSQuery(raw)
			if err != nil {
				http.Error(w, fmt.Sprintf("%s %q: %v", param, raw, err), http.StatusBadRequest)
				return
			}
			*field = id
		}
	}
	rows, err := s.audit.ListDNS(r.Context(), opts)
	writeControlJSON(w, rows, err)
}

// handleControlDropped answers with client_id's own drop counts, or the
// pool's totals when none is given. A sandbox-scoped token always has one
// (scopeToToken), so it never reads the totals, which count its neighbours'.
func (s *Server) handleControlDropped(w http.ResponseWriter, r *http.Request) {
	clientID := r.URL.Query().Get("client_id")
	writeControlJSON(w, AuditStanding{Drops: s.audit.Drops(clientID), BoundStatus: s.audit.Bound(clientID)}, nil)
}

// handleControlUsage answers with one client's model usage (ADR 26-12-01-953
// §§5–6): its totals, the sums of its records at or after task_since when
// given, and the plan windows its responses carried. client_id is required:
// a client's usage is its own, and there is no pool-wide read of it.
func (s *Server) handleControlUsage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	clientID := query.Get("client_id")
	if clientID == "" {
		http.Error(w, "client_id is required", http.StatusBadRequest)
		return
	}
	var since time.Time
	if value := query.Get("task_since"); value != "" {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			http.Error(w, "invalid task_since", http.StatusBadRequest)
			return
		}
		since = parsed
	}
	usage, err := s.audit.Usage(r.Context(), clientID, since)
	writeControlJSON(w, usage, err)
}

func (s *Server) handleControlHTTPArtifact(w http.ResponseWriter, r *http.Request) {
	id, artifact, ok := controlHTTPArtifact(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if artifact == "" {
		// The row itself, which is every field the recorder wrote, with the
		// model responses a WebSocket connection carried.
		row, err := s.audit.GetHTTP(r.Context(), id, r.URL.Query().Get("client_id"))
		if errors.Is(err, gorm.ErrRecordNotFound) {
			http.NotFound(w, r)
			return
		}
		detail := audit.HTTPExchangeDetail{HTTPExchange: row}
		if err == nil && row.Upgrade && row.StreamSessionID != "" {
			detail.Responses, err = s.audit.ListWebSocketResponses(r.Context(), row.ClientID, row.StreamSessionID)
		}
		writeControlJSON(w, detail, err)
		return
	}
	row, err := s.audit.GetHTTP(r.Context(), id, r.URL.Query().Get("client_id"))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	var (
		file          io.ReadSeekCloser
		truncatedFrom int64
		contentType   string
		format        string
		name          string
		openErr       error
	)
	// openSpool takes a spool open's result apart: what a truncated file was
	// cut from, and the file only on success, since a nil *OpenedSpool in
	// file would not compare equal to nil.
	openSpool := func(opened *audit.OpenedSpool, err error) {
		openErr = err
		if err == nil {
			file = opened
			truncatedFrom = opened.TruncatedFrom
		}
	}
	switch artifact {
	case "stream":
		openSpool(s.audit.OpenStream(row))
		contentType = "application/vnd.discobox.upgrade-stream"
		format = row.StreamFormat
		name = row.StreamFile
	case "request-body":
		openSpool(s.audit.OpenBody(row, audit.BodyKindRequest))
		contentType = "application/octet-stream"
		format = row.RequestBodyFormat
		name = row.RequestBodyFile
	case "response-body":
		contentType = "application/octet-stream"
		format = row.ResponseBodyFormat
		name = row.ResponseBodyFile
		if row.ResponseBodyFormat == audit.BodyFormatCache {
			// Recorded by reference to the cache entry it was served from
			// or stored as (ADR 26-10-08-698 §1). The cache bounds itself,
			// so the entry can be gone while the row remains.
			file, openErr = s.cache.OpenBody(row.CacheKey)
			if errors.Is(openErr, cache.ErrMiss) || errors.Is(openErr, cache.ErrDisabled) {
				openErr = audit.ErrSpoolReclaimed
			}
			format = audit.BodyFormatRaw
			name = "response-body"
		} else {
			openSpool(s.audit.OpenBody(row, audit.BodyKindResponse))
		}
	default:
		http.NotFound(w, r)
		return
	}
	if errors.Is(openErr, net.ErrClosed) {
		http.NotFound(w, r)
		return
	}
	if errors.Is(openErr, audit.ErrSpoolReclaimed) {
		// Gone rather than not found: the row recorded this artifact, and the
		// spool budget or the response cache has since reclaimed it. The two
		// are bounded by different settings, so the answer names which.
		reason := "reclaimed to keep the pool's audit spool within its budget"
		if artifact == "response-body" && row.ResponseBodyFormat == audit.BodyFormatCache {
			reason = "no longer held by the pool's response cache, which holds the recorded body: evicted under its own size ceiling, deleted because the cache could not tell that it was whole, or the cache is off"
		}
		http.Error(w, reason, http.StatusGone)
		return
	}
	if openErr != nil {
		http.Error(w, openErr.Error(), http.StatusNotFound)
		return
	}
	defer file.Close()
	w.Header().Set("Content-Type", contentType)
	if artifact == "stream" {
		w.Header().Set("X-Discobox-Stream-Format", format)
	} else {
		w.Header().Set("X-Discobox-Body-Format", format)
	}
	if truncatedFrom > 0 {
		w.Header().Set(AuditTruncatedHeader, strconv.FormatInt(truncatedFrom, 10))
	}
	http.ServeContent(w, r, name, row.CreatedAt, file)
}

// AuditTruncatedHeader carries, on an artifact the spool budget cut to its
// head, the size it had before the cut (ADR 26-10-08-698 §6). Absent, the
// artifact is whole. Every relay between the proxy and a reader forwards it.
const AuditTruncatedHeader = "X-Discobox-Audit-Truncated"

func controlQueryOptions(r *http.Request) (audit.QueryOptions, error) {
	query := r.URL.Query()
	since, until, ascending, limit, err := controlWindow(query)
	if err != nil {
		return audit.QueryOptions{}, err
	}
	opts := audit.QueryOptions{
		ClientID:  query.Get("client_id"),
		Host:      query.Get("host"),
		Since:     since,
		Until:     until,
		Ascending: ascending,
		Limit:     limit,
	}
	for param, field := range map[string]*int{"min_status": &opts.MinStatus, "max_status": &opts.MaxStatus} {
		if raw := query.Get(param); raw != "" {
			status, err := strconv.Atoi(raw)
			if err != nil || status < 0 {
				return audit.QueryOptions{}, fmt.Errorf("%s %q is not a status code", param, raw)
			}
			*field = status
		}
	}
	if raw := query.Get("after_id"); raw != "" {
		after, err := auditid.ParseExchange(raw)
		if err != nil {
			return audit.QueryOptions{}, fmt.Errorf("after_id %q: %w", raw, err)
		}
		opts.AfterID = after
	}
	if raw := query.Get("blocked"); raw != "" {
		blocked, err := strconv.ParseBool(raw)
		if err != nil {
			return audit.QueryOptions{}, fmt.Errorf("blocked %q is not true or false", raw)
		}
		opts.Blocked = &blocked
	}
	return opts, nil
}

// controlWindow reads the parameters every audit list shares: the time window
// the read covers, which way it runs, and how many rows it returns.
func controlWindow(query url.Values) (since, until time.Time, ascending bool, limit int, err error) {
	limit, _ = strconv.Atoi(query.Get("limit"))
	for param, field := range map[string]*time.Time{"since": &since, "until": &until} {
		if raw := query.Get(param); raw != "" {
			if *field, err = time.Parse(time.RFC3339Nano, raw); err != nil {
				return time.Time{}, time.Time{}, false, 0, fmt.Errorf("%s %q is not an RFC 3339 time", param, raw)
			}
		}
	}
	switch order := query.Get("order"); order {
	case "", "desc":
	case "asc":
		ascending = true
	default:
		return time.Time{}, time.Time{}, false, 0, fmt.Errorf("order %q is not asc or desc", order)
	}
	return since, until, ascending, limit, nil
}

// controlHTTPArtifact reads /audit/http/{id}, whose artifact is empty and
// which is the row, and /audit/http/{id}/{artifact}, which is what it recorded
// beside it. The id is spelled the way every API above this one spells it.
func controlHTTPArtifact(path string) (auditid.ExchangeID, string, bool) {
	rest := strings.TrimPrefix(path, "/audit/http/")
	idPart, artifact, hasArtifact := strings.Cut(rest, "/")
	if idPart == "" || (hasArtifact && artifact == "") {
		return 0, "", false
	}
	id, err := auditid.ParseExchange(idPart)
	if err != nil {
		return 0, "", false
	}
	return id, artifact, true
}

func writeControlJSON(w http.ResponseWriter, value any, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
