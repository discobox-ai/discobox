// Package layout is the single description of where Discobox stores state.
//
// Every path is resolved against a Root, and the pool's shape picks the root
// (ADR 0144 §1):
//
//   - A pool whose agent runs in a container addresses state as the container
//     sees it, under ContainerRoot. That view is deliberately invariant: the
//     pool agent, the proxy, and the sandbox agent all address state the same
//     way no matter which backend they run on. Only where that root is
//     *mounted from* varies, and only a driver decides it — see HostMapping.
//   - A pool whose agent runs on the host keeps state under the user's own
//     data directory on that machine — see Host. ContainerRoot describes the
//     container's view and is not one of the host roots.
//
// Both shapes lay out the same trees below their root, so everything an
// accessor says about scoping holds for either.
//
// # Scoping
//
// One Docker daemon can host pools from different projects at once: the local
// Docker provider runs every pool on the developer's daemon. Any state written
// to a path shared by two pools is therefore a correctness bug, not merely
// untidy — two pools would overwrite each other's material.
//
// So every accessor here requires the scope it belongs to, and there is
// deliberately no exported accessor that returns a writable unscoped directory
// at all: a caller cannot address pool state without naming the pool.
package layout

import (
	"path"
	"path/filepath"
	"strings"
)

// ContainerRoot is where Discobox state appears inside every container. It does
// not vary by backend, platform, or driver.
const ContainerRoot = "/var/lib/discobox"

// Root is where one process finds Discobox state. The zero value is the
// container's view, Container.
type Root struct {
	// state is the directory the trees below are rooted at, as this process
	// sees it.
	state string
	// system is where the pool container's own filesystem appears to this
	// process: empty for "/", and a directory only for ContainerAt.
	system string
	// host marks a root on the user's own machine, which has no container
	// filesystem around it.
	host bool
	// native marks a root on this machine's own filesystem, whose paths use
	// the platform's separator. The container's view is slash-separated on
	// every platform, including a Windows server rendering a pool's mounts.
	native bool
}

func (r Root) join(elem ...string) string {
	if r.native {
		return filepath.Join(elem...)
	}
	return path.Join(elem...)
}

func (r Root) clean(p string) string {
	if r.native {
		return filepath.Clean(p)
	}
	return path.Clean(p)
}

// Container is the container's view of state: ContainerRoot, and the pool
// container's filesystem at "/". It is the root of every pool whose agent runs
// in a container, and of every server-side caller that hands a pool container
// its mounts.
func Container() Root {
	return Root{}
}

// ContainerAt is the container's view with its whole filesystem relocated under
// dir: state at dir + ContainerRoot, and every system path (System) under dir
// too. It exists for tests, which have no container mounts and cannot write to
// absolute container paths; production code has no reason to relocate a pool
// container's state.
func ContainerAt(dir string) Root {
	dir = filepath.Clean(dir)
	return Root{state: filepath.Join(dir, filepath.FromSlash(ContainerRoot)), system: dir, native: true}
}

// Dir is the directory every tree is rooted at, as this process sees it.
func (r Root) Dir() string {
	if r.state == "" {
		return ContainerRoot
	}
	return r.state
}

// containerOnly panics when r is a host root. A host pool has no pool
// container: no filesystem of its own around the state, no mounts, and no
// Docker daemon to translate a path for (ADR 0144 §§1, 3). Asking a host root
// for any of those is a bug, and an answer would be a path that does not exist
// on the user's machine.
func (r Root) containerOnly(what string) {
	if r.host {
		panic("layout: a host root has no pool container, so no " + what)
	}
}

// System is p, an absolute path in the pool container's own filesystem outside
// the state trees (its /etc/discobox, /run/discobox, /proc), as this process
// sees it. A host root has none: a host pool runs none of the units those
// files configure (ADR 0144 §3).
func (r Root) System(p string) string {
	r.containerOnly(p)
	if r.system == "" || p == "" {
		return p
	}
	return filepath.Join(r.system, filepath.FromSlash(p))
}

// The four trees under a root. They are separate top-level roots so a backend
// can mount them from different storage — durable state and disposable cache
// do not have to share a device.
func (r Root) dataTree() string  { return r.join(r.Dir(), "projects") }
func (r Root) cacheTree() string { return r.join(r.Dir(), "cache") }
func (r Root) proxyTree() string { return r.join(r.Dir(), "proxy") }

// identityTree holds credentials that authenticate a pool to the control
// plane. It is deliberately not under dataTree: the pool-sync reaper and the
// volume reaper both enumerate that tree in order to delete from it, and a
// sandbox's own subtree is derived from it, so a key that authenticates as the
// pool belongs in neither (ADR 0063).
func (r Root) identityTree() string { return r.join(r.Dir(), "identity") }

// MountRoots returns the trees a backend must make available to a pool. Docker
// does not create a missing bind source, so a driver whose host lacks these has
// to create them before the pool container starts. A host root has no pool
// container to mount them into.
func (r Root) MountRoots() []string {
	r.containerOnly("mount roots")
	return []string{r.dataTree(), r.cacheTree(), r.proxyTree(), r.identityTree()}
}

// PoolIdentity is one pool's private credential directory. It is pool-scoped
// because a shared host daemon runs every pool's container against the same
// tree.
func (r Root) PoolIdentity(projectID, poolID string) string {
	return r.join(r.identityTree(), projectID, poolID)
}

// PoolIdentityKey is the pool agent's Ed25519 identity key: the key whose
// public half the control plane records as Pool.PublicKey, and whose signature
// authenticates every agent request afterwards.
func (r Root) PoolIdentityKey(projectID, poolID string) string {
	return r.join(r.PoolIdentity(projectID, poolID), "agent.key")
}

// PoolPprofToken is the token one of the pool's processes (agent, proxy,
// mediator) requires on its profiling listener, written fresh at each start
// and removed at stop (ADR 26-11-24-418 §1). In PoolIdentity, root's alone and
// never mounted into a sandbox.
func (r Root) PoolPprofToken(projectID, poolID, process string) string {
	return r.join(r.PoolIdentity(projectID, poolID), "pprof-"+process+".token")
}

// PoolTrees is every directory one pool owns, one in each of the trees
// MountRoots names: its durable data, its cache and build state, its proxy
// material, and its identity. Removing them all removes the pool's state on its
// host and nothing of another pool's. Only an explicit pool deletion may: a
// reaper must not enumerate the identity tree (ADR 0063).
func (r Root) PoolTrees(projectID, poolID string) []string {
	return []string{
		r.PoolData(projectID, poolID),
		r.CachePool(projectID, poolID),
		r.ProxyPool(projectID, poolID),
		r.PoolIdentity(projectID, poolID),
	}
}

// --- durable pool and sandbox state ----------------------------------------

// ProjectData is the root of one project's durable state. It is the shallowest
// path the pool-sync reaper needs, and it is already project-scoped so a reaper
// can never see another project's pools.
func (r Root) ProjectData(projectID string) string {
	return r.join(r.dataTree(), projectID)
}

// ProjectPools is the parent of every pool's durable subtree in a project. The
// reaper enumerates it to find pools with no live counterpart.
func (r Root) ProjectPools(projectID string) string {
	return r.join(r.ProjectData(projectID), "pools")
}

// PoolLocksDir is where PoolLocks are, under System.
const PoolLocksDir = "/run/discobox/locks"

// PoolData is one pool's durable subtree.
func (r Root) PoolData(projectID, poolID string) string {
	return r.join(r.ProjectPools(projectID), poolID)
}

// PoolSandboxes is the parent of every sandbox's tree for one pool. The volume
// reaper scans only here, which is what stops it touching another pool's data.
func (r Root) PoolSandboxes(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "sandboxes")
}

// PoolDiagnostics is the pool's outbox of diagnostic snapshots the control
// plane does not have yet (ADR 26-12-12-243 §4). It is durable, so a restart
// of the pool loses none of them.
func (r Root) PoolDiagnostics(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "diagnostics")
}

// PoolSourceData is the parent of durable data shared by sandboxes in one pool
// according to source identity. Unlike PoolSandboxes, deleting one sandbox
// must not remove anything below this tree.
func (r Root) PoolSourceData(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "data-per-source")
}

// PoolGitCache holds the pool's cache of Git: one bare repository per remote
// its sandboxes' sources came from, each holding a namespace per sandbox
// source (ADR 26-10-10-545 §2). It is the pool's own — never mounted into a
// sandbox and no part of any sandbox's tree — and it is durable: a sandbox's
// namespace is its origin for as long as the sandbox exists, archived or not.
func (r Root) PoolGitCache(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "git-cache")
}

// PoolMachines is the disco-vm state root of a pool whose sandboxes are
// machines (ADR 26-10-23-551 §3): where a driver whose provider is this
// host's disk keeps them. A remote driver's provider keeps its machines, and
// nothing is written here.
func (r Root) PoolMachines(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "machines")
}

// PoolLocks holds the files a pool's processes lock to exclude each other
// (handover): a sandbox's power lock and boot mark, one file each. It is on
// the run directory, which lives as long as the boot every process of the
// pool shares, so a file left by a lock of a sandbox gone goes with it; a
// sandbox's removal also removes its files while holding its power lock (a
// locker checks it holds the file the path still names). They are kept out
// of the sandbox's tree, which its delete removes as a whole, and of the
// pool's durable data, which outlives the processes that lock them.
//
// A host root has no run directory of its own (System), so its locks are in a
// tree of their own under its state, outside the trees the pool's sweeps
// delete from; a file left there by a sandbox gone is reaped by the sandbox
// runtime's lock-file reaper, as one in the run directory is.
func (r Root) PoolLocks(projectID, poolID string) string {
	if r.host {
		return r.join(r.Dir(), "locks", projectID, poolID)
	}
	return r.join(r.System(PoolLocksDir), projectID, poolID)
}

// SourceData is one source's durable pool-local data directory. sourceKey is
// an opaque key resolved before the pool boundary; layout does not interpret
// source identity.
func (r Root) SourceData(projectID, poolID, sourceKey string) string {
	return r.join(r.PoolSourceData(projectID, poolID), sourceKey)
}

// Sandbox is one sandbox's tree.
func (r Root) Sandbox(projectID, poolID, sandboxID string) string {
	return r.join(r.PoolSandboxes(projectID, poolID), sandboxID)
}

// SandboxLastSend records when the pool last relayed a send to the sandbox's
// terminal: where its current task's records begin (ADR 26-12-01-953 §6). It
// sits beside the mounted subtrees, never in one: the sandbox does not see or
// write it, and it goes with the tree.
func (r Root) SandboxLastSend(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "last-send")
}

// SandboxData, SandboxConfig, SandboxSecrets, and SandboxSources are the
// per-sandbox subtrees mounted into a sandbox container.
func (r Root) SandboxData(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "data")
}

// SandboxSourceData is the source data a sandbox keeps to itself, mounted at
// `/.discobox/data-per-source/<slug>` when the source has no key to share it
// under — a sandbox with no primary source, or one with no origin. No source
// is a private source: it lives inside SandboxData, at the path it is mounted
// on, so it is the sandbox's alone and survives and travels exactly as the
// rest of that tree does.
func (r Root) SandboxSourceData(projectID, poolID, sandboxID, slug string) string {
	return r.join(r.SandboxData(projectID, poolID, sandboxID), ".discobox", "data-per-source", slug)
}

func (r Root) SandboxConfig(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "config")
}

func (r Root) SandboxSecrets(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "secrets")
}

func (r Root) SandboxSources(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "sources")
}

// SandboxOrigins holds one bare repository per push-delivered source, which the
// client pushes into and the sandbox fetches as its `origin` (ADR 0058). Unlike
// the subtrees above it is never mounted: the pool serves each repository over
// its git-origins route (ADR 0126 §4).
func (r Root) SandboxOrigins(projectID, poolID, sandboxID string) string {
	return r.join(r.Sandbox(projectID, poolID, sandboxID), "origins")
}

// --- disposable cache ------------------------------------------------------

// ProjectCachePools is the parent of every pool's cache in a project.
func (r Root) ProjectCachePools(projectID string) string {
	return r.join(r.cacheTree(), "projects", projectID, "pools")
}

// CachePool is one pool's whole disposable subtree: the parent of PoolCache
// and PoolBuild.
func (r Root) CachePool(projectID, poolID string) string {
	return r.join(r.ProjectCachePools(projectID), poolID)
}

// PoolCache is the cache shared by every sandbox one pool runs. It is separate
// from the durable tree so a backend can back it with disposable storage.
//
// It is bind-mounted whole into every sandbox, so everything under it is a
// harness-declared target path mirrored onto the host, and nothing under it is
// privileged. Pool-agent state belongs in PoolBuild instead (ADR 0050).
func (r Root) PoolCache(projectID, poolID string) string {
	return r.join(r.CachePool(projectID, poolID), "cache")
}

// PoolBuild holds the pool's own machinery: BuildKit's state, the pool
// registry's blobs, and the blob cache of the bundles its sandboxes are pinned
// to (ADR 26-10-16-423 §13). A sibling of PoolCache rather than a child,
// because no sandbox may reach it -- PoolCache is mounted into every sandbox,
// and mode bits are not a boundary against a sandbox user holding sudo (ADR
// 0050).
//
// Disposable like its sibling: everything here rebuilds, from the sandboxes'
// sources or, for the bundles, from the server.
func (r Root) PoolBuild(projectID, poolID string) string {
	return r.join(r.CachePool(projectID, poolID), "build")
}

// SnapshotIDPrefix begins the identity of every snapshot build (ADR
// 26-10-16-423 §8): a box provisioned for no sandbox, whose proxy client
// certificate names it as a sandbox's names that sandbox. No sandbox ID
// begins with it, so what is a build's is told from what is a sandbox's by
// its ID alone.
const SnapshotIDPrefix = "snapshot_"

// IsSnapshotID reports whether id is a snapshot build's.
func IsSnapshotID(id string) bool { return strings.HasPrefix(id, SnapshotIDPrefix) }

// PoolSnapshots is the parent of every snapshot build's tree for one pool:
// beside the sandboxes' trees, since a build's is bound into its box as a
// sandbox's config is, and never in PoolBuild, which no box may reach (ADR
// 0050); and not among PoolSandboxes, which the control plane is told of and
// the volume reaper scans, since a build is no sandbox.
func (r Root) PoolSnapshots(projectID, poolID string) string {
	return r.join(r.PoolData(projectID, poolID), "snapshots")
}

// Snapshot is one snapshot build's tree.
func (r Root) Snapshot(projectID, poolID, buildID string) string {
	return r.join(r.PoolSnapshots(projectID, poolID), buildID)
}

// --- proxy material --------------------------------------------------------

// ProxyCerts holds one pool's proxy CA bundle and server certificate.
//
// It is pool-scoped because a pool's proxy is its own trust domain: the proxy
// runs inside the pool container, on a per-pool internal network, and every
// pool's proxy presents a certificate for the same DNS name. A CA shared across
// pools would leave a sandbox trusting another pool's proxy — a trust boundary
// wider than the isolation boundary it is meant to enforce.
//
// Per-client certificates live below it, keyed by sandbox ID.
func (r Root) ProxyCerts(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "certs")
}

// ProxyControlKey is the private key the pool agent signs proxy control API
// tokens with; the proxy trusts its public half (ADR 0130 §4). It sits in
// ProxyCerts because that directory already holds the MITM CA's private key,
// which is the same custody: readable on the pool, never mounted into a
// sandbox.
func (r Root) ProxyControlKey(projectID, poolID string) string {
	return r.join(r.ProxyCerts(projectID, poolID), "control-ed25519.key")
}

// ProxyProjectPools is the parent of every pool's proxy subtree in a project.
func (r Root) ProxyProjectPools(projectID string) string {
	return r.join(r.proxyTree(), "projects", projectID, "pools")
}

// ProxyPool is one pool's proxy subtree.
func (r Root) ProxyPool(projectID, poolID string) string {
	return r.join(r.ProxyProjectPools(projectID), poolID)
}

// ProxyAssetsSocket is the Unix socket the pool agent serves its sandboxes'
// bundles on, which the proxy forwards assets.discobox.internal to (ADR
// 26-10-16-423 §13). A socket rather than a loopback port, because the proxy
// sends a sandbox's ordinary egress from the same network namespace: a port
// there is one a box can name through its proxy, and a socket path is not.
func (r Root) ProxyAssetsSocket(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "assets.sock")
}

// ProxyRegistrySocket is the Unix socket the pool's registry front serves on,
// which the proxy forwards registry.discobox.internal to (ADR 26-10-29-160
// §1). A socket for ProxyAssetsSocket's reason: the front decides on the
// proxy's client header alone.
func (r Root) ProxyRegistrySocket(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "registry.sock")
}

// ProxyPoolSandboxes is where one pool stages each sandbox's proxy material.
func (r Root) ProxyPoolSandboxes(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "sandboxes")
}

// ProxyAuditDB is one pool's proxy audit database.
//
// It is pool-scoped because it records the requests that pool's sandboxes made.
// A database shared across pools on one daemon would interleave the audit trails
// of different projects, which is a disclosure problem as much as a storage one.
func (r Root) ProxyAuditDB(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "audit.db")
}

// ProxySSHKnownHosts is the pool proxy's record of the host keys of the SSH
// remotes its sandboxes reach, recorded on first use (ADR 26-12-12-398 §5).
func (r Root) ProxySSHKnownHosts(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "ssh_known_hosts")
}

// ProxyCache, ProxyStreams, and ProxyBodies hold one pool's proxy response
// cache and recorded traffic. Each is pool-scoped for the same reason as the
// audit database: the contents are that pool's traffic.
func (r Root) ProxyCache(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "cache")
}

func (r Root) ProxyStreams(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "streams")
}

func (r Root) ProxyBodies(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "bodies")
}

// ProxySecretsFile is the sentinel registry the proxy watches for one pool.
//
// It is pool-scoped because the file names sandboxes belonging to that pool. A
// shared file would be overwritten by whichever pool wrote last, silently losing
// another pool's sentinels.
func (r Root) ProxySecretsFile(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "secrets.json")
}

// ProxyResolveContextFile is the credential the proxy unit reads to resolve
// secrets for one pool.
//
// It is pool-scoped because it carries that pool's ID and its scoped
// secret-resolve token. Sharing it across pools on one daemon would let a pool's
// proxy present another pool's credential — an authorization bug, not just lost
// state.
func (r Root) ProxyResolveContextFile(projectID, poolID string) string {
	return r.join(r.ProxyPool(projectID, poolID), "resolve-context.json")
}

// --- host translation ------------------------------------------------------

// HostMapping translates a path under a container root into the path the
// Docker daemon sees.
//
// The pool agent creates sandbox containers through the daemon, so any path it
// hands over must be valid on the *daemon's* filesystem, which is not
// necessarily where the agent reads and writes. This is the only place that
// difference is expressed: everything else uses the root's own paths.
type HostMapping struct {
	// from is the root mapped from.
	from Root
	// hostRoot is where the daemon sees it, or empty when the daemon sees the
	// same paths this process does.
	hostRoot string
}

// HostMapping maps this root's state directory onto hostRoot. An empty hostRoot
// means the daemon sees the same paths this process does: the case whenever the
// state root is bind-mounted at the same location in the pool container, and
// for a test whose fake daemon shares the test's filesystem. A
// host root has no daemon to map for.
func (r Root) HostMapping(hostRoot string) HostMapping {
	r.containerOnly("Docker daemon to map " + hostRoot + " for")
	return HostMapping{from: r, hostRoot: strings.TrimRight(strings.TrimSpace(hostRoot), "/")}
}

// HostPath converts a path under the root into the daemon's view of it. Paths
// outside the root are returned unchanged: they are already daemon paths, such
// as a developer's own source directory bound into a sandbox.
func (m HostMapping) HostPath(p string) string {
	if p == "" || m.hostRoot == "" {
		return p
	}
	rest, ok := strings.CutPrefix(m.from.clean(p), m.from.Dir())
	if !ok || (rest != "" && rest[0] != '/' && rest[0] != filepath.Separator) {
		return p
	}
	return m.HostRoot() + filepath.ToSlash(rest)
}

// HostRoot is where the daemon sees the root's state directory: the root's own
// directory when no translation applies.
func (m HostMapping) HostRoot() string {
	if m.hostRoot == "" {
		return m.from.Dir()
	}
	return m.hostRoot
}
