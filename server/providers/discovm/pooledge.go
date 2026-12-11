package discovm

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/vm/pkg/engine"
	"github.com/discobox-ai/vm/pkg/machine"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/wire"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/bundle"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/poolruntime"
)

// A pool machine's listener on a driver whose URLs answer only a credential
// (disco-vm's URLCapabilities.Credential: archil) is reached with one of two
// credentials the server holds, never the guest (ADR 26-11-16-619 §2): its
// own, for its calls to the pool's agent and the control-plane channel, kept
// in memory; and one the pool's sandboxes share, which it mints and places
// beside the bootstrap (bundle.SandboxEdgeCredentialFile) for the agent to
// hand each sandbox with its tunnel endpoint. On such a driver every URL
// lookup mints a token the driver neither keeps nor revokes until it expires,
// so the server asks for each only as one it holds passes half its life
// (serviceEndpoints, ensureSandboxEdge), or as one is found refused (below),
// never on every reconcile; a token is never kept past its machine, since the
// driver's tokens reach one machine and expire.
//
// A token can also stop being taken before it expires: revoked at the
// provider, as the machine's were by hand in #1879. The edge's refusal of the
// server's own, a 401 the agent did not write (workerapimodel.PoolAgentHeader),
// flags it for replacement. A fresh server mint also renews the sandboxes'
// credential if it predates that mint. Separately, the pool agent probes
// the sandboxes' credential and reports refusals for renewal with backoff.

// sandboxEdgeRecord is the credential placed for the pool's sandboxes, as the
// provider's record keeps it: never the token.
type sandboxEdgeRecord struct {
	PlacedAt time.Time `json:"placedAt"`
	Expires  time.Time `json:"expires"`
	// Refusals is how many credentials in a row were placed because the
	// pool's agent reported its edge refusing the one before: zero after a
	// placing for any other reason. It spaces the next such placing
	// (refusalRenewAfter). Absent in a record from before it, which reads
	// as zero.
	Refusals int `json:"refusals,omitempty"`
}

// due is whether the credential is replaced now: past half its life, or
// placed before serverFresh, when the server last minted a credential of its
// own for the machine afresh (serviceEndpoints.freshAt).
func (r sandboxEdgeRecord) due(now, serverFresh time.Time) bool {
	return !now.Before(halfLife(r.PlacedAt, r.Expires)) || r.PlacedAt.Before(serverFresh)
}

// sandboxEdgeRefusalRenewAfter is how long a credential is kept, refused or
// not, when the one before it was not placed over a refusal.
var sandboxEdgeRefusalRenewAfter = time.Minute

// refusalRenewAfter is how long this credential is kept, refused or not:
// sandboxEdgeRefusalRenewAfter, doubled for each refusal in a row that placed
// it, up to half its life. Each placing mints a token the driver neither
// keeps nor revokes until it expires, so an edge that refuses every new one
// too, or a probe that misreads its edge, falls back to the half-life's rate
// rather than minting one a minute.
func (r sandboxEdgeRecord) refusalRenewAfter() time.Duration {
	half := r.Expires.Sub(r.PlacedAt) / 2
	after := sandboxEdgeRefusalRenewAfter
	for range r.Refusals {
		if after >= half {
			break
		}
		after *= 2
	}
	return min(after, half)
}

// refused reports whether the pool's agent, in a status report still fresh,
// says its edge refuses this credential, named by its expiry, and it has been
// kept refusalRenewAfter (ADR 26-12-01-339 §4). A refusal of a credential
// since replaced says nothing of this one.
func (r sandboxEdgeRecord) refused(pool *model.Pool, now time.Time) bool {
	if health := pool.Health(now); health != model.PoolHealthReady && health != model.PoolHealthNotReady {
		return false
	}
	refusal, ok := pool.SandboxEdgeRefusal()
	return ok && refusal.Expires.Equal(r.Expires) && now.Sub(r.PlacedAt) >= r.refusalRenewAfter()
}

func halfLife(from, expires time.Time) time.Time {
	return from.Add(expires.Sub(from) / 2)
}

// ensureSandboxEdge mints the credential the pool's sandboxes reach its
// listener with, a pool URL of its own, and places it. The one
// recorded is renewed at half-life, after the server mints a fresh machine
// credential, on a reported refusal after backoff, or on repair (force).
// The new credential is recorded after placement. A driver whose
// URLs need none places nothing and keeps no record. A renewal that fails
// keeps the pool on the credential it holds while unexpired, and is tried
// again on the next reconcile: a pool that works is never failed over a
// credential it does not need yet, and one whose edge refuses it gains
// nothing by failing, which would only have it repaired.
func (h *poolMachine) ensureSandboxEdge(ctx context.Context, pool *model.Pool, inst engine.Instance, guest machine.Guest, record *poolRuntimeState, force bool) error {
	if !h.engine.Driver.Capabilities().URLs.Credential {
		record.SandboxEdge = nil
		return nil
	}
	now := time.Now()
	current := record.SandboxEdge
	regularRenewal := current != nil && current.due(now, h.endpoints.freshAt(inst.ID))
	refused := current != nil && current.refused(pool, now)
	if current != nil && !regularRenewal && !force && !refused {
		return nil
	}
	// A placing over a refusal counts the refusals in a row, which space
	// the next; a placing for any other reason starts the count again.
	refusals := 0
	if refused && !regularRenewal && !force {
		refusals = current.Refusals + 1
		slog.WarnContext(ctx, "placing a new credential for the pool's sandboxes: its agent reports its edge refusing the one placed", "pool", pool.ID, "placed", current.PlacedAt, "expires", current.Expires, "refusalsInARow", refusals)
	}
	endpoint, err := h.engine.URL(ctx, inst, machine.URLPool)
	if err == nil {
		err = heldCredential(endpoint, now)
	}
	if err == nil {
		err = placeable(endpoint.Credential)
	}
	if err == nil {
		var data []byte
		data, err = json.Marshal(endpoint.Credential) //nolint:gosec // G117: the credential file the pool's agent reads, placed root's alone
		if err == nil {
			err = poolruntime.PlaceBoxFiles(ctx, guest, poolruntime.BoxFile{Path: bundle.SandboxEdgeCredentialFile, Data: data})
		}
	}
	if err != nil {
		if current != nil && now.Before(current.Expires) {
			slog.WarnContext(ctx, "keeping the pool's sandboxes' listener credential until it expires: its renewal failed", "pool", pool.ID, "expires", current.Expires, "error", err)
			return nil
		}
		return fmt.Errorf("place the credential pool %s's sandboxes reach its listener with: %w", pool.ID, notReachable(err))
	}
	record.SandboxEdge = &sandboxEdgeRecord{PlacedAt: now, Expires: endpoint.Credential.Expires, Refusals: refusals}
	return nil
}

// heldCredential refuses an endpoint on a credentialed driver that came
// without a credential a request can carry to its URL, or with one already
// expired. A credential with no header, its token in the URL (disco-vm ADR
// 26-12-04-945), is held as one in a header is (ADR 26-12-10-098 §§1–2).
func heldCredential(endpoint machine.Endpoint, now time.Time) error {
	credential := endpoint.Credential
	switch {
	case credential == nil:
		return errors.New("the driver gave the machine's URL without the credential its URLs answer")
	case !now.Before(credential.Expires):
		return errors.New("the driver's credential has already expired")
	}
	return sandboxconfig.ValidateEdgeCredential(credential.Header, credential.Token, endpoint.URL)
}

// edgeStandIn is the origin the server's callers address a pool machine at
// when its credential is in its URL (ADR 26-12-10-098 §2): the client's
// transport alone puts the URL in, so an error (net/url's names the URL it
// failed on) or a log line names this, never the token. .invalid resolves
// nowhere, so a request that escaped the transport would reach nothing.
const edgeStandIn = "https://pool-machine.invalid"

// placeable refuses a credential the server would place where it is kept:
// in the pool's bootstrap, or for its sandboxes. One in its URL is held in
// memory alone, never placed (ADR 26-12-10-098 §3): a URL that holds a token
// changes with each, so it cannot be the fixed pool URL a bootstrap names and
// its sandboxes tunnel to and are fenced by.
func placeable(credential *machine.Credential) error {
	if credential != nil && credential.Header == "" {
		return errors.New("the driver gives the machine's URL with its credential's token in the URL itself, which discobox holds in memory alone and never places in a pool's bootstrap or for its sandboxes")
	}
	return nil
}

// serviceEndpoints is the server's own view of each pool machine's URLs, by
// the machine's ID at the driver and the URL's scope, on a driver whose URLs
// answer only a credential: each held with the credential it came with, and
// the client that sends it, until half that credential's life has passed, or
// the edge refused it (edgeCredential) at least edgeRefusalRefreshAfter after
// it was asked for. A machine made again under the pool's name is asked anew. Each entry has its
// own lock, so one pool's lookup that the driver is slow to answer holds up
// no other pool's.
type serviceEndpoints struct {
	mu   sync.Mutex
	held map[serviceKey]*heldEndpoint
}

type serviceKey struct {
	instance string
	scope    machine.URLScope
}

type heldEndpoint struct {
	mu       sync.Mutex
	endpoint machine.Endpoint
	asked    time.Time
	// client reaches the endpoint with its credential: one per credential,
	// so every lease of the pool's agent shares its connections.
	client *http.Client
	// refused is the edge refusing client's credential: set by its
	// transport, without mu, which a lookup holds while the driver answers.
	// Each client has its own, so a refusal of one replaced since, answered
	// late, says nothing of the one held now.
	refused *atomic.Bool
	// fresh is when one was last asked for with none held that could be
	// renewed: the first since the process started, or one after a refusal.
	// A half-life renewal leaves it.
	fresh time.Time
	// agentMarks is the machine's agent having been seen to mark its
	// answers (workerapimodel.PoolAgentHeader), on any of the entry's
	// clients: only then is a 401 without the mark surely the edge's, and
	// failed as its refusal. Kept across clients, since the agent is the
	// machine's, not the credential's.
	agentMarks atomic.Bool
}

// edgeRefusalRefreshAfter is how long a credential is kept, refused or not:
// a 401 without the agent's mark can still come from an agent too old to set
// it, never seen to mark one, so a refusal mints at most once a while per
// machine and scope.
var edgeRefusalRefreshAfter = time.Minute

// endpoint is the machine's URL in scope, with the client that reaches it:
// the one held while its credential is in its first half-life, and otherwise
// one asked for anew. A driver whose URLs need no credential is asked every
// time, as its lookup mints nothing and a local driver's URLs move with a
// start; its client is the default.
func (c *serviceEndpoints) endpoint(ctx context.Context, e *engine.Engine, inst engine.Instance, scope machine.URLScope) (machine.Endpoint, *http.Client, error) {
	if !e.Driver.Capabilities().URLs.Credential {
		endpoint, err := e.URL(ctx, inst, scope)
		return endpoint, http.DefaultClient, err
	}
	key := serviceKey{instance: inst.ID, scope: scope}
	c.mu.Lock()
	if c.held == nil {
		c.held = map[serviceKey]*heldEndpoint{}
	}
	held, ok := c.held[key]
	if !ok {
		held = &heldEndpoint{}
		c.held[key] = held
	}
	c.mu.Unlock()

	held.mu.Lock()
	defer held.mu.Unlock()
	now := time.Now()
	refused := held.refused != nil && held.refused.Load() && now.Sub(held.asked) >= edgeRefusalRefreshAfter
	if held.client != nil && !refused && now.Before(halfLife(held.asked, held.endpoint.Credential.Expires)) {
		return held.endpoint, held.client, nil
	}
	if refused {
		slog.WarnContext(ctx, "asking for a new credential for the pool machine's URL: its edge refused the one held", "machine", inst.Name, "scope", scope)
	}
	endpoint, err := e.URL(ctx, inst, scope)
	if err != nil {
		return machine.Endpoint{}, nil, err
	}
	if err := heldCredential(endpoint, now); err != nil {
		return machine.Endpoint{}, nil, fmt.Errorf("machine %s's %s URL: %w", inst.Name, scope, err)
	}
	if held.client != nil {
		// The renewed credential's client replaces it: connections already
		// open on the old one stay until their leases end, and none is kept
		// idle.
		held.client.CloseIdleConnections()
	}
	flag := &atomic.Bool{}
	client, err := edgeHTTPClient(defaultTransport(), endpoint, flag, &held.agentMarks)
	if err != nil {
		return machine.Endpoint{}, nil, fmt.Errorf("machine %s's %s URL: %w", inst.Name, scope, err)
	}
	if held.client == nil || refused {
		held.fresh = now
	}
	if endpoint.Credential.Header == "" {
		// The URL is the secret, and the client holds it: its callers see
		// the stand-in (edgeStandIn).
		endpoint.URL = edgeStandIn
	}
	held.endpoint, held.asked, held.client, held.refused = endpoint, now, client, flag
	return held.endpoint, held.client, nil
}

// freshAt is when the server last minted a credential of its own for the
// machine instanceID afresh, in any scope: its first since the process
// started, or one after the edge refused the one held; zero until its first
// call to the machine asks for one. A half-life renewal is not counted, so
// the sandboxes' credential, which follows it, is not replaced at every
// renewal of the server's.
func (c *serviceEndpoints) freshAt(instanceID string) time.Time {
	c.mu.Lock()
	var held []*heldEndpoint
	for key, h := range c.held {
		if key.instance == instanceID {
			held = append(held, h)
		}
	}
	c.mu.Unlock()
	var newest time.Time
	for _, h := range held {
		h.mu.Lock()
		if h.fresh.After(newest) {
			newest = h.fresh
		}
		h.mu.Unlock()
	}
	return newest
}

// forget drops what is held for a machine that is gone, closing its
// connections.
func (c *serviceEndpoints) forget(instanceID string) {
	c.mu.Lock()
	var gone []*heldEndpoint
	for key, held := range c.held {
		if key.instance == instanceID {
			delete(c.held, key)
			gone = append(gone, held)
		}
	}
	c.mu.Unlock()
	for _, held := range gone {
		held.mu.Lock()
		if held.client != nil {
			held.client.CloseIdleConnections()
		}
		held.mu.Unlock()
	}
}

// edgeHTTPClient is the client the server reaches a pool's agent through an
// edge that answers only a credential: base, over HTTP/1.1 alone, since a
// port credential is checked on HTTP/1.1 and the control-plane channel opens
// with an HTTP/1.1 Upgrade, sending credential on every request (ADR
// 26-11-16-619 §2).
//
// The credential is sent only to the endpoint's own scheme and host: a
// redirect, which the client follows, or any request the transport carries
// elsewhere, goes without it. A credential in the URL (ADR 26-12-10-098 §2)
// is sent by addressing the URL: the client's callers address edgeStandIn,
// and only a request to it is sent to the URL. refused and agentMarks are
// edgeCredential's.
func edgeHTTPClient(base *http.Transport, endpoint machine.Endpoint, refused, agentMarks *atomic.Bool) (*http.Client, error) {
	u, err := url.Parse(endpoint.URL)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return nil, errors.New("the driver gave a URL with no host to send its credential to")
	}
	edge := edgeCredential{scheme: u.Scheme, host: u.Host, credential: *endpoint.Credential, refused: refused, agentMarks: agentMarks}
	if endpoint.Credential.Header == "" {
		standIn, _ := url.Parse(edgeStandIn)
		edge.scheme, edge.host, edge.url = standIn.Scheme, standIn.Host, u
	}
	transport := base.Clone()
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	transport.Protocols = &protocols
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	edge.next = transport
	return &http.Client{Transport: edge}, nil
}

// defaultTransport is the process's default transport, the one every other
// call to a pool's agent uses, or one of its settings where something has
// replaced it with a transport of another kind.
func defaultTransport() *http.Transport {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok {
		return transport
	}
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
}

// edgeCredential sends the edge's credential on every request to scheme and
// host, and on no other: not to another host, and not in the clear to the
// same one. A credential in its URL is sent by sending such a request to url
// in place of scheme and host, which are then the stand-in's. A 401 to one it
// sent the credential on (or, for a credential in its URL, a 403, which a
// signed URL's edge answers too, or its host no longer resolving: disco-vm
// ADR 26-12-04-945 §4) that the pool's agent did
// not write (workerapimodel.PoolAgentHeader) may be the edge refusing it: it
// sets refused, so the next lookup asks for another. Once agentMarks says the
// agent marks its answers, such a 401 surely is the edge's, and the request
// fails with sandbox.ErrPoolEdgeRefused in place of it, so a caller waits it
// out and calls again on a renewed credential, as for an agent that was not
// there; until then it is passed on as it is, since an agent too old to mark
// its answers may have written it, or proxied a sandbox's.
type edgeCredential struct {
	scheme     string
	host       string
	credential machine.Credential
	// url is the endpoint's URL where the credential is in it, and nil
	// where the credential goes in a header.
	url  *url.URL
	next http.RoundTripper
	// refused is set on a 401 without the agent's mark; agentMarks is set
	// on any response with it. Either may be nil.
	refused    *atomic.Bool
	agentMarks *atomic.Bool
}

// CloseIdleConnections closes the transport's idle connections, which
// http.Client.CloseIdleConnections reaches only through this method.
func (c edgeCredential) CloseIdleConnections() {
	if closer, ok := c.next.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (c edgeCredential) RoundTrip(req *http.Request) (*http.Response, error) {
	if !strings.EqualFold(req.URL.Scheme, c.scheme) || !strings.EqualFold(req.URL.Host, c.host) {
		return c.next.RoundTrip(req)
	}
	req = req.Clone(req.Context())
	if c.url != nil {
		req.URL.Scheme = c.url.Scheme
		wire.ToEdgeURL(req, c.url)
	} else {
		req.Header.Set(c.credential.Header, c.credential.Token)
	}
	resp, err := c.next.RoundTrip(req)
	if err != nil && c.url != nil {
		// A signed URL's host no longer resolving is its edge refusing it
		// as surely as a 401 (disco-vm ADR 26-12-04-945 §4): the token was
		// in the name, and a revoked one names no host.
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound && c.refused != nil {
			c.refused.Store(true)
		}
		// net and net/http name the host they dialed, which holds the
		// token: the error names the stand-in instead.
		return resp, wire.HideEdgeURL(err, c.url, c.credential.Token, edgeStandIn)
	}
	if err != nil {
		return resp, err
	}
	if resp.Header.Get(workerapimodel.PoolAgentHeader) != "" {
		if c.agentMarks != nil {
			c.agentMarks.Store(true)
		}
		return resp, nil
	}
	if resp.StatusCode != http.StatusUnauthorized && (c.url == nil || resp.StatusCode != http.StatusForbidden) {
		return resp, nil
	}
	if c.refused != nil {
		c.refused.Store(true)
	}
	if c.agentMarks == nil || !c.agentMarks.Load() {
		return resp, nil
	}
	_ = resp.Body.Close()
	// c.host is the stand-in where the credential is in the URL.
	return nil, fmt.Errorf("%w: %s answered %s", sandbox.ErrPoolEdgeRefused, c.host, resp.Status)
}
