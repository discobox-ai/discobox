package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	"github.com/discobox-ai/discobox/proxy/internal/audit"
	"github.com/discobox-ai/discobox/proxy/internal/cache"
	"github.com/discobox-ai/discobox/proxy/internal/filter"
	"github.com/discobox-ai/discobox/proxy/internal/secrets"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// Server is the mTLS pool proxy server.
type Server struct {
	ctx         context.Context
	cfg         Config
	certs       *CertificateBundle
	audit       *audit.Recorder
	cache       *cache.Cache
	filter      *filter.Filter
	http        *httpProxy
	socks       *socksProxy
	controlAuth *controlAuthenticator

	// connMu guards listener and conns, the closing of closed, and every
	// wg.Add that Close waits on: each happens under it after a check of
	// closed, so a Close racing a starting ListenAndServe or an Accept
	// either sees what it started, or stops it from starting at all.
	connMu   sync.Mutex
	listener net.Listener
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
	closed   chan struct{}
	// draining is closed once Drain begins: the listener closing then is
	// not a failure to serve.
	draining chan struct{}
	// sweepStop ends the retention sweeper and the cache's wait for the end
	// of a handover. A drain stops both before it waits on the connections wg
	// also counts.
	sweepStop chan struct{}
	sweepOnce sync.Once
}

// NewServer creates a pool-scoped proxy server. A nil resolver disables
// sentinel secret swapping; the resolver is a stable dependency preserved across
// ApplyConfig reloads.
func NewServer(ctx context.Context, cfg Config, certs *CertificateBundle, resolver SecretResolver) (*Server, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cfg = normalizeConfig(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if certs == nil {
		var err error
		certs, err = LoadCertificateBundle(cfg.CertDir)
		if err != nil {
			return nil, err
		}
	}
	recorder, err := audit.Open(ctx, cfg.DatabaseDSN, cfg.Recording.QueueSize, cfg.Recording.Enabled)
	if err != nil {
		return nil, fmt.Errorf("audit: %w", err)
	}
	// A proxy that writes the database alone drops what its schema retired
	// before it serves; one with a SweepGate waits for the other to exit
	// (startRetentionSweeper).
	if cfg.SweepGate == nil {
		if err := recorder.DropRetiredColumns(ctx); err != nil {
			_ = recorder.Close()
			return nil, fmt.Errorf("audit: %w", err)
		}
	} else {
		// The other proxy writes what a purge here removes until it exits,
		// so each purge is run again then (startRetentionSweeper).
		recorder.BeginHandover()
	}
	recorder.ConfigureStreamSpool(cfg.Recording.StreamDir, cfg.Recording.StreamQueueSize)
	recorder.ConfigureBodySpool(cfg.Recording.BodyDir)
	recorder.ConfigureHeaderLimit(cfg.Recording.MaxHeaderBytes)
	recorder.ConfigureUnaudited(cfg.Recording.UnauditedClients)
	recorder.ConfigureRetention(cfg.Recording.Retention)
	recorder.ConfigureBound(cfg.Recording.clientBound())
	recorder.ConfigureSpoolBudget(audit.SpoolBudget{
		MaxBytes:   cfg.Recording.MaxSpoolBytes,
		MaxPercent: cfg.Recording.MaxSpoolPercent,
		HeadBytes:  cfg.Recording.BodyHeadBytes,
	})
	recorder.SetUsageRoutes(cfg.Usage.Clients)
	c, err := cache.New(cache.Config{
		Enabled:      cfg.Cache.Enabled,
		Dir:          cfg.Cache.Dir,
		MaxSizeBytes: cfg.Cache.MaxSizeBytes,
		Patterns:     cfg.Cache.Patterns,
		ContentAware: cfg.Cache.ContentAware,
		// The other proxy stores entries until it exits, so the directory is
		// read again then (startCacheHandover).
		Handover: cfg.SweepGate != nil,
	})
	if err != nil {
		return nil, fmt.Errorf("cache: %w", err)
	}
	controlAuth, err := newControlAuthenticator(cfg.Control)
	if err != nil {
		return nil, fmt.Errorf("control auth: %w", err)
	}
	flt := buildFilter(cfg)
	var swapper *secrets.Swapper
	if resolver != nil {
		swapper = secrets.New(resolver, swapperConfig(cfg))
		// A client's raw secrets never reach its trail (ADR 26-10-27-840).
		recorder.SetRedactor(func(clientID string) audit.Redactor {
			if set := swapper.Raw(clientID); set != nil {
				return set
			}
			return nil
		})
	}
	s := &Server{
		ctx:         ctx,
		cfg:         cfg,
		certs:       certs,
		audit:       recorder,
		cache:       c,
		filter:      flt,
		controlAuth: controlAuth,
		conns:       map[net.Conn]struct{}{},
		closed:      make(chan struct{}),
		draining:    make(chan struct{}),
		sweepStop:   make(chan struct{}),
	}
	s.http = newHTTPProxy(certs, s.filter, buildGatewayTables(cfg.Gateways), resolver, swapper, c, recorder)
	s.http.destinations.allowLoopback = cfg.AllowLoopbackDestinations
	s.http.destinations.rule.Store(&cfg.Destinations)
	if s.http.poolHosts, err = newPoolHosts(cfg.PoolHosts); err != nil {
		return nil, err
	}
	var upstream, httpsUpstream *url.URL
	var noProxy string
	if cfg.Outbound != nil {
		if err := pooloutbound.ValidateEndpoint(cfg.Outbound.HTTP); err != nil {
			return nil, err
		}
		if err := pooloutbound.ValidateEndpoint(cfg.Outbound.HTTPS); err != nil {
			return nil, err
		}
		if cfg.Outbound.HTTP != "" {
			upstream, _ = url.Parse(cfg.Outbound.HTTP)
		}
		if cfg.Outbound.HTTPS != "" {
			httpsUpstream, _ = url.Parse(cfg.Outbound.HTTPS)
		}
		noProxy = cfg.Outbound.NoProxy
	} else if cfg.UpstreamProxy == "" {
		inherited, resolveErr := pooloutbound.Resolve(pooloutbound.Intent{Mode: "inherit"}, os.LookupEnv)
		if resolveErr != nil {
			return nil, resolveErr
		}
		// Standalone consumes the host route itself rather than delivering
		// the logical endpoint into a backend's container or guest.
		inherited, resolveErr = inherited.ResolveLocalForwarder()
		if resolveErr != nil {
			return nil, resolveErr
		}
		if inherited.HTTP != "" {
			upstream, _ = url.Parse(inherited.HTTP)
		}
		if inherited.HTTPS != "" {
			httpsUpstream, _ = url.Parse(inherited.HTTPS)
		}
		noProxy = inherited.NoProxy
		if cfg.UpstreamNoProxy != "" {
			noProxy = cfg.UpstreamNoProxy
		}
	} else {
		upstream, err = upstreamProxyURL(cfg)
		if err != nil {
			return nil, err
		}
		httpsUpstream = upstream
		noProxy = upstreamNoProxy(cfg)
	}
	applyUpstreamProxy(s.http, upstream, httpsUpstream, noProxy)
	// After the upstream is applied: a pinned transport is a clone of the
	// proxy's own, and must leave the way it does.
	trusts, err := buildTrustTable(cfg.Trusts, s.http.proxy.Tr, nil)
	if err != nil {
		return nil, err
	}
	s.http.setTrusts(trusts)
	s.http.h2c = cleartextHTTP2Transport(s.http.proxy.Tr)
	known, err := newSSHKnownHosts(cfg.SSHKnownHostsPath)
	if err != nil {
		return nil, err
	}
	terminator, err := newSSHTerminator(certs.SSHCA, known, sshSwapperKeys{swapper: swapper}, recorder)
	if err != nil {
		return nil, err
	}
	s.socks = newSOCKSProxy(s.filter, recorder, s.http.dialSOCKS, terminator, certs.SOCKSCredentialKey)
	return s, nil
}

func normalizeConfig(cfg Config) Config {
	if cfg.Recording.Enabled && cfg.Recording.StreamDir == "" {
		if cfg.DatabaseDSN != "" {
			cfg.Recording.StreamDir = filepath.Join(filepath.Dir(cfg.DatabaseDSN), "proxy-streams")
		} else {
			cfg.Recording.StreamDir = DefaultConfig().Recording.StreamDir
		}
	}
	if cfg.Recording.Enabled && cfg.Recording.BodyDir == "" {
		if cfg.DatabaseDSN != "" {
			cfg.Recording.BodyDir = filepath.Join(filepath.Dir(cfg.DatabaseDSN), "proxy-bodies")
		} else {
			cfg.Recording.BodyDir = DefaultConfig().Recording.BodyDir
		}
	}
	return cfg
}

// ApplyConfig hot-swaps runtime policy from cfg. Listener, certificate, cache,
// and database settings are startup-only and are intentionally ignored here.
// The sentinel set and swap tuning are installed in the running swapper rather
// than a new one, so a resolved value survives the apply unless its sentinel
// left its client's set.
func (s *Server) ApplyConfig(cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	flt := buildFilter(cfg)
	gateways := buildGatewayTables(cfg.Gateways)
	trusts, err := buildTrustTable(cfg.Trusts, s.http.proxy.Tr, s.http.trustTable())
	if err != nil {
		return err
	}
	s.filter = flt
	s.cfg.Allowlist = cfg.Allowlist
	s.cfg.Passthrough = cfg.Passthrough
	s.cfg.Gateways = cfg.Gateways
	s.cfg.Secrets = cfg.Secrets
	s.cfg.Trusts = cfg.Trusts
	s.cfg.Usage = cfg.Usage
	s.cfg.Destinations = cfg.Destinations
	destinations := cfg.Destinations
	// The rule's pointer changes only with the rule: connections are tied to
	// the one they were made under.
	before := s.http.destinations.rule.Load()
	changed := before == nil || !reflect.DeepEqual(*before, destinations)
	if changed {
		s.http.destinations.rule.Store(&destinations)
	}
	s.audit.SetUsageRoutes(cfg.Usage.Clients)
	s.http.setPolicy(flt, gateways)
	s.http.swapper.Reconfigure(swapperConfig(cfg))
	s.http.setTrusts(trusts)
	s.socks.setFilter(flt)
	// A connection made before the pool was held to public addresses is not
	// used again.
	if destinations.PublicOnly && changed {
		s.http.closeConnectionsMadeUnderOldRule()
	}
	return nil
}

func buildFilter(cfg Config) *filter.Filter {
	return filter.New(filter.Config{Clients: cfg.Allowlist.Clients, Passthrough: cfg.Passthrough.Clients})
}

func swapperConfig(cfg Config) secrets.Config {
	sentinels := make(map[string][]string, len(cfg.Secrets.Clients))
	raw := make(map[string][]string, len(cfg.Secrets.Clients))
	ssh := make(map[string]map[string]string, len(cfg.Secrets.Clients))
	generations := make(map[string]map[string]string, len(cfg.Secrets.Clients))
	exchanges := map[string]bool{}
	for _, client := range cfg.Secrets.Clients {
		sentinels[client.ClientID] = client.Sentinels
		ssh[client.ClientID] = client.SSHHandles
		if client.Exchanges {
			exchanges[client.ClientID] = true
		}
		if len(client.Raw) > 0 {
			raw[client.ClientID] = client.Raw
		}
		if len(client.Generations) > 0 {
			generations[client.ClientID] = client.Generations
		}
	}
	return secrets.Config{
		Sentinels:       sentinels,
		SSHHandles:      ssh,
		Raw:             raw,
		Generations:     generations,
		Exchanges:       exchanges,
		PositiveTTL:     time.Duration(cfg.Secrets.PositiveTTLSeconds) * time.Second,
		NegativeTTL:     time.Duration(cfg.Secrets.NegativeTTLSeconds) * time.Second,
		RefreshInterval: time.Duration(cfg.Secrets.RefreshIntervalSeconds) * time.Second,
		ResolveRetry:    time.Duration(cfg.Secrets.ResolveRetrySeconds) * time.Second,
		GateHost:        cfg.Secrets.GateHost,
	}
}

// ListenAndServe binds the configured address and serves the mTLS proxy on
// it (Serve).
func (s *Server) ListenAndServe() error {
	var listenConfig net.ListenConfig
	tcp, err := listenConfig.Listen(s.ctx, "tcp", s.cfg.ListenAddress)
	if err != nil {
		return err
	}
	return s.Serve(tcp)
}

// Serve serves the mTLS proxy on tcp, a listener bound for it: by
// ListenAndServe, or a socket systemd holds for a pool, which the proxy
// taking over from this one serves too (ADR 26-11-26-536 §4). On a server
// already closed it returns nil without serving, and once a drain has closed
// the listener it returns nil.
func (s *Server) Serve(tcp net.Listener) error {
	listener := tls.NewListener(tcp, &tls.Config{
		Certificates: []tls.Certificate{s.certs.ServerCert},
		ClientCAs:    s.certs.ClientCAPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS12,
	})
	s.connMu.Lock()
	select {
	case <-s.closed:
		s.connMu.Unlock()
		_ = listener.Close()
		return nil
	case <-s.draining:
		s.connMu.Unlock()
		_ = listener.Close()
		return nil
	default:
	}
	s.listener = listener
	s.startRetentionSweeper()
	s.startCacheHandover()
	// The accept loop counts in wg until it returns, so a connection it
	// accepted just before a drain closed the listener is admitted while Drain
	// and Close still wait on wg, never after their Wait began at zero.
	s.wg.Add(1)
	defer s.wg.Done()
	s.connMu.Unlock()
	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-s.closed:
				return nil
			case <-s.draining:
				return nil
			default:
				return err
			}
		}
		if !s.admit(conn) {
			_ = conn.Close()
			return nil
		}
		go s.serveConn(conn)
	}
}

// admit tracks an accepted connection for Close to close and wait on, unless
// the server has closed.
func (s *Server) admit(conn net.Conn) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	select {
	case <-s.closed:
		return false
	default:
	}
	s.conns[conn] = struct{}{}
	s.wg.Add(1)
	return true
}

// startRetentionSweeper runs the audit retention pass on an interval derived
// from the configured window, beginning with one immediate pass so a proxy that
// was down longer than the window reclaims on start rather than an interval
// later. The spool budget pass runs beside it on the same tick, and also
// whenever spool writes take the trees over their budget (ADR 26-10-08-698).
// Both run on this one goroutine, so they never race over the same file.
//
// It is driven from the configuration rather than by the pool agent so that the
// bound travels with the recorder: anything that records is swept, and there is
// no deployment in which the two can be wired apart.
//
// The caller holds connMu, so Close either waits for the sweeper or stops it
// from starting.
//
// With a SweepGate, its first pass waits on it, and so do dropping the
// columns this schema retired, which it does first, and starting the usage
// extractor (ADR 26-12-01-953 §2): a proxy still draining beside this one
// writes the same database and trees (ADR 26-11-26-536 §3).
// Once it opens, or at once without one, the purges made while the other
// proxy wrote are run again (finishHandover), and those that fail again on
// each later pass.
func (s *Server) startRetentionSweeper() {
	retention := s.cfg.Recording.Retention
	budgeted := s.audit.SpoolBudget().Enabled()
	if !s.cfg.Recording.Enabled {
		return
	}
	sweeps := retention > 0 || budgeted
	interval := maxSweepInterval
	if retention > 0 {
		interval = SweepInterval(retention)
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		// Everything the sweeper runs stops when the proxy closes or drains,
		// a pass under way included, between its batches or by interrupting
		// one: a draining proxy's pass would hold the write lock against the
		// proxy taking over, and keep this one from exiting (#2314). The
		// proxy taking over sweeps the same database and trees.
		ctx, stop := s.untilDrained()
		defer stop()
		if gate := s.cfg.SweepGate; gate != nil {
			if err := gate(ctx); err != nil {
				// A gate ended by a close or a drain is not an error.
				if ctx.Err() == nil {
					_, span := proxyTracer().Start(ctx, "proxy.audit.sweep.gate")
					recordSpanError(span, err)
					span.End()
				}
				return
			}
			s.retireColumns(ctx)
		}
		handedOver := s.finishHandover(ctx)
		// The usage extractor passes over the same records and trees, so it
		// starts behind the same gate, and after the handover's purges are
		// run again, so its first pass finds none of what they removed. One
		// that failed does not hold it back: a purge takes the client's usage
		// rows too, so what it counts meanwhile goes when that purge is
		// tried again.
		s.audit.StartUsage()
		if !sweeps {
			s.reclaimAudit(ctx)
			return
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		var lastBudgetPass time.Time
		reclaimed := false
		for ctx.Err() == nil {
			// A purge whose run again failed is tried again each pass.
			if !handedOver {
				handedOver = s.finishHandover(ctx)
			}
			if retention > 0 {
				s.sweepAudit(ctx, retention)
			}
			if budgeted {
				s.enforceSpoolBudget(ctx)
				lastBudgetPass = time.Now()
			}
			// Freed pages go back after each age sweep, and once where there
			// is none. It follows the budget pass, which frees disk that a
			// first conversion needs.
			if retention > 0 || !reclaimed {
				s.reclaimAudit(ctx)
				reclaimed = true
			}
			select {
			case <-ctx.Done():
				return
			case <-s.audit.OverBudget():
				// A long upload keeps the total over the budget while it is
				// written, and its tail cannot be cut until it closes, so
				// every write would wake a pass that walks both trees. Passes
				// woken this way are spaced out instead.
				if wait := budgetPassSpacing - time.Since(lastBudgetPass); wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-ctx.Done():
						timer.Stop()
						return
					case <-timer.C:
					}
				}
				s.enforceSpoolBudget(ctx)
				lastBudgetPass = time.Now()
				continue
			case <-ticker.C:
			}
		}
	}()
}

// untilDrained returns a context that ends when the proxy closes or drains.
func (s *Server) untilDrained() (context.Context, context.CancelFunc) {
	ctx, stop := context.WithCancel(contextOrBackground(s.ctx))
	go func() {
		select {
		case <-s.closed:
		case <-s.sweepStop:
		case <-ctx.Done():
		}
		stop()
	}()
	return ctx, stop
}

// startCacheHandover has the response cache read its directory again once the
// SweepGate opens. The proxy draining beside this one has then exited, and the
// cache counts what that proxy stored. It is separate from the retention
// sweeper because the sweeper does not run when recording is off.
//
// The caller holds connMu, as for startRetentionSweeper.
func (s *Server) startCacheHandover() {
	gate := s.cfg.SweepGate
	if gate == nil || !s.cfg.Cache.Enabled {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx, stop := s.untilDrained()
		defer stop()
		err := gate(ctx)
		if ctx.Err() != nil {
			// The proxy that takes over from this one reads the directory.
			return
		}
		_, span := proxyTracer().Start(ctx, "proxy.cache.handover")
		defer span.End()
		if err == nil {
			err = s.cache.FinishHandover()
		}
		span.SetAttributes(attribute.Int64("proxy.cache.size", s.cache.Stats().CurrentSize))
		recordSpanError(span, err)
	}()
}

// handshakeTimeout bounds a client's mTLS handshake with the proxy.
const handshakeTimeout = 10 * time.Second

// budgetPassSpacing is the least time between budget passes woken by spool
// writes. It bounds how far past the budget a burst of writes can take the
// trees before a pass reclaims them.
const budgetPassSpacing = 10 * time.Second

// sweepAudit runs one retention pass and reports it on a span, where the rest of
// the proxy's background work — cache stores, audit writes — already reports.
// The one thing this package logs is a failed reclaim (reclaimAudit).
func (s *Server) sweepAudit(ctx context.Context, retention time.Duration) {
	ctx, span := proxyTracer().Start(ctx, "proxy.audit.retention.sweep")
	defer span.End()
	result, err := s.audit.Sweep(ctx, time.Now().UTC().Add(-retention))
	span.SetAttributes(
		attribute.Int64("proxy.audit.retention.http_rows", result.HTTPRows),
		attribute.Int64("proxy.audit.retention.socks_rows", result.SOCKSRows),
		attribute.Int64("proxy.audit.retention.dns_rows", result.DNSRows),
		attribute.Int64("proxy.audit.retention.files", result.Files),
		attribute.Int64("proxy.audit.retention.bytes", result.Bytes),
	)
	recordSpanError(span, err)
}

// reclaimAudit gives the audit database's file back its free pages, and
// reports it on a span, as sweepAudit does. A failure is logged too, beside the
// line that says a conversion began (gormdb's Pools.Reclaim). The next call
// frees pages again, but only the next proxy tries a failed conversion again.
// One a drain or a close stopped is no failure.
func (s *Server) reclaimAudit(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	spanCtx, span := proxyTracer().Start(ctx, "proxy.audit.reclaim")
	defer span.End()
	if err := s.audit.Reclaim(spanCtx); err != nil && ctx.Err() == nil {
		recordSpanError(span, err)
		log.Printf("proxy: give back the audit database's free pages: %v", err)
	}
}

// retireColumns drops the audit columns this schema retired, and reports it
// on a span.
func (s *Server) retireColumns(ctx context.Context) {
	ctx, span := proxyTracer().Start(ctx, "proxy.audit.retire_columns")
	defer span.End()
	recordSpanError(span, s.audit.DropRetiredColumns(ctx))
}

// finishHandover runs again each purge made while another proxy wrote the
// audit, once none does, and any an earlier run of this proxy recorded and
// never ran again, and reports it on a span, as sweepAudit does. It reports
// whether every one of them succeeded.
func (s *Server) finishHandover(ctx context.Context) bool {
	ctx, span := proxyTracer().Start(ctx, "proxy.audit.handover.purge")
	defer span.End()
	repurged, err := s.audit.FinishHandover(ctx)
	span.SetAttributes(attribute.Int("proxy.audit.handover.repurged", repurged))
	recordSpanError(span, err)
	return err == nil
}

// enforceSpoolBudget runs one spool budget pass and reports it on a span, as
// sweepAudit does.
func (s *Server) enforceSpoolBudget(ctx context.Context) {
	ctx, span := proxyTracer().Start(ctx, "proxy.audit.budget.enforce")
	defer span.End()
	result, err := s.audit.EnforceBudget(ctx)
	span.SetAttributes(
		attribute.Int64("proxy.audit.budget.limit", result.Limit),
		attribute.Int64("proxy.audit.budget.bytes", result.Bytes),
		attribute.Int64("proxy.audit.budget.remaining", result.Remaining),
		attribute.Int64("proxy.audit.budget.truncated", result.Truncated),
		attribute.Int64("proxy.audit.budget.deleted", result.Deleted),
	)
	recordSpanError(span, err)
}

// DNSAuditEvent is one DNS query to record in the proxy's audit trail.
type DNSAuditEvent = audit.DNSEvent

// AuditAdmission is the room reserved for a lookup's audit row (AdmitDNS).
type AuditAdmission = audit.Admission

// AdmitDNS reserves room for a lookup's audit row before the lookup is sent
// upstream. It reports false when the row would not fit the share of its
// sandbox's audit limit that lookups have: the lookup must be refused, not sent.
// The caller sets the admission on the event it records and releases it after.
func (s *Server) AdmitDNS(event DNSAuditEvent) (*AuditAdmission, bool) {
	return s.audit.AdmitDNS(event)
}

// RecordDNS audits a DNS query answered in this process on the proxy's behalf:
// the pool's sandbox DNS runs beside the proxy and shares its trail, its
// client identity and its retention (ADR 0148). It never blocks; under burst
// the event is dropped and counted in /audit/dropped as dnsDropped.
func (s *Server) RecordDNS(event DNSAuditEvent) {
	s.audit.RecordDNS(event)
}

// RawSecret is one value a client holds of a raw binding (ADR 26-10-27-840),
// as it is handed over: the binding's sentinel, which names it, the value,
// and when it lapses, zero when it does not.
type RawSecret = secrets.RawValue

// RawSecrets is every raw value clientID holds now, each asked for again once
// its refresh is due; one the resolver denies is left out. It is what the
// sandbox is handed, from the values this proxy already watches its requests
// for, and is never written anywhere.
func (s *Server) RawSecrets(ctx context.Context, clientID string) []RawSecret {
	if s == nil || s.http == nil {
		return nil
	}
	return s.http.swapper.RawValues(ctx, clientID)
}

// ClientHTTPAudit reads one client's audited HTTP exchanges in this process,
// for a caller that has already established who the client is: the pool's
// credentials endpoint, from the certificate a sandbox reached it over
// (ADR 26-10-02-678). It never reads the pool-wide trail, so an empty client
// is an error rather than every client's rows; that read is the control API's,
// behind its token.
func (s *Server) ClientHTTPAudit(ctx context.Context, clientID string, query AuditQuery) ([]AuditHTTPExchange, error) {
	if clientID == "" {
		return nil, errors.New("an audit read for a client names the client")
	}
	query.ClientID = clientID
	return s.audit.ListHTTP(ctx, query)
}

// ClientSOCKSAudit reads the authenticated client's SOCKS and SSH audit.
func (s *Server) ClientSOCKSAudit(ctx context.Context, clientID string, query AuditSOCKSQueryOptions) ([]audit.SOCKSConnect, error) {
	if clientID == "" {
		return nil, errors.New("an audit read for a client names the client")
	}
	query.ClientID = clientID
	return s.audit.ListSOCKS(ctx, query)
}

// StopAccepting closes the proxy's listener: the connections it accepted are
// still served, and Serve returns nil. Under a handover the listener is a
// socket systemd holds, which the proxy taking over accepts from (ADR
// 26-11-26-536 §4). Before it closes, a plain connection stops being kept
// alive and an idle one is closed, so by the time Serve returns, a client's
// next request opens a connection the proxy taking over accepts.
func (s *Server) StopAccepting() {
	if s.http != nil {
		s.http.drain()
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	select {
	case <-s.draining:
	default:
		close(s.draining)
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
}

// Drain stops accepting, and serves the connections the proxy holds to their
// end, until ctx ends, which is when it returns ctx's error; it returns nil
// once they have all ended (ADR 26-11-26-536 §3): a plain HTTP connection
// closes once its current response is sent, while a CONNECT tunnel, a MITM'd
// one included, and an upgraded stream run until they end. The retention
// sweeper stops at once, a pass under way included: the proxy taking over
// sweeps the same database and trees. The cache's wait for the end of an
// earlier handover stops too. The caller closes the proxy afterwards (Close),
// which cuts what is left and flushes the audit.
func (s *Server) Drain(ctx context.Context) error {
	s.StopAccepting()
	s.sweepOnce.Do(func() { close(s.sweepStop) })
	// The usage extractor too: the proxy taking over reads the same records.
	s.audit.StopUsage()
	served := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(served)
	}()
	select {
	case <-served:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the proxy and flushes queued audit events, for at most the
// recorder's flush bound; its error counts any it gave up writing.
func (s *Server) Close() error {
	s.connMu.Lock()
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	if s.listener != nil {
		_ = s.listener.Close()
	}
	for conn := range s.conns {
		_ = conn.Close()
	}
	s.connMu.Unlock()
	// Every connection's serving goroutine, then every exchange still to be
	// recorded when its body stream finishes, before the recorder closes;
	// the two share one 30s bound.
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		if s.http != nil {
			select {
			case <-s.http.recording.wait():
			case <-timeout.C:
			}
		}
	case <-timeout.C:
	}
	if s.http != nil {
		s.http.reports.close()
	}
	return s.audit.Close()
}

// Addr returns the listener address after Serve starts.
func (s *Server) Addr() net.Addr {
	if s == nil {
		return nil
	}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *Server) serveConn(conn net.Conn) {
	ctx, span := proxyTracer().Start(s.ctx, "proxy.connection", trace.WithSpanKind(trace.SpanKindServer))
	defer span.End()
	defer s.wg.Done()
	defer func() {
		s.connMu.Lock()
		_, stillTracked := s.conns[conn]
		if stillTracked {
			delete(s.conns, conn)
		}
		s.connMu.Unlock()
		if stillTracked {
			_ = conn.Close()
		}
	}()
	if tlsConn, ok := conn.(*tls.Conn); ok {
		// Bounded, since a connection holds descriptors here before any
		// certificate names it: through a pool's tunnel listener that is
		// anyone who reaches the edge (ADR 26-10-23-719).
		_ = tlsConn.SetDeadline(time.Now().Add(handshakeTimeout))
		if err := tlsConn.HandshakeContext(s.ctx); err != nil {
			recordSpanError(span, err)
			return
		}
		_ = tlsConn.SetDeadline(time.Time{})
	}
	client := clientIdentityFromConn(conn)
	span.SetAttributes(clientAttrs(client)...)
	proto, peeked, err := detect(conn)
	if err != nil {
		recordSpanError(span, err)
		return
	}
	span.SetAttributes(attribute.String("proxy.protocol", proto.String()))
	switch proto {
	case protocolHTTP:
		s.http.serveConn(ctx, peeked, client)
	case protocolSOCKS5:
		if err := s.socks.serveConn(ctx, peeked, client); err != nil {
			recordSpanError(span, err)
		}
	}
}
