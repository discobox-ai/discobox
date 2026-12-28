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
	"path"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentcreds"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/proxy/bridge"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
	"github.com/discobox-ai/discobox/sandbox-agent/rawsecrets"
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
// untrusted side of the boundary. It records pending approvals for the idle
// policy (ADR 26-12-02-054 §1) and checks whether a credential the pool reports
// delivered has reached the processes this sandbox starts (Box). The delivery
// check can hold a grant back as delivering (ADR 26-12-04-514 §2).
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
	box   Box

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

// Box is what this sandbox delivers to the processes it starts: its secret
// environment, each variable to the sentinel in it, and the raw secrets it
// holds. The relay reads it to tell a credential the pool has delivered from
// one this sandbox can use (ADR 26-12-04-514 §2).
type Box struct {
	SecretEnv func() map[string]string
	Raw       *rawsecrets.Holder
}

// What a credential the pool has delivered still waits on in this sandbox, as
// the sandbox is told it.
const (
	awaitingRawFetch = "this discobox has not fetched the value from its pool yet; it asks within seconds of being told it holds it"
	awaitingBoxEnv   = "this discobox does not hand the variable to the processes it starts yet; it is delivered within seconds of the pool taking up the grant"
)

// awaiting says what credential still waits on before a process this sandbox
// starts can use it, or nothing once it can. poolEnv is the pool's
// environment read, asked for only when needed. A delegation delivers
// nothing here, so waits on nothing.
func (b Box) awaiting(credential agentcreds.Credential, poolEnv func() map[string]string) string {
	if credential.Purpose == agentcreds.PurposeDelegate || credential.EnvVar == "" {
		return ""
	}
	if credential.Raw != "" {
		if !b.Raw.Holds(credential.EnvVar, credential.Raw) {
			return awaitingRawFetch
		}
		return ""
	}
	var env map[string]string
	if b.SecretEnv != nil {
		env = b.SecretEnv()
	}
	held, ok := env[credential.EnvVar]
	if !ok {
		return awaitingBoxEnv
	}
	// The pool publishes the variable's sentinel ahead of delivering it
	// here: one that differs is a sentinel this sandbox has not been sent.
	if published, ok := poolEnv()[credential.EnvVar]; ok && published != held {
		return awaitingBoxEnv
	}
	return ""
}

// New builds a relay from the intake-rendered bridge config at path (or
// DefaultBridgeConfigPath when empty). It checks delivery using box and
// records approval waits in waits, which may be nil.
func New(path string, box Box, waits *approvalwait.Tracker) (*Relay, error) {
	if path == "" {
		path = DefaultBridgeConfigPath
	}
	client, stamp, err := load(path)
	if err != nil {
		return nil, err
	}
	return &Relay{path: path, box: box, waits: waits, built: stamp, client: client}, nil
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

func (r *Relay) List(ctx context.Context, query agentcreds.ListQuery) ([]agentcreds.Credential, error) {
	client := r.current()
	credentials, err := client.protocol.List(ctx, query)
	if err != nil {
		return nil, err
	}
	poolEnv := poolEnvironment(ctx, client)
	for i := range credentials {
		if credentials[i].Delivery != "" {
			continue
		}
		if awaiting := r.box.awaiting(credentials[i], poolEnv); awaiting != "" {
			credentials[i].Undelivered(awaiting)
		}
	}
	return credentials, nil
}

// poolEnvironment is the pool's environment read, asked for once, the first
// time it is needed. One that fails reads as naming nothing: it can then hold
// nothing back, which the pool's own check of its proxy still does.
func poolEnvironment(ctx context.Context, client *poolClient) func() map[string]string {
	var env map[string]string
	var asked bool
	return func() map[string]string {
		if !asked {
			asked = true
			env, _ = client.protocol.Environment(ctx)
		}
		return env
	}
}

func (r *Relay) Request(ctx context.Context, body agentcreds.RequestBody) (agentcreds.RequestStatus, error) {
	status, err := r.current().protocol.Request(ctx, body)
	if err == nil {
		r.record(approvalwait.KindRequest, status.RequestID, status.Status)
	}
	return status, err
}

func (r *Relay) RequestStatus(ctx context.Context, requestID string) (agentcreds.RequestStatus, error) {
	client := r.current()
	status, err := client.protocol.RequestStatus(ctx, requestID)
	if err != nil {
		return status, err
	}
	r.record(approvalwait.KindRequest, requestID, status.Status)
	if status.Use == nil || status.Use.Status != agentcreds.StatusGranted || status.Use.Credential == nil {
		return status, err
	}
	if awaiting := r.box.awaiting(*status.Use.Credential, poolEnvironment(ctx, client)); awaiting != "" {
		status.Undelivered(status.Use, awaiting)
	}
	return status, nil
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

// Environment is the pool's, less each raw secret's file this sandbox does
// not hold yet: its path would name a file that is not there.
func (r *Relay) Environment(ctx context.Context) (map[string]string, error) {
	env, err := r.current().protocol.Environment(ctx)
	if err != nil {
		return nil, err
	}
	for name, value := range env {
		if value == sandboxconfig.RawSecretPath(name) && !r.box.Raw.Holds(name, sandboxconfig.RawDeliveryFile) {
			delete(env, name)
		}
		if rawName := path.Base(value); name == agentcreds.RawFileVar(rawName) &&
			value == sandboxconfig.RawSecretPath(rawName) && !r.box.Raw.Holds(rawName, sandboxconfig.RawDeliveryEnv) {
			delete(env, name)
		}
	}
	return env, nil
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

func (r *Relay) AuditSOCKS(ctx context.Context, query agentcreds.AuditQuery) ([]agentcreds.AuditSOCKSEvent, error) {
	return r.current().protocol.AuditSOCKS(ctx, query)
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
