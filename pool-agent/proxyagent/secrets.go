package proxyagent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/pkg/wire"
	"github.com/discobox-ai/discobox/pool-agent/destfence"
	"github.com/discobox-ai/discobox/proxy"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
)

const (
	secretsPollInterval = 2 * time.Second
	// secretsBackstopInterval re-applies the file periodically in case an
	// fsnotify event is dropped; the watcher handles the immediate path.
	secretsBackstopInterval = 30 * time.Second
	resolveHTTPTimeout      = 10 * time.Second
)

// secretsDoc is the on-disk per-sandbox proxy policy, keyed by sandbox (proxy
// client) ID: each sandbox's sentinel set, and the allow list of each
// restricted sandbox (ADR 26-10-01-032). A sandbox absent from Egress is
// unrestricted; one present reaches only its entries.
type secretsDoc struct {
	// Version is the document's shape; see secretsDocVersion.
	Version int `json:"version,omitempty"`
	// Serial counts the writes of the document: each one advances it. The
	// proxy unit records the serial it last took up (markSecretsApplied), so
	// the pool agent can wait for a write to reach it (AwaitSecretsApplied).
	// None from a pool agent that predates it.
	Serial  uint64              `json:"serial,omitempty"`
	Clients map[string][]string `json:"clients"`
	// Routes are, per sandbox, the grants each injected sentinel is held to
	// (ADR 26-11-03-329 §3): one for the binding its row was made for, then
	// one for each addition stacking on it, each its route lists — its
	// secret's, its binding's when the binding has any, and its parent's —
	// and its expiry. A request it is sent in passes when some grant that has
	// not lapsed allows it in every one of its lists
	// (secretroute.DecideGrants). A sentinel with no grants is sent nowhere.
	Routes map[string]map[string][]secretroute.Grant `json:"routes,omitempty"`
	Egress map[string][]string                       `json:"egress,omitempty"`
	// Passthrough is, per sandbox, the hosts whose CONNECT the proxy splices
	// unread (ADR 26-10-31-819), restricted or not. A sandbox absent from it
	// has none.
	Passthrough map[string][]string `json:"passthrough,omitempty"`
	// Gateways are, per sandbox, its project's gateways (ADR 26-10-16-470).
	// A header value from the server's environment is its variable's name.
	Gateways map[string][]gateway.Route `json:"gateways,omitempty"`
	// Usage is, per sandbox, its harness's usage routes (ADR 26-12-01-953
	// §3): where its model traffic carries a provider's usage, which the
	// proxy reads each response's tokens on.
	Usage map[string][]modelusage.Route `json:"usage,omitempty"`
	// Destinations is, per sandbox, the limit on destinations its policy
	// carried (ADR 26-12-14-049 §6). The proxy holds the whole pool to
	// their merge.
	Destinations map[string]egress.Destinations `json:"destinations,omitempty"`
	// Environment is, per sandbox, each variable a credential is delivered
	// in and the sentinel delivered there: the sandbox's secret environment
	// less what its harness reads from a file. The credentials broker answers
	// the protocol's environment read from it, for a process that started
	// before a grant (agentcreds.PathEnvironment), and a route refusal names
	// its credential by it (secretResolver.credentialReason).
	Environment map[string]map[string]string `json:"environment,omitempty"`
	// Raw are, per sandbox, the sentinels of its raw bindings (ADR
	// 26-10-27-840): never delivered into the sandbox, and never swapped. Each
	// is the handle this pool resolves the value by, to hand the sandbox and
	// to watch its requests for; its route lists are in Routes beside the
	// others. The value itself is never written here.
	Raw map[string]map[string]RawSentinel               `json:"raw,omitempty"`
	SSH map[string]map[string]sandboxconfig.SSHIdentity `json:"ssh,omitempty"`
	// Generations are, per sandbox, the value generation the control plane
	// last delivered for each sentinel (#1022): a value the proxy holds of
	// another generation was replaced behind the sentinel, and the proxy drops
	// it rather than sending it (proxy.SecretClient.Generations). A sentinel
	// with none, from a control plane that predates generations, keeps what
	// the proxy holds.
	Generations map[string]map[string]string `json:"generations,omitempty"`
}

// RawSentinel is how a raw binding's value is delivered in its sandbox: the
// variable and sandboxconfig.RawDeliveryEnv or RawDeliveryFile.
type RawSentinel struct {
	EnvName  string `json:"envName"`
	Delivery string `json:"delivery"`
}

// resolveContext is the on-disk resolve credential the proxy unit reads.
type resolveContext struct {
	ControlPlaneURL string `json:"controlPlaneUrl"`
	PoolID          string `json:"poolId"`
	Token           string `json:"token"`
}

// secretsFileMu serializes read-modify-write updates to SecretsFile within the
// pool-agent process. The proxy unit only reads the file.
var secretsFileMu sync.Mutex

// secretsDocVersion is the shape this pool agent writes SecretsFile in. 4 is
// a sentinel held to grants (ADR 26-11-03-329 §3), each route lists and an
// expiry. 3 held it to route lists of the route shape of ADR 26-10-27-880 §4:
// host patterns, methods, path globs and protocol blocks. 2 held it to route
// lists of one host covering the hosts beneath it and one path prefix, and a
// sentinel with no lists was sent nowhere. A document with no version was
// written before that: one route list a sentinel, and a sentinel with none
// held to no route at all. parseSecretsDoc reads each as its writer meant it.
const secretsDocVersion = 5

// UpgradeStoredPolicies commits the effective policy before the proxy starts.
// An older reader of the rewritten snapshot cannot recover retired policy.
func UpgradeStoredPolicies(root layout.Root, projectID, poolID string) error {
	return updateSecretsDoc(root, projectID, poolID, func(doc *secretsDoc) bool {
		return doc.Version < secretsDocVersion && (doc.Version > 0 || len(doc.Clients) > 0 || len(doc.Routes) > 0)
	})
}

// SandboxPolicy is what one change sets of a sandbox's record in SecretsFile.
// A nil field leaves that part of the record as it is.
type SandboxPolicy struct {
	// Sentinels replaces the sandbox's sentinel sets and what they are held to.
	Sentinels *SandboxSentinels
	// Egress is the effective egress policy. An unrestricted policy removes
	// the sandbox's allow entry, and an empty passthrough its passthrough
	// entry.
	Egress *egress.Policy
	// Destinations is the limit on destinations the sandbox's policy carried.
	// What leaves the pool past its proxy is then held to the pool's rules
	// (FenceDestinations). One that restricts nothing removes the entry.
	Destinations *egress.Destinations
	// Gateways are the sandbox's gateways; none removes the entry.
	Gateways *[]gateway.Route
	// Usage are the sandbox's usage routes; none removes the entry.
	Usage *[]modelusage.Route
	// Environment are the variables the sandbox's credentials are delivered
	// in, each with its sentinel; none removes the entry.
	Environment *map[string]string
}

// SandboxSentinels is a sandbox's sentinel set, with its raw bindings'
// sentinels (Raw, ADR 26-10-27-840), its SSH identities and the grants each
// sentinel of any of them is held to (ADR 26-11-03-329 §3). Empty sets remove
// the sandbox's entries. A sentinel Grants names none for is sent nowhere.
// Generations is the current value generation of each sentinel
// (secretsDoc.Generations); nil from a control plane that sends none.
type SandboxSentinels struct {
	Sentinels   []string
	Raw         map[string]RawSentinel
	Grants      map[string][]secretroute.Grant
	Generations map[string]string
	SSH         map[string]sandboxconfig.SSHIdentity
}

// UpdateSandboxPolicy records policy for a sandbox in SecretsFile, for the
// proxy, in one read and one replace of the file however many parts it sets.
func UpdateSandboxPolicy(ctx context.Context, root layout.Root, projectID, poolID, sandboxID string, policy SandboxPolicy) error {
	if err := updateSecretsDoc(root, projectID, poolID, func(doc *secretsDoc) bool {
		changed := false
		if policy.Sentinels != nil {
			setSentinels(doc, sandboxID, *policy.Sentinels)
			changed = true
		}
		if policy.Egress != nil {
			setEgress(doc, sandboxID, *policy.Egress)
			changed = true
		}
		if rule := policy.Destinations; rule != nil {
			// Unchanged is not written: a create records the rule ahead of its
			// Git fetches, restricted or not, and again with the rest.
			if held, ok := doc.Destinations[sandboxID]; !rule.PublicOnly {
				changed = deleteEntry(doc.Destinations, sandboxID) || changed
			} else if !ok || !reflect.DeepEqual(held, *rule) {
				doc.Destinations[sandboxID] = *rule
				changed = true
			}
		}
		if routes := policy.Gateways; routes != nil {
			if len(*routes) > 0 {
				doc.Gateways[sandboxID] = slices.Clone(*routes)
			} else {
				delete(doc.Gateways, sandboxID)
			}
			changed = true
		}
		if routes := policy.Usage; routes != nil {
			if len(*routes) > 0 {
				doc.Usage[sandboxID] = slices.Clone(*routes)
				changed = true
			} else {
				changed = deleteEntry(doc.Usage, sandboxID) || changed
			}
		}
		if env := policy.Environment; env != nil {
			if len(*env) > 0 {
				doc.Environment[sandboxID] = maps.Clone(*env)
			} else {
				delete(doc.Environment, sandboxID)
			}
			changed = true
		}
		return changed
	}); err != nil || policy.Destinations == nil {
		return err
	}
	return FenceDestinations(ctx, root, projectID, poolID)
}

// PoolSecrets is SecretsFile as one read found it, for a caller that wants
// more than one of a sandbox's entries. What it returns for a sandbox may be
// shared with every other reader, so a caller changes none of it.
type PoolSecrets struct{ doc secretsDoc }

// ReadPoolSecrets reads the pool's SecretsFile.
func ReadPoolSecrets(root layout.Root, projectID, poolID string) (PoolSecrets, error) {
	// Route notes are left to the writer.
	doc, _, err := loadSecretsDoc(root.ProxySecretsFile(projectID, poolID))
	return PoolSecrets{doc: doc}, err
}

// SSHIdentities are the public identities and the SSH routes the
// sandbox uses to explain missing keys, keyed by binding: the box is never
// told an identity's handle, which the pool alone authenticates with, so no
// reader that took a handle for an HTTP sentinel (a server or pool of an
// earlier release, during a rollback) could be handed one by the box. The
// proxy authorizes each key's use against the pool's own grants.
//
// A raw identity's routes are given on the sandbox's passthrough hosts alone:
// the pool terminates SSH to any other host and never spends a raw key, so
// those are the only hosts the box's own key reaches (ADR 26-12-12-398 §§7,
// 8), and the box says so for the rest.
func (s PoolSecrets) SSHIdentities(sandboxID string) map[string]sandboxconfig.SSHIdentity {
	doc := s.doc
	passthrough := egress.NewMatcher(doc.Passthrough[sandboxID])
	identities := make(map[string]sandboxconfig.SSHIdentity, len(doc.SSH[sandboxID]))
	for handle, identity := range doc.SSH[sandboxID] {
		if identity.BindingID == "" {
			// Every identity the control plane sends names its binding; one
			// that does not has no key the box may be told.
			continue
		}
		for _, grant := range doc.Routes[sandboxID][handle] {
			hint := secretroute.Grant{ExpiresAt: grant.ExpiresAt}
			for _, list := range grant.Lists {
				var routes []secretroute.Route
				for _, route := range list {
					if route.SSH == nil {
						continue
					}
					if identity.RawFile != "" {
						if route.Hosts = secretroute.HostsWithin(route.Hosts, doc.Passthrough[sandboxID], passthrough.Allows); len(route.Hosts) == 0 {
							continue
						}
					}
					routes = append(routes, route)
				}
				hint.Lists = append(hint.Lists, routes)
			}
			// Clipped: the array behind it belongs to the shared document.
			identity.Grants = append(slices.Clip(identity.Grants), hint)
		}
		identities[identity.BindingID] = identity
	}
	return identities
}

// RawSentinels are the raw sentinels SecretsFile holds for a sandbox
// (ADR 26-10-27-840): how each raw binding is delivered there, never its
// value.
func (s PoolSecrets) RawSentinels(sandboxID string) map[string]RawSentinel {
	return maps.Clone(s.doc.Raw[sandboxID])
}

// FenceDestinations loads the rules that hold the pool's builder and Git
// fetches to the destination rule of its sandboxes (destfence).
func FenceDestinations(ctx context.Context, root layout.Root, projectID, poolID string) error {
	return fence(ctx, root, projectID, poolID, false)
}

// FenceBuilderDestinations is FenceDestinations as the builder starts, whose
// cgroup the rules must then match.
func FenceBuilderDestinations(ctx context.Context, root layout.Root, projectID, poolID string) error {
	return fence(ctx, root, projectID, poolID, true)
}

func fence(ctx context.Context, root layout.Root, projectID, poolID string, inBuilder bool) error {
	return destfence.Apply(ctx, func() (egress.Destinations, error) {
		secretsFileMu.Lock()
		defer secretsFileMu.Unlock()
		doc, _, err := loadSecretsDoc(root.ProxySecretsFile(projectID, poolID))
		if err != nil {
			return egress.Destinations{}, err
		}
		return egress.MergeDestinations(slices.Collect(maps.Values(doc.Destinations))...), nil
	}, inBuilder)
}

// RemoveSandboxPolicy drops a sandbox's sentinel set, its raw sentinels, its
// sentinels' routes, its egress policy, its gateways, and its credential
// environment from SecretsFile.
//
// A sandbox with nothing in the file is not written for: an archive has
// already removed its policy, and a delete that follows must not depend on
// rewriting a file it would leave as it is (ADR 26-12-05-146 §3).
func RemoveSandboxPolicy(ctx context.Context, root layout.Root, projectID, poolID string, sandboxID string) error {
	restricted := false
	if err := updateSecretsDoc(root, projectID, poolID, func(doc *secretsDoc) bool {
		removed := deleteEntry(doc.Clients, sandboxID)
		removed = deleteEntry(doc.Raw, sandboxID) || removed
		removed = deleteEntry(doc.SSH, sandboxID) || removed
		removed = deleteEntry(doc.Routes, sandboxID) || removed
		removed = deleteEntry(doc.Generations, sandboxID) || removed
		removed = deleteEntry(doc.Egress, sandboxID) || removed
		removed = deleteEntry(doc.Passthrough, sandboxID) || removed
		removed = deleteEntry(doc.Gateways, sandboxID) || removed
		restricted = deleteEntry(doc.Destinations, sandboxID)
		removed = restricted || removed
		removed = deleteEntry(doc.Usage, sandboxID) || removed
		removed = deleteEntry(doc.Environment, sandboxID) || removed
		return removed
	}); err != nil || !restricted {
		return err
	}
	// The last restricted discobox takes the pool's rules with it.
	return FenceDestinations(ctx, root, projectID, poolID)
}

// deleteEntry deletes key from m and reports whether it was there.
func deleteEntry[V any](m map[string]V, key string) bool {
	_, ok := m[key]
	delete(m, key)
	return ok
}

// setSentinels replaces a sandbox's sentinel sets in doc. Each route is written
// normalized (secretroute.Normalize), and one that does not normalize is held as
// heldList says: never as anything wider than it was.
func setSentinels(doc *secretsDoc, sandboxID string, set SandboxSentinels) {
	current := map[string]string{}
	for _, sentinel := range set.Sentinels {
		if generation := set.Generations[sentinel]; generation != "" {
			current[sentinel] = generation
		}
	}
	for handle := range set.SSH {
		if generation := set.Generations[handle]; generation != "" {
			current[handle] = generation
		}
	}
	if len(set.SSH) == 0 {
		delete(doc.SSH, sandboxID)
	} else {
		if doc.SSH == nil {
			doc.SSH = make(map[string]map[string]sandboxconfig.SSHIdentity)
		}
		doc.SSH[sandboxID] = maps.Clone(set.SSH)
	}
	if len(current) == 0 {
		delete(doc.Generations, sandboxID)
	} else {
		if doc.Generations == nil {
			doc.Generations = map[string]map[string]string{}
		}
		doc.Generations[sandboxID] = current
	}
	if len(set.Sentinels) == 0 {
		delete(doc.Clients, sandboxID)
	} else {
		doc.Clients[sandboxID] = set.Sentinels
	}
	if len(set.Raw) == 0 {
		delete(doc.Raw, sandboxID)
	} else {
		doc.Raw[sandboxID] = maps.Clone(set.Raw)
	}
	held := map[string][]secretroute.Grant{}
	hold := func(sentinel string) {
		if _, done := held[sentinel]; done || len(set.Grants[sentinel]) == 0 {
			return
		}
		out := make([]secretroute.Grant, 0, len(set.Grants[sentinel]))
		for _, grant := range set.Grants[sentinel] {
			lists := make([][]secretroute.Route, 0, len(grant.Lists))
			for _, list := range grant.Lists {
				routes, err := heldList(list)
				if err != nil {
					slog.Warn(refusedListNote, "sandbox", sandboxID, "binding", grant.Binding, "error", err)
				}
				lists = append(lists, routes)
			}
			out = append(out, secretroute.Grant{Lists: lists, ExpiresAt: grant.ExpiresAt, Binding: grant.Binding, Revision: grant.Revision})
		}
		held[sentinel] = out
	}
	for _, sentinel := range set.Sentinels {
		hold(sentinel)
	}
	for sentinel := range set.Raw {
		hold(sentinel)
	}
	for handle := range set.SSH {
		hold(handle)
	}
	if len(held) == 0 {
		delete(doc.Routes, sandboxID)
	} else {
		if doc.Routes == nil {
			doc.Routes = map[string]map[string][]secretroute.Grant{}
		}
		doc.Routes[sandboxID] = held
	}
}

// setEgress sets a sandbox's allow list and passthrough hosts in doc.
func setEgress(doc *secretsDoc, sandboxID string, policy egress.Policy) {
	if passthrough := egress.Normalize(policy.Passthrough); len(passthrough) > 0 {
		doc.Passthrough[sandboxID] = passthrough
	} else {
		delete(doc.Passthrough, sandboxID)
	}
	if !policy.DenyByDefault {
		delete(doc.Egress, sandboxID)
		return
	}
	doc.Egress[sandboxID] = append([]string{}, egress.Normalize(policy.Allow)...)
}

// updateSecretsDoc applies update to SecretsFile under its lock and writes the
// result, unless update reports it changed nothing.
func updateSecretsDoc(root layout.Root, projectID, poolID string, update func(*secretsDoc) bool) error {
	path := root.ProxySecretsFile(projectID, poolID)
	secretsFileMu.Lock()
	defer secretsFileMu.Unlock()
	held, notes, err := loadSecretsDoc(path)
	if err != nil {
		return err
	}
	doc := held.forUpdate()
	// The write below stores each list noted as it is now held, so the
	// pool agent logs a note once.
	logSecretsDocNotes(path, notes)
	if doc.Clients == nil {
		doc.Clients = map[string][]string{}
	}
	if doc.Egress == nil {
		doc.Egress = map[string][]string{}
	}
	if doc.Passthrough == nil {
		doc.Passthrough = map[string][]string{}
	}
	if doc.Destinations == nil {
		doc.Destinations = map[string]egress.Destinations{}
	}
	if doc.Gateways == nil {
		doc.Gateways = map[string][]gateway.Route{}
	}
	if doc.Usage == nil {
		doc.Usage = map[string][]modelusage.Route{}
	}
	if doc.Environment == nil {
		doc.Environment = map[string]map[string]string{}
	}
	if doc.Raw == nil {
		doc.Raw = map[string]map[string]RawSentinel{}
	}
	// A list noted is written back as it is now held even when update
	// changes nothing, so the file converges and the note is not made again.
	if changed := update(&doc); !changed && len(notes) == 0 {
		return nil
	}
	doc.Version = secretsDocVersion
	doc.Serial++
	return writeJSONAtomic(path, secretsFileOf(doc))
}

// secretsFile is SecretsFile as this pool agent writes it: secretsDoc, with
// every route that has a block an older reader may not know moved out of
// Routes into a key of its own. A proxy unit can run older than its agent
// until it restarts, and an older reader meets an unknown route field in one
// of two ways. One from before strict route decoding (83bdd0873, 2026-12-08)
// reads past the field and keeps the route without it, so a body or SSH block
// read away leaves an open route for HTTP to its hosts: a credential sent
// where nothing allowed it. One from after refuses the field, fails its read
// of the whole file, and keeps its last policy for every box on the pool,
// which may be wider than the new one. Moved aside, the route is never seen
// by such a reader, which only narrows its lists: a list left with no route
// refuses everything. The control plane, told by the agent's report, sends a
// route only to an agent that takes it.
//
// Each kind of block gets its own key, since a reader from after one kind
// reads that key and would meet the next kind there: BodyRoutes (#1012),
// WebSocketRoutes (ADR 26-11-06-442), GitRoutes (ADR 26-12-21-520 §1),
// StrictMethodRoutes and SSHRoutes.
type secretsFile struct {
	secretsDoc
	// BodyRoutes are, per sandbox and sentinel, the body routes of Routes,
	// each with the grant and list it belongs to.
	BodyRoutes map[string]map[string][]placedRoute `json:"bodyRoutes,omitempty"`
	// WebSocketRoutes are the WebSocket routes of Routes, the same way.
	WebSocketRoutes map[string]map[string][]placedRoute `json:"websocketRoutes,omitempty"`
	// GitRoutes are the Git routes of Routes, the same way.
	GitRoutes map[string]map[string][]placedRoute `json:"gitRoutes,omitempty"`
	// StrictMethodRoutes are kept away from older readers, which accept
	// unreadable or multipart POST bodies on method-scoped routes.
	StrictMethodRoutes map[string]map[string][]placedRoute `json:"strictMethodRoutes,omitempty"`
	// SSHRoutes are the ssh=auth routes of Routes, the same way.
	SSHRoutes map[string]map[string][]placedRoute `json:"sshRoutes,omitempty"`
}

// placedRoute is a route moved aside from Routes and where in a sentinel's
// grants it belongs.
type placedRoute struct {
	Grant int               `json:"grant"`
	List  int               `json:"list"`
	Route secretroute.Route `json:"route"`
}

// secretsFileOf moves aside doc's routes that an older reader may not know,
// leaving doc as it was.
func secretsFileOf(doc secretsDoc) secretsFile {
	file := secretsFile{secretsDoc: doc}
	file.Routes = make(map[string]map[string][]secretroute.Grant, len(doc.Routes))
	for sandboxID, sentinels := range doc.Routes {
		file.Routes[sandboxID] = make(map[string][]secretroute.Grant, len(sentinels))
		for sentinel, grants := range sentinels {
			kept := make([]secretroute.Grant, 0, len(grants))
			for g, grant := range grants {
				lists := make([][]secretroute.Route, 0, len(grant.Lists))
				for l, list := range grant.Lists {
					routes := make([]secretroute.Route, 0, len(list))
					for _, route := range list {
						if len(list) > 1 && len(route.Hosts) == 0 {
							continue
						}
						aside := &file.BodyRoutes
						switch {
						case route.SSH != nil:
							aside = &file.SSHRoutes
						case slices.Contains(route.Methods, http.MethodPost):
							aside = &file.StrictMethodRoutes
						case route.WebSocket != nil:
							aside = &file.WebSocketRoutes
						case route.Git != nil:
							aside = &file.GitRoutes
						case route.Body == nil:
							routes = append(routes, route)
							continue
						}
						if *aside == nil {
							*aside = map[string]map[string][]placedRoute{}
						}
						if (*aside)[sandboxID] == nil {
							(*aside)[sandboxID] = map[string][]placedRoute{}
						}
						(*aside)[sandboxID][sentinel] = append((*aside)[sandboxID][sentinel], placedRoute{Grant: g, List: l, Route: route})
					}
					lists = append(lists, routes)
				}
				grant.Lists = lists
				kept = append(kept, grant)
			}
			file.Routes[sandboxID][sentinel] = kept
		}
	}
	return file
}

// WriteResolveContext writes the resolve credential the proxy unit reads.
func WriteResolveContext(root layout.Root, projectID, poolID string, controlPlaneURL, token string) error {
	return writeJSONAtomic(root.ProxyResolveContextFile(projectID, poolID), resolveContext{
		ControlPlaneURL: controlPlaneURL,
		PoolID:          poolID,
		Token:           token,
	})
}

// secretsDocOnDisk is SecretsFile as any pool agent may have written it. The
// file outlives the binary that wrote it, so a field this one no longer has,
// or one whose shape changed, is read here and converted rather than dropped
// or refused (pool-agent/proxyagent/REVIEW.md).
type secretsDocOnDisk struct {
	secretsDoc
	Routes             map[string]map[string]json.RawMessage        `json:"routes,omitempty"`
	BodyRoutes         map[string]map[string][]persistedPlacedRoute `json:"bodyRoutes,omitempty"`
	WebSocketRoutes    map[string]map[string][]persistedPlacedRoute `json:"websocketRoutes,omitempty"`
	GitRoutes          map[string]map[string][]persistedPlacedRoute `json:"gitRoutes,omitempty"`
	StrictMethodRoutes map[string]map[string][]persistedPlacedRoute `json:"strictMethodRoutes,omitempty"`
	SSHRoutes          map[string]map[string][]persistedPlacedRoute `json:"sshRoutes,omitempty"`
}

// heldList normalizes a required list. An invalid policy cannot replace it
// with a less restrictive interpretation: a list holding a route that does
// not normalize, such as one stored before the route rules refused it, is
// held as refusing every request, and err says which route and why, for its
// caller to log. The sandbox sees only that the credential has no route.
func heldList(routes []secretroute.Route) ([]secretroute.Route, error) {
	out := make([]secretroute.Route, 0, len(routes))
	for _, route := range routes {
		normalized, err := secretroute.Normalize(route)
		if err != nil {
			return secretroute.RefusingList(), fmt.Errorf("route %s: %w", secretroute.Format(route), err)
		}
		out = append(out, normalized)
	}
	return out, nil
}

// refusedListNote is what a log says of a list heldList holds as refusing.
const refusedListNote = "a route list now refuses every request because a route in it does not parse under the current route rules"

type persistedRoute struct {
	route   secretroute.Route
	retired bool
}

func (p *persistedRoute) UnmarshalJSON(raw []byte) error {
	clean, retired, _, err := secretroute.StripRetiredPolicy(raw)
	if err != nil {
		return err
	}
	p.retired = retired
	if retired {
		return nil
	}
	return json.Unmarshal(clean, &p.route)
}

type persistedPlacedRoute struct {
	Grant int            `json:"grant"`
	List  int            `json:"list"`
	Route persistedRoute `json:"route"`
}

// persistedRouteList keeps an empty list distinct from an absent grant. note
// says why a list is held as refusing every request: it held a retired
// route, or one that does not parse (heldList); empty otherwise.
func persistedRouteList(in []persistedRoute) (routes []secretroute.Route, note string) {
	out := make([]secretroute.Route, 0, len(in))
	for _, route := range in {
		if route.retired {
			return secretroute.RefusingList(), "the list now refuses every request because it contained a blocked or judged route"
		}
		out = append(out, route.route)
	}
	held, err := heldList(out)
	if err != nil {
		return held, refusedListNote + ": " + err.Error()
	}
	return held, ""
}

// legacyRoute is a route as a pool agent before version 3 wrote it to
// SecretsFile: one host, which covered every host beneath it, and one path
// prefix. UseID is what a pool agent from before ADR 26-10-27-880 wrote for a
// route a judge read: a request on one was sent only on the judge's yes, so
// it reads as blocked, and a pool upgraded under a running sandbox never
// sends one unjudged before the control plane pushes the route again.
type legacyRoute struct {
	Host    string `json:"host"`
	Path    string `json:"path,omitempty"`
	Blocked bool   `json:"blocked,omitempty"`
	UseID   string `json:"useId,omitempty"`
}

// persistedGrants reads one sentinel's routes as the document's version
// wrote them: grants from version 4; before it, the route lists of one grant
// with no expiry, which is what they meant — route lists from version 3,
// legacy route lists from version 2, and one legacy list before it, each read
// through secretroute.FromLegacyList as the control plane reads its own
// stored routes, so a list reads the same on either side (ADR 26-10-27-880
// §8). Notes say what of a list was read narrower than written, each naming
// its grant's binding; the caller names the sandbox.
func persistedGrants(version int, raw json.RawMessage) ([]secretroute.Grant, []secretsDocNote, error) {
	if version >= 4 {
		var stored []struct {
			Lists     [][]persistedRoute `json:"lists"`
			ExpiresAt *time.Time         `json:"expiresAt,omitempty"`
			Binding   string             `json:"binding,omitempty"`
			Revision  string             `json:"revision,omitempty"`
		}
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, nil, err
		}
		grants := make([]secretroute.Grant, 0, len(stored))
		var notes []secretsDocNote
		for _, item := range stored {
			grant := secretroute.Grant{ExpiresAt: item.ExpiresAt, Binding: item.Binding, Revision: item.Revision, Lists: make([][]secretroute.Route, 0, len(item.Lists))}
			for _, list := range item.Lists {
				routes, note := persistedRouteList(list)
				grant.Lists = append(grant.Lists, routes)
				if note != "" {
					notes = append(notes, secretsDocNote{msg: narrowerReadNote, binding: item.Binding, detail: note})
				}
			}
			grants = append(grants, grant)
		}
		return grants, notes, nil
	}
	lists, listNotes, err := persistedLists(version, raw)
	if err != nil {
		return nil, nil, err
	}
	notes := make([]secretsDocNote, 0, len(listNotes))
	for _, note := range listNotes {
		notes = append(notes, secretsDocNote{msg: narrowerReadNote, detail: note})
	}
	return []secretroute.Grant{{Lists: lists}}, notes, nil
}

// persistedLists reads one sentinel's route lists as a document before
// grants wrote them (persistedGrants).
func persistedLists(version int, raw json.RawMessage) ([][]secretroute.Route, []string, error) {
	if version == 3 {
		var stored [][]persistedRoute
		if err := json.Unmarshal(raw, &stored); err != nil {
			return nil, nil, err
		}
		lists := make([][]secretroute.Route, 0, len(stored))
		var notes []string
		for _, item := range stored {
			list, note := persistedRouteList(item)
			lists = append(lists, list)
			if note != "" {
				notes = append(notes, note)
			}
		}
		return lists, notes, nil
	}
	var lists [][]legacyRoute
	if version == 2 {
		if err := json.Unmarshal(raw, &lists); err != nil {
			return nil, nil, err
		}
	} else {
		var one []legacyRoute
		if err := json.Unmarshal(raw, &one); err != nil {
			return nil, nil, err
		}
		lists = [][]legacyRoute{one}
	}
	out := make([][]secretroute.Route, 0, len(lists))
	var notes []string
	for _, list := range lists {
		legacy := make([]secretroute.LegacyRoute, 0, len(list))
		for _, route := range list {
			legacy = append(legacy, secretroute.LegacyRoute{
				Host:    route.Host,
				Path:    route.Path,
				Blocked: route.Blocked || strings.TrimSpace(route.UseID) != "",
			})
		}
		converted, listNotes := secretroute.FromLegacyList(legacy, nil)
		if converted == nil {
			converted = []secretroute.Route{}
		}
		out = append(out, converted)
		notes = append(notes, listNotes...)
	}
	return out, notes, nil
}

// anyHost is the route list a sentinel from a document before version 2 is
// held to when that document named no routes for it: such a sentinel was held
// to none, so it reads as held to any host (ADR 26-10-27-939) until the
// control plane pushes its lists, rather than as sent nowhere. The control
// plane still hands its value out only for a host its routes allow.
var anyHost = []secretroute.Grant{{Lists: [][]secretroute.Route{{{Hosts: []string{secretroute.AnyHost}}}}}}

// narrowerReadNote is logged for a stored route list read narrower than it
// was written.
const narrowerReadNote = "a stored route list of a sentinel was read narrower than it was written"

// secretsDocNote is a stored route list parseSecretsDoc read narrower than it
// was written. It returns its notes rather than logging them: the pool agent
// logs them where it writes the file, which stores the narrower list and so
// stops the note, and the proxy where it loads the file, once per change.
// A reader of raw sentinels alone (one polled every few seconds) has no use
// for routes, and leaves them unlogged.
type secretsDocNote struct {
	msg, sandbox, binding, detail string
}

// logSecretsDocNotes logs each note, naming the file it was read from.
func logSecretsDocNotes(path string, notes []secretsDocNote) {
	for _, n := range notes {
		slog.Warn(n.msg, "file", path, "sandbox", n.sandbox, "binding", n.binding, "note", n.detail)
	}
}

// parseSecretsDoc reads data, the content of the SecretsFile at path.
func parseSecretsDoc(path string, data []byte) (secretsDoc, []secretsDocNote, error) {
	var onDisk secretsDocOnDisk
	if err := json.Unmarshal(data, &onDisk); err != nil {
		return secretsDoc{}, nil, fmt.Errorf("parse %s: %w", path, err)
	}
	var docNotes []secretsDocNote
	doc := onDisk.secretsDoc
	doc.Routes = nil
	set := func(sandboxID, sentinel string, grants []secretroute.Grant) {
		if doc.Routes == nil {
			doc.Routes = map[string]map[string][]secretroute.Grant{}
		}
		if doc.Routes[sandboxID] == nil {
			doc.Routes[sandboxID] = map[string][]secretroute.Grant{}
		}
		doc.Routes[sandboxID][sentinel] = grants
	}
	for sandboxID, sentinels := range onDisk.Routes {
		for sentinel, raw := range sentinels {
			grants, notes, err := persistedGrants(doc.Version, raw)
			if err != nil {
				return secretsDoc{}, nil, fmt.Errorf("parse %s: routes of a sentinel of %s: %w", path, sandboxID, err)
			}
			for _, note := range notes {
				note.sandbox = sandboxID
				docNotes = append(docNotes, note)
			}
			set(sandboxID, sentinel, grants)
		}
	}
	// Routes moved aside go back where secretsFileOf took them from.
	// One that names a grant or list its sentinel no longer has belongs to
	// nothing it can widen, and is left out.
	for _, aside := range []map[string]map[string][]persistedPlacedRoute{onDisk.BodyRoutes, onDisk.WebSocketRoutes, onDisk.GitRoutes, onDisk.StrictMethodRoutes, onDisk.SSHRoutes} {
		for sandboxID, sentinels := range aside {
			for sentinel, placed := range sentinels {
				grants := doc.Routes[sandboxID][sentinel]
				for _, p := range placed {
					if p.Grant < 0 || p.Grant >= len(grants) || p.List < 0 || p.List >= len(grants[p.Grant].Lists) {
						continue
					}
					list := &grants[p.Grant].Lists[p.List]
					if p.Route.retired {
						docNotes = append(docNotes, secretsDocNote{msg: "a stored route list now refuses every request because it contained a blocked or judged route", sandbox: sandboxID, binding: grants[p.Grant].Binding})
						*list = secretroute.RefusingList()
						continue
					}
					if len(*list) == 1 && len((*list)[0].Hosts) == 0 {
						continue
					}
					held, err := heldList(append(*list, p.Route.route))
					if err != nil {
						docNotes = append(docNotes, secretsDocNote{msg: refusedListNote, sandbox: sandboxID, binding: grants[p.Grant].Binding, detail: err.Error()})
					}
					*list = held
				}
			}
		}
	}
	if doc.Version < 2 {
		for sandboxID, sentinels := range doc.Clients {
			for _, sentinel := range sentinels {
				if _, ok := doc.Routes[sandboxID][sentinel]; !ok {
					set(sandboxID, sentinel, anyHost)
				}
			}
		}
	}
	return doc, docNotes, nil
}

func writeJSONAtomic(path string, value any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, 0o600)
}

// secretResolver implements proxy.SecretResolver by calling the control-plane
// resolve endpoint with the scoped token from ResolveContextFile. It reads the
// context file per call so token refreshes take effect without a restart.
type secretResolver struct {
	contextPath string
	client      *http.Client
	// gateClient carries a sandbox's calls to the discobox API (gate.go).
	gateClient *http.Client

	// sentinelRoutes are the grants a sentinel is held to, by sandbox, as
	// SecretsFile last said (secretsDoc.Routes).
	routesMu       sync.RWMutex
	sentinelRoutes map[string]map[string][]secretroute.Grant
	// policy is the publisher of SecretsFile, set before the proxy serves:
	// a refusal names its credential from the document it last applied
	// (credentialReason). Nil names none.
	policy *policyPublisher
}

// credentialReason leads a refusal's reason with the variables the refused
// sentinel is delivered in, as the document the proxy last applied says
// (secretsDoc.Environment): `discobox-access list` shows each beside its
// credential's name, which the pool is never told, so whoever reads the
// refusal can find whose routes to look at. A credential delivered in no
// variable (one its harness reads from a file) keeps the reason as it is.
func (r *secretResolver) credentialReason(sandboxID, sentinel, reason string) string {
	var names []string
	for variable, delivered := range r.policy.appliedDoc().Environment[sandboxID] {
		if delivered == sentinel {
			names = append(names, secretroute.Safe(variable))
		}
	}
	if len(names) == 0 {
		return reason
	}
	slices.Sort(names)
	return strings.Join(names, ", ") + ": " + reason
}

func (r *secretResolver) setSentinelRoutes(routes map[string]map[string][]secretroute.Grant) {
	r.routesMu.Lock()
	defer r.routesMu.Unlock()
	r.sentinelRoutes = routes
}

// stageSentinelRoutes installs next while keeping the current routes of every
// sentinel next does not name, for the moment the sentinel set takes to catch
// up with it. setSentinelRoutes(next) then drops them.
func (r *secretResolver) stageSentinelRoutes(next map[string]map[string][]secretroute.Grant) {
	r.routesMu.Lock()
	defer r.routesMu.Unlock()
	staged := make(map[string]map[string][]secretroute.Grant, len(next)+len(r.sentinelRoutes))
	for sandboxID, sentinels := range next {
		staged[sandboxID] = maps.Clone(sentinels)
	}
	for sandboxID, sentinels := range r.sentinelRoutes {
		for sentinel, routes := range sentinels {
			if _, ok := staged[sandboxID][sentinel]; ok {
				continue
			}
			if staged[sandboxID] == nil {
				staged[sandboxID] = map[string][]secretroute.Grant{}
			}
			staged[sandboxID][sentinel] = routes
		}
	}
	r.sentinelRoutes = staged
}

func (r *secretResolver) heldGrants(sandboxID, sentinel string) []secretroute.Grant {
	r.routesMu.RLock()
	defer r.routesMu.RUnlock()
	return r.sentinelRoutes[sandboxID][sentinel]
}

func newSecretResolver(root layout.Root, projectID, poolID string) *secretResolver {
	return &secretResolver{
		contextPath: root.ProxyResolveContextFile(projectID, poolID),
		client:      controlPlaneHTTPClient(),
		gateClient:  gateHTTPClient(),
	}
}

// controlPlaneHTTPClient builds the client the proxy unit uses to reach the
// control plane: same URL and same transport resolution as the agent itself,
// which the unit inherits from the unit environment file.
func controlPlaneHTTPClient() *http.Client {
	client := &http.Client{Timeout: resolveHTTPTimeout}
	if url := strings.TrimSpace(os.Getenv(envControlPlaneURL)); url != "" {
		if _, resolved, err := wire.HTTPClient(url, resolveHTTPTimeout); err == nil {
			client = resolved
		}
	}
	return client
}

type resolveRequestBody struct {
	SSH bool `json:"ssh,omitempty"`
	// Port is an SSH key's destination port, which its routes must open.
	Port      int    `json:"port,omitempty"`
	SandboxID string `json:"sandboxId"`
	Sentinel  string `json:"sentinel"`
	Host      string `json:"host"`
}

type resolveResponseBody struct {
	Status    string     `json:"status"`
	Value     string     `json:"value"`
	ExpiresAt *time.Time `json:"expiresAt"`
	// SecretID is the secret the value is, which the proxy records on every
	// request it swaps the value into (ADR 26-10-01-240). Empty from a control
	// plane that predates it.
	SecretID string `json:"secretId"`
	// ValueGeneration names the value (proxy.SecretResolveResult.Generation).
	// Empty from a control plane that predates it.
	ValueGeneration string `json:"valueGeneration"`
	// ReportScope names the requests that answer for the credential, which the
	// proxy reports a refusal or an acceptance of and no others
	// (ADR 26-10-13-595). Absent is every request.
	ReportScope []reportRuleBody `json:"reportScope,omitempty"`
}

type reportRuleBody struct {
	Host  string   `json:"host"`
	Paths []string `json:"paths,omitempty"`
	// Statuses are those besides 401 that refuse the credential on a request
	// the rule covers (ADR 26-12-01-379 §1). Absent from a control plane
	// that predates them, which leaves a 401 alone.
	Statuses []int `json:"statuses,omitempty"`
}

// rejectionRequestBody reports what an upstream made of a credential this pool
// swapped in. It carries the sentinel, never the value (ADR 0132 §2).
type rejectionRequestBody struct {
	SandboxID string `json:"sandboxId"`
	Sentinel  string `json:"sentinel"`
	Host      string `json:"host"`
	Outcome   string `json:"outcome"`
	// ValueGeneration is that of the value the upstream answered for, which
	// the control plane handed out with it; left out when it did not, so a
	// control plane that predates it is sent nothing it does not know.
	ValueGeneration string `json:"valueGeneration,omitempty"`
}

func (r *secretResolver) Resolve(ctx context.Context, req proxy.SecretResolveRequest) (proxy.SecretResolveResult, error) {
	if req.ClientID == EngineClientID {
		return r.resolveDriverKey(ctx, req)
	}
	rc, err := readResolveContext(r.contextPath)
	if err != nil || rc.Token == "" || rc.ControlPlaneURL == "" || rc.PoolID == "" {
		// No usable credential yet says nothing about the sandbox's: it is
		// transient, so the request is held while the pool agent writes one,
		// and never sent with its sentinel (ADR 26-11-17-078 §1).
		return proxy.SecretResolveResult{}, errors.New("resolve secret: no control plane credential yet")
	}
	url := fmt.Sprintf("%s/api/pool-agent/%s/resolve-sandbox-secret", rc.ControlPlaneURL, rc.PoolID)
	payload, err := json.Marshal(resolveRequestBody{SandboxID: req.ClientID, Sentinel: req.Sentinel, Host: req.Host, SSH: req.SSH, Port: req.Port})
	if err != nil {
		return proxy.SecretResolveResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return proxy.SecretResolveResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+rc.Token)
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return proxy.SecretResolveResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError || resolveStatusTransient(resp.StatusCode) {
		// No answer about the credential, only about the control plane or the
		// pool's own assertion: treat it as transient, not an authoritative
		// denial, so a cached value keeps serving until its grant expires and
		// a request with nothing cached is held and then refused rather than
		// sent with its sentinel (ADR 26-10-14-482 §2, ADR 26-11-17-078 §1).
		return proxy.SecretResolveResult{}, fmt.Errorf("resolve secret: control plane returned %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		// Not found / forbidden: the control plane's answer about the
		// sandbox or its credential. Leave the sentinel in place.
		return proxy.SecretResolveResult{}, proxy.ErrSecretResolveDenied
	}
	var out resolveResponseBody
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return proxy.SecretResolveResult{}, err
	}
	if out.Status != "approved" || out.Value == "" {
		return proxy.SecretResolveResult{}, proxy.ErrSecretResolveDenied
	}
	result := proxy.SecretResolveResult{Value: out.Value, SecretID: out.SecretID, Generation: out.ValueGeneration}
	for _, rule := range out.ReportScope {
		result.ReportScope = append(result.ReportScope, proxy.SecretReportRule{Host: rule.Host, Paths: rule.Paths, Statuses: rule.Statuses})
	}
	if out.ExpiresAt != nil {
		result.ExpiresAt = *out.ExpiresAt
	}
	return result, nil
}

type resolveRawRequestBody struct {
	SandboxID string `json:"sandboxId"`
	Sentinel  string `json:"sentinel"`
}

type resolveRawResponseBody struct {
	Status    string     `json:"status"`
	Value     string     `json:"value"`
	ExpiresAt *time.Time `json:"expiresAt"`
	SecretID  string     `json:"secretId"`
	BindingID string     `json:"bindingId"`
}

// ResolveRaw asks the control plane for the value of one of a sandbox's raw
// bindings, by the sentinel that is its handle (ADR 26-10-27-840). The value
// is held in memory by the proxy, to hand the sandbox and to watch its
// requests for, and is never written or logged. An answer about the control
// plane rather than the binding is an error, so a value already held keeps
// standing; one about the binding — any other refusal, or not approved — is a
// denial.
func (r *secretResolver) ResolveRaw(ctx context.Context, req proxy.SecretRawRequest) (proxy.SecretRawResult, error) {
	rc, err := readResolveContext(r.contextPath)
	if err != nil || rc.Token == "" || rc.ControlPlaneURL == "" || rc.PoolID == "" {
		return proxy.SecretRawResult{}, errors.New("resolve raw secret: no control plane credential yet")
	}
	url := fmt.Sprintf("%s/api/pool-agent/%s/resolve-sandbox-raw-secret", rc.ControlPlaneURL, rc.PoolID)
	payload, err := json.Marshal(resolveRawRequestBody{SandboxID: req.ClientID, Sentinel: req.Sentinel})
	if err != nil {
		return proxy.SecretRawResult{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return proxy.SecretRawResult{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+rc.Token)
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return proxy.SecretRawResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= http.StatusInternalServerError || resolveStatusTransient(resp.StatusCode) {
		return proxy.SecretRawResult{}, fmt.Errorf("resolve raw secret: control plane returned %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return proxy.SecretRawResult{}, proxy.ErrSecretResolveDenied
	}
	var out resolveRawResponseBody
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return proxy.SecretRawResult{}, err
	}
	if out.Status != "approved" || out.Value == "" {
		return proxy.SecretRawResult{}, proxy.ErrSecretResolveDenied
	}
	result := proxy.SecretRawResult{Value: out.Value, SecretID: out.SecretID, BindingID: out.BindingID}
	if out.ExpiresAt != nil {
		result.ExpiresAt = *out.ExpiresAt
	}
	return result, nil
}

type gatewayHeadersBody struct {
	SandboxID string   `json:"sandboxId"`
	Gateway   string   `json:"gateway"`
	Env       []string `json:"env"`
}

type gatewayHeadersResponse struct {
	Values map[string]string `json:"values"`
}

// ResolveGatewayHeaders asks the control plane for the server environment
// values a sandbox's gateway sets headers from (ADR 26-10-16-470 §4). The
// control plane checks the sandbox is this pool's, that its project's gateway
// is one the server configuration file keeps (ADR 26-10-17-271 §3), and that
// it names each variable; any answer but 200 is no answer, which the
// proxy holds the request on rather than sending it without its headers.
func (r *secretResolver) ResolveGatewayHeaders(ctx context.Context, req proxy.GatewayHeadersRequest) (map[string]string, error) {
	rc, err := readResolveContext(r.contextPath)
	if err != nil || rc.Token == "" || rc.ControlPlaneURL == "" || rc.PoolID == "" {
		return nil, errors.New("resolve gateway headers: no control plane credential yet")
	}
	url := fmt.Sprintf("%s/api/pool-agent/%s/resolve-gateway-headers", rc.ControlPlaneURL, rc.PoolID)
	payload, err := json.Marshal(gatewayHeadersBody{SandboxID: req.ClientID, Gateway: req.Gateway, Env: req.Env})
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+rc.Token)
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("resolve gateway headers: control plane returned %d", resp.StatusCode)
	}
	var out gatewayHeadersResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Values, nil
}

// resolveStatusTransient reports whether a status below 500 says the resolve
// was not answered rather than answered no: the request timed out, came too
// early, or was rate limited, or the control plane did not take the pool's own
// assertion. Asked again, any of them can be approved.
//
// A 401 is only ever about the caller (ADR 26-11-17-078): an assertion that
// expired across a host sleep, or was minted by a guest whose clock lags, is
// replaced by the pool agent within seconds, and every ask re-reads it. A
// revoked pool gets the same 401 and is not told apart; it has no sandboxes
// left to answer (§4).
func resolveStatusTransient(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return true
	}
	return false
}

// Report tells the control plane what an upstream made of a value this resolver
// handed out.
func (r *secretResolver) Report(ctx context.Context, req proxy.SecretReportRequest) error {
	if req.ClientID == EngineClientID {
		// The driver's key is the provider's, which no sandbox's report
		// is about: the engine's own driver says what its service made of it.
		return nil
	}
	rc, err := readResolveContext(r.contextPath)
	if err != nil || rc.Token == "" || rc.ControlPlaneURL == "" || rc.PoolID == "" {
		return nil
	}
	payload, err := json.Marshal(rejectionRequestBody{
		SandboxID: req.ClientID,
		Sentinel:  req.Sentinel,
		Host:      req.Host,
		Outcome:   string(req.Outcome),

		ValueGeneration: req.Generation,
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("%s/api/pool-agent/%s/sandbox-secret-rejections", rc.ControlPlaneURL, rc.PoolID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+rc.Token)
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("report rejected secret: control plane returned %d", resp.StatusCode)
	}
	return nil
}

// Authorize decides whether a request may carry the credentials its sentinels
// stand for, before any of them is resolved. Every sentinel holds the request
// to the grants it was sent with (ADR 26-11-03-329 §3,
// secretroute.DecideGrants): some grant that has not lapsed by this pool's
// clock must allow it, as each of that grant's route lists must (ADR
// 26-10-27-880 §4) — in each, it must fall on an open route and on no
// blocked one (ADR 26-11-23-665). An addition therefore stops
// allowing at its expiry, whether or not the delivery that removes it has
// landed. A sentinel with no grants is sent nowhere. The first refusal is the
// answer; nothing is asked of the control plane.
//
// A sentinel is held to every use the request makes of it, its headers and
// each body place it stands at (secretroute.Request.At), and one grant must
// allow them all: two grants each allowing one use allow neither together.
// A sentinel in a WebSocket message (req.Message) is held the same way to
// each place it stands in the message (ADR 26-11-06-442 §2).
func (r *secretResolver) Authorize(_ context.Context, req proxy.SecretAuthorizeRequest) (proxy.SecretVerdict, error) {
	now := time.Now()
	uses := map[string][]string{}
	var order []string
	use := func(sentinel, at string) {
		if _, ok := uses[sentinel]; !ok {
			order = append(order, sentinel)
		}
		if !slices.Contains(uses[sentinel], at) {
			uses[sentinel] = append(uses[sentinel], at)
		}
	}
	for _, sentinel := range req.Sentinels {
		use(sentinel, secretroute.InHeaders)
	}
	for _, place := range req.Places {
		use(place.Sentinel, place.At)
	}
	for _, sentinel := range order {
		if allowed, reason := secretroute.DecideGrants(r.heldGrants(req.ClientID, sentinel), now, secretroute.Request{
			Method:  req.Method,
			Host:    req.Host,
			URL:     req.URL,
			Header:  req.Header,
			Body:    req.Body,
			At:      uses[sentinel],
			Message: req.Message,
			SSH:     req.SSH,
			Port:    req.Port,
		}); !allowed {
			// A message's refusal is a WebSocket close reason, cut at 123
			// bytes: the variables would push out the route it names.
			if req.Message == nil {
				reason = r.credentialReason(req.ClientID, sentinel, reason)
			}
			return proxy.SecretVerdict{Reason: reason}, nil
		}
	}
	return proxy.SecretVerdict{Allow: true}, nil
}

// BodyPlaces are the body places some live grant of the client's sentinels
// names for a request (secretroute.BodyPlaces): what the proxy reads its body
// for. It asks nothing of the control plane.
func (r *secretResolver) BodyPlaces(_ context.Context, req proxy.SecretPlacesRequest) []string {
	r.routesMu.RLock()
	defer r.routesMu.RUnlock()
	var grants []secretroute.Grant
	for _, held := range r.sentinelRoutes[req.ClientID] {
		grants = append(grants, held...)
	}
	return secretroute.BodyPlaces(grants, time.Now(), secretroute.Request{Method: req.Method, Host: req.Host, URL: req.URL})
}

// InspectsMessages reports whether some live grant of the client's
// sentinels has an open WebSocket route covering an upgrade request
// (secretroute.WebSocketCandidate): whether the proxy reads its connection's
// messages. It asks nothing of the control plane.
func (r *secretResolver) InspectsMessages(_ context.Context, req proxy.SecretPlacesRequest) bool {
	r.routesMu.RLock()
	defer r.routesMu.RUnlock()
	for _, held := range r.sentinelRoutes[req.ClientID] {
		if secretroute.WebSocketCandidate(held, time.Now(), secretroute.Request{Method: req.Method, Host: req.Host, URL: req.URL}) {
			return true
		}
	}
	return false
}

func readResolveContext(path string) (resolveContext, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return resolveContext{}, err
	}
	var rc resolveContext
	if err := json.Unmarshal(data, &rc); err != nil {
		return resolveContext{}, err
	}
	return rc, nil
}

// policyPublisher owns the per-client policy the running proxy enforces.
// Two sources feed it and neither can be applied alone, because ApplyConfig
// replaces the whole of it:
//
//   - SecretsFile, each sandbox's sentinels and the allow list of each
//     restricted one, written by the pool-agent process as sandboxes come and
//     go and as their egress policy changes (ADR 26-10-01-032).
//   - host trusts, the pins people approved for this pool's sandboxes
//     (hostTrusts, ADR 0149).
//
// Holding them here is what lets a newly approved pin take effect the instant
// it is known: publishing is a function call rather than a file the proxy has
// to notice.
type policyPublisher struct {
	server  *proxy.Server
	base    proxy.Config
	onError func(error)

	mu     sync.Mutex
	file   secretsDoc
	trusts []proxy.HostTrust
	// applied is SecretsFile as the running proxy last took it: what it
	// swaps and enforces now, which file may be ahead of while an apply is
	// failing. The credentials broker reports a grant delivered only once it
	// is here (ADR 26-12-04-514 §2).
	applied secretsDoc
	// applyMu makes each publish one read-and-apply, so two that race cannot
	// land an older reading of the sources over a newer one.
	applyMu sync.Mutex
}

func newPolicyPublisher(server *proxy.Server, base proxy.Config, onError func(error)) *policyPublisher {
	return &policyPublisher{server: server, base: base, onError: onError}
}

// setFile records SecretsFile's sentinel sets and egress policies and
// republishes.
func (p *policyPublisher) setFile(doc secretsDoc) {
	p.mu.Lock()
	p.file = doc
	p.mu.Unlock()
	p.publish()
}

// setTrusts records the pool's live host trusts and republishes.
func (p *policyPublisher) setTrusts(trusts []proxy.HostTrust) {
	p.mu.Lock()
	p.trusts = trusts
	p.mu.Unlock()
	p.publish()
}

// publish applies every source to the running proxy.
func (p *policyPublisher) publish() {
	if err := p.apply(); err != nil && p.onError != nil {
		p.onError(err)
	}
}

// loadFile applies SecretsFile as it stands before the proxy serves anything,
// and says when it cannot. A restricted sandbox's allow list is in that file,
// and the proxy filters only the clients it has a policy for, so serving
// before it is applied — or after reading it failed — would let every
// restricted sandbox out unfiltered (ADR 26-10-01-032 §6). A missing file is
// a pool with no sandboxes yet, not a failure.
//
// The sentinels' routes are staged and set around the publish in the order
// the watcher keeps (watchSecretsFile), so no sentinel is ever swappable
// without the routes it was written with (ADR 26-10-02-924).
func (p *policyPublisher) loadFile(path string, resolver *secretResolver) error {
	doc, notes, err := loadSecretsDoc(path)
	if err != nil {
		return fmt.Errorf("read proxy policy file: %w", err)
	}
	logSecretsDocNotes(path, notes)
	if resolver != nil {
		resolver.stageSentinelRoutes(doc.Routes)
	}
	p.mu.Lock()
	p.file = doc
	p.mu.Unlock()
	if err := p.apply(); err != nil {
		return fmt.Errorf("apply proxy policy file: %w", err)
	}
	if resolver != nil {
		resolver.setSentinelRoutes(doc.Routes)
	}
	markSecretsApplied(path, doc)
	return nil
}

// apply applies every source to the running proxy. A failed apply leaves the
// proxy on the last policy it took.
func (p *policyPublisher) apply() error {
	p.applyMu.Lock()
	defer p.applyMu.Unlock()
	p.mu.Lock()
	merged := make(map[string][]string, len(p.file.Clients))
	for clientID, sentinels := range p.file.Clients {
		merged[clientID] = append([]string(nil), sentinels...)
	}
	generations := make(map[string]map[string]string, len(p.file.Generations))
	for clientID, bySentinel := range p.file.Generations {
		generations[clientID] = maps.Clone(bySentinel)
	}
	raw := make(map[string][]string, len(p.file.Raw))
	for clientID, sentinels := range p.file.Raw {
		for sentinel := range sentinels {
			raw[clientID] = append(raw[clientID], sentinel)
		}
		slices.Sort(raw[clientID])
	}
	// Each SSH identity's handle, to the binding its audit rows name.
	ssh := make(map[string]map[string]string, len(p.file.SSH))
	for clientID, identities := range p.file.SSH {
		for handle, identity := range identities {
			if identity.RawFile == "" {
				if ssh[clientID] == nil {
					ssh[clientID] = map[string]string{}
				}
				ssh[clientID][handle] = identity.BindingID
			}
		}
	}
	allowlist := make(map[string][]string, len(p.file.Egress))
	for clientID, allow := range p.file.Egress {
		allowlist[clientID] = append([]string(nil), allow...)
	}
	passthrough := make(map[string][]string, len(p.file.Passthrough))
	for clientID, hosts := range p.file.Passthrough {
		passthrough[clientID] = slices.Clone(hosts)
	}
	gateways := make(map[string][]gateway.Route, len(p.file.Gateways))
	for clientID, routes := range p.file.Gateways {
		gateways[clientID] = slices.Clone(routes)
	}
	usage := make(map[string][]modelusage.Route, len(p.file.Usage))
	for clientID, routes := range p.file.Usage {
		// A route in a format this proxy does not read, from a newer
		// control plane, is left out rather than refusing the whole policy.
		for _, route := range routes {
			if normalized, err := modelusage.Normalize(route); err == nil {
				usage[clientID] = append(usage[clientID], normalized)
			}
		}
	}
	destinations := egress.MergeDestinations(slices.Collect(maps.Values(p.file.Destinations))...)
	slices.Sort(destinations.Allowed)
	trusts := p.trusts
	file := p.file
	p.mu.Unlock()

	cfg := p.base
	// Keep the swap tuning (TTLs, refresh interval, query scanning) from the
	// startup config; only the sentinel client set changes per apply.
	cfg.Secrets = p.base.Secrets
	cfg.Secrets.Clients = secretClients(merged, raw, ssh, generations)
	cfg.Trusts = trusts
	cfg.Allowlist = proxy.AllowlistConfig{Clients: allowlist}
	cfg.Passthrough = proxy.PassthroughConfig{Clients: passthrough}
	cfg.Gateways = proxy.GatewaysConfig{Clients: gateways}
	cfg.Usage = proxy.UsageConfig{Clients: usage}
	cfg.Destinations = destinations
	if err := p.server.ApplyConfig(cfg); err != nil {
		return err
	}
	// A document read from SecretsFile is never changed once read, so it is
	// kept as it is.
	p.mu.Lock()
	p.applied = file
	p.mu.Unlock()
	return nil
}

// appliedDoc is SecretsFile as the running proxy last took it. A nil
// publisher, which serves no proxy, has applied nothing.
func (p *policyPublisher) appliedDoc() secretsDoc {
	if p == nil {
		return secretsDoc{}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.applied
}

// watchSecretsFile watches SecretsFile and feeds its sentinel sets to the
// publisher. It uses fsnotify so a sentinel push takes effect immediately
// (rather than after a poll interval), with a slow ticker backstop in case an
// event is missed.
func watchSecretsFile(ctx context.Context, publisher *policyPublisher, resolver *secretResolver, path string) {
	onError := publisher.onError
	var lastMod time.Time
	apply := func() {
		info, err := os.Stat(path)
		if err != nil {
			if !os.IsNotExist(err) && onError != nil {
				onError(err)
			}
			return
		}
		if !info.ModTime().After(lastMod) {
			return
		}
		doc, notes, err := loadSecretsDoc(path)
		if err != nil {
			// Keep egress enforcement and stop resolving cached sentinels until
			// a valid snapshot is published.
			resolver.setSentinelRoutes(nil)
			if onError != nil {
				onError(err)
			}
			return
		}
		// A sentinel's routes bound where it may be swapped, so it is never
		// swappable without the ones it was written with (ADR 26-10-02-924):
		// the new routes go in before the sentinel set moves — keeping the old
		// routes of any sentinel on its way out — and only once it has moved
		// are those dropped. Either order alone leaves a moment in which a
		// sentinel arriving, or one leaving, reads as having no routes.
		logSecretsDocNotes(path, notes)
		resolver.stageSentinelRoutes(doc.Routes)
		publisher.setFile(doc)
		resolver.setSentinelRoutes(doc.Routes)
		lastMod = info.ModTime()
		if publisher.appliedDoc().Serial == doc.Serial {
			markSecretsApplied(path, doc)
		}
	}
	apply()

	// SecretsFile is written atomically (write temp + rename), so watch the
	// containing directory for the rename rather than the file itself.
	watcher, err := fsnotify.NewWatcher()
	if err == nil {
		if addErr := watcher.Add(filepath.Dir(path)); addErr != nil {
			_ = watcher.Close()
			watcher = nil
			if onError != nil {
				onError(fmt.Errorf("watch secrets dir: %w", addErr))
			}
		}
	} else if onError != nil {
		onError(fmt.Errorf("create secrets watcher: %w", err))
	}
	if watcher == nil {
		pollSecretsFile(ctx, apply) // fall back to polling when fsnotify is unavailable
		return
	}
	defer watcher.Close()

	// Backstop the event stream in case an event is dropped.
	ticker := time.NewTicker(secretsBackstopInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case event := <-watcher.Events:
			if filepath.Clean(event.Name) == filepath.Clean(path) {
				apply()
			}
		case watchErr := <-watcher.Errors:
			if watchErr != nil && onError != nil {
				onError(watchErr)
			}
		case <-ticker.C:
			apply()
		}
	}
}

// pollSecretsFile applies the secrets file on a fixed interval. It is the
// fallback when an fsnotify watcher cannot be established.
func pollSecretsFile(ctx context.Context, apply func()) {
	ticker := time.NewTicker(secretsPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			apply()
		}
	}
}

// secretClients is each client's sentinels, raw sentinels and value
// generations as the proxy takes them. A client with neither kind of sentinel
// is left out.
func secretClients(byClient, rawByClient map[string][]string, sshByClient map[string]map[string]string, generations map[string]map[string]string) []proxy.SecretClient {
	all := make(map[string]struct{}, len(byClient))
	for _, group := range []map[string][]string{byClient, rawByClient} {
		for clientID := range group {
			all[clientID] = struct{}{}
		}
	}
	for clientID := range sshByClient {
		all[clientID] = struct{}{}
	}
	clients := make([]proxy.SecretClient, 0, len(all))
	for clientID := range all {
		sentinels, raw, ssh := byClient[clientID], rawByClient[clientID], sshByClient[clientID]
		if len(sentinels)+len(raw)+len(ssh) == 0 {
			continue
		}
		clients = append(clients, proxy.SecretClient{
			ClientID: clientID, Sentinels: sentinels, Raw: raw, SSHHandles: ssh,
			Generations: generations[clientID], Exchanges: clientID == EngineClientID,
		})
	}
	return clients
}
