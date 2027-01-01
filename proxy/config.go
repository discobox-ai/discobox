// Package proxy provides the pool-scoped HTTP/HTTPS and SOCKS proxy
// component used by Discobox sandboxes.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/pooloutbound"

	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/proxy/internal/audit"
)

// Config controls a pool proxy instance.
type Config struct {
	// Outbound is server-resolved routing; nonnil suppresses all environment fallback.
	Outbound *pooloutbound.Resolved

	ListenAddress string
	PublicURL     string
	CertDir       string
	DatabaseDSN   string
	Control       ControlConfig
	Cache         CacheConfig
	Recording     RecordingConfig
	Allowlist     AllowlistConfig
	Passthrough   PassthroughConfig
	Gateways      GatewaysConfig
	Secrets       SecretsConfig
	Usage         UsageConfig
	// SweepGate is set when another proxy may still write this proxy's audit
	// database, spool trees, and response cache directory, as the draining
	// proxy of a pool's handover does. It returns nil once that proxy has
	// exited. It does not depend on Recording or Cache being enabled.
	//
	// Until then this proxy deletes nothing the other may still be writing.
	// The retention sweeper makes no pass, the columns this schema retired are
	// not dropped, and the cache keeps incomplete entries. Afterwards it runs
	// each purge made in the meantime again, since the draining proxy writes a
	// purged client's rows until it exits, and the cache counts what that
	// proxy stored. Nil means this proxy is alone from the start.
	SweepGate func(context.Context) error `json:"-" yaml:"-"`
	// Destinations limits the addresses any client's request is connected
	// to. ApplyConfig replaces it.
	Destinations egress.Destinations
	// PoolHosts are the hosts the pool serves its sandboxes itself — its Git
	// origins and its bundle assets — which the proxy answers by forwarding to
	// the pool rather than sending to the internet. Fixed for the life of the
	// proxy: ApplyConfig leaves them.
	PoolHosts []PoolHostConfig
	// Trusts are the host pins in force, each one client's (ADR 0149). They
	// are runtime policy: ApplyConfig replaces them whole.
	Trusts []HostTrust
	// SSHKnownHostsPath is the file the proxy records SSH remotes' host keys
	// in, on first use, for the sessions it terminates (ADR 26-12-12-398 §5).
	// Empty keeps the record in memory, for the life of the proxy.
	SSHKnownHostsPath string

	// UpstreamProxy forwards this proxy's own egress through another proxy.
	// Empty means direct, and falls back to the standard proxy environment
	// variables (read as pooloutbound's inherit mode). It exists for the
	// nested case: a pool proxy running inside a Discobox sandbox has no route
	// off-box, so it must hand traffic to the sandbox's own forwarder instead
	// of dialing origins itself.
	UpstreamProxy string

	// UpstreamNoProxy exempts destinations from UpstreamProxy, using the same
	// syntax as NO_PROXY. Empty falls back to the NO_PROXY environment
	// variable. Exemptions matter even when an upstream exists: the proxy
	// reaches its own control plane and loopback services directly.
	UpstreamNoProxy string

	// AllowLoopbackDestinations lets a client's request reach this host's own
	// loopback. Never set in a pool: the proxy runs beside services that
	// listen on the pool's loopback for the pool alone, and no sandbox's
	// egress may reach them (ADR 26-10-29-160 §3). Only tests set it, for
	// upstreams they serve on loopback. Startup-only.
	AllowLoopbackDestinations bool
}

// SecretsConfig controls runtime sentinel secret swapping. The real values are
// resolved on demand through an injected resolver; this config carries only the
// non-secret sentinel strings and swap tuning.
type SecretsConfig struct {
	// PositiveTTLSeconds is the ceiling on how long a resolved value is held,
	// regardless of what the resolver says. A resolver may return an earlier
	// expiry and always wins; this bounds the case where it returns none at all
	// — a grant that never expires — so a resolved credential is never cached
	// indefinitely by a process that is not the one authorizing it. Zero sets
	// no ceiling.
	PositiveTTLSeconds     int64
	NegativeTTLSeconds     int64
	RefreshIntervalSeconds int64
	// ResolveRetrySeconds is how long a sentinel that failed to resolve for
	// any reason but a denial is asked about again before the request is
	// refused with a 503, rather than sent with the sentinel in it (ADR
	// 26-10-14-482 §2). Zero is five seconds, which outlasts a control-plane
	// restart.
	ResolveRetrySeconds int64
	Clients             []SecretClient
	// GateHost is a host the proxy never sends to the internet. A request for
	// it is answered by the resolver's Gate: admitted to the upstream behind it
	// only while it carries a live use of the credential that opens it, and
	// refused by the proxy otherwise (ADR 0140 §2). Empty is no gate.
	GateHost string
}

// DefaultSecretPositiveTTLSeconds bounds the positive resolution cache when no
// operator value is set. Five minutes is long enough that a busy sandbox is not
// re-resolving on every request, and short enough that a revocation the
// resolver would report takes effect on a human timescale.
const DefaultSecretPositiveTTLSeconds = 300

// SecretClient binds a client (sandbox) ID to the sentinel strings whose values
// the proxy swaps in that client's requests, and to the sentinels of its raw
// bindings (ADR 26-10-27-840): never swapped, each the handle of a value the
// sandbox holds itself, which the proxy resolves to hand it over and watches
// its requests for.
type SecretClient struct {
	ClientID  string
	Sentinels []string
	// SSHHandles are the handles of the client's SSH identities, each to the
	// binding it is recorded under, which is what an audit row names: the
	// handle never leaves the pool (ADR 26-12-12-398 §4).
	SSHHandles map[string]string
	Raw        []string
	// Generations is the current value generation of each sentinel, as the
	// control plane delivered it: a value the proxy holds of another one was
	// replaced, and is dropped rather than sent (secrets.Config.Generations).
	Generations map[string]string
	// Exchanges is a client whose every swapped request trades the
	// credential for whatever the upstream answers: a pool's own engine
	// calling its driver's service, whose answers can carry a credential the
	// key obtained (a process URL's token). Such a request's response body
	// is never recorded and its header values are redacted, as a body swap's
	// are (ADR 26-11-11-080 §9).
	Exchanges bool
}

// ControlConfig controls the optional control API — audit reads, and the purge
// of one client's audit — which ListenAndServeControl serves when
// ListenAddress is set. A pool's proxy serves it on loopback, with the trust
// key always set beside the listener (pool-agent/proxyagent controlConfig).
type ControlConfig struct {
	ListenAddress  string
	TrustPublicKey string
	ProjectID      string
	PoolID         string
}

// CacheConfig controls disk-backed response caching.
type CacheConfig struct {
	Enabled      bool
	Dir          string
	MaxSizeBytes int64
	Patterns     []string
	ContentAware bool
}

// RecordingConfig controls audit persistence.
//
// The queues are bounded and drop rather than block, so their depth is the
// burst the proxy can absorb before the audit log develops holes. QueueSize
// buffers the HTTP and SOCKS rows shared by the whole proxy, and sizes the
// DNS lookups' own queue alike, and is sized generously. StreamQueueSize is
// per upgraded stream and buffers raw payload chunks, so its depth multiplies
// by both chunk size and concurrent streams.
type RecordingConfig struct {
	Enabled   bool
	QueueSize int
	// MaxHeaderBytes is how many bytes of each header set, the request's and
	// the response's, an HTTP audit row keeps, measured after redaction. A
	// request past it is refused, not sent; a response past it keeps its
	// smallest values and its row is marked truncated. Zero keeps the
	// default.
	MaxHeaderBytes  int
	StreamDir       string
	StreamQueueSize int
	BodyDir         string
	// Retention is how long an audit row and the spool files it names are kept.
	// Zero keeps them forever, which is what an embedder that manages the
	// database itself wants; every Discobox pool sets a window, because it is
	// the only thing that removes rows. Sandbox deletion deliberately does
	// not: the audit trail of a sandbox that has been deleted is the case it
	// exists for.
	Retention time.Duration
	// MaxSpoolBytes and MaxSpoolPercent bound the body and stream spool trees
	// together, by bytes rather than age (ADR 26-10-08-698): the budget is the
	// lesser of an absolute ceiling and a percentage of the filesystem holding
	// them. A zero term drops out, and with both zero the trees are bounded by
	// Retention alone.
	MaxSpoolBytes   int64
	MaxSpoolPercent float64
	// BodyHeadBytes is what a spool file keeps when the budget truncates it.
	BodyHeadBytes int64
	// MaxClientBytes is the most one client's rows may hold of the database
	// (ADR 26-12-21-741): past it the client's requests are refused until older
	// rows expire. Nil is DefaultMaxClientBytes while Retention is set, and no
	// bound without it, since no row would ever expire to make room. Zero is
	// no bound.
	MaxClientBytes *int64
	// UnauditedClients are client IDs whose traffic is not recorded at all:
	// no row and no spool file. A client ID is the identity of the
	// certificate the proxy issued the client, so no other client can pass
	// as one of these. A pool lists its own engine here
	// (pool-agent/proxyagent.EngineClientID): its polls of its driver's
	// service are the pool's own bookkeeping, not a sandbox's traffic.
	UnauditedClients []string
}

// clientBound is the bound MaxClientBytes stands for, zero for none.
func (c RecordingConfig) clientBound() int64 {
	switch {
	case c.MaxClientBytes != nil:
		return *c.MaxClientBytes
	case c.Retention > 0:
		return DefaultMaxClientBytes
	default:
		return 0
	}
}

// UsageConfig is each client's usage routes (ADR 26-12-01-953 §3), keyed by
// client ID (the sandbox ID): which of its requests carry a model provider's
// usage, and in which format. A client absent has none declared, and keeps
// the records it has. Runtime policy: ApplyConfig replaces it whole, and a
// client whose routes changed has its records still in retention read again.
type UsageConfig struct {
	Clients map[string][]modelusage.Route
}

// AllowlistConfig is the destination policy (ADR 26-10-01-032 §6): each
// restricted client's allow list, keyed by client ID (the sandbox ID). A client
// absent from Clients is unrestricted; one present reaches only its entries,
// so an empty list reaches nothing. Entries are egress.ValidateEntry's.
type AllowlistConfig struct {
	Clients map[string][]string
}

// PassthroughConfig is each client's passthrough hosts (ADR 26-10-31-819),
// keyed by client ID (the sandbox ID): an allowed CONNECT to one of them is
// spliced to the origin unread instead of intercepted. A client absent from
// Clients has none. Entries are egress.ValidateEntry's. It never admits a
// host: Allowlist decides that.
type PassthroughConfig struct {
	Clients map[string][]string
}

// GatewaysConfig is each client's gateways (ADR 26-10-16-470), keyed by client
// ID (the sandbox ID): the routes its requests are forwarded by once every
// other policy has judged them as the sandbox sent them. A client absent from
// Clients has none. They are validated where they are written, never here
// (§1): one route this proxy reads differently is skipped
// (gateway.NewTable), where refusing it would stop every other client's policy
// from being applied with it.
type GatewaysConfig struct {
	Clients map[string][]gateway.Route
}

const (
	// DefaultRetention is how long audit rows, recorded bodies, and upgraded
	// stream captures are kept. Two days spans a weekend day plus the working
	// day either side of it, which is the window in which someone actually goes
	// looking at what a sandbox sent.
	DefaultRetention = 48 * time.Hour

	// DefaultMaxSpoolBytes and DefaultMaxSpoolPercent are the spool budget's
	// terms: 5% of the default 100 GiB pool VM data disk is 5 GiB, and the
	// ceiling applies once a Docker pool's host filesystem reaches 2 TB.
	DefaultMaxSpoolBytes   = 100 << 30
	DefaultMaxSpoolPercent = 5
	// DefaultBodyHeadBytes keeps enough of a body to identify it: a status
	// line, a JSON envelope, an archive's first entries.
	DefaultBodyHeadBytes = 64 << 10

	// DefaultMaxClientBytes is the most one client's rows may hold of the
	// audit database.
	DefaultMaxClientBytes = audit.DefaultClientBytes

	// minSweepInterval and maxSweepInterval bound how often a retention pass
	// runs, whatever the window is set to.
	minSweepInterval = time.Minute
	maxSweepInterval = time.Hour
)

// SweepInterval is how often to run a retention pass for a given window.
//
// It is derived rather than configured for the same reason imagereap derives
// its own: the two are useless apart. Half the window bounds how far past the
// retention a row can survive at 1.5x, and the clamps stop a very short window
// becoming a busy loop or a very long one leaving the next pass days away.
func SweepInterval(retention time.Duration) time.Duration {
	interval := retention / 2
	if interval < minSweepInterval {
		return minSweepInterval
	}
	if interval > maxSweepInterval {
		return maxSweepInterval
	}
	return interval
}

// DefaultConfig returns conservative pool proxy defaults.
func DefaultConfig() Config {
	return Config{
		ListenAddress: "127.0.0.1:17080",
		PublicURL:     "https://127.0.0.1:17080",
		CertDir:       "./proxy-certs",
		DatabaseDSN:   "./proxy-audit.db",
		Cache: CacheConfig{
			Dir:          "./proxy-cache",
			MaxSizeBytes: 20 * 1024 * 1024 * 1024,
		},
		Recording: RecordingConfig{
			Enabled:         true,
			QueueSize:       16384,
			MaxHeaderBytes:  audit.DefaultHeaderBytes,
			StreamDir:       "./proxy-streams",
			StreamQueueSize: 1024,
			BodyDir:         "./proxy-bodies",
			Retention:       DefaultRetention,
			MaxSpoolBytes:   DefaultMaxSpoolBytes,
			MaxSpoolPercent: DefaultMaxSpoolPercent,
			BodyHeadBytes:   DefaultBodyHeadBytes,
		},
		Secrets: SecretsConfig{
			PositiveTTLSeconds: DefaultSecretPositiveTTLSeconds,
		},
	}
}

// Validate checks proxy configuration before runtime startup.
func (c Config) Validate() error {
	if strings.TrimSpace(c.ListenAddress) == "" {
		return errors.New("listen address is required")
	}
	if _, _, err := net.SplitHostPort(c.ListenAddress); err != nil {
		return fmt.Errorf("invalid listen address: %w", err)
	}
	if strings.TrimSpace(c.CertDir) == "" {
		return errors.New("cert dir is required")
	}
	if c.Recording.Enabled {
		if strings.TrimSpace(c.DatabaseDSN) == "" {
			return errors.New("database DSN is required when recording is enabled")
		}
		if c.Recording.QueueSize < 0 {
			return errors.New("recording queue size cannot be negative")
		}
		if c.Recording.MaxHeaderBytes < 0 {
			return errors.New("recording max header bytes cannot be negative")
		}
		if c.Recording.StreamQueueSize < 0 {
			return errors.New("recording stream queue size cannot be negative")
		}
		if c.Recording.Retention < 0 {
			return errors.New("recording retention cannot be negative")
		}
		if c.Recording.MaxClientBytes != nil && *c.Recording.MaxClientBytes < 0 {
			return errors.New("recording max client bytes cannot be negative")
		}
		if c.Recording.MaxSpoolBytes < 0 {
			return errors.New("recording max spool bytes cannot be negative")
		}
		if c.Recording.MaxSpoolPercent < 0 || c.Recording.MaxSpoolPercent > 100 {
			return errors.New("recording max spool percent must be within [0, 100]")
		}
		if c.Recording.BodyHeadBytes < 0 {
			return errors.New("recording body head bytes cannot be negative")
		}
		if (c.Recording.MaxSpoolBytes > 0 || c.Recording.MaxSpoolPercent > 0) && c.Recording.BodyHeadBytes == 0 {
			return errors.New("recording body head bytes must be positive when a spool budget is set")
		}
	}
	if strings.TrimSpace(c.Control.ListenAddress) != "" {
		if _, _, err := net.SplitHostPort(c.Control.ListenAddress); err != nil {
			return fmt.Errorf("invalid control listen address: %w", err)
		}
	}
	if c.Cache.Enabled {
		if strings.TrimSpace(c.Cache.Dir) == "" {
			return errors.New("cache dir is required when cache is enabled")
		}
		if c.Cache.MaxSizeBytes <= 0 {
			return errors.New("cache max size must be positive when cache is enabled")
		}
	}
	for _, trust := range c.Trusts {
		if err := trust.Validate(); err != nil {
			return err
		}
	}
	for clientID, allow := range c.Allowlist.Clients {
		if strings.TrimSpace(clientID) == "" {
			return errors.New("allowlist has an empty client ID")
		}
		if err := (egress.Policy{Allow: allow}).Validate(); err != nil {
			return fmt.Errorf("allowlist for client %q: %w", clientID, err)
		}
	}
	for clientID, hosts := range c.Passthrough.Clients {
		if strings.TrimSpace(clientID) == "" {
			return errors.New("passthrough has an empty client ID")
		}
		if err := (egress.Policy{Passthrough: hosts}).Validate(); err != nil {
			return fmt.Errorf("passthrough for client %q: %w", clientID, err)
		}
	}
	for _, client := range c.Secrets.Clients {
		if err := validateSecretClient(client); err != nil {
			return err
		}
	}
	for clientID, routes := range c.Usage.Clients {
		if strings.TrimSpace(clientID) == "" {
			return errors.New("usage routes have an empty client ID")
		}
		for _, route := range routes {
			if _, err := modelusage.Normalize(route); err != nil {
				return fmt.Errorf("usage route for client %q: %w", clientID, err)
			}
		}
	}
	return nil
}

func validateSecretClient(client SecretClient) error {
	if strings.TrimSpace(client.ClientID) == "" {
		return errors.New("secret client ID is required")
	}
	if len(client.Sentinels)+len(client.Raw)+len(client.SSHHandles) == 0 {
		return fmt.Errorf("secret client %q must include at least one sentinel", client.ClientID)
	}
	for _, sentinel := range slices.Concat(client.Sentinels, client.Raw, slices.Collect(maps.Keys(client.SSHHandles))) {
		if strings.TrimSpace(sentinel) == "" {
			return fmt.Errorf("secret client %q has empty sentinel", client.ClientID)
		}
	}
	return nil
}

// ClientMaterial describes the proxy configuration distributed to a sandbox.
type ClientMaterial struct {
	ClientID        string
	ProxyURL        string
	HTTPProxy       string
	HTTPSProxy      string
	AllProxy        string
	NoProxy         string
	MITMCAPath      string
	MTLSCAPath      string
	ClientCertPath  string
	ClientKeyPath   string
	GeneratedAt     time.Time
	ExpiresAt       time.Time
	EnvironmentVars map[string]string
}
