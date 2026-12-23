package sandboxruntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/discobox-ai/vm/pkg/machine"

	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/provisioner"
	"github.com/discobox-ai/discobox/pool-agent/proxyagent"
	"github.com/discobox-ai/discobox/proxy/egress"
)

// A snapshot is a box provisioned for no sandbox, kept so a sandbox wanting
// the same plan starts from it (ADR 26-10-16-423 §8, ADR 26-11-03-986). Every
// runtime builds one the same way: it starts its base with the agent placed
// and a snapshot plan (agentlayer.SnapshotPlan) where a sandbox's bootstrap
// would be, runs the agent's snapshot command in it as one blocking exec —
// which provisions with every step blocking, checks every feature is done,
// and cleans and seals the box — then stops the box in order and commits it.
// On a Docker pool that is an image committed from a build container
// (snapshotdocker.go); on a machine pool whose driver commits, a committed
// disco-vm VM (machinesnapshot.go). It is only ever a cache: a delivered
// create finding no snapshot for its plan starts from the base and provisions
// from scratch, as before, and asks for the snapshot to be built behind it,
// so the next create of the plan finds it. The pool reports what it holds,
// builds and failed to build on its resource report, and each box what it
// was made from on the state channel (ADR 26-11-17-316); the control plane
// only shows them, and decides nothing from them.
//
// A build is anonymous. Its proxy identity is its own (layout.SnapshotIDPrefix), its
// egress is the create's provisionEgress — every level but the sandbox's own
// — and its plan names no sandbox, account, source, secret, gateway or
// credentials endpoint, so nothing of the create that asked for it is in it.

const (
	// snapshotBuildTimeout bounds a build from when it starts, and an
	// own-restricted create's wait for it (awaitSnapshot). A build
	// provisions everything a fresh box does in the background — Docker, Chromium, Nix, Go,
	// Homebrew — with every step blocking.
	snapshotBuildTimeout = 45 * time.Minute
	// snapshotRetryAfter is how long a plan whose build failed waits before
	// a create asks for it again.
	snapshotRetryAfter = time.Hour
	// snapshotStopTimeout is how long a build's box gets to shut down in
	// order before it is forced off.
	snapshotStopTimeout = time.Minute
	// snapshotFailuresName is the directory, in the pool's durable state,
	// that holds when each plan's build last failed, by key. It is on disk so
	// an agent that keeps restarting does not keep building (ADR 26-11-03-986
	// §5).
	snapshotFailuresName = "snapshot-failures"
	// snapshotWaitsName is the directory, beside it, that holds each plan's
	// wait of own-restricted creates, by key (snapshotWait).
	snapshotWaitsName = "snapshot-waits"
	// snapshotErrorLimit bounds the error a failure record keeps, which can
	// end with the build guest's own output (ADR 26-11-17-316 §3).
	snapshotErrorLimit = 2048
)

// snapshotBuilds is the builds under way, and the creates holding a snapshot.
type snapshotBuilds struct {
	mu sync.Mutex
	// active is the builds asked for and not yet ended, by key.
	active map[string]*snapshotBuild
	// using counts, by key, the creates making a box from that plan's
	// snapshot: nothing removes one while a create reads it.
	using map[string]int
	// clearing counts the clears under way, which no build starts during.
	clearing int
	// one runs a build at a time: each is as heavy as a fresh box. A sweep
	// holds it too, so nothing a build makes appears while a sweep decides
	// what is left over, and a clear waits on it for the build it ended.
	one sync.Mutex
	// records serializes writes of the records a snapshot is kept by.
	records sync.Mutex
}

// snapshotWait is the creates waiting for one plan's snapshot, kept in the
// pool's durable state (snapshotWaitsName) so a pool agent that restarts does
// not start the ceiling over: when the first was told to wait, when the first
// build of the wait started (never a later one's), and when one last asked.
type snapshotWait struct {
	Since   time.Time `json:"since"`
	Started time.Time `json:"started,omitzero"`
	Last    time.Time `json:"last"`
}

// snapshotWaitStale is how long a plan's wait may go unasked before it is a
// wait that ended (its box deleted, or its snapshot reclaimed since): the
// control plane asks again every few seconds, so a longer silence means no
// create is waiting any more, and the next one starts a ceiling of its own.
const snapshotWaitStale = 5 * time.Minute

// snapshotBuild is one build asked for and not yet ended. What it says of
// its box is set while its snapshot command runs (runSnapshotCommand), under
// snapshotBuilds.mu. A build function is handed its own.
type snapshotBuild struct {
	// cancel ends it early: a cache clear does.
	cancel     context.CancelFunc
	plan       SnapshotPlanName
	warmCommit string
	// requested is when a create asked for it; started, once it holds the
	// build lock, when it began. A build with no start is queued.
	requested, started time.Time
	// box is what it runs in, as its runtime names it, once it has one.
	box string
	// guest reaches its box while its snapshot command runs, and is nil
	// before and after: an admin's logs and exec go through it (ADR
	// 26-11-23-004 §4). provisioned is set once the command has ended, while
	// the box is stopped and committed.
	guest       machine.Guest
	provisioned bool
	// ended ends, by end, when its snapshot command does, which ends every
	// read and exec session in its box.
	ended context.Context
	end   context.CancelFunc
	// progress is the latest status its snapshot command reported (ADR
	// 26-11-23-004 §1); nil before the first, and from an agent that reports
	// none.
	progress *SnapshotProgress
	// opened is whether an admin has run a command in its box: its result
	// is then never committed (ADR 26-11-23-004 §5).
	opened bool
}

// snapshotRunTimeout is the time a build's command is given; a test shortens it.
var snapshotRunTimeout = snapshotBuildTimeout

// errSnapshotHeld ends a build that would replace a snapshot a create is
// still making a box from. It is not the plan's failure.
var errSnapshotHeld = errors.New("a create is still making a box from the snapshot it would replace")

// errSnapshotOpened ends a build an admin ran a command in: whatever was
// typed would be in every box of its plan, so it is never committed (ADR
// 26-11-23-004 §5). It is not the plan's failure.
var errSnapshotOpened = errors.New("an admin ran a command in the build's box, so its result is not committed")

// newSnapshotBuild is a build of plan asked for now; requestImageBuild sets
// what cancels it.
func newSnapshotBuild(plan SnapshotPlanName) *snapshotBuild {
	ended, end := context.WithCancel(context.Background())
	return &snapshotBuild{cancel: func() {}, plan: plan, requested: time.Now().UTC(), ended: ended, end: end}
}

// snapshotPlan is what a delivered create is provisioned with, as a snapshot
// is keyed: everything a snapshot of it holds depends on, and nothing of the
// sandbox.
type snapshotPlan struct {
	// Base is what a build starts from: the sandbox base image's ID on a
	// Docker pool, the driver and its configured base on a machine pool.
	Base    string          `json:"base"`
	Project string          `json:"project"`
	Pool    string          `json:"pool"`
	Pins    agentlayer.Pins `json:"pins"`
	// Agent is the agent bundle placed in the build, which the snapshot
	// holds (ADR 26-10-24-953 §2).
	Agent  string        `json:"agent"`
	Off    []string      `json:"off,omitempty"`
	Egress egress.Policy `json:"egress"`
	// Destinations is the pool's limit on destinations, which the build's
	// provisioning is held to as a sandbox is (ADR 26-12-14-049 §6).
	Destinations egress.Destinations `json:"destinations,omitzero"`
	// Size is what a machine pool's build is made at, the size of the box
	// that asked for it, since a machine made from a snapshot keeps the
	// snapshot's size (ADR 26-11-23-445 §5). Nil is the driver's default, and
	// always nil on a Docker pool, whose image carries no limit (§4).
	Size      *MachineSize `json:"size,omitempty"`
	features  map[string]sandboxconfig.Feature
	delivered assetcache.Delivery
}

// SnapshotPlanName is a plan as a person reads it: what it provisions, which
// is what tells one key from another (ADR 26-11-17-316 §3). The project, the
// pool and the egress policy are in the key and not here. Every record a
// snapshot is kept by carries it.
type SnapshotPlanName struct {
	Base    string          `json:"base"`
	Agent   string          `json:"agent,omitempty"`
	Bundles agentlayer.Pins `json:"bundles,omitempty"`
	Off     []string        `json:"off,omitempty"`
	// Size is the size a machine snapshot was built at; absent is the
	// driver's default (ADR 26-11-23-445 §5).
	Size *MachineSize `json:"size,omitempty"`
}

// name is how the plan is reported.
func (p snapshotPlan) name() SnapshotPlanName {
	name := SnapshotPlanName{Base: p.Base, Agent: p.Agent, Bundles: slices.Clone(p.Pins), Off: slices.Clone(p.Off)}
	if p.Size != nil {
		size := *p.Size
		name.Size = &size
	}
	return name
}

// Key is the plan's digest's hex: what its snapshot is found by.
func (p snapshotPlan) Key() string {
	data, err := json.Marshal(p)
	if err != nil {
		panic(err) // A struct of strings and slices always marshals.
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// buildID is the build's identity, which its proxy client certificate names.
func (p snapshotPlan) buildID() string { return snapshotBuildID(p.Key()) }

// snapshotBuildID is the build identity of the plan keyed key.
func snapshotBuildID(key string) string { return layout.SnapshotIDPrefix + key[:24] }

// newSnapshotPlan is the plan of a delivered create on base.
func (r *sandboxCore) newSnapshotPlan(base string, req *workerapimodel.PoolSandboxCreateRequest) (snapshotPlan, error) {
	delivered := delivery(req)
	pins, _, err := applied(delivered)
	if err != nil {
		return snapshotPlan{}, err
	}
	plan := snapshotPlan{
		Base:         base,
		Project:      r.projectID,
		Pool:         r.poolID,
		Pins:         pins,
		Agent:        delivered.Agent.Digest,
		Egress:       egress.Merge(egressPolicy(req.ProvisionEgress)),
		Destinations: destinationRule(req.Destinations),
		features:     map[string]sandboxconfig.Feature{},
		delivered:    delivered,
	}
	if features, ok := req.Config.Features.Get(); ok {
		for _, name := range slices.Sorted(maps.Keys(features)) {
			plan.features[name] = sandboxconfig.Feature{Enabled: features[name].Enabled}
			if !features[name].Enabled {
				plan.Off = append(plan.Off, name)
			}
		}
	}
	return plan, nil
}

// requestSnapshot builds plan's snapshot in the background with build,
// unless one is being built or failed within snapshotRetryAfter.
func (r *sandboxCore) requestSnapshot(plan snapshotPlan, build func(context.Context, snapshotPlan, *snapshotBuild) error) {
	key := plan.Key()
	active := newSnapshotBuild(plan.name())
	r.requestImageBuild("snapshot", key, active, func() bool {
		return r.snapshotFailedRecently(key, time.Now())
	}, func(ctx context.Context) error {
		err := build(ctx, plan, active)
		// The failure is recorded before the build stops being one, so a
		// create in between neither builds it again nor finds it failed.
		r.snapshots.mu.Lock()
		progress := active.progress
		r.snapshots.mu.Unlock()
		switch {
		case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, errSnapshotHeld), errors.Is(err, errSnapshotOpened):
			// Ended by a clear, by a create holding what it would replace,
			// or by an admin's shell: the next create asks again.
			if err != nil {
				slog.Info("a snapshot build ended with no snapshot; the plan's next create asks again", "snapshot", key, "reason", err)
			}
		case err != nil:
			slog.Warn("build a snapshot; its plan provisions from scratch", "snapshot", key, "error", err, "retryAfter", snapshotRetryAfter)
			if recordErr := r.recordSnapshotFailure(key, time.Now(), err.Error(), &active.plan, progress); recordErr != nil {
				slog.Warn("record a failed snapshot build", "snapshot", key, "error", recordErr)
			}
		default:
			if err := r.forgetSnapshotFailure(key); err != nil {
				slog.Warn("forget a snapshot build's failure", "snapshot", key, "error", err)
			}
		}
		return err
	})
}

// requestImageBuild admits a plan or warm build, active, to the pool's
// common imaging queue, unless one of key is being built, a clear is under
// way, or backedOff reports its last failure too recent. build records its
// own outcome, before the build stops being one, and logs its own failure:
// an error it returns may be a build ended by a clear, a create or a moved
// tip, none of them a failure. kind names the image ("snapshot", "warm
// image") in the start and success logs.
func (r *sandboxCore) requestImageBuild(kind, key string, active *snapshotBuild, backedOff func() bool, build func(context.Context) error) {
	b := &r.snapshots
	b.mu.Lock()
	if b.active == nil {
		b.active = map[string]*snapshotBuild{}
	}
	if _, building := b.active[key]; building || b.clearing > 0 || backedOff() {
		b.mu.Unlock()
		return
	}
	// Ended by a clear, and bounded once it starts (below): a build queued
	// behind another is not cut short by the queue.
	ctx, cancel := context.WithCancel(context.Background())
	active.cancel = cancel
	b.active[key] = active
	b.mu.Unlock()
	built := r.background.Begin()
	go func() {
		defer built()
		defer cancel()
		defer active.end()
		b.one.Lock()
		defer b.one.Unlock()
		started := time.Now()
		b.mu.Lock()
		active.started = started.UTC()
		b.mu.Unlock()
		slog.Info("building a "+kind, "key", key)
		buildCtx, stop := context.WithTimeout(ctx, snapshotRunTimeout)
		defer stop()
		err := build(buildCtx)
		b.mu.Lock()
		delete(b.active, key)
		b.mu.Unlock()
		if err == nil {
			slog.Info("built a "+kind, "key", key, "took", time.Since(started).Round(time.Second))
		}
	}()
}

// holdSnapshotClear ends every build asked for and starts none until the
// returned release, then waits out the build it ended, for a clear that
// drops what builds publish.
func (r *sandboxCore) holdSnapshotClear() func() {
	b := &r.snapshots
	b.mu.Lock()
	b.clearing++
	for _, build := range b.active {
		build.cancel()
	}
	b.mu.Unlock()
	b.one.Lock()
	return func() {
		b.one.Unlock()
		b.mu.Lock()
		b.clearing--
		b.mu.Unlock()
	}
}

// cancelSnapshotBuilds ends every build asked for, as a cache clear does.
func (r *sandboxCore) cancelSnapshotBuilds() {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	for _, build := range r.snapshots.active {
		build.cancel()
	}
}

// lockSnapshotSweep takes the build lock for a sweep, so no build makes
// anything while it decides what is left over, and reports false while a
// build holds it: what a build under way has made is not left over, and the
// next pass sweeps. The caller unlocks r.snapshots.one when it reports true.
func (r *sandboxCore) lockSnapshotSweep() bool { return r.snapshots.one.TryLock() }

// buildingSnapshots is the keys of the builds asked for and not yet ended.
func (r *sandboxCore) buildingSnapshots() map[string]bool {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	keys := make(map[string]bool, len(r.snapshots.active))
	for key, build := range r.snapshots.active {
		if build.warmCommit == "" {
			keys[key] = true
		}
	}
	return keys
}

// snapshotBuildsReport is the plan builds asked for and not yet ended, as
// the pool reports them, by key. A warm build is reported with the warm
// images (ADR 26-11-23-564 §9), never here.
func (r *sandboxCore) snapshotBuildsReport() []BuildingSnapshot {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	out := make([]BuildingSnapshot, 0, len(r.snapshots.active))
	for key, build := range r.snapshots.active {
		if build.warmCommit != "" {
			continue
		}
		entry := BuildingSnapshot{Key: key, Plan: build.plan, RequestedAt: build.requested, Box: build.box, Progress: build.progress.clone()}
		if !build.started.IsZero() {
			started := build.started
			entry.StartedAt = &started
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b BuildingSnapshot) int { return a.RequestedAt.Compare(b.RequestedAt) })
	return out
}

// holdSnapshot marks a create making a box from the snapshot keyed key, and
// returns what releases it.
func (r *sandboxCore) holdSnapshot(key string) func() {
	b := &r.snapshots
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.using == nil {
		b.using = map[string]int{}
	}
	b.using[key]++
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.using[key]--; b.using[key] <= 0 {
			delete(b.using, key)
		}
	}
}

// snapshotInUse reports whether a create holds the snapshot keyed key.
func (r *sandboxCore) snapshotInUse(key string) bool {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	return r.snapshots.using[key] > 0
}

// snapshotHeldBy reports whether a create holds a snapshot whose key names
// match: a sweep knows a VM or build by its name, which holds only a key's
// prefix.
func (r *sandboxCore) snapshotHeldBy(match func(key string) bool) bool {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	for key, n := range r.snapshots.using {
		if n > 0 && match(key) {
			return true
		}
	}
	return false
}

// snapshotFailurePath holds when the build of the plan keyed key last failed.
func (r *sandboxCore) snapshotFailurePath(key string) string {
	return filepath.Join(r.root.PoolData(r.projectID, r.poolID), snapshotFailuresName, key)
}

// snapshotFailure is a failure record: when the plan's build last failed,
// why, and what the plan is (ADR 26-11-17-316 §3).
type snapshotFailure struct {
	FailedAt time.Time         `json:"failedAt"`
	Error    string            `json:"error,omitempty"`
	Plan     *SnapshotPlanName `json:"plan,omitempty"`
	// Progress is the last status the build reported before it failed (ADR
	// 26-11-23-004 §2); absent from a failure recorded before it was kept.
	Progress *SnapshotProgress `json:"progress,omitempty"`
}

// readSnapshotFailure reads the failure record at path: the JSON document,
// or the bare time a pool wrote before it, which reads as a failure with no
// reason and no plan.
func readSnapshotFailure(path string) (snapshotFailure, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshotFailure{}, false
	}
	var record snapshotFailure
	if json.Unmarshal(data, &record) == nil && !record.FailedAt.IsZero() {
		return record, true
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return snapshotFailure{}, false
	}
	return snapshotFailure{FailedAt: at}, true
}

// snapshotFailedRecently reports whether the plan keyed key failed to build
// within snapshotRetryAfter of now.
func (r *sandboxCore) snapshotFailedRecently(key string, now time.Time) bool {
	record, ok := readSnapshotFailure(r.snapshotFailurePath(key))
	return ok && now.Sub(record.FailedAt) < snapshotRetryAfter
}

// recordSnapshotFailure records that the build of plan, keyed key, failed at
// at for reason, which is kept bounded, having last reported progress. A nil
// plan is one the pool no longer knows; a nil progress, a build that reported
// none.
func (r *sandboxCore) recordSnapshotFailure(key string, at time.Time, reason string, plan *SnapshotPlanName, progress *SnapshotProgress) error {
	path := r.snapshotFailurePath(key)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(snapshotFailure{FailedAt: at.UTC(), Error: boundText(reason, snapshotErrorLimit), Plan: plan, Progress: progress})
	if err != nil {
		return err
	}
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	return fsdurable.WriteFile(path, data, 0o600)
}

// boundText keeps text within limit bytes, cut on a rune boundary, its head
// and its end kept and the middle elided: a failure's head says which step
// failed, and its end what the failing command said.
func boundText(text string, limit int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	if len(text) <= limit {
		return text
	}
	const elided = " … "
	half := (limit - len(elided)) / 2
	head, tail := half, len(text)-half
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail < len(text) && !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + elided + text[tail:]
}

// snapshotFailuresReport is the plans whose last build failed within
// snapshotRetryAfter of now, as the pool reports them.
func (r *sandboxCore) snapshotFailuresReport(now time.Time) ([]FailedSnapshot, error) {
	dir := filepath.Join(r.root.PoolData(r.projectID, r.poolID), snapshotFailuresName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []FailedSnapshot{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []FailedSnapshot{}
	for _, entry := range entries {
		if fsdurable.IsStaged(entry.Name()) || entry.IsDir() {
			continue
		}
		record, ok := readSnapshotFailure(filepath.Join(dir, entry.Name()))
		if !ok || now.Sub(record.FailedAt) >= snapshotRetryAfter {
			continue
		}
		out = append(out, FailedSnapshot{
			Key:        entry.Name(),
			Plan:       record.Plan,
			FailedAt:   record.FailedAt.UTC(),
			RetryAfter: record.FailedAt.Add(snapshotRetryAfter).UTC(),
			Error:      record.Error,
			Progress:   record.Progress,
		})
	}
	slices.SortFunc(out, func(a, b FailedSnapshot) int { return b.FailedAt.Compare(a.FailedAt) })
	return out, nil
}

// forgetSnapshotFailure forgets the failure of the plan keyed key, and the
// logs kept with it.
func (r *sandboxCore) forgetSnapshotFailure(key string) error {
	if err := os.Remove(r.snapshotFailurePath(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(r.snapshotFailureLogsPath(key))
}

// sweepSnapshotFailures forgets the failures past snapshotRetryAfter, which
// hold nothing back any longer, the logs kept with them, and the waits of
// creates nobody has asked about for snapshotWaitStale (a deleted box's, or a
// plan no longer asked for). Logs kept for a failure never recorded — a build
// ended while it copied them — go too, unless a build of their plan is under
// way and may yet record it.
func (r *sandboxCore) sweepSnapshotFailures(now time.Time) {
	r.sweepSnapshotWaits(now)
	dir := filepath.Join(r.root.PoolData(r.projectID, r.poolID), snapshotFailuresName)
	entries, _ := os.ReadDir(dir)
	building := r.buildingSnapshots()
	for _, entry := range entries {
		name := entry.Name()
		if key, ok := strings.CutSuffix(name, snapshotFailureLogsSuffix); ok && entry.IsDir() {
			if _, recorded := readSnapshotFailure(r.snapshotFailurePath(key)); !recorded && !building[key] {
				_ = os.RemoveAll(filepath.Join(dir, name))
			}
			continue
		}
		if !r.snapshotFailedRecently(name, now) {
			_ = r.forgetSnapshotFailure(name)
		}
	}
}

// forgetSnapshotHistory forgets every plan that failed to build and every
// plan's wait, as a cache clear does: a box that came up wrong from a failed
// plan starts from scratch next, and the build asked for after a clear, which
// is a new one, gets the whole ceiling rather than what the canceled build
// had left of it.
func (r *sandboxCore) forgetSnapshotHistory() error {
	data := r.root.PoolData(r.projectID, r.poolID)
	return errors.Join(
		os.RemoveAll(filepath.Join(data, snapshotFailuresName)),
		os.RemoveAll(filepath.Join(data, snapshotWaitsName)),
	)
}

// snapshotsDir holds each build's tree (layout.Root.PoolSnapshots): its asset
// record, its registry namespace, and, on a Docker pool, the directory bound
// at agentlayer.SnapshotDir.
func (r *sandboxCore) snapshotsDir() string {
	return r.root.PoolSnapshots(r.projectID, r.poolID)
}

// prepareSnapshotBuild lays what the build of plan needs on the pool's side —
// its tree, with the asset record assets.discobox.internal answers it from,
// and its proxy material and egress policy — and returns its plan document,
// and the agent to place beside it. What it laid goes with
// removeSnapshotBuildMaterial, once the build's box is gone.
func (r *sandboxCore) prepareSnapshotBuild(ctx context.Context, plan snapshotPlan, id string, warm *agentlayer.WarmSnapshotPlan, edge *sandboxconfig.RuntimeEdge) ([]byte, agentlayer.Agent, error) {
	// Behind an edge, the edge as it is now: the address the build's bridges
	// dial, so they resolve nothing their fence closes, and the credential
	// the edge takes (ADR 26-11-16-619 §3). A build's plan is delivered once
	// and never renewed, so one the pool cannot complete yet is refused
	// rather than started to reach nothing — nor with a credential that may
	// expire before it ends: refused, it is a failed build, built again later.
	if warm == nil && r.poolEdge != nil {
		edge = r.poolEdge()
		switch {
		case edge.Address == "":
			return nil, agentlayer.Agent{}, errors.New("the pool's host has not resolved yet, so the build could not reach the pool through its edge")
		case edge.Token == "":
			return nil, agentlayer.Agent{}, errors.New("the pool holds no credential for its edge, so the edge would refuse the build's tunnels")
		case edge.Expires.Before(time.Now().Add(snapshotBuildTimeout)):
			return nil, agentlayer.Agent{}, fmt.Errorf("the pool's credential for its edge expires at %s, before the longest build would end, and the server has not renewed it", edge.Expires.Format(time.RFC3339))
		}
	}
	dir := r.root.Snapshot(r.projectID, r.poolID, id)
	if err := os.RemoveAll(dir); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	// What assets.discobox.internal answers the build, as a sandbox's record
	// is what it answers the sandbox.
	if err := assetcache.WriteRecord(dir, plan.delivered); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	material, err := proxyagent.EnsureSandboxMaterial(r.root, r.projectID, r.poolID, id)
	if err != nil {
		return nil, agentlayer.Agent{}, err
	}
	if err := proxyagent.SetSandboxDestinations(ctx, r.root, r.projectID, r.poolID, id, plan.Destinations); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	if err := proxyagent.SetSandboxEgress(r.root, r.projectID, r.poolID, id, plan.Egress); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	agent, ok, err := r.sandboxAgent(ctx, id)
	if err != nil {
		return nil, agentlayer.Agent{}, fmt.Errorf("the agent of pins %v: %w", plan.Pins, err)
	}
	if !ok {
		return nil, agentlayer.Agent{}, errors.New("this pool has no asset cache to place the agent from")
	}
	// The pool's sandboxes' hop, all of it — on a machine pool its address
	// and resolver are what reach the pool at all (#1197) — less the
	// credentials endpoint and the builder's: a build asks for no
	// credentials and builds nothing through the pool's builder.
	endpoints := r.poolEndpoints
	endpoints.Credentials, endpoints.BuildKit = "", ""
	proxy := material.Proxy
	proxy.Edge = edge
	doc := agentlayer.SnapshotPlan{
		ID:            id,
		ProjectID:     r.projectID,
		PoolID:        r.poolID,
		Pool:          endpoints,
		Env:           material.Env,
		RuntimeConfig: sandboxconfig.RuntimeConfig{Revision: 1, Proxy: &proxy},
		Features:      plan.features,
		Warm:          warm,
	}
	if err := doc.Validate(); err != nil {
		return nil, agentlayer.Agent{}, err
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, agentlayer.Agent{}, err
	}
	return data, agent, nil
}

// removeSnapshotBuildMaterial removes what the pool laid for the build id: its
// proxy material, then its egress policy, then its tree, each only once what goes
// before it is gone. Its caller has removed the build's box first, or seen it
// committed, which never runs again: an identity with no egress entry is
// unrestricted. The tree goes last, since it is what the next sweep finds a
// build by to try again.
func (r *sandboxCore) removeSnapshotBuildMaterial(ctx context.Context, id string) error {
	if err := proxyagent.RemoveSandboxMaterial(r.root, r.projectID, r.poolID, id); err != nil {
		return fmt.Errorf("remove build %s's proxy material: %w", id, err)
	}
	if err := proxyagent.RemoveSandboxPolicy(ctx, r.root, r.projectID, r.poolID, id); err != nil {
		return fmt.Errorf("remove build %s's proxy policy: %w", id, err)
	}
	return os.RemoveAll(r.root.Snapshot(r.projectID, r.poolID, id))
}

// snapshotCommand is the agent's snapshot command, as a build runs it.
var snapshotCommand = []string{agentlayer.AgentPath, agentlayer.SnapshotCommand}

// runSnapshotCommand is a build's one imaging exec, on every runtime (ADR
// 26-11-03-986 §1): it places the agent, its units and pins in the started
// box and runs the snapshot command there, its plan on standard input — never
// on the box's disk, since the plan holds the build's client key. Its exit
// status, and the end of its stderr, are the build's result.
//
// While it runs, build holds box, the box's name, and guest, which an
// admin's logs and exec reach it by, and the progress the command reports on
// its stdout (ADR 26-11-23-004 §§1, 4). Once it ends, no exec starts and
// every exec session ends. A build an admin ran a command in ends with
// errSnapshotOpened, whatever the command's outcome, which it says; one that
// failed otherwise keeps the tail of its feature logs beside its failure
// (§6). A warm build runs the command with --warm (ADR 26-11-23-564).
func (r *sandboxCore) runSnapshotCommand(ctx context.Context, build *snapshotBuild, key, box string, guest machine.Guest, agent agentlayer.Agent, pins agentlayer.Pins, plan []byte, warm bool) error {
	r.attachSnapshotBuild(build, box, guest)
	reader, writer := io.Pipe()
	go func() { writer.CloseWithError(agentlayer.Archive(writer, agent, false, pins, agentlayer.Units)) }()
	defer reader.Close()
	progress := &snapshotProgressWriter{report: func(status SnapshotProgress) { r.reportSnapshotProgress(build, status) }}
	command := snapshotCommand
	if warm {
		command = []string{agentlayer.AgentPath, agentlayer.SnapshotCommand, "--warm"}
	}
	result, err := provisioner.Provision(ctx, guest, provisioner.Plan{
		Dir:     "/",
		Tree:    reader,
		Command: machine.ExecRequest{Argv: command},
		Stdin:   bytes.NewReader(plan),
		Stdout:  progress,
	})
	progress.flush()
	if exit := (*provisioner.ExitError)(nil); errors.As(err, &exit) {
		if tail := strings.TrimSpace(string(result.Stderr)); tail != "" {
			err = fmt.Errorf("its provisioning failed (status %d): %s", exit.ExitCode, tail)
		} else {
			err = fmt.Errorf("its provisioning failed with status %d", exit.ExitCode)
		}
	} else if err != nil {
		err = fmt.Errorf("run the build's provisioning: %w", err)
	}
	opened := r.detachSnapshotBuild(build)
	if opened {
		// Not a failure, and nothing is kept of it; what the admin saw
		// happen is said.
		if err != nil {
			return fmt.Errorf("%w; %w", errSnapshotOpened, err)
		}
		return errSnapshotOpened
	}
	// A failure's logs are kept while its box is still up to copy them from.
	// A build that ran out its time is the failure they are kept for; only a
	// canceled one (the pool stopping) has nothing to copy them with.
	// A warm build's failure is recorded apart from the plans' (warm
	// failures), whose sweep would take logs kept beside a plan's, so it
	// keeps none: its failure carries its output's tail.
	if err != nil && !warm && !errors.Is(ctx.Err(), context.Canceled) {
		if keepErr := r.keepSnapshotLogs(context.WithoutCancel(ctx), key, guest); keepErr != nil {
			slog.Warn("keep a failed snapshot build's logs", "snapshot", key, "error", keepErr)
		}
	}
	return err
}

// attachSnapshotBuild records that build runs in box, reached by guest.
func (r *sandboxCore) attachSnapshotBuild(build *snapshotBuild, box string, guest machine.Guest) {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	build.box, build.guest, build.progress, build.opened, build.provisioned = box, guest, nil, false, false
}

// detachSnapshotBuild closes build's box to admins, its command having
// ended, ends their sessions, and reports whether one ran a command in it.
func (r *sandboxCore) detachSnapshotBuild(build *snapshotBuild) bool {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	build.guest, build.provisioned = nil, true
	build.end()
	return build.opened
}

// reportSnapshotProgress keeps status as build's latest.
func (r *sandboxCore) reportSnapshotProgress(build *snapshotBuild, status SnapshotProgress) {
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	build.progress = &status
}

// ErrSnapshotPending is a create answered with its plan's snapshot not being
// ready: the box is not made, and the control plane asks again. See
// SnapshotPendingError.
var ErrSnapshotPending = errors.New("the box is waiting for its plan's snapshot")

// SnapshotPendingError is ErrSnapshotPending with why the create waits, for a
// person to read.
type SnapshotPendingError struct{ Reason string }

func (e *SnapshotPendingError) Error() string {
	return ErrSnapshotPending.Error() + ": " + e.Reason
}

func (e *SnapshotPendingError) Is(target error) bool { return target == ErrSnapshotPending }

// ownRestricted reports whether the box's own egress is the only level that
// restricts it: provisionEgress is every level but the box's own, so a create
// whose effective egress denies by default where provisionEgress does not is
// restricted by its own level alone. Such a box must not provision its
// features in place, under a policy its own programs run beneath, so it starts
// from its plan's snapshot, which was provisioned without it. A create from a
// server that sends no provisionEgress is never own-restricted.
func ownRestricted(req *workerapimodel.PoolSandboxCreateRequest) bool {
	return req != nil && req.ProvisionEgress.Set &&
		egressPolicy(req.Egress).DenyByDefault && !egressPolicy(req.ProvisionEgress).DenyByDefault
}

// restrictedFallback is the reason an own-restricted box starts from the
// base after all, its provisioning in place under its own level, which its
// startedFrom carries.
func restrictedFallback(why string) string {
	return "its own egress restricts it, so its features were to come from its plan's snapshot, but " + why
}

// freshReason is the reason a box made from the base after a snapshot it was
// to start from failed it, for a create its own egress restricts: empty for
// any other.
func freshReason(req *workerapimodel.PoolSandboxCreateRequest, why string) string {
	if !ownRestricted(req) {
		return ""
	}
	return restrictedFallback(why)
}

// awaitSnapshot is what an own-restricted create does with a plan that has no
// snapshot: it asks for the build when request is set (or joins the one under
// way), and answers with a SnapshotPendingError while the build may still
// finish. It returns the reason the box starts from the base instead when the
// plan's build failed, or the wait has reached its ceiling: snapshotBuildTimeout
// after the build started, or after the create first waited when no build
// has started by then.
func (r *sandboxCore) awaitSnapshot(plan snapshotPlan, build func(context.Context, snapshotPlan, *snapshotBuild) error, request bool) (string, error) {
	key := plan.Key()
	now := time.Now()
	if request {
		if record, failed := readSnapshotFailure(r.snapshotFailurePath(key)); failed && now.Sub(record.FailedAt) < snapshotRetryAfter {
			r.stopAwaitingSnapshot(key)
			why := "the plan's build failed"
			if record.Error != "" {
				why += ": " + record.Error
			}
			return restrictedFallback(why), nil
		}
		r.requestSnapshot(plan, build)
	}
	b := &r.snapshots
	b.mu.Lock()
	var active snapshotBuild
	var building bool
	if build := b.active[key]; build != nil {
		active, building = *build, true
	}
	b.mu.Unlock()
	wait := r.noteSnapshotWait(key, now, active.started)
	since := wait.Since
	if !wait.Started.IsZero() {
		since = wait.Started
	}
	if now.Sub(since) >= snapshotBuildTimeout {
		// The record stays, so the create's own second look (a machine pool
		// decides before it stages and again where it makes the machine)
		// reaches the same ceiling; it goes stale once nobody asks, or when
		// the snapshot is found.
		return restrictedFallback(fmt.Sprintf("the plan's snapshot was not ready within %s", snapshotBuildTimeout)), nil
	}
	switch {
	case !building:
		return "", &SnapshotPendingError{Reason: "its plan's snapshot is not being built yet"}
	case active.started.IsZero():
		return "", &SnapshotPendingError{Reason: "its plan's snapshot waits behind another build"}
	default:
		return "", &SnapshotPendingError{Reason: fmt.Sprintf("its plan's snapshot is being built, started %s ago", now.Sub(active.started).Round(time.Second))}
	}
}

func (r *sandboxCore) snapshotWaitPath(key string) string {
	return filepath.Join(r.root.PoolData(r.projectID, r.poolID), snapshotWaitsName, key)
}

// noteSnapshotWait records that a create asked about the plan keyed key at
// now, whose build, if one has started, started at started, and returns the
// wait as it stands. A wait nobody has asked about for snapshotWaitStale is
// over and starts afresh; one that cannot be written is kept in neither
// place, which is a wait that starts afresh at the next ask.
func (r *sandboxCore) noteSnapshotWait(key string, now, started time.Time) snapshotWait {
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	path := r.snapshotWaitPath(key)
	var wait snapshotWait
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &wait)
	}
	if wait.Since.IsZero() || now.Sub(wait.Last) > snapshotWaitStale {
		wait = snapshotWait{Since: now}
	}
	wait.Last = now
	if wait.Started.IsZero() && !started.IsZero() {
		wait.Started = started
	}
	data, err := json.Marshal(wait)
	if err == nil {
		err = os.MkdirAll(filepath.Dir(path), 0o700)
	}
	if err == nil {
		err = fsdurable.WriteFile(path, data, 0o600)
	}
	if err != nil {
		slog.Warn("record a create's wait for a snapshot", "snapshot", key, "error", err)
	}
	return wait
}

// stopAwaitingSnapshot forgets that a create waited for the plan keyed key.
func (r *sandboxCore) stopAwaitingSnapshot(key string) {
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	if err := os.Remove(r.snapshotWaitPath(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("forget a create's wait for a snapshot", "snapshot", key, "error", err)
	}
}

// sweepSnapshotWaits forgets the waits nobody has asked about for
// snapshotWaitStale, which are over.
func (r *sandboxCore) sweepSnapshotWaits(now time.Time) {
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	dir := filepath.Join(r.root.PoolData(r.projectID, r.poolID), snapshotWaitsName)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if fsdurable.IsStaged(entry.Name()) {
			continue
		}
		var wait snapshotWait
		if data, err := os.ReadFile(path); err != nil || json.Unmarshal(data, &wait) != nil || now.Sub(wait.Last) > snapshotWaitStale {
			_ = os.Remove(path)
		}
	}
}
