package proxy

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// AuditHTTPExchange is one audited HTTP exchange, as the control API returns it.
type AuditHTTPExchange = audit.HTTPExchange

// AuditHTTPExchangeDetail is one audited HTTP exchange read whole, with the
// model responses a WebSocket connection carried.
type AuditHTTPExchangeDetail = audit.HTTPExchangeDetail

// AuditWebSocketResponse is one model response a WebSocket connection carried.
type AuditWebSocketResponse = audit.WebSocketResponse

// AuditUsageRecord is a model response's tokens on its record.
type AuditUsageRecord = audit.Usage

// AuditStanding is what a client's trail has lost, and where the client stands
// against the bound on its rows; or the pool's totals.
type AuditStanding struct {
	audit.Drops
	audit.BoundStatus
}

// AuditBodyFormatCache is the body format of a response recorded by reference
// to the response cache entry it was served from (ADR 26-10-08-698 §1).
const AuditBodyFormatCache = audit.BodyFormatCache

// The phases of a passthrough tunnel's audit rows (ADR 26-10-31-819 §4).
const (
	AuditTunnelPhaseOpen   = audit.TunnelPhaseOpen
	AuditTunnelPhaseClose  = audit.TunnelPhaseClose
	AuditTunnelPhaseFailed = audit.TunnelPhaseFailed
)

// AuditDNSQuery is one audited DNS query, as the control API returns it.
type AuditDNSQuery = audit.DNSQuery

// AuditDNSQueryOptions narrows a control API DNS audit read; ClientID is not
// set here, as with AuditQuery.
type AuditDNSQueryOptions = audit.DNSQueryOptions

// AuditSOCKSEvent is one audited SOCKS or SSH event, as the control API returns
// it.
type AuditSOCKSEvent = audit.SOCKSConnect

// AuditSOCKSQueryOptions narrows a control API SOCKS audit read; ClientID is not
// set here, as with AuditQuery.
type AuditSOCKSQueryOptions = audit.SOCKSQueryOptions

// AuditQuery narrows a control API audit read. ClientID is not set here: a
// ControlClient takes the sandbox separately and puts it both in the token it
// signs and in the query (see sandboxParams).
type AuditQuery = audit.QueryOptions

// ControlClient reads a proxy's control API. It is the other half of
// ControlHandler, kept in this package so the paths, parameters, token and
// response shape have one owner rather than one on each side of the wire.
//
// It signs its own short-lived token on every call, so it holds the control
// private key — the same custody as whatever holds the proxy's CA keys.
type ControlClient struct {
	baseURL string
	key     ed25519.PrivateKey
	claims  ControlTokenClaims
	http    *http.Client
}

// NewControlClient returns a client for the control API at baseURL. projectID
// and poolID are the claims the proxy's Control config checks when it sets
// them. A nil httpClient uses a default with a response header timeout.
func NewControlClient(baseURL string, key ed25519.PrivateKey, projectID, poolID string, httpClient *http.Client) *ControlClient {
	if httpClient == nil {
		// No overall timeout: an artifact is a body or a stream of unbounded
		// length, and a whole-request timeout would cut one off part way. The
		// header wait is bounded here; everything after is the caller's context.
		httpClient = &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}}
	}
	return &ControlClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		key:     key,
		claims:  ControlTokenClaims{ProjectID: projectID, PoolID: poolID, Scopes: []string{ScopeAuditRead}},
		http:    httpClient,
	}
}

// Standing returns what a sandbox's trail has lost and where the sandbox stands
// against the bound on its rows. An empty sandboxID reads the pool's totals.
func (c *ControlClient) Standing(ctx context.Context, sandboxID string) (AuditStanding, error) {
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return AuditStanding{}, err
	}
	target := c.baseURL + "/audit/dropped"
	if params := sandboxParams(sandboxID); len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return AuditStanding{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return AuditStanding{}, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var standing AuditStanding
	if err := json.NewDecoder(resp.Body).Decode(&standing); err != nil {
		return AuditStanding{}, fmt.Errorf("decode the audit standing: %w", err)
	}
	return standing, nil
}

// ListHTTP returns audited HTTP exchanges, newest first unless the query asks
// for ascending. A non-empty sandboxID scopes the read to that sandbox; an empty
// one is the pool-wide read.
func (c *ControlClient) ListHTTP(ctx context.Context, sandboxID string, query AuditQuery) ([]AuditHTTPExchange, error) {
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return nil, err
	}
	params := sandboxParams(sandboxID)
	if query.Host != "" {
		params.Set("host", query.Host)
	}
	if !query.Since.IsZero() {
		params.Set("since", query.Since.UTC().Format(time.RFC3339Nano))
	}
	if !query.Until.IsZero() {
		params.Set("until", query.Until.UTC().Format(time.RFC3339Nano))
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.Ascending {
		params.Set("order", "asc")
	}
	if query.AfterID > 0 {
		params.Set("after_id", query.AfterID.String())
	}
	if query.MinStatus > 0 {
		params.Set("min_status", strconv.Itoa(query.MinStatus))
	}
	if query.MaxStatus > 0 {
		params.Set("max_status", strconv.Itoa(query.MaxStatus))
	}
	if query.Blocked != nil {
		params.Set("blocked", strconv.FormatBool(*query.Blocked))
	}
	target := c.baseURL + "/audit/http"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var rows []AuditHTTPExchange
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode proxy audit rows: %w", err)
	}
	return rows, nil
}

// ListDNS returns audited DNS queries, newest first unless the query asks for
// ascending. sandboxID scopes the read as it does ListHTTP's.
func (c *ControlClient) ListDNS(ctx context.Context, sandboxID string, query AuditDNSQueryOptions) ([]AuditDNSQuery, error) {
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return nil, err
	}
	params := sandboxParams(sandboxID)
	if query.Name != "" {
		params.Set("name", query.Name)
	}
	if !query.Since.IsZero() {
		params.Set("since", query.Since.UTC().Format(time.RFC3339Nano))
	}
	if !query.Until.IsZero() {
		params.Set("until", query.Until.UTC().Format(time.RFC3339Nano))
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.Ascending {
		params.Set("order", "asc")
	}
	if query.AfterID > 0 {
		params.Set("after_id", query.AfterID.String())
	}
	if query.ID > 0 {
		params.Set("id", query.ID.String())
	}
	target := c.baseURL + "/audit/dns"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var rows []AuditDNSQuery
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode proxy dns audit rows: %w", err)
	}
	return rows, nil
}

// ListSOCKS returns audited SOCKS and SSH events, newest first unless the query
// asks for ascending. sandboxID scopes the read as it does ListHTTP's.
func (c *ControlClient) ListSOCKS(ctx context.Context, sandboxID string, query AuditSOCKSQueryOptions) ([]AuditSOCKSEvent, error) {
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return nil, err
	}
	params := sandboxParams(sandboxID)
	if query.Host != "" {
		params.Set("host", query.Host)
	}
	if !query.Since.IsZero() {
		params.Set("since", query.Since.UTC().Format(time.RFC3339Nano))
	}
	if !query.Until.IsZero() {
		params.Set("until", query.Until.UTC().Format(time.RFC3339Nano))
	}
	if query.Blocked != nil {
		params.Set("blocked", strconv.FormatBool(*query.Blocked))
	}
	if query.Limit > 0 {
		params.Set("limit", strconv.Itoa(query.Limit))
	}
	if query.Ascending {
		params.Set("order", "asc")
	}
	if query.AfterID > 0 {
		params.Set("after_id", query.AfterID.String())
	}
	if query.ID > 0 {
		params.Set("id", query.ID.String())
	}
	target := c.baseURL + "/audit/socks"
	if len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var rows []AuditSOCKSEvent
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		return nil, fmt.Errorf("decode proxy socks audit rows: %w", err)
	}
	return rows, nil
}

// Artifacts an HTTP audit row can have recorded beside it.
const (
	AuditArtifactRequestBody  = "request-body"
	AuditArtifactResponseBody = "response-body"
	AuditArtifactStream       = "stream"
)

// ErrAuditArtifactNotFound is an artifact the proxy has no record of: the row
// does not exist, belongs to another sandbox, or recorded no such body.
var ErrAuditArtifactNotFound = errors.New("audit artifact not found")

// ErrAuditArtifactReclaimed is an artifact its row recorded that is no longer
// held: the spool budget deleted it or it is otherwise gone from disk, or the
// response cache the row references evicted it (ADR 26-10-08-698 §6).
var ErrAuditArtifactReclaimed = errors.New("audit artifact reclaimed")

// AuditArtifact is a recorded body or upgraded stream, still being read.
type AuditArtifact struct {
	Body io.ReadCloser
	// Format is the spool format the proxy recorded it in: a body is raw bytes;
	// a stream is framed.
	Format      string
	ContentType string
	// TruncatedFrom is the size the artifact had before the spool budget cut
	// it to its head, and zero when it is whole.
	TruncatedFrom int64
}

// AuditUsage is one sandbox's model usage as its proxy recorded it (ADR
// 26-12-01-953 §§5–6).
type AuditUsage = audit.ClientUsage

// AuditTaskUsage is the sums of a sandbox's records since a time.
type AuditTaskUsage = audit.TaskUsage

// Usage reads one sandbox's model usage: its totals, and the sums of its
// records at or after taskSince when it is set.
func (c *ControlClient) Usage(ctx context.Context, sandboxID string, taskSince time.Time) (AuditUsage, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return AuditUsage{}, errors.New("a read of model usage names its sandbox")
	}
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return AuditUsage{}, err
	}
	params := sandboxParams(sandboxID)
	if !taskSince.IsZero() {
		params.Set("task_since", taskSince.UTC().Format(time.RFC3339Nano))
	}
	resp, err := c.get(ctx, c.baseURL+"/usage?"+params.Encode(), token)
	if err != nil {
		return AuditUsage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return AuditUsage{}, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var usage AuditUsage
	if err := json.NewDecoder(resp.Body).Decode(&usage); err != nil {
		return AuditUsage{}, fmt.Errorf("decode the model usage of %s: %w", sandboxID, err)
	}
	return usage, nil
}

// GetHTTP reads one audited exchange in full: every field the recorder wrote,
// with the model responses a WebSocket connection carried. A non-empty
// sandboxID scopes the read, so a row belonging to another sandbox reads as
// not found.
func (c *ControlClient) GetHTTP(ctx context.Context, sandboxID string, id auditid.ExchangeID) (*AuditHTTPExchangeDetail, error) {
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return nil, err
	}
	target := fmt.Sprintf("%s/audit/http/%s", c.baseURL, id)
	if params := sandboxParams(sandboxID); len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrAuditArtifactNotFound
	}
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var row AuditHTTPExchangeDetail
	if err := json.NewDecoder(resp.Body).Decode(&row); err != nil {
		return nil, fmt.Errorf("decode audited exchange %d: %w", id, err)
	}
	return &row, nil
}

// OpenHTTPArtifact streams one artifact recorded beside audit row id. A
// non-empty sandboxID scopes the token, so a row belonging to another sandbox
// reads as not found.
func (c *ControlClient) OpenHTTPArtifact(ctx context.Context, sandboxID string, id auditid.ExchangeID, artifact string) (*AuditArtifact, error) {
	switch artifact {
	case AuditArtifactRequestBody, AuditArtifactResponseBody, AuditArtifactStream:
	default:
		return nil, fmt.Errorf("unknown audit artifact %q", artifact)
	}
	claims := c.claims
	claims.SandboxID = sandboxID
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return nil, err
	}
	target := fmt.Sprintf("%s/audit/http/%s/%s", c.baseURL, id, artifact)
	if params := sandboxParams(sandboxID); len(params) > 0 {
		target += "?" + params.Encode()
	}
	resp, err := c.get(ctx, target, token)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, ErrAuditArtifactNotFound
	}
	if resp.StatusCode == http.StatusGone {
		resp.Body.Close()
		return nil, ErrAuditArtifactReclaimed
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("proxy control API answered %d: %s", resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	format := resp.Header.Get("X-Discobox-Body-Format")
	if artifact == AuditArtifactStream {
		format = resp.Header.Get("X-Discobox-Stream-Format")
	}
	truncatedFrom, _ := strconv.ParseInt(resp.Header.Get(AuditTruncatedHeader), 10, 64)
	return &AuditArtifact{Body: resp.Body, Format: format, ContentType: resp.Header.Get("Content-Type"), TruncatedFrom: truncatedFrom}, nil
}

// AuditPurgeResult is what a purge of one client's audit removed.
type AuditPurgeResult = audit.PurgeResult

// PurgeClient removes everything the proxy's audit holds of one sandbox: its
// rows and its recorded bodies and streams (ADR 26-11-14-896 §5). It signs a
// token of its own for it, naming the sandbox and carrying ScopeAuditPurge
// alone: every read keeps signing ScopeAuditRead, so a read can never delete.
// A sandbox with nothing recorded purges to an empty result.
func (c *ControlClient) PurgeClient(ctx context.Context, sandboxID string) (AuditPurgeResult, error) {
	if strings.TrimSpace(sandboxID) == "" {
		return AuditPurgeResult{}, errors.New("a purge of the proxy's audit names its sandbox")
	}
	claims := c.claims
	claims.SandboxID = sandboxID
	claims.Scopes = []string{ScopeAuditPurge}
	token, err := CreateControlToken(c.key, claims)
	if err != nil {
		return AuditPurgeResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.baseURL+controlPurgePath+url.PathEscape(sandboxID), nil)
	if err != nil {
		return AuditPurgeResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return AuditPurgeResult{}, fmt.Errorf("purge the proxy's audit of %s: %w", sandboxID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return AuditPurgeResult{}, fmt.Errorf("purge the proxy's audit of %s: the proxy control API answered %d: %s", sandboxID, resp.StatusCode, strings.TrimSpace(string(detail)))
	}
	var result AuditPurgeResult
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return AuditPurgeResult{}, fmt.Errorf("decode the proxy's purge of %s: %w", sandboxID, err)
	}
	return result, nil
}

// sandboxParams is the query half of a sandbox scope. The token half is what an
// authenticated proxy narrows by, and it rewrites client_id to match; this half
// is what narrows a proxy serving its control API without authentication, which
// would otherwise ignore the token and answer for every sandbox. Sending both
// means the scope holds whichever way the proxy is configured.
func sandboxParams(sandboxID string) url.Values {
	params := url.Values{}
	if sandboxID != "" {
		params.Set("client_id", sandboxID)
	}
	return params
}

func (c *ControlClient) get(ctx context.Context, target, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	return c.http.Do(req)
}
