// Package sourcecache names the pool cache a sandbox's Git source is
// delivered into (ADR 26-10-10-545 §2). The control plane forms the key when
// a sandbox is created and the pool agent keeps one bare repository per key,
// so both read it through here.
//
// A key is one of three kinds, and the kind is its first path element:
//
//   - remote/<host>/<path> — the source's remote, normalized, so every user
//     of a project and every spelling of one repository share a cache;
//   - directory/<key> — a source with no remote, by its client's host
//     identity and directory;
//   - sandbox/<sandboxID>/<slug> — a source with neither, which shares with
//     nothing and is removed with its sandbox.
package sourcecache

import (
	"strings"

	"github.com/discobox-ai/discobox/pkg/sourceref"
)

const (
	remotePrefix    = "remote/"
	directoryPrefix = "directory/"
	sandboxPrefix   = "sandbox/"
)

// How the control plane addresses a pool's cache when it forwards a client's
// request. The route a client uses names a sandbox and a source slug (ADR
// 0058 §3); which cache that is, and whose request it is, are the control
// plane's to say, so a pool needs no record of a sandbox to take a delivery
// for it (ADR 26-10-10-545 §3).
const (
	// PoolOriginRoute is the pool agent's route for a source's namespace of
	// its cache: a delivery into it, and the pin that precedes one.
	PoolOriginRoute = "git-cache-origins"
	// PoolRemoteRoute is the pool agent's route for what a cache remembers
	// of its remote, fetch-only.
	PoolRemoteRoute = "git-cache-remotes"
	// PinSuffix follows "<slug>.git" on the origin routes for the one request
	// there that is not git's own: the client names the refs of a delivery
	// and the object each points at, and the pool creates those its cache
	// already holds.
	PinSuffix = "/pin"
	// KeyHeader carries the cache's key.
	KeyHeader = "X-Discobox-Git-Cache"
	// CallerHeader carries the id of the sandbox making the request, when one
	// is: a discobox delivering the source of another in its project, which a
	// pool holds to what it sends and what its own sources hold (§7).
	CallerHeader = "X-Discobox-Git-Cache-Caller"
)

// PoolOriginsHost is the host a sandbox reaches its pool's origins at (ADR
// 26-10-08-561). A remote there is a sandbox's plumbing — the route to its
// own pool — and never a source's remote: it resolves nowhere but inside that
// sandbox, and names no repository anyone else could reach.
const PoolOriginsHost = "git.discobox.internal"

// DefaultHeadRef carries the remote HEAD observed by a source delivery.
// It is separate from branches so a remote branch beneath HEAD can still
// be delivered.
const DefaultHeadRef = "refs/discobox/default-head"

// OnPoolOriginsHost reports whether remote is on a pool's origins host.
func OnPoolOriginsHost(remote string) bool {
	normalized := sourceref.NormalizeRemote(remote)
	host, _, _ := strings.Cut(normalized, "/")
	host, _, _ = strings.Cut(host, ":")
	return host == PoolOriginsHost
}

// RemoteKey is the key of the cache for remote, or empty when remote does not
// name a repository on a network: a path on the client's machine means
// nothing on another, and is not a remote here.
func RemoteKey(remote string) string {
	normalized := sourceref.NormalizeRemote(remote)
	if normalized == "" || OnPoolOriginsHost(remote) {
		return ""
	}
	return remotePrefix + normalized
}

// DirectoryKey is the key of the cache for a source with no remote, by the
// key that already names its pool-local data (originkey.Of). Empty in, empty
// out: a client with no host identity has no such key.
func DirectoryKey(dataKey string) string {
	if dataKey == "" {
		return ""
	}
	return directoryPrefix + dataKey
}

// CreatorKey is key's cache for one creator alone, apart from the cache
// everyone else's sources share. It keeps key's kind. A person who is not a
// project's admin delivers into theirs: a push into a shared cache can point
// refs at any object the cache holds, and records what the remote has for
// everyone (ADR 26-12-14-049 §2).
func CreatorKey(key, creator string) string {
	if key == "" || ForOneSandbox(key) {
		return key
	}
	suffix := creatorMark + creator
	if strings.HasSuffix(key, suffix) {
		return key
	}
	return key + suffix
}

// creatorMark starts a creator's part of a key. A normalized remote holds no
// query, so it cannot occur in the rest of one.
const creatorMark = "?creator="

// SharedKey is key without the creator it was made for: what the remote or
// directory it names is read from.
func SharedKey(key string) string {
	shared, _, _ := strings.Cut(key, creatorMark)
	return shared
}

// SandboxKey is the key of a cache made for one source of one sandbox.
func SandboxKey(sandboxID, slug string) string {
	return sandboxPrefix + sandboxID + "/" + slug
}

// ForOneSandbox reports whether key names a cache made for one sandbox's
// source alone, which nothing outlives.
func ForOneSandbox(key string) bool {
	return strings.HasPrefix(key, sandboxPrefix)
}

// WarmCreateScope marks a control-plane create authorized for a project member.
const WarmCreateScope = "snapshot:warm-create"
