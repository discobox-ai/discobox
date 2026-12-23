// Package intake is the sandbox's side of the runtime-config document
// (sandboxconfig.RuntimeConfig, ADR 0126 §3): the one channel through which
// the pool tells a running sandbox what it is to be.
//
// The document is the dynamic half of what the sandbox is; the static half is
// the bootstrap, sandbox.json, which this package never writes
// (ADR 26-10-08-127 §1). Applying a document writes the local files the
// agent's readers already watch — the secrets file, the proxy material and the
// bridge configs rendered from it, and the source-readiness marker. A reader
// that serves a file from memory is told to read it again before readiness is
// published (Config.ReloadSecrets), since its watch would be too late for what
// is waiting on the marker. What it carries for
// the agent itself, the idle timeout, the caller applies from Applied.
//
// A delivery is all or nothing. Every file is rendered and staged beside its
// target before any target changes, the targets are then replaced in order,
// and a replacement that fails puts back what every earlier one replaced. The
// units that read what changed are started before readiness is published, so
// the gate never opens over a hop that is not up. The document is kept, so a
// restart applies it again without waiting on the pool.
package intake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxpath"
	"github.com/discobox-ai/discobox/proxy/bridge"
)

// Layout is where a document's files land.
type Layout struct {
	// ConfigDir holds the readiness marker, beside sandbox.json.
	ConfigDir string
	// ProxyDir holds the proxy material and the bridge configs that name it.
	ProxyDir string
	// AgentTLSDir holds the keypair the agent serves its API over TLS with
	// (sandboxconfig.AgentTLS), which the pool placed and a document renews.
	AgentTLSDir string
	// SecretsPath is the resolved-secrets file secretswatch watches.
	SecretsPath string
	// SecretMetadataPath is the per-variable secret metadata file beside it
	// (sandboxconfig.SecretMetadataFile), which secretswatch reads with it.
	SecretMetadataPath string
	SSHDir             string
	// StatePath is where the last applied document is kept. It holds the
	// sandbox's client key, so it is the agent's alone (0600).
	StatePath string
	// Paths is this sandbox's platform's path rules, which a document's
	// source targets are judged by. The zero value judges POSIX paths.
	Paths sandboxpath.Paths
}

// DefaultLayout is the paths the sandbox's readers use. The state file sits
// beside the agent's database on /var/lib/discobox, a data volume, so it
// survives the restarts that empty /run.
func DefaultLayout() Layout {
	//nolint:gosec // G101: file paths, not credentials.
	return Layout{
		ConfigDir:          sandboxconfig.SandboxConfigDir,
		ProxyDir:           filepath.Join(sandboxconfig.SandboxConfigDir, "proxy"),
		AgentTLSDir:        filepath.Join(sandboxconfig.SandboxConfigDir, sandboxconfig.AgentTLSDirName),
		SecretsPath:        "/run/discobox/secrets/secrets.json",
		SecretMetadataPath: sandboxconfig.SecretMetadataFile,
		SSHDir:             sandboxconfig.SSHDir,
		StatePath:          "/var/lib/discobox/runtime-config.json",
		// The agent runs inside the sandbox, so its own platform is the
		// sandbox's.
		Paths: sandboxpath.For(platform.Current()),
	}
}

// ErrInvalid wraps a document that fails validation.
var ErrInvalid = errors.New("invalid runtime config")

// ErrConflict is a document that differs from the one already applied under
// the same revision.
var ErrConflict = errors.New("a different runtime config was already applied at this revision")

// Owner is the sandbox a kept document was applied for, as sandbox.json names
// it.
type Owner struct {
	ProjectID string `json:"projectId"`
	SandboxID string `json:"sandboxId"`
	PoolID    string `json:"poolId"`
}

// keptDocument is the state file: the document, and whose it is.
//
// The owner is there because the file travels. /var/lib/discobox is a data
// volume an export carries, so a sandbox brought up again elsewhere starts
// with the document its old pool sent — and that document's revision would
// then outrank everything its new pool sends, whose revisions owe nothing to
// the old pool's. A document is restored only into the sandbox and pool it was
// applied for.
type keptDocument struct {
	Owner    Owner                       `json:"owner"`
	Document sandboxconfig.RuntimeConfig `json:"document"`
}

// Activator starts what reads the files a delivery changed, named by their
// paths. It is called after they are in place and before readiness is
// published, and an error is a reader that is not up: the delivery then
// publishes no readiness and is not applied, and the paths are handed to the
// activator again with the next delivery — the pool's convergence redelivers
// the same document — until it succeeds.
type Activator func(ctx context.Context, changed []string) error

// ErrActivation is a delivery whose files are in place but whose readers could
// not all be started; it is neither applied nor ready yet.
var ErrActivation = errors.New("the units that read the runtime config did not all start")

// Config is what an intake applies documents for.
type Config struct {
	Layout Layout
	// Owner is the sandbox the documents are for.
	Owner Owner
	// Pool is where the sandbox's pool serves it, from the bootstrap. The
	// bridges are rendered from it; nil renders none.
	Pool *sandboxconfig.PoolEndpoints
	// Activate is called with the files a delivery changed; nil starts nothing.
	Activate Activator
	// ReloadSecrets reads the secrets and metadata files into whatever serves
	// them from memory. It is called once they are replaced and before
	// readiness is published, so nothing waiting on the gate reads the ones
	// before them; nil is nothing that holds them.
	ReloadSecrets func()
	// Sources are the bootstrap's sources, whose SSH aliases and the host
	// keys the client knows for them are written with the SSH files (ADR
	// 26-12-12-398 §3). The bootstrap is static, so they are given once.
	Sources []sandboxconfig.Source
	// User is the box's user, who alone reads the sandbox's SOCKS credential
	// (ADR 26-12-12-398 §5). Nil leaves it the agent's, as an agent that runs
	// as the box's user does.
	User *FileOwner
}

// FileOwner is a file's owning user and group.
type FileOwner struct {
	UID, GID int
}

// Intake applies runtime-config documents and remembers the last one.
type Intake struct {
	layout   Layout
	owner    Owner
	pool     *sandboxconfig.PoolEndpoints
	activate Activator
	reload   func()
	sources  []sandboxconfig.Source
	user     *FileOwner

	// mu serializes deliveries, which hold it while they write files and start
	// units. Readers do not take it: applied is read on every status poll, which
	// must not wait out a delivery restarting units.
	mu      sync.Mutex
	applied atomic.Pointer[sandboxconfig.RuntimeConfig]
	// pending is the files whose readers an earlier delivery could not start,
	// handed to the activator again with the next one. Guarded by mu.
	pending []string
	// first is closed once a document is applied, restored or delivered
	// (WaitApplied).
	first     chan struct{}
	firstOnce sync.Once
}

// Open returns the intake for cfg.Owner's sandbox, and applies the document it
// last kept, if that was the owner's, so the files a restart lost (/run is a
// tmpfs) are back before anything reads them. The intake is usable even when
// that fails — the error says why nothing was restored, and the pool's next
// delivery repairs it. A document kept for another sandbox or pool is not
// restored and orders nothing; the first delivery replaces it.
func Open(ctx context.Context, cfg Config) (*Intake, error) {
	in := &Intake{layout: cfg.Layout, owner: cfg.Owner, pool: cfg.Pool, activate: cfg.Activate, reload: cfg.ReloadSecrets, sources: cfg.Sources, user: cfg.User, first: make(chan struct{})}
	layout, owner := cfg.Layout, cfg.Owner
	data, err := os.ReadFile(layout.StatePath)
	if errors.Is(err, fs.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return in, fmt.Errorf("read kept runtime config: %w", err)
	}
	var file keptDocument
	if err := json.Unmarshal(data, &file); err != nil {
		return in, fmt.Errorf("decode kept runtime config %s: %w", layout.StatePath, err)
	}
	if file.Owner != owner {
		return in, fmt.Errorf("kept runtime config %s was applied for %+v, not this sandbox (%+v); not restored", layout.StatePath, file.Owner, owner)
	}
	kept := file.Document
	// The kept document carries no private key (see plan); each is the one
	// already where its readers read it, its only copy on disk.
	if kept.Proxy != nil && kept.Proxy.ClientKey == "" {
		key, err := os.ReadFile(filepath.Join(layout.ProxyDir, clientKeyFile))
		if err != nil {
			return in, fmt.Errorf("read the client key the kept runtime config names: %w", err)
		}
		kept.Proxy.ClientKey = string(key)
	}
	if kept.Proxy != nil && kept.Proxy.SSHCA != "" && kept.Proxy.SOCKSCredential == "" {
		credential, err := os.ReadFile(filepath.Join(layout.ProxyDir, sandboxconfig.SOCKSCredentialName))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return in, fmt.Errorf("read the SOCKS credential the kept runtime config names: %w", err)
		}
		kept.Proxy.SOCKSCredential = string(credential)
	}
	if kept.Agent.TLS != nil && kept.Agent.TLS.Key == "" {
		key, err := os.ReadFile(filepath.Join(layout.AgentTLSDir, sandboxconfig.AgentTLSKeyName))
		if err != nil {
			return in, fmt.Errorf("read the agent's TLS key the kept runtime config names: %w", err)
		}
		kept.Agent.TLS.Key = string(key)
	}
	if err := kept.Validate(layout.Paths); err != nil {
		return in, fmt.Errorf("kept runtime config %s: %w", layout.StatePath, err)
	}
	// The state file already holds this document; only its files are put back.
	if err := in.commit(ctx, kept, false); err != nil {
		return in, fmt.Errorf("restore runtime config revision %d: %w", kept.Revision, err)
	}
	in.store(&kept)
	return in, nil
}

// store holds doc as the one applied.
func (in *Intake) store(doc *sandboxconfig.RuntimeConfig) {
	in.applied.Store(doc)
	in.firstOnce.Do(func() { close(in.first) })
}

// WaitApplied returns once a document is applied — the one kept from before
// a restart, or the pool's first delivery — and so once the bridge to the
// pool that document's material feeds is up: what fetching the box's
// bundles waits on (ADR 26-10-16-423 §7). It returns the document then
// held, or ctx's error.
func (in *Intake) WaitApplied(ctx context.Context) (sandboxconfig.RuntimeConfig, error) {
	select {
	case <-in.first:
	case <-ctx.Done():
		// One already applied answers whatever ctx says.
		if doc, ok := in.Applied(); ok {
			return doc, nil
		}
		return sandboxconfig.RuntimeConfig{}, ctx.Err()
	}
	doc, _ := in.Applied()
	return doc, nil
}

// Applied returns the last document applied, and false when there is none.
func (in *Intake) Applied() (sandboxconfig.RuntimeConfig, bool) {
	held := in.applied.Load()
	if held == nil {
		return sandboxconfig.RuntimeConfig{}, false
	}
	return *held, true
}

// Revision is the revision applied, zero when none has been.
func (in *Intake) Revision() int64 {
	held := in.applied.Load()
	if held == nil {
		return 0
	}
	return held.Revision
}

// Apply converges the sandbox on doc and returns the document it now holds.
//
// A revision older than the one applied is ignored and the held document
// returned, so a delayed delivery cannot roll the sandbox back. The same
// revision is a retry when the document matches, and ErrConflict when it does
// not. A document that fails validation, or whose files cannot all be written,
// changes nothing.
func (in *Intake) Apply(ctx context.Context, doc sandboxconfig.RuntimeConfig) (sandboxconfig.RuntimeConfig, error) {
	in.mu.Lock()
	defer in.mu.Unlock()
	// Ordering comes first: only a document newer than the held one can
	// change anything, so only that one is worth validating. An out-of-date
	// delivery is ignored whatever it says, and anything but the held
	// document under the held revision is a conflict, malformed or not.
	if held := in.applied.Load(); held != nil {
		switch {
		case doc.Revision < held.Revision:
			return *held, nil
		case doc.Revision == held.Revision && doc.SameDocument(*held):
			return *held, nil
		case doc.Revision == held.Revision:
			return sandboxconfig.RuntimeConfig{}, fmt.Errorf("%w (revision %d)", ErrConflict, doc.Revision)
		}
	}
	if err := doc.Validate(in.layout.Paths); err != nil {
		return sandboxconfig.RuntimeConfig{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := in.commit(ctx, doc, true); err != nil {
		return sandboxconfig.RuntimeConfig{}, err
	}
	in.store(&doc)
	return doc, nil
}

// commit writes doc's files, and the state file when keep is set, as one
// change, then has the secrets re-read and starts what reads the files that
// changed, then publishes readiness when doc grants it.
func (in *Intake) commit(ctx context.Context, doc sandboxconfig.RuntimeConfig, keep bool) error {
	body, tail, err := in.plan(doc, keep)
	if err != nil {
		return err
	}
	activate := func(done []op) error {
		if in.reload != nil {
			in.reload()
		}
		if in.activate == nil {
			return nil
		}
		changed := unionPaths(changedPaths(done), in.pending)
		if len(changed) == 0 {
			return nil
		}
		if err := in.activate(ctx, changed); err != nil {
			in.pending = changed
			return fmt.Errorf("%w: %w", ErrActivation, err)
		}
		in.pending = nil
		return nil
	}
	return run(append(body, tail...), len(tail), activate)
}

// plan renders every file doc implies, in the order they are to be replaced:
// the body, which the units the activator starts read, and the tail, which says
// the delivery took — the kept state file, then the readiness marker when doc
// grants it. The tail goes in only once the activator has started what reads
// the body, so a delivery whose readers did not come up is neither kept nor
// ready, and an agent that restarts before the pool redelivers restores the
// document before it rather than one it never finished applying.
//
// The readiness marker brackets the rest. It is removed before anything else
// changes, whatever the document says — a marker left up from the previous
// document while this one's files go in would be a gate open over files from
// two documents. A document that grants readiness writes it again after
// everything else is in place, the state file included, since a failed rename
// there rolls the rest back, and after the units reading the new files have
// been started, so that a waiter never runs ahead of the hop it needs. The
// state file comes after every file it describes, so a kept document is never
// newer than they are.
func (in *Intake) plan(doc sandboxconfig.RuntimeConfig, keep bool) ([]op, []op, error) {
	ready := filepath.Join(in.layout.ConfigDir, sandboxconfig.SourcesReadyFileName)
	var ops []op
	ops = append(ops, op{path: ready, remove: true})
	proxyOps, err := proxyFiles(in.layout.ProxyDir, in.pool, doc.Proxy, in.user)
	if err != nil {
		return nil, nil, err
	}
	ops = append(ops, proxyOps...)
	ops = append(ops, agentTLSFiles(in.layout.AgentTLSDir, doc.Agent.TLS)...)
	secrets, err := secretsFile(in.layout.SecretsPath, doc.SecretEnv)
	if err != nil {
		return nil, nil, err
	}
	metadata, err := secretMetadataFile(in.layout.SecretMetadataPath, doc.SecretMetadata)
	if err != nil {
		return nil, nil, err
	}
	// The metadata before secrets.json, whose change is what secretswatch
	// wakes on, so a reader woken by a new sentinel finds its metadata in place.
	ops = append(ops, metadata, secrets)
	if in.layout.SSHDir != "" {
		ssh, err := sshFiles(in.layout.SSHDir, doc, in.sources)
		if err != nil {
			return nil, nil, err
		}
		ops = append(ops, ssh...)
	}
	var tail []op
	if keep {
		// /var/lib/discobox is a data volume, which an export carries, so the
		// kept document leaves the private keys out: client.key and
		// socks-credential in the proxy directory and the agent's TLS key stay
		// the one copy each, and a restore reads them from there.
		state, err := json.MarshalIndent(keptDocument{Owner: in.owner, Document: doc.WithoutPrivateKeys()}, "", "  ")
		if err != nil {
			return nil, nil, err
		}
		tail = append(tail, op{path: in.layout.StatePath, data: state, mode: 0o600})
	}
	if doc.SourcesDelivered() {
		//nolint:gosec // a public runtime signal read by the sandbox, like sandbox.json beside it.
		tail = append(tail, op{path: ready, data: []byte{}, mode: 0o644})
	}
	return ops, tail, nil
}

// unionPaths is a and b without repeats, sorted.
func unionPaths(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, path := range append(append([]string{}, a...), b...) {
		if !seen[path] {
			seen[path] = true
			out = append(out, path)
		}
	}
	sort.Strings(out)
	return out
}

// changedPaths are the targets of done whose contents a replacement changed,
// sorted. The readiness marker is not among them: nothing is started for it.
// Contents alone decide it — what a unit reads is the bytes — and a file's
// mode is not comparable everywhere anyway: Windows reports 0666 or 0444
// whatever was asked for.
func changedPaths(done []op) []string {
	var out []string
	for _, o := range done {
		if filepath.Base(o.path) == sandboxconfig.SourcesReadyFileName {
			continue
		}
		switch {
		case o.remove && o.prior != nil:
		case !o.remove && (o.prior == nil || !bytes.Equal(o.held, o.data)):
		default:
			continue
		}
		out = append(out, o.path)
	}
	sort.Strings(out)
	return out
}

// secretsFile is the resolved-secrets file: env name to sentinel, readable by
// the agent alone. An empty map is written rather than the file removed, so a
// sandbox whose last secret was unbound reads "none" rather than "not yet".
func secretsFile(path string, env map[string]string) (op, error) {
	if env == nil {
		env = map[string]string{}
	}
	data, err := json.Marshal(env)
	if err != nil {
		return op{}, err
	}
	return op{path: path, data: data, mode: 0o600, dirMode: 0o700}, nil
}

// secretMetadataFile is the per-variable secret metadata (ADR 26-12-03-730),
// root's alone like the secrets file beside it. A document without any writes
// an empty map, so metadata of a binding that went does not outlive it.
func secretMetadataFile(path string, metadata map[string]sandboxconfig.SecretMetadata) (op, error) {
	if metadata == nil {
		metadata = map[string]sandboxconfig.SecretMetadata{}
	}
	data, err := json.Marshal(metadata)
	if err != nil {
		return op{}, err
	}
	return op{path: path, data: data, mode: 0o600, dirMode: 0o700}, nil
}

// Proxy material file names, the ones the sandbox's units and readers name.
const (
	mtlsCAFile             = "mtls-ca.crt"
	mitmCAFile             = "mitm-ca.crt"
	clientCertFile         = "client.crt"
	clientKeyFile          = "client.key"
	egressBridgeFile       = "bridge.json"
	nestedDockerBridgeFile = "bridge-docker.json"
	buildKitBridgeFile     = "bridge-buildkit.json"
	// registryNamespaceFile held the unguessable registry namespace a pool
	// before ADR 26-10-29-160 minted. Nothing delivers it now — a sandbox's
	// namespace is its ID — and it is named only so an older sandbox's is
	// removed.
	registryNamespaceFile = "registry-namespace"
)

// proxyFileNames is every file the proxy directory may hold, so that what a
// document leaves out is removed rather than left over from an older one.
var proxyFileNames = []string{
	mtlsCAFile, mitmCAFile, clientCertFile, clientKeyFile, sandboxconfig.SOCKSCredentialName, bridge.EdgeFile,
	egressBridgeFile, nestedDockerBridgeFile, buildKitBridgeFile, registryNamespaceFile,
}

// proxyFiles renders the proxy material into dir, and each bridge config from
// its three parts: where the pool serves it (pool, from the bootstrap), where
// this sandbox listens for it (sandboxconfig's constants), and the credential
// the document delivers, named by where this sandbox keeps it. A bridge exists
// only where all three do; the nested-Docker one names no listener, which the
// sandbox discovers when its dockerd makes one (ADR 26-10-08-127 §4).
func proxyFiles(dir string, pool *sandboxconfig.PoolEndpoints, proxy *sandboxconfig.RuntimeProxy, user *FileOwner) ([]op, error) {
	files := map[string]op{}
	if proxy != nil {
		//nolint:gosec // CA certificates and the client certificate are public.
		files[mtlsCAFile] = op{data: []byte(proxy.MTLSCA), mode: 0o644}
		//nolint:gosec // as above.
		files[mitmCAFile] = op{data: []byte(proxy.MITMCA), mode: 0o644}
		//nolint:gosec // as above.
		files[clientCertFile] = op{data: []byte(proxy.ClientCert), mode: 0o644}
		files[clientKeyFile] = op{data: []byte(proxy.ClientKey), mode: 0o600}
		// The SOCKS credential is the box's user's alone, for its
		// discobox-ssh-proxy to present (ADR 26-12-12-398 §5): a build step
		// or a nested container, which reach the pool as the box does, hold
		// nothing to prove themselves with. Kept here rather than in /run, a
		// tmpfs, so it has, like client.key, one copy on disk that a restart
		// keeps.
		if proxy.SOCKSCredential != "" {
			files[sandboxconfig.SOCKSCredentialName] = op{data: []byte(proxy.SOCKSCredential), mode: 0o600, owner: user}
		}
		// Through an edge, every bridge's tunnel reads the edge file at each
		// tunnel it opens: the address it dials and the credential it sends
		// (ADR 26-11-16-619 §§2–3). An edge's renewal restarts nothing.
		edgePath := ""
		if proxy.Edge != nil && pool != nil && strings.HasPrefix(pool.Proxy, "wss://") {
			data, err := json.MarshalIndent(bridge.Edge{Address: proxy.Edge.Address, Header: proxy.Edge.Header, Token: proxy.Edge.Token}, "", "  ")
			if err != nil {
				return nil, err
			}
			files[bridge.EdgeFile] = op{data: data, mode: 0o600}
			edgePath = filepath.Join(dir, bridge.EdgeFile)
		}
		if pool != nil && pool.Proxy != "" {
			egress := bridge.File{
				ListenAddress:  sandboxconfig.SandboxEgressListenAddress,
				UpstreamURL:    pool.Proxy,
				CredentialsURL: pool.Credentials,
			}
			// discobox-ssh-proxy presents the SOCKS credential only on this
			// socket, which the box's user alone reaches (ADR 26-12-12-398
			// §5); a box with no such user has no personality to serve.
			if user != nil {
				egress.SSHSocket = &bridge.Socket{Path: sandboxconfig.SSHEgressSocket, UID: user.UID, GID: user.GID}
			}
			if pool.DNS != "" {
				egress.DNSServer = pool.DNS
				egress.DNSSystemResolver = pool.DNSSystemResolver
				egress.DNSListenAddress = sandboxconfig.SandboxDNSListenAddress
			}
			bridges := map[string]bridge.File{
				egressBridgeFile:       egress,
				nestedDockerBridgeFile: {UpstreamURL: pool.Proxy},
			}
			if pool.BuildKit != "" {
				bridges[buildKitBridgeFile] = bridge.File{
					ListenAddress: sandboxconfig.SandboxBuildKitListenAddress,
					UpstreamURL:   pool.BuildKit,
				}
			}
			for name, bridge := range bridges {
				bridge.ServerName = pool.ServerName
				bridge.Address = pool.Address
				bridge.EdgePath = edgePath
				bridge.MTLSCAPath = filepath.Join(dir, mtlsCAFile)
				bridge.ClientCertPath = filepath.Join(dir, clientCertFile)
				bridge.ClientKeyPath = filepath.Join(dir, clientKeyFile)
				data, err := json.MarshalIndent(bridge, "", "  ")
				if err != nil {
					return nil, err
				}
				files[name] = op{data: data, mode: 0o600}
			}
		}
	}
	ops := make([]op, 0, len(proxyFileNames))
	for _, name := range proxyFileNames {
		file, ok := files[name]
		if !ok {
			file = op{remove: true}
		}
		file.path = filepath.Join(dir, name)
		ops = append(ops, file)
	}
	return ops, nil
}

// agentTLSFiles writes the agent's renewed keypair where it serves it from.
// A document that renews none leaves the keypair the pool placed: unlike the
// proxy material, the keypair arrives before any document does, placed at
// every start.
func agentTLSFiles(dir string, keypair *sandboxconfig.AgentTLS) []op {
	if keypair == nil {
		return nil
	}
	return []op{
		//nolint:gosec // a server certificate is public.
		{path: filepath.Join(dir, sandboxconfig.AgentTLSCertName), data: []byte(keypair.Cert), mode: 0o644, dirMode: 0o755},
		{path: filepath.Join(dir, sandboxconfig.AgentTLSKeyName), data: []byte(keypair.Key), mode: 0o600, dirMode: 0o755},
	}
}
