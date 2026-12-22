package sandboxruntime

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/pool-agent/sandboxtoken"
)

// A sandbox materializes its own sources (ADR 0126 §4): the pool says, in the
// runtime-config document, where each source's origin is served, what is
// pinned and where its checkout belongs, and the sandbox agent clones it,
// as the checkout's owner, in its own namespace. The pool runs no git in a
// sandbox's checkout and binds no origin into it.
//
// What the pool still owns is settling (ADR 0055): a sandbox's spec is final
// only once its primary source's project layer has been read, and a source is
// marked delivered — which is what opens the sandbox's readiness gate — only
// then. The layer is read by asking the sandbox, never by reading its tree.

const (
	// originTokenTTL is how long a source's origin token lives, and
	// originTokenRenewBefore how close to its end the pool issues the next.
	// Deciding the document renews it, and the status poll decides it every
	// fifteen seconds for a running sandbox, so a token is replaced long
	// before a fetch could meet an expired one.
	originTokenTTL         = 24 * time.Hour
	originTokenRenewBefore = 12 * time.Hour

	// sourceStatePollInterval is how often a create asks the sandbox how far
	// its sources have converged while it waits for them.
	sourceStatePollInterval = 500 * time.Millisecond
	// sourceSettleTimeout bounds that wait. It outlasts the sandbox agent's
	// own bound on one source's clone, so the agent's verdict arrives first.
	sourceSettleTimeout = 35 * time.Minute
	// sourceWaitingTimeout bounds a source the sandbox has not begun to clone
	// at all: its agent tries as soon as a document names it, so one that is
	// still waiting this long after has an origin with nothing in it.
	sourceWaitingTimeout = 2 * time.Minute
	// sourceFailureLimit is how many attempts in a row the sandbox may fail
	// to clone a source before the create gives up on it. The agent goes on
	// retrying either way; a create that waits on a source that will not come
	// fails rather than hanging.
	sourceFailureLimit = 3
	// sourceProjectLayerRetryTimeout bounds how long a create goes on asking
	// the sandbox for its primary source's project layer while the answer is
	// one that can change: the sandbox unreachable, refusing the pool's token,
	// or failing. The /sources wait before it already retries the same way, so
	// one failed read no longer fails a create that has its sources in place.
	sourceProjectLayerRetryTimeout = time.Minute
	// sourceFinalPhaseTimeout bounds the report the settle wait ends on.
	sourceFinalPhaseTimeout = 5 * time.Second

	// sandboxLabelProjectLayer is the digest of the project layer a
	// container's bootstrap was built from, empty for none. Settling compares
	// it with the layer the sandbox reads from its delivered source: the
	// container says what it was built from, so a rebuild that failed part way
	// is still seen as owed.
	sandboxLabelProjectLayer = "discobox.project_layer"
)

// Source states as the sandbox agent reports them
// (sandbox-agent/sourceconverge).
const (
	sourceStateWaiting      = "waiting"
	sourceStateCloning      = "cloning"
	sourceStateMaterialized = "materialized"
	sourceStateFailed       = "failed"

	// sourceWaitingOnSandbox is a waiting source the sandbox itself is not
	// ready to clone (its git cannot take the origin's token yet), rather
	// than one whose origin has nothing in it. An agent that reports no
	// waitingOn predates it, and means the origin.
	sourceWaitingOnSandbox = "sandbox"
)

// sourceState is one source's convergence as the sandbox reports it.
type sourceState struct {
	Slug      string               `json:"slug"`
	State     string               `json:"state"`
	WaitingOn string               `json:"waitingOn,omitempty"`
	Commit    string               `json:"commit,omitempty"`
	Error     string               `json:"error,omitempty"`
	Progress  *sourceCloneProgress `json:"progress,omitempty"`
	Revision  int64                `json:"revision"`
	UpdatedAt time.Time            `json:"updatedAt"`
}

// sourceCloneProgress is how far a cloning source has got, as git reports it.
type sourceCloneProgress struct {
	Stage        string `json:"stage"`
	Objects      int64  `json:"objects,omitempty"`
	ObjectsTotal int64  `json:"objectsTotal,omitempty"`
	Bytes        int64  `json:"bytes,omitempty"`
}

// runtimeSources is the sandbox's sources as its document names them: where
// each checkout belongs, where its origin is served, and its pin. Whether each
// has been delivered, and its origin token, are carried over from prior, the
// document as recorded: a source is delivered once, and a token is the
// decision's to renew (refreshOriginTokens).
func (r *sandboxCore) runtimeSources(sandboxID string, sources []sandboxSource, prior []sandboxconfig.RuntimeSource) []sandboxconfig.RuntimeSource {
	before := make(map[string]sandboxconfig.RuntimeSource, len(prior))
	for _, source := range prior {
		before[source.Slug] = source
	}
	out := make([]sandboxconfig.RuntimeSource, 0, len(sources))
	for _, source := range sources {
		origin := r.sourceOriginURL(sandboxID, source)
		next := sandboxconfig.RuntimeSource{
			Slug:      source.slug,
			Target:    source.target,
			OriginURL: origin,
			Commit:    sourceBaseCommit(source.git),
			Delivered: before[source.slug].Delivered,
		}
		if previous := before[source.slug]; previous.OriginURL == origin {
			next.OriginToken = previous.OriginToken
		}
		out = append(out, next)
	}
	return out
}

// sourceOriginURL is where the sandbox fetches a source from: this pool's
// git-origins route, at the origins host its proxy answers, for every source
// a client delivers — into this pool's cache, or into the bare repository an
// earlier pool made for the sandbox — and the remote itself for a remote-URL
// source created before a pool cached Git, which the sandbox cloned directly.
func (r *sandboxCore) sourceOriginURL(sandboxID string, source sandboxSource) string {
	if poolServesOrigin(source.git) {
		return proxyagent.OriginURL(r.projectID, r.poolID, sandboxID, source.slug)
	}
	if remote, ok := source.git.URL.Get(); ok {
		return remote.String()
	}
	return ""
}

// poolServesOrigin reports whether a source's origin is this pool's to serve:
// one a client delivers, or one in a directory on the client's machine.
func poolServesOrigin(source workerapimodel.GitSource) bool {
	return gitSourceClientDelivers(source) || gitSourceHasOwnOrigin(source)
}

// refreshOriginTokens gives every source whose origin this pool serves a token
// that fetches it, keeping the one the document holds until it is near its
// end. The token is this pool's sandbox token, scope origin:fetch, which reads
// this sandbox's origins and nothing else (sandboxtoken).
func (r *sandboxCore) refreshOriginTokens(sandboxID string, doc *sandboxconfig.RuntimeConfig) error {
	if len(r.identityKey) == 0 {
		return nil
	}
	var verifier *sandboxtoken.Verifier
	for i := range doc.Sources {
		source := &doc.Sources[i]
		if !strings.HasPrefix(source.OriginURL, "https://"+proxyagent.OriginsHost+"/") {
			source.OriginToken = ""
			continue
		}
		if source.OriginToken != "" {
			if verifier == nil {
				public, _ := r.identityKey.Public().(ed25519.PublicKey)
				v, err := sandboxtoken.NewVerifier(public)
				if err != nil {
					return err
				}
				verifier = v
			}
			if claims, err := verifier.Verify(source.OriginToken); err == nil &&
				claims.SandboxID == sandboxID && time.Until(claims.Expires) > originTokenRenewBefore {
				continue
			}
		}
		token, err := sandboxtoken.Issue(r.identityKey, sandboxtoken.Claims{
			ProjectID: r.projectID,
			PoolID:    r.poolID,
			SandboxID: sandboxID,
			Scopes:    []string{sandboxtoken.ScopeOriginFetch},
		}, originTokenTTL)
		if err != nil {
			return fmt.Errorf("issue origin token for source %q: %w", source.Slug, err)
		}
		source.OriginToken = token
	}
	return nil
}

// settleSources finishes a create whose container is up: it waits for the
// sandbox to materialize every source its document names, reads the primary
// source's project layer from it, and either marks the sources delivered —
// which opens the sandbox's readiness gate — or reports that the container
// has to be rebuilt against a bootstrap that carries that layer (ADR 0055).
// The layer it read is recorded first, so the rebuild uses it.
//
// Nothing is settled while a push-delivered source's origin is still empty:
// the sandbox parks, and the resume create after the client's push settles it.
// A sandbox that is not running is left to the convergence after its next
// start (settleConverged), since only a running sandbox can answer.
func (r *sandboxCore) settleSources(ctx context.Context, sb *Sandbox, req *workerapimodel.PoolSandboxCreateRequest) (bool, error) {
	sandboxID := sb.SandboxID
	record, ok, err := r.readRuntimeConfig(sandboxID)
	if err != nil || !ok || record.Document.SourcesDelivered() || sb.Status != StatusRunning {
		return false, err
	}
	// Only a sandbox with a source left to settle reports checking one out: a
	// box with none, or whose sources were settled before, is past the step.
	r.publishSandboxPhase(ctx, sandboxID, PhaseMaterializingSource)
	sources := sandboxSources(r.paths, req)
	landed, err := r.pushedSourcesLanded(ctx, sandboxID, sources, resolveSandboxUser(r.paths, req))
	if err != nil || !landed {
		return false, err
	}
	// Delivered again, so a sandbox whose agent is backing off from an origin
	// that was empty until now goes again at once: a delivery wakes it, the
	// same document or not.
	if err := r.deliverRuntimeConfig(ctx, sandboxID, nil); err != nil {
		if errors.Is(err, ErrRuntimeConfigUnsupported) || errors.Is(err, ErrRuntimeConfigRefused) {
			return false, err
		}
		slog.WarnContext(ctx, "deliver sandbox runtime config before settling its sources", "sandboxId", sandboxID, "error", err)
	}
	dial, err := r.boxes.SandboxDialer(ctx, sandboxID, SandboxAgentPort)
	if err != nil {
		return false, err
	}
	labels := make(map[string]string, len(sources))
	for _, source := range sources {
		labels[source.slug] = sourceLabel(source)
	}
	if err := r.awaitSourcesMaterialized(ctx, dial, sandboxID, record.Document.Sources, labels); err != nil {
		return false, err
	}
	built, err := r.boxes.builtProjectLayer(ctx, sb)
	if err != nil {
		return false, err
	}
	// The primary's slug is the request's, not the record's: a record from
	// before it named the slug names none.
	primary := ""
	if _, hasPrimary := req.Config.Source.Get(); hasPrimary {
		primary = sources[0].slug
	}
	rebuild, err := r.settleProjectLayer(ctx, dial, sandboxID, primary, built, sourceProjectLayerRetryTimeout)
	if err != nil || rebuild {
		return rebuild, err
	}
	return false, r.markSourcesDelivered(ctx, sandboxID)
}

// settleConverged is settleSources for a running sandbox no create is waiting
// on — one started rather than created, such as an unarchived or imported
// sandbox, or a sandbox whose create stopped short of settling. The status
// poll calls it through ConvergeRuntimeConfig while the record names a source
// not yet delivered. It does not wait: a source the sandbox has not
// materialized yet is looked at again on the next poll. A project layer that
// needs the box made again is the runtime's (rebuildForProjectLayer): a
// container pool, with no create request in hand, removes the container for
// the control plane to recreate on the bootstrap the recorded layer now gives
// it; a machine pool makes the machine again in place from the bootstrap it
// kept.
func (r *sandboxCore) settleConverged(ctx context.Context, sb *Sandbox) error {
	held, ok, err := r.readRuntimeConfig(sb.SandboxID)
	if err != nil || !ok || held.Document.SourcesDelivered() {
		return err
	}
	dial, err := r.boxes.SandboxDialer(ctx, sb.SandboxID, SandboxAgentPort)
	if err != nil {
		return err
	}
	states, err := r.readSourceStates(ctx, dial, sb.SandboxID)
	if errors.Is(err, ErrSourceStatesUnsupported) {
		// Nothing this poll can do; the create that rebuilds the sandbox on a
		// current image says so.
		return nil
	}
	if err != nil {
		return err
	}
	for _, source := range held.Document.Sources {
		if states[source.Slug].State != sourceStateMaterialized {
			return nil
		}
	}
	// The sandbox may have cloned a pushed source the moment the push landed,
	// before the create that resumes it: its origin's HEAD has to name what
	// arrived before the source is settled, as the resume would have made it.
	if err := r.headPushedOrigins(ctx, sb.SandboxID, held.Document.Sources); err != nil {
		return err
	}
	built, err := r.boxes.builtProjectLayer(ctx, sb)
	if err != nil {
		return err
	}
	record, err := r.readProjectLayerRecord(sb.SandboxID)
	if err != nil || record.Source == nil {
		return err
	}
	// One read: the next poll is the retry, and a poll is not held up.
	rebuild, err := r.settleProjectLayer(ctx, dial, sb.SandboxID, *record.Source, built, 0)
	if err != nil {
		return err
	}
	if !rebuild {
		return r.markSourcesDelivered(ctx, sb.SandboxID)
	}
	return r.boxes.rebuildForProjectLayer(ctx, sb)
}

// settleProjectLayer reads the primary source's project layer from a sandbox
// whose sources are all materialized — none when primary, its slug, is empty
// — and reports whether the container, built with the layer whose digest is
// built, has to be rebuilt for it. A layer that calls for a rebuild is
// recorded, so the rebuild's bootstrap carries it. A read that fails in a way
// that can change is retried for up to retryFor (readSourceProjectLayer).
func (r *sandboxCore) settleProjectLayer(ctx context.Context, dial *Dialer, sandboxID, primary, built string, retryFor time.Duration) (bool, error) {
	var layer *sandboxconfig.ProjectLayer
	if primary != "" {
		var err error
		if layer, err = r.readSourceProjectLayer(ctx, dial, sandboxID, primary, retryFor); err != nil {
			return false, err
		}
	}
	if projectLayerDigest(layer) == built {
		return false, nil
	}
	return true, r.writeProjectLayerRecord(sandboxID, projectLayerRecord{Project: layer, Source: &primary})
}

// markSourcesDelivered tells the sandbox its spec is final and its sources
// delivered, which is what clears its readiness gate (ADR 0055).
func (r *sandboxCore) markSourcesDelivered(ctx context.Context, sandboxID string) error {
	return logRuntimeConfigFailure(ctx, sandboxID, r.deliverRuntimeConfig(ctx, sandboxID, func(doc *sandboxconfig.RuntimeConfig) {
		for i := range doc.Sources {
			doc.Sources[i].Delivered = true
		}
	}))
}

// pushedSourcesLanded reports whether every source a client delivers has
// arrived — its namespace of this pool's cache, or its own bare origin, holds
// a branch — and gives each one that has the HEAD its clone reads. It runs
// git in the pool's own repositories, never in the sandbox's checkout.
//
// A local source that an earlier pool served live from the developer's Git
// directory has a bare origin now, empty until a client pushes (ADR
// 26-10-10-545 §8). One the sandbox has not materialized waits for that push
// as a pushed source does; one it has is not asked about, because a sandbox
// whose sources are delivered never reaches this.
func (r *sandboxCore) pushedSourcesLanded(ctx context.Context, sandboxID string, sources []sandboxSource, user sandboxuser.User) (bool, error) {
	for _, source := range sources {
		if key := gitSourceCacheKey(source.git); key != "" {
			landed, err := r.cachedSourceLanded(ctx, key, sandboxID, source)
			if err != nil || !landed {
				if err == nil {
					slog.InfoContext(ctx, "source not delivered into its origin yet; the sandbox waits for it", "sandboxId", sandboxID, "slug", source.slug, "cacheKey", key)
				}
				return false, err
			}
			continue
		}
		if !gitSourceHasOwnOrigin(source.git) {
			continue
		}
		origin := r.sandboxOriginPath(sandboxID, source.slug)
		uid, gid := chownID(user.UID), chownID(user.GID)
		if !gitOriginHasRefs(ctx, origin, uid, gid) {
			// The client has not pushed yet: the sandbox parks until the push
			// is reported complete and create runs again (ADR 0001 §4).
			slog.InfoContext(ctx, "source not delivered into its origin yet; the sandbox waits for it", "sandboxId", sandboxID, "slug", source.slug)
			return false, nil
		}
		if err := ensureOriginHead(ctx, origin, source.git, uid, gid); err != nil {
			return false, fmt.Errorf("source %q origin: %w", source.slug, err)
		}
	}
	return true, nil
}

// cachedSourceLanded reports whether a cache-delivered source's namespace
// holds a branch, and points the namespace's HEAD at the source's own.
func (r *sandboxCore) cachedSourceLanded(ctx context.Context, key, sandboxID string, source sandboxSource) (bool, error) {
	path, release, err := r.gitCache.Use(ctx, key)
	if err != nil {
		return false, fmt.Errorf("source %q cache: %w", source.slug, err)
	}
	defer release()
	landed, err := r.gitCache.HasBranches(ctx, path, sandboxID, source.slug)
	if err != nil {
		return false, fmt.Errorf("source %q cache: %w", source.slug, err)
	}
	if !landed {
		return false, nil
	}
	if err := r.gitCache.EnsureHead(ctx, path, sandboxID, source.slug, gitSourceInitialBranch(source.git)); err != nil {
		return false, fmt.Errorf("source %q cache: %w", source.slug, err)
	}
	return true, nil
}

// headPushedOrigins points the HEAD of each of the sandbox's origins that has
// received a delivery at what arrived: a bare origin's as its owner
// (headOriginAtWhatArrived), and a cache namespace's in the cache. A source
// with neither is not delivered by a client.
func (r *sandboxCore) headPushedOrigins(ctx context.Context, sandboxID string, sources []sandboxconfig.RuntimeSource) error {
	caches, err := r.readSourceCaches(sandboxID)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if key := caches[source.Slug]; key != "" {
			path, release, err := r.gitCache.Use(ctx, key)
			if err != nil {
				return fmt.Errorf("source %q cache: %w", source.Slug, err)
			}
			err = r.gitCache.EnsureHead(ctx, path, sandboxID, source.Slug, "")
			release()
			if err != nil {
				return fmt.Errorf("source %q cache: %w", source.Slug, err)
			}
			continue
		}
		origin := r.sandboxOriginPath(sandboxID, source.Slug)
		info, err := os.Stat(origin)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		uid, gid := fileOwner(info)
		if err := headOriginAtWhatArrived(ctx, origin, uid, gid); err != nil {
			return fmt.Errorf("source %q origin: %w", source.Slug, err)
		}
	}
	return nil
}

// ErrSourceStatesUnsupported is a sandbox agent that cannot say how far its
// sources have converged: an image whose agent predates the route, or one with
// no source converger. Waiting on it would wait forever.
var ErrSourceStatesUnsupported = errors.New("the sandbox's image predates cloning its own sources; rebuild it on a current discobox base")

// awaitSourcesMaterialized waits until the sandbox reports every source named
// materialized. A source whose clone keeps failing, or that the sandbox never
// starts on, fails the wait with what the sandbox said.
//
// Each read is reported as the phase this wait is, naming the first source
// not yet materialized — by its entry in labels — and how far its clone has
// got. A clone of a large remote is minutes, and the phase published once
// as the wait began would age out of what a client counts as current long
// before it ends (#138).
func (r *sandboxCore) awaitSourcesMaterialized(ctx context.Context, dial *Dialer, sandboxID string, sources []sandboxconfig.RuntimeSource, labels map[string]string) (err error) {
	start := time.Now()
	// The record is the last report and is never cleared, so the wait ends
	// on a bare phase: a CLI that predates clone progress fails to decode a
	// record carrying it (ADR 0118), and only a create still waiting should.
	// A wait that settled every source ends on waiting_for_agent, not
	// materializing_source: the source step is over, and a box still
	// provisioning itself after it — fetching its bundles, say — is waiting
	// on its own agent, which every CLI decodes and names as the box coming
	// up (#1881). A new phase value would not do: an older CLI validates the
	// record and refuses one outside its enum. A wait that failed, or ran out
	// of time, stopped on a source, and its last phase says so.
	// It is sent however the create's context ended, and bounded on its own so
	// a control plane that stalls cannot hold the create's result. How long
	// the wait took is logged either way, so a create slow to settle is read
	// from the pool's journal (#2261).
	defer func() {
		if err != nil {
			// The error can carry the sandbox's text: bounded, as every
			// field it reports is below.
			slog.WarnContext(ctx, "sandbox did not materialize its sources", "sandboxId", sandboxID, "sources", len(sources), "waited", time.Since(start), "error", boundText(err.Error(), sandboxLogErrorLimit))
		} else {
			slog.InfoContext(ctx, "sandbox materialized its sources", "sandboxId", sandboxID, "sources", len(sources), "waited", time.Since(start))
		}
		final, cancel := context.WithTimeout(context.WithoutCancel(ctx), sourceFinalPhaseTimeout)
		defer cancel()
		phase := PhaseWaitingForAgent
		if err != nil {
			phase = PhaseMaterializingSource
		}
		r.publishSandboxPhase(final, sandboxID, phase)
	}()
	ctx, cancel := context.WithTimeout(ctx, sourceSettleTimeout)
	defer cancel()
	// The first failure seen may be from before this wait woke the agent, so
	// only a failure reported later counts, and only a run of them.
	firstSeen := map[string]sourceState{}
	failures := map[string]int{}
	// Why the sandbox last said it could not clone a source yet, for a wait
	// that ends on its deadline to give.
	var notReady string
	// What each source was last logged as: a source is logged each time the
	// sandbox reports it in a new state, or waiting on something new, not on
	// every poll and not each time its error text changes. Every field is the
	// sandbox's own text, so each is bounded before it is logged.
	logged := map[string]sourceState{}
	for {
		states, err := r.readSourceStates(ctx, dial, sandboxID)
		if errors.Is(err, ErrSourceStatesUnsupported) {
			return fmt.Errorf("sandbox %s: %w", sandboxID, err)
		}
		if err != nil {
			// The error can carry the sandbox's own answer: bounded, as
			// every field it reports is below.
			slog.WarnContext(ctx, "read sandbox source states", "sandboxId", sandboxID, "error", boundText(err.Error(), sandboxLogErrorLimit))
		}
		pending := 0
		if err == nil {
			// Only a read the sandbox answered says why it cannot clone yet.
			// One that failed — the create's deadline passing while it was in
			// flight — leaves the last reason standing, or the wait would end
			// on that deadline without it.
			notReady = ""
		}
		for _, source := range sources {
			state, ok := states[source.Slug]
			if last, logs := logged[source.Slug]; ok && (!logs || last.State != state.State || last.WaitingOn != state.WaitingOn) {
				logged[source.Slug] = state
				slog.InfoContext(ctx, "sandbox source state", "sandboxId", sandboxID, "slug", source.Slug,
					"state", boundText(state.State, sandboxLogWordLimit),
					"waitingOn", boundText(state.WaitingOn, sandboxLogWordLimit),
					"error", boundText(state.Error, sandboxLogErrorLimit),
					"waited", time.Since(start))
			}
			if ok && state.State == sourceStateMaterialized {
				continue
			}
			if pending == 0 {
				r.publishSandboxCloneProgress(ctx, sandboxID, cloneProgress(labels, source.Slug, state))
			}
			pending++
			if !ok {
				continue
			}
			first, seen := firstSeen[source.Slug]
			if !seen {
				firstSeen[source.Slug] = state
				first = state
			}
			switch {
			case state.State == sourceStateFailed && !state.UpdatedAt.Equal(first.UpdatedAt):
				failures[source.Slug]++
				firstSeen[source.Slug] = state
				if failures[source.Slug] >= sourceFailureLimit {
					return fmt.Errorf("materialize source %q: %s", source.Slug, state.Error)
				}
			// A source waiting on the sandbox itself (a git it is still
			// installing), not on an origin with nothing in it, is waited on
			// for as long as the create is.
			case state.State == sourceStateWaiting && state.WaitingOn == sourceWaitingOnSandbox:
				notReady = fmt.Sprintf("source %q: %s", source.Slug, state.Error)
			case state.State == sourceStateWaiting && time.Since(start) > sourceWaitingTimeout:
				return fmt.Errorf("materialize source %q: its origin %s has nothing to clone", source.Slug, source.OriginURL)
			}
		}
		if pending == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			if notReady != "" {
				return fmt.Errorf("wait for the sandbox to materialize its sources (%s): %w", notReady, ctx.Err())
			}
			return fmt.Errorf("wait for the sandbox to materialize its sources: %w", ctx.Err())
		case <-time.After(sourceStatePollInterval):
		}
	}
}

// sandboxLogErrorLimit and sandboxLogWordLimit bound the text a sandbox
// reports that a log line carries (boundText): its error, and its words for
// a source's state and what it waits on. The sandbox controls all of it, and
// the pool's journal is shared.
const (
	sandboxLogErrorLimit = 512
	sandboxLogWordLimit  = 64
)

// cloneProgress is what a status line says about a source the sandbox has not
// materialized: what it is, and how far its clone has got when the sandbox
// has said.
func cloneProgress(labels map[string]string, slug string, state sourceState) CloneProgress {
	clone := CloneProgress{Source: labels[slug]}
	if clone.Source == "" {
		clone.Source = slug
	}
	if progress := state.Progress; progress != nil && state.State == sourceStateCloning {
		clone.Stage = progress.Stage
		clone.Objects, clone.ObjectsTotal, clone.Bytes = progress.Objects, progress.ObjectsTotal, progress.Bytes
	}
	return clone
}

// sourceLabel names a source for a person waiting on its clone: a remote-URL
// source by its remote's host and path — "github.com/discobox-ai/discobox" —
// and a source from a checkout on the client's machine by that checkout's
// directory, since the pool's own origin URL for it means nothing to them.
func sourceLabel(source sandboxSource) string {
	// The client's path, in its own OS's spelling: a Windows client's has
	// backslashes, which filepath on this Linux pool does not split on.
	directory := strings.TrimRight(strings.TrimSpace(optString(source.git.LocalDirectory)), `/\`)
	if directory == "" {
		remote, ok := source.git.URL.Get()
		if !ok {
			// A cache-delivered remote-URL source carries its URL as its
			// remote alone.
			if parsed, err := url.Parse(strings.TrimSpace(optString(source.git.UpstreamUrl))); err == nil {
				remote, ok = *parsed, true
			}
		}
		if ok && remote.Host != "" {
			// The escaped path: a decoded one would carry whatever a %1b
			// in a URL declared by repository content spells.
			return remote.Host + strings.TrimSuffix(strings.TrimSuffix(remote.EscapedPath(), "/"), ".git")
		}
	}
	if cut := strings.LastIndexAny(directory, `/\`); cut >= 0 {
		directory = directory[cut+1:]
	}
	if directory != "" {
		return directory
	}
	return source.slug
}

// readSourceStates asks the sandbox how far each source has converged.
func (r *sandboxCore) readSourceStates(ctx context.Context, dial *Dialer, sandboxID string) (map[string]sourceState, error) {
	var body struct {
		Sources []sourceState `json:"sources"`
	}
	if err := r.getFromSandboxAgent(ctx, dial, sandboxID, "/sources", &body); err != nil {
		return nil, err
	}
	out := make(map[string]sourceState, len(body.Sources))
	for _, state := range body.Sources {
		out[state.Slug] = state
	}
	return out, nil
}

// readSourceProjectLayer asks the sandbox for a materialized source's project
// layer, nil when the source has none (ADR 0012 §7). A read the sandbox may
// answer differently next time (retryableSandboxAgentRead) is asked again
// until retryFor has passed; the error then says how many times it was asked.
func (r *sandboxCore) readSourceProjectLayer(ctx context.Context, dial *Dialer, sandboxID, slug string, retryFor time.Duration) (*sandboxconfig.ProjectLayer, error) {
	deadline := time.Now().Add(retryFor)
	for attempt := 1; ; attempt++ {
		var body struct {
			ProjectLayer json.RawMessage `json:"projectLayer"`
		}
		err := r.getFromSandboxAgent(ctx, dial, sandboxID, "/sources/"+slug+"/project-layer", &body)
		if err == nil {
			if len(body.ProjectLayer) == 0 || string(body.ProjectLayer) == "null" {
				return nil, nil
			}
			var layer sandboxconfig.ProjectLayer
			if err := json.Unmarshal(body.ProjectLayer, &layer); err != nil {
				return nil, fmt.Errorf("parse source %q project layer: %w", slug, err)
			}
			return &layer, nil
		}
		if !retryableSandboxAgentRead(err) || ctx.Err() != nil || !time.Now().Before(deadline) {
			if attempt > 1 {
				return nil, fmt.Errorf("read source %q project layer (asked %d times over %s): %w", slug, attempt, retryFor, err)
			}
			return nil, fmt.Errorf("read source %q project layer: %w", slug, err)
		}
		slog.WarnContext(ctx, "read sandbox source project layer; retrying", "sandboxId", sandboxID, "source", slug, "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("read source %q project layer: %w (last answer: %w)", slug, ctx.Err(), err)
		case <-time.After(sourceStatePollInterval):
		}
	}
}

// sandboxAgentStatusError is a sandbox agent's answer, other than 200, to one
// of the routes the pool reads with its own token (getFromSandboxAgent).
type sandboxAgentStatusError struct {
	sandboxID string
	route     string
	status    int
	body      string
}

func (e *sandboxAgentStatusError) Error() string {
	msg := fmt.Sprintf("sandbox %s answered %s with status %d: %s", e.sandboxID, e.route, e.status, e.body)
	if e.status == http.StatusUnauthorized {
		// The agent answers a refused token with a bare 401, which says
		// nothing about why.
		msg += fmt.Sprintf(" (the sandbox refused the pool's token: it trusts another pool's key, or its clock is off the pool's, more than %s behind or %s ahead)", poolTokenClockSkew, runtimeConfigTokenTTL)
	}
	return msg
}

// retryableSandboxAgentRead reports whether a read from the sandbox agent
// failed in a way a later read can change: the sandbox not reached, a token it
// could not verify (401: the next is signed afresh, and the clocks may agree
// by then), a source not yet materialized, or the agent failing. A route it
// does not have, a request it calls bad, a token it verified and found for
// another pool, scope or sandbox (403), or a body that does not decode are the
// same next time.
func retryableSandboxAgentRead(err error) bool {
	var status *sandboxAgentStatusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
			return false
		}
		return true
	}
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	return !errors.As(err, &syntax) && !errors.As(err, &mistyped)
}

// getFromSandboxAgent reads one of the sandbox agent's runtime-config routes,
// with the token the pool signs for them (poolToken).
func (r *sandboxCore) getFromSandboxAgent(ctx context.Context, dial *Dialer, sandboxID, route string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, runtimeConfigCallTimeout)
	defer cancel()
	token, err := r.poolToken(sandboxID, sandboxconfig.RuntimeConfigScope)
	if err != nil {
		return err
	}
	target := HTTPURL(SandboxAgentPort, fmt.Sprintf("/api/projects/%s/sandboxes/%s%s", r.projectID, sandboxID, route))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Transport: dial.Transport()}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		err := &sandboxAgentStatusError{sandboxID: sandboxID, route: route, status: resp.StatusCode, body: strings.TrimSpace(string(data))}
		// The router's bare 404 for a route it does not have, and the 503 of
		// an agent with no converger, are answers no retry changes.
		if route == "/sources" && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusServiceUnavailable) {
			return fmt.Errorf("%w: %w", ErrSourceStatesUnsupported, err)
		}
		return err
	}
	return json.Unmarshal(data, out)
}

// projectLayerDigest names a project layer for a container label: the SHA-256
// of its JSON, and empty for none, which is what a container built before the
// label existed carries too.
func projectLayerDigest(layer *sandboxconfig.ProjectLayer) string {
	if layer == nil {
		return ""
	}
	data, err := json.Marshal(layer)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// builtProjectLayer is the project layer digest the sandbox's container was
// built with.
func (r *DockerSandboxRuntime) builtProjectLayer(ctx context.Context, sb *Sandbox) (string, error) {
	return r.containerProjectLayerDigest(ctx, sb.ID)
}

// rebuildForProjectLayer removes a container whose delivered source declares
// project configuration it was not built with, for the control plane to
// recreate on the bootstrap the recorded layer now gives it. The container is
// running (ConvergeRuntimeConfig), and the create that replaces it carries no
// start, so what it was doing is recorded first (recordRebuildRunning).
func (r *DockerSandboxRuntime) rebuildForProjectLayer(ctx context.Context, sb *Sandbox) error {
	if err := r.recordRebuildRunning(sb.SandboxID); err != nil {
		return err
	}
	slog.InfoContext(ctx, "removing a sandbox container whose delivered source declares project configuration it was not built with; the control plane rebuilds it", "sandboxId", sb.SandboxID)
	return r.removeForRebuild(ctx, sb)
}

// rebuildRunningName is the pool's record that it removed a running container
// for the control plane to recreate (rebuildForProjectLayer), beside
// project-layer.json. A create replacing a container takes its power state from
// that container (ADR 0021 §3), and this one is gone by the time its create
// comes.
//
// It is read and written under the sandbox's power lock. It stands until a
// container of the sandbox starts, however that start came about, or until a
// stop or an archive, so it cannot start a sandbox that was put down since.
const rebuildRunningName = "rebuild-running"

func (r *sandboxCore) rebuildRunningPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), rebuildRunningName)
}

func (r *sandboxCore) recordRebuildRunning(sandboxID string) error {
	if err := fsdurable.WriteFile(r.rebuildRunningPath(sandboxID), nil, 0o600); err != nil {
		return fmt.Errorf("record that sandbox %s was running: %w", sandboxID, err)
	}
	return nil
}

func (r *sandboxCore) rebuildsRunning(sandboxID string) (bool, error) {
	_, err := os.Stat(r.rebuildRunningPath(sandboxID))
	if err != nil && !os.IsNotExist(err) {
		return false, fmt.Errorf("read whether sandbox %s was running: %w", sandboxID, err)
	}
	return err == nil, nil
}

func (r *sandboxCore) clearRebuildRunning(sandboxID string) error {
	running, err := r.rebuildsRunning(sandboxID)
	if err != nil || !running {
		return err
	}
	if err := fsdurable.Remove(r.rebuildRunningPath(sandboxID)); err != nil {
		return fmt.Errorf("clear that sandbox %s was running: %w", sandboxID, err)
	}
	return nil
}

// rebuildStarted drops the record once a container has started. A failure is
// logged and not returned, because the container is already up: what is left
// behind can only start the sandbox again on a later create, and the next stop
// drops it.
func (r *sandboxCore) rebuildStarted(ctx context.Context, sandboxID string) {
	if err := r.clearRebuildRunning(sandboxID); err != nil {
		slog.WarnContext(ctx, "a started sandbox keeps the record of its rebuild", "sandboxId", sandboxID, "error", err)
	}
}

// containerProjectLayerDigest is the project layer digest a container was
// built with.
func (r *DockerSandboxRuntime) containerProjectLayerDigest(ctx context.Context, containerID string) (string, error) {
	inspect, err := r.client.ContainerInspect(ctx, containerID, client.ContainerInspectOptions{})
	if err != nil {
		if cerrdefs.IsNotFound(err) {
			return "", ErrNotFound
		}
		return "", err
	}
	if inspect.Container.Config == nil {
		return "", nil
	}
	return inspect.Container.Config.Labels[sandboxLabelProjectLayer], nil
}

// projectLayerRecordName is the pool's record of a sandbox's project layer, in
// the sandbox's tree root beside — not inside — the volumes it mounts: the
// layer the pool has decided the sandbox's bootstrap is built from, and which
// source it is read from.
const projectLayerRecordName = "project-layer.json"

type projectLayerRecord struct {
	Project *sandboxconfig.ProjectLayer `json:"project,omitempty"`
	// Source is the slug the layer is read from: the primary source's, and
	// empty when the sandbox has no primary source and so no layer. Nil is a
	// record written before it named one, by a pool that read the layer from
	// the checkout itself: only a create, which has the request, can say.
	Source *string `json:"source"`
}

func (r *sandboxCore) projectLayerRecordPath(sandboxID string) string {
	return filepath.Join(r.sandboxRoot(sandboxID), projectLayerRecordName)
}

// readProjectLayerRecord is the sandbox's project layer record; none is the
// zero record. It is the pool's own, never sandbox.json's _provenance read
// back: that file is the sandbox's once it boots, and nothing the pool
// decides is read from what a sandbox can write (ADR 26-10-08-127).
func (r *sandboxCore) readProjectLayerRecord(sandboxID string) (projectLayerRecord, error) {
	data, err := os.ReadFile(r.projectLayerRecordPath(sandboxID))
	if err != nil {
		if os.IsNotExist(err) {
			return projectLayerRecord{}, nil
		}
		return projectLayerRecord{}, err
	}
	var record projectLayerRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return projectLayerRecord{}, fmt.Errorf("parse %s: %w", projectLayerRecordName, err)
	}
	return record, nil
}

func (r *sandboxCore) writeProjectLayerRecord(sandboxID string, record projectLayerRecord) error {
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	path := r.projectLayerRecordPath(sandboxID)
	if err := os.MkdirAll(r.sandboxRoot(sandboxID), 0o755); err != nil {
		return fmt.Errorf("record project layer: %w", err)
	}
	if err := fsdurable.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("record project layer: %w", err)
	}
	return nil
}
