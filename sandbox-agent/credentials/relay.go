// Package credentials serves the agent credentials protocol inside the sandbox
// and relays it to the pool (ADR 0031).
//
// It holds no credential and makes no authorization decision. Its whole job is
// to put a URL in front of the sandbox that speaks the portable protocol, and
// to carry each call to the pool over the sandbox's own mTLS client
// certificate — the same material, and the same bridge.Dialer, the egress
// bridge uses, so the identity a request arrives with is the identity the
// sandbox already has and cannot choose, over whichever transport the pool's
// URL names.
package credentials

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/proxy/bridge"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
)

const (
	// DefaultBridgeConfigPath is the egress bridge config the runtime-config
	// intake renders, which carries both the mTLS keypair and the pool endpoint
	// to dial.
	DefaultBridgeConfigPath = "/etc/discobox/proxy/bridge.json"
)

// ListenAddress is where the protocol is served inside the sandbox: the
// protocol's own well-known loopback address, so the server and every client
// built from the protocol package agree on it without either naming a port.
//
// Loopback-only matters here: sandboxes on a pool share a network, and an
// endpoint that answers for whoever connects must not be reachable from a
// sibling sandbox.
const ListenAddress = agentcreds.DefaultAddress

// Relay implements the protocol by forwarding to the pool. Every method is a
// pass-through: interpreting a request here would be interpreting it on the
// untrusted side of the boundary. The one thing it reads of what it relays is
// whether a request's answer is pending, which it records in its waits for
// the idle policy (ADR 26-12-02-054 §1): it decides nothing on it.
//
// The material it relays with is delivered to the sandbox while it runs — in
// the pool's runtime-config document, and again whenever the pool renews or
// replaces it (ADR 26-10-08-127 §5) — so a relay built once at start would go
// on presenting a certificate the pool has moved past. Each call checks the
// files it was built from and rebuilds when any has changed. The Dialer reads
// the material afresh on every handshake, but the HTTP client keeps
// connections open between calls, each carrying the certificate it was opened
// with; a new client is what makes the next call handshake again.
type Relay struct {
	path  string
	waits *approvalwait.Tracker

	mu     sync.Mutex
	built  materialStamp
	client *poolClient
}

// poolClient is the protocol client and, beside it, the HTTP client and base
// URL it calls the pool with, which RawSecrets uses for the one route that is
// not the protocol's.
type poolClient struct {
	protocol *agentcreds.Client
	http     *http.Client
	baseURL  string
}

var _ agentcreds.Service = (*Relay)(nil)

// New builds a relay from the intake-rendered bridge config at path (or
// DefaultBridgeConfigPath when empty). It records the waits it relays in
// waits, which may be nil.
func New(path string, waits *approvalwait.Tracker) (*Relay, error) {
	if path == "" {
		path = DefaultBridgeConfigPath
	}
	client, stamp, err := load(path)
	if err != nil {
		return nil, err
	}
	return &Relay{path: path, waits: waits, built: stamp, client: client}, nil
}

// materialStamp is the size and modification time of each file a relay was
// built from: the bridge config and the material it names. The intake replaces
// a file by renaming a new one over it, so any change shows here.
type materialStamp [4]struct {
	size    int64
	modTime time.Time
}

func stampOf(paths ...string) materialStamp {
	var out materialStamp
	for i, path := range paths {
		if info, err := os.Stat(path); err == nil {
			out[i].size, out[i].modTime = info.Size(), info.ModTime()
		}
	}
	return out
}

// load builds the protocol client from the bridge config at path, and stamps
// the files it read.
func load(path string) (*poolClient, materialStamp, error) {
	cfg, err := bridge.LoadFile(path)
	if err != nil {
		return nil, materialStamp{}, fmt.Errorf("read proxy material: %w", err)
	}
	if cfg.CredentialsURL == "" {
		return nil, materialStamp{}, fmt.Errorf("%s names no pool credentials endpoint", path)
	}
	stamp := stampOf(path, cfg.MTLSCAPath, cfg.ClientCertPath, cfg.ClientKeyPath)
	pool, err := bridge.NewDialer(cfg.Dial(cfg.CredentialsURL))
	if err != nil {
		return nil, materialStamp{}, fmt.Errorf("pool credentials endpoint: %w", err)
	}
	// No client-wide timeout: the protocol client bounds each call itself.
	httpClient := &http.Client{
		Transport: &http.Transport{
			// Never proxied: this call goes straight to the pool, and the
			// sandbox's HTTP_PROXY points at the egress forwarder, which has no
			// business carrying it.
			Proxy:          nil,
			DialTLSContext: pool.DialTLSContext,
		},
	}
	return &poolClient{
		protocol: agentcreds.NewClient(pool.ServerURL(), agentcreds.WithHTTPClient(httpClient)),
		http:     httpClient,
		baseURL:  pool.ServerURL(),
	}, stamp, nil
}

// current is the client for the material as it is now. A rebuild that fails
// keeps the client that worked, and is tried again on the next call. One
// failure is expected: the intake replaces the certificate and the key one
// after the other, so a call between the two finds a pair that does not match.
func (r *Relay) current() *poolClient {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.path == "" {
		return r.client
	}
	cfg, err := bridge.LoadFile(r.path)
	if err != nil {
		return r.client
	}
	if stampOf(r.path, cfg.MTLSCAPath, cfg.ClientCertPath, cfg.ClientKeyPath) == r.built {
		return r.client
	}
	client, stamp, err := load(r.path)
	if err != nil {
		slog.Warn("reload sandbox credentials material; keeping the previous", "error", err)
		return r.client
	}
	r.client, r.built = client, stamp
	return r.client
}

func (r *Relay) List(ctx context.Context) ([]agentcreds.Credential, error) {
	return r.current().protocol.List(ctx)
}

func (r *Relay) Request(ctx context.Context, body agentcreds.RequestBody) (agentcreds.RequestStatus, error) {
	status, err := r.current().protocol.Request(ctx, body)
	if err == nil {
		r.record(approvalwait.KindRequest, status.RequestID, status.Status)
	}
	return status, err
}

func (r *Relay) RequestStatus(ctx context.Context, requestID string) (agentcreds.RequestStatus, error) {
	status, err := r.current().protocol.RequestStatus(ctx, requestID)
	if err == nil {
		r.record(approvalwait.KindRequest, requestID, status.Status)
	}
	return status, err
}

// record notes a request's answer as it is relayed: pending keeps its wait in
// flight, anything else ends it. A failed call says nothing about the request
// and records nothing.
func (r *Relay) record(kind, requestID, status string) {
	if status == agentcreds.StatusPending {
		r.waits.Pending(kind, requestID, time.Now())
		return
	}
	r.waits.Settled(kind, requestID)
}

func (r *Relay) Environment(ctx context.Context) (map[string]string, error) {
	return r.current().protocol.Environment(ctx)
}

func (r *Relay) Trusts(ctx context.Context) ([]agentcreds.Trust, error) {
	return r.current().protocol.Trusts(ctx)
}

func (r *Relay) RequestTrust(ctx context.Context, body agentcreds.TrustRequestBody) (agentcreds.TrustRequestStatus, error) {
	status, err := r.current().protocol.RequestTrust(ctx, body)
	if err == nil {
		r.record(approvalwait.KindTrust, status.RequestID, status.Status)
	}
	return status, err
}

func (r *Relay) TrustRequestStatus(ctx context.Context, requestID string) (agentcreds.TrustRequestStatus, error) {
	status, err := r.current().protocol.TrustRequestStatus(ctx, requestID)
	if err == nil {
		r.record(approvalwait.KindTrust, requestID, status.Status)
	}
	return status, err
}

func (r *Relay) AuditHTTP(ctx context.Context, query agentcreds.AuditQuery) ([]agentcreds.AuditExchange, error) {
	return r.current().protocol.AuditHTTP(ctx, query)
}

// rawSecretsTimeout bounds one ask for the sandbox's raw secrets.
const rawSecretsTimeout = 15 * time.Second

// RawSecrets asks the pool for every raw secret the sandbox holds now
// (ADR 26-10-27-840 §3), over the same client certificate as the protocol.
// It is the agent's own call and not the protocol's: Serve's handler is the
// protocol's alone, so no process in the sandbox reaches this route through
// the loopback endpoint.
func (r *Relay) RawSecrets(ctx context.Context) (sandboxconfig.RawSecretsResponse, error) {
	client := r.current()
	ctx, cancel := context.WithTimeout(ctx, rawSecretsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(client.baseURL, "/")+sandboxconfig.RawSecretsRoute, nil)
	if err != nil {
		return sandboxconfig.RawSecretsResponse{}, err
	}
	resp, err := client.http.Do(req)
	if err != nil {
		return sandboxconfig.RawSecretsResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return sandboxconfig.RawSecretsResponse{}, fmt.Errorf("pool answered %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out sandboxconfig.RawSecretsResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, rawSecretsMaxBody)).Decode(&out); err != nil {
		return sandboxconfig.RawSecretsResponse{}, fmt.Errorf("parse raw secrets: %w", err)
	}
	return out, nil
}

// rawSecretsMaxBody bounds the answer read.
const rawSecretsMaxBody = 4 << 20

// Serve runs the loopback protocol endpoint until ctx is done.
//
// There is no token on this listener, for the same reason the hook socket has
// none: everything inside the sandbox is equally untrusted, so a secret shared
// between them would authenticate nothing. Authority comes from the client
// certificate one hop out, which no in-sandbox process can forge or borrow
// without already having root in the sandbox — at which point it has the
// listener too.
func Serve(ctx context.Context, logger *slog.Logger, relay *Relay, addr string) error {
	if logger == nil {
		logger = slog.Default()
	}
	if addr == "" {
		addr = ListenAddress
	}
	server := &http.Server{
		Addr:              addr,
		Handler:           agentcreds.NewHandler(relay),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		// Longer than any call the relay makes to the pool, so a slow pool
		// answer reaches the caller as the pool's error rather than as a
		// truncated response.
		WriteTimeout: 2 * time.Minute,
		IdleTimeout:  120 * time.Second,
		BaseContext:  func(net.Listener) context.Context { return ctx },
	}
	go func() {
		<-ctx.Done()
		// WithoutCancel, not Background: the shutdown deadline has to outlive the
		// cancellation that triggered it, while still descending from the caller's
		// context rather than starting a detached one.
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	logger.Info("sandbox credentials endpoint serving", "addr", addr)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
