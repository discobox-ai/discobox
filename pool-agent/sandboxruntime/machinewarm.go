package sandboxruntime

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/sandboxuser"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/assetcache"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
	"github.com/discobox-ai/discobox/pool-agent/sandboxtoken"
	"github.com/discobox-ai/vm/pkg/machine"
)

// The warm types below are persisted (warm-records/, warm-failures/ and
// machine.json), so each field is named on disk by its tag, never by its Go
// name (pool-agent/REVIEW.md, Records the pool keeps).

// warmPlan is what a warm build of one key needs: the plan snapshot it
// starts from, with what that plan delivered and turned off, and the
// primary source and account the key is made of (ADR 26-11-23-564 §4).
type warmPlan struct {
	Snapshot snapshotPlan                     `json:"snapshot"`
	Delivery assetcache.Delivery              `json:"delivery"`
	Features map[string]sandboxconfig.Feature `json:"features,omitempty"`
	Remote   string                           `json:"remote"`
	Target   string                           `json:"target"`
	Account  sandboxuser.User                 `json:"account"`
}

// warmIntent is a staged machine's claim to a warm image, kept in its
// record until its first start replaces it from one or starts it as made.
type warmIntent struct {
	Plan warmPlan `json:"plan"`
	Slug string   `json:"slug"`
}

// key is the warm key: the digest of the plan snapshot's key, the remote,
// the target and the account (ADR 26-11-23-564 §4).
func (p warmPlan) key() string {
	//nolint:errchkjson // Strings and an account of strings and integers; encoding cannot fail.
	body, _ := json.Marshal(struct {
		Snapshot string           `json:"snapshot"`
		Remote   string           `json:"remote"`
		Target   string           `json:"target"`
		Account  sandboxuser.User `json:"account"`
	}{p.Snapshot.Key(), p.Remote, p.Target, p.Account})
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:])
}

// warmReplacement is a staged machine's pending replacement, written before
// the staged machine is removed so a crash finishes it at the next start:
// Name is the VM to make it From (empty for the driver's base), and the rest
// is what the box then reports it started from.
type warmReplacement struct {
	Name     string `json:"name,omitempty"`
	Snapshot string `json:"snapshot,omitempty"`
	Warm     string `json:"warm,omitempty"`
	Commit   string `json:"commit,omitempty"`
}

func (w warmReplacement) origin() StartedFrom {
	return StartedFrom{Snapshot: w.Snapshot, Warm: w.Warm, Commit: w.Commit}
}

// warmRecord is a warm key's done record: the published VM, by name and
// instance ID, and the commit it was warmed at (ADR 26-11-23-564 §5).
type warmRecord struct {
	Plan     warmPlan  `json:"plan"`
	Name     string    `json:"name"`
	Instance string    `json:"instance"`
	Commit   string    `json:"commit"`
	Built    time.Time `json:"built"`
	LastUsed time.Time `json:"lastUsed"`
}

// warmFailure is a warm key's failed build, which holds its retry back until
// RetryAfter unless the tip has moved (ADR 26-11-23-564 §8).
type warmFailure struct {
	Commit     string    `json:"commit"`
	FailedAt   time.Time `json:"failedAt"`
	RetryAfter time.Time `json:"retryAfter"`
	Error      string    `json:"error"`
}

// warmIntent is what a member's create asks of its first start: a warm
// image of its source's remote, if one serves it then. A box imported from a
// container (ADR 26-12-08-382) is never one: it is not a new box, and its own
// data root, placed over the machine's, would bury what a warm image's script
// left there. A staged tree that cannot be read is taken as one.
func (r *MachineSandboxRuntime) warmIntent(req *workerapimodel.PoolSandboxCreateRequest, member bool) *warmIntent {
	if req == nil || !member || !req.ProvisionEgress.Set || !r.commits() || !req.Config.Source.Set {
		return nil
	}
	if imported, err := r.importedTreeStaged(strings.TrimSpace(req.SandboxId)); err != nil || imported {
		return nil
	}
	source := sandboxSources(r.paths, req)[0]
	remote := gitSourceCacheKey(source.git)
	if !strings.HasPrefix(remote, "remote/") {
		return nil
	}
	account := resolveSandboxUser(r.paths, req)
	if len(account.AdditionalGroups) == 0 {
		if harness, ok := req.ResolvedHarnessConfig.Get(); ok {
			account.AdditionalGroups = slices.Clone(harness.AdditionalGroups.Or(nil))
		}
	}
	slices.Sort(account.AdditionalGroups)
	account.AdditionalGroups = slices.Compact(account.AdditionalGroups)
	// An account the guest would still have to resolve, or a target the
	// build refuses, is the plan snapshot's: a build per retry would fail.
	if agentlayer.ValidateWarmPlacement(account, source.target) != nil {
		return nil
	}
	plan, err := r.newSnapshotPlan(r.snapshotBase(), req)
	if err != nil {
		return nil
	}
	plan.Size = requestedSize(req).machine().planSize()
	return &warmIntent{Plan: warmPlan{Snapshot: plan, Delivery: plan.delivered, Features: plan.features, Remote: remote, Target: source.target, Account: account}, Slug: source.slug}
}

// cachedWarmOptIn reports whether a create's repository opts in at the
// cached tip. Only then is its machine staged stopped for a warm image to
// replace at its first start; every other create keeps being made running.
func (r *MachineSandboxRuntime) cachedWarmOptIn(ctx context.Context, intent *warmIntent) bool {
	if intent == nil {
		return false
	}
	_, opted, err := r.cachedWarmTip(ctx, intent.Plan.Remote)
	return err == nil && opted
}

func (r *MachineSandboxRuntime) warmPath(dir, key string) string {
	return filepath.Join(r.root.PoolData(r.projectID, r.poolID), dir, key+".json")
}

func readWarmJSON[T any](path string) (T, error) {
	var result T
	data, err := os.ReadFile(path)
	if err != nil {
		return result, err
	}
	err = json.Unmarshal(data, &result)
	return result, err
}

func writeWarmJSON(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return fsdurable.WriteFile(path, data, 0o600)
}

const warmRecords = "warm-records"
const warmFailures = "warm-failures"

// warmDeliveryWait bounds how long an opted-in member's first start waits
// for its own delivery (ADR 26-11-23-564 §6). A client delivers a box's
// sources alongside its create, so the create's own start can come first;
// without the wait the box would start from the plan snapshot, and nothing
// asks again. One whose delivery is later still starts from the plan's
// snapshot. A variable for tests.
var warmDeliveryWait = time.Minute

const warmDeliveryPoll = 250 * time.Millisecond

// awaitWarmDelivery waits up to warmDeliveryWait for sandboxID's delivery
// of the intent's source to land, and returns "" once it has, or why not. It
// holds the cache (Use) for each look only, never across the wait, so a
// delivery is not held behind a sweep queued for the cache.
func (r *MachineSandboxRuntime) awaitWarmDelivery(ctx context.Context, sandboxID string, intent *warmIntent) string {
	ctx, cancel := context.WithTimeout(ctx, warmDeliveryWait)
	defer cancel()
	tick := time.NewTicker(warmDeliveryPoll)
	defer tick.Stop()
	for {
		path, release, err := r.gitCache.Use(ctx, intent.Plan.Remote)
		if err != nil {
			if ctx.Err() != nil {
				return "its delivery did not land in time"
			}
			return "its source's cache could not be read while waiting for its delivery"
		}
		delivered, err := r.gitCache.HasBranches(ctx, path, sandboxID, intent.Slug)
		release()
		if err != nil {
			if ctx.Err() != nil {
				return "its delivery did not land in time"
			}
			return "its delivery could not be read"
		}
		if delivered {
			return ""
		}
		select {
		case <-ctx.Done():
			return "its delivery did not land in time"
		case <-tick.C:
		}
	}
}

// warmFor applies ADR 26-11-23-564 §6 at a staged machine's first start:
// it waits for the box's own delivery (awaitWarmDelivery), then returns the
// warm image the box may be made from, held against the sweep until the
// returned release, or none with why, and asks for a rebuild where the
// table says to.
// Only the record's read and stamp hold the records lock: the Git checks,
// driver lookups and any VM drop run outside it, so one box's first start
// never waits behind another's.
func (r *MachineSandboxRuntime) warmFor(ctx context.Context, sandboxID string, intent *warmIntent) (warmRecord, func(), string) {
	none := func(why string) (warmRecord, func(), string) { return warmRecord{}, func() {}, why }
	if intent == nil {
		return none("not opted in at create")
	}
	p := intent.Plan
	key := p.key()
	if why := r.awaitWarmDelivery(ctx, sandboxID, intent); why != "" {
		return none(why)
	}
	path, release, err := r.gitCache.Use(ctx, p.Remote)
	if err != nil {
		return none("its source's cache could not be read")
	}
	defer release()
	tip, optedIn, err := r.warmTip(ctx, path)
	if err != nil || tip == "" {
		return none("no default tip is recorded")
	}
	if !optedIn {
		r.snapshots.records.Lock()
		record, _ := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
		err := r.unpublishWarmRecord(key, record)
		r.snapshots.records.Unlock()
		if err == nil {
			err = r.dropWarmVM(ctx, record.Name)
		}
		if err != nil {
			slog.WarnContext(ctx, "drop warm image", "error", err)
		}
		return none("the default tip has no .discobox/warm")
	}
	record, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return none("its warm record could not be read")
	}
	now := time.Now().UTC()
	use, rebuild := warmImageAge(now, record.Built, tip, record.Commit)
	if use {
		inst, err := r.engine.Driver.Instance(ctx, record.Name)
		use = err == nil && inst.ID == record.Instance
		rebuild = rebuild || errors.Is(err, machine.ErrNotFound) || (err == nil && !use)
	}
	if rebuild && r.gitCache.DeliveryCovers(ctx, path, sandboxID, intent.Slug, tip) {
		if state, _, err := r.snapshotState(ctx, p.Snapshot.Key()); err == nil && state == snapshotPublished {
			r.requestWarm(p, tip)
		}
	}
	if !use {
		return none("no warm image is held for it")
	}
	if !r.gitCache.DeliveryCovers(ctx, path, sandboxID, intent.Slug, record.Commit) {
		return none("its delivery does not cover the image's commit")
	}
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	// Read again under the lock: a build or a drop since the read above
	// leaves this start the plan snapshot, and the next box the new image.
	current, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
	if err != nil || current.Name != record.Name || current.Instance != record.Instance {
		return none("the warm image changed while it was chosen")
	}
	current.LastUsed = now
	if err := writeWarmJSON(r.warmPath(warmRecords, key), current); err != nil {
		slog.WarnContext(ctx, "stamp warm image use", "error", err)
	}
	return current, r.holdSnapshot(current.Name), ""
}

// unpublishWarmRecord removes key's done record, so no create picks its VM
// again; the caller holds the records lock, and drops the VM after it lets
// the lock go (dropWarmVM).
func (r *MachineSandboxRuntime) unpublishWarmRecord(key string, record warmRecord) error {
	if record.Name == "" {
		return nil
	}
	// Synced: a record back after a crash would serve a broken image again.
	if err := fsdurable.Remove(r.warmPath(warmRecords, key)); err != nil {
		return fmt.Errorf("unpublish warm image: %w", err)
	}
	return nil
}

// dropWarmVM destroys a warm VM no record names. One a create holds, or one
// the driver will not drop while copies made from it stand (ErrInUse), is
// left for the sweep.
func (r *MachineSandboxRuntime) dropWarmVM(ctx context.Context, name string) error {
	// No record names no VM: a repository that has not opted in usually has
	// none, and asking the driver for a nameless machine is a remote call.
	if name == "" || r.snapshotInUse(name) {
		return nil
	}
	if err := r.destroyMachine(ctx, name); err != nil {
		if errors.Is(err, machine.ErrInUse) {
			return nil
		}
		return err
	}
	return nil
}

func (r *MachineSandboxRuntime) requestWarm(plan warmPlan, commit string) {
	key := plan.key()
	active := newSnapshotBuild(plan.Snapshot.name())
	active.warmCommit = commit
	r.requestImageBuild("warm image", key, active, func() bool {
		failure, _ := readWarmJSON[warmFailure](r.warmPath(warmFailures, key))
		return failure.Commit == commit && time.Now().Before(failure.RetryAfter)
	}, func(ctx context.Context) error {
		err := r.buildWarm(ctx, active, plan, key, commit)
		switch {
		case err == nil:
			_ = os.Remove(r.warmPath(warmFailures, key))
		case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, gitcache.ErrWarmTipMoved), errors.Is(err, errNoWarmBase), errors.Is(err, errSnapshotOpened):
			slog.Info("a warm build ended with no image; the next create asks again", "key", key, "commit", commit, "reason", err)
		default:
			slog.Warn("build a warm image; its boxes start from the plan snapshot", "key", key, "commit", commit, "error", err, "retryAfter", snapshotRetryAfter)
			r.recordWarmFailure(key, commit, err)
		}
		return err
	})
}

var errNoWarmBase = errors.New("no published plan snapshot for warming")

func (r *MachineSandboxRuntime) recordWarmFailure(key, commit string, err error) {
	now := time.Now().UTC()
	// A commit missing from the cache waits like any failure: the retry
	// fails at the pin, before any VM is made, and a moved tip retries at
	// once.
	failure := warmFailure{Commit: commit, FailedAt: now, RetryAfter: now.Add(snapshotRetryAfter), Error: boundText(err.Error(), snapshotErrorLimit)}
	if writeErr := writeWarmJSON(r.warmPath(warmFailures, key), failure); writeErr != nil {
		slog.Warn("record warm failure", "key", key, "error", writeErr)
	}
}

func (r *MachineSandboxRuntime) buildWarm(ctx context.Context, build *snapshotBuild, p warmPlan, key, commit string) (result error) {
	plan := p.Snapshot
	base := plan.Key()
	hold := r.holdSnapshot(base)
	defer hold()
	state, _, err := r.snapshotState(ctx, base)
	if err != nil {
		return err
	}
	if state != snapshotPublished {
		return errNoWarmBase
	}
	name, err := newWarmMachineName(key, commit, time.Now())
	if err != nil {
		return err
	}
	id := layout.SnapshotIDPrefix + name
	_, revoke, err := r.gitCache.PinWarm(ctx, p.Remote, id, commit)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, revoke()) }()
	token, err := sandboxtoken.Issue(r.identityKey, sandboxtoken.Claims{ProjectID: r.projectID, PoolID: r.poolID, SandboxID: id, Scopes: []string{sandboxtoken.ScopeOriginFetch}}, snapshotBuildTimeout)
	if err != nil {
		return err
	}
	plan.delivered, plan.features = p.Delivery, p.Features
	doc := &agentlayer.WarmSnapshotPlan{Account: p.Account, Target: p.Target, Commit: commit, OriginToken: token}
	// The image this one replaces is dropped once the records lock is let
	// go: a destroy is a remote call every record stamp would wait on, and
	// a create that took it under the lock holds it (holdSnapshot), so
	// dropWarmVM leaves it for the sweep.
	var replaced string
	defer func() {
		if replaced != "" {
			_ = r.dropWarmVM(ctx, replaced)
		}
	}()
	return r.buildMachineImage(ctx, build, plan, key, name, id, snapshotMachineName(base), doc, revoke, func(inst machine.Instance) error {
		r.snapshots.records.Lock()
		defer r.snapshots.records.Unlock()
		path := r.warmPath(warmRecords, key)
		old, _ := readWarmJSON[warmRecord](path)
		now := time.Now().UTC()
		lastUsed := old.LastUsed
		if lastUsed.IsZero() {
			lastUsed = now
		}
		if err := writeWarmJSON(path, warmRecord{Plan: p, Name: name, Instance: inst.ID, Commit: commit, Built: now, LastUsed: lastUsed}); err != nil {
			return err
		}
		if old.Name != name {
			replaced = old.Name
		}
		return nil
	})
}

func (r *MachineSandboxRuntime) replaceWarmRoot(ctx context.Context, sandboxID string, record machineRecord, replacement warmReplacement) error {
	record.WarmReplacement = &replacement
	if err := r.writeMachineRecord(sandboxID, record); err != nil {
		return err
	}
	return r.finishWarmReplacement(ctx, sandboxID, replacement)
}

func (r *MachineSandboxRuntime) finishWarmReplacement(ctx context.Context, sandboxID string, replacement warmReplacement) error {
	if err := r.remakeMachine(ctx, sandboxID, replacement.Name, replacement.origin()); err != nil {
		if ctx.Err() != nil || replacement.Name == "" {
			return err
		}
		if replacement.Warm != "" {
			return r.remakeFromWarmBase(ctx, sandboxID, replacement.Snapshot)
		}
		return r.remakeFromWarmBase(ctx, sandboxID, "")
	}
	return nil
}

func (r *MachineSandboxRuntime) remakeFromWarmBase(ctx context.Context, sandboxID, key string) error {
	record, ok, err := r.readMachineRecord(sandboxID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNoContainer
	}
	if len(key) == 64 {
		release := r.holdSnapshot(key)
		defer release()
		if state, _, err := r.snapshotState(ctx, key); err == nil && state == snapshotPublished {
			return r.replaceWarmRoot(ctx, sandboxID, record, warmReplacement{Name: snapshotMachineName(key), Snapshot: key})
		}
	}
	return r.replaceWarmRoot(ctx, sandboxID, record, warmReplacement{})
}

// remakeFromFailedWarm handles a box made from a warm image whose agent
// never answered on its first start (ADR 26-11-23-564 §8): the image is
// dropped and backed off, if it is still the one published, and the box is
// made again from the plan's snapshot, or the base, in the same start.
func (r *MachineSandboxRuntime) remakeFromFailedWarm(ctx context.Context, sandboxID string, record machineRecord, cause error, wake time.Time) error {
	r.snapshots.records.Lock()
	current, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, record.Warm))
	failed := err == nil && current.Name == record.WarmMachine
	if failed {
		if err := r.unpublishWarmRecord(record.Warm, current); err != nil {
			slog.WarnContext(ctx, "unpublish failed warm image", "error", err)
		}
		r.recordWarmFailure(record.Warm, record.WarmCommit, cause)
	}
	r.snapshots.records.Unlock()
	slog.InfoContext(ctx, "a box made from a warm image never answered; making it again from the plan's snapshot", "sandboxId", sandboxID, "image", record.WarmMachine, "warm", record.Warm, "dropped", failed, "error", cause)
	if failed {
		if err := r.dropWarmVM(ctx, current.Name); err != nil {
			slog.WarnContext(ctx, "drop failed warm image", "error", err)
		}
	}
	if err := r.remakeFromWarmBase(ctx, sandboxID, record.Snapshot); err != nil {
		return errors.Join(cause, err)
	}
	return r.startLocked(ctx, sandboxID, wake, false)
}

// warmMachineDigits is how many hex digits end a warm build's VM name. A VM
// name has to fit the tightest driver: Archil names a VM's sandbox
// dvm-<pool>--<name>, at most 63 characters, and a sandbox machine's pool is
// pool-<16>, which leaves a name 36. Twelve digits make the name 34; the
// timestamp before them already sets builds a second apart.
const warmMachineDigits = 12

// newWarmMachineName names a warm build's VM: warm-, the UTC build start, and
// digits of the warm key, the commit and a random build ID (ADR 26-11-23-564
// §5).
func newWarmMachineName(key, commit string, now time.Time) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	digest := sha256.Sum256(append([]byte(key+commit), nonce[:]...))
	return fmt.Sprintf("warm-%s-%x", now.UTC().Format("20060102t150405z"), digest[:warmMachineDigits/2]), nil
}

func warmMachineName(name string) bool {
	if len(name) != len("warm-20060102t150405z-")+warmMachineDigits || !strings.HasPrefix(name, "warm-") || name[21] != '-' {
		return false
	}
	_, err := time.Parse("20060102t150405z", name[5:21])
	if err != nil {
		return false
	}
	_, err = hex.DecodeString(name[22:])
	return err == nil
}

func (r *MachineSandboxRuntime) listWarmKeys(dir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Dir(r.warmPath(dir, "")))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if key, ok := strings.CutSuffix(entry.Name(), ".json"); ok && !entry.IsDir() && len(key) == 64 {
			if _, err := hex.DecodeString(key); err == nil {
				keys = append(keys, key)
			}
		}
	}
	return keys, nil
}

// sweepWarm is the imaging sweep's warm pass (ADR 26-11-23-564 §5–6). It
// runs under the build lock, so no build is publishing meanwhile. Records are
// read and unpublished under the records lock; the Git checks, the rebuilds
// asked for and the VM drops run after it is let go.
func (r *MachineSandboxRuntime) sweepWarm(ctx context.Context, instances []machine.Instance, now time.Time) error {
	current := make(map[string]string)
	for _, inst := range instances {
		if warmMachineName(inst.Name) {
			current[inst.Name] = inst.ID
		}
	}
	type keyed struct {
		key    string
		record warmRecord
	}
	var recent []keyed
	held := make(map[string]bool)
	err := func() error {
		r.snapshots.records.Lock()
		defer r.snapshots.records.Unlock()
		keys, err := r.listWarmKeys(warmRecords)
		if err != nil {
			return err
		}
		for _, key := range keys {
			record, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
			if err != nil {
				return err
			}
			if current[record.Name] != record.Instance || now.Sub(record.LastUsed) >= snapshotRetention {
				if err := r.unpublishWarmRecord(key, record); err != nil {
					return err
				}
				continue
			}
			held[record.Name] = true
			if now.Sub(record.LastUsed) < warmRefreshAfter {
				recent = append(recent, keyed{key, record})
			}
		}
		return r.sweepWarmFailures(now)
	}()
	if err != nil {
		return err
	}
	var errs []error
	for _, k := range recent {
		tip, opted, err := r.cachedWarmTip(ctx, k.record.Plan.Remote)
		if err != nil || tip == "" {
			continue
		}
		if opted {
			if _, rebuild := warmImageAge(now, k.record.Built, tip, k.record.Commit); rebuild {
				r.requestWarm(k.record.Plan, tip)
			}
			continue
		}
		r.snapshots.records.Lock()
		if again, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, k.key)); err == nil && again.Name == k.record.Name {
			if err := r.unpublishWarmRecord(k.key, again); err != nil {
				errs = append(errs, err)
			} else {
				delete(held, again.Name)
			}
		}
		r.snapshots.records.Unlock()
	}
	for name := range current {
		if !held[name] && !r.snapshotInUse(name) {
			errs = append(errs, r.dropWarmVM(ctx, name))
		}
	}
	return errors.Join(errs...)
}

// sweepWarmFailures removes failure records whose retry time has passed:
// such a record no longer holds a build back and is no longer reported. The
// caller holds the records lock.
func (r *MachineSandboxRuntime) sweepWarmFailures(now time.Time) error {
	keys, err := r.listWarmKeys(warmFailures)
	if err != nil {
		return err
	}
	for _, key := range keys {
		failure, err := readWarmJSON[warmFailure](r.warmPath(warmFailures, key))
		if err == nil && now.Before(failure.RetryAfter) {
			continue
		}
		if err := os.Remove(r.warmPath(warmFailures, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// cachedWarmTip reads the cached default tip of remote and whether it opts
// in, holding the cache only for the read.
func (r *MachineSandboxRuntime) cachedWarmTip(ctx context.Context, remote string) (string, bool, error) {
	path, release, err := r.gitCache.Use(ctx, remote)
	if err != nil {
		return "", false, err
	}
	defer release()
	return r.warmTip(ctx, path)
}

// clearWarm is a cache clear's warm part: every record and failure goes,
// then every warm VM a create does not hold.
func (r *MachineSandboxRuntime) clearWarm(ctx context.Context) error {
	err := func() error {
		r.snapshots.records.Lock()
		defer r.snapshots.records.Unlock()
		// Synced, as an unpublish is: records back after a crash would
		// name images the sweep below has destroyed.
		for _, dir := range []string{filepath.Dir(r.warmPath(warmRecords, "")), filepath.Dir(r.warmPath(warmFailures, ""))} {
			if err := os.RemoveAll(dir); err != nil {
				return err
			}
			if err := fsdurable.SyncDir(filepath.Dir(dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		return nil
	}()
	if err != nil {
		return err
	}
	instances, err := r.engine.List(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for _, inst := range instances {
		if warmMachineName(inst.Name) {
			errs = append(errs, r.dropWarmVM(ctx, inst.Name))
		}
	}
	return errors.Join(errs...)
}

func (r *MachineSandboxRuntime) warmReport(boxes map[string]int64, now time.Time) (*WarmSnapshotReport, error) {
	report := &WarmSnapshotReport{Held: []HeldWarmSnapshot{}, Building: []BuildingWarmSnapshot{}, Failed: []FailedWarmSnapshot{}}
	keys, err := r.listWarmKeys(warmRecords)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		w, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		report.Held = append(report.Held, HeldWarmSnapshot{Key: key, Snapshot: w.Plan.Snapshot.Key(), Remote: w.Plan.Remote, Target: w.Plan.Target, Account: w.Plan.Account.Name, Commit: w.Commit, BuiltAt: w.Built, LastUsedAt: w.LastUsed, Boxes: boxes[w.Name]})
	}
	keys, err = r.listWarmKeys(warmFailures)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		f, err := readWarmJSON[warmFailure](r.warmPath(warmFailures, key))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if now.Before(f.RetryAfter) {
			report.Failed = append(report.Failed, FailedWarmSnapshot{Key: key, Commit: f.Commit, FailedAt: f.FailedAt, RetryAfter: f.RetryAfter, Error: f.Error})
		}
	}
	r.snapshots.mu.Lock()
	defer r.snapshots.mu.Unlock()
	for key, active := range r.snapshots.active {
		if active.warmCommit == "" {
			continue
		}
		entry := BuildingWarmSnapshot{Key: key, Commit: active.warmCommit, RequestedAt: active.requested}
		if !active.started.IsZero() {
			started := active.started
			entry.StartedAt = &started
		}
		report.Building = append(report.Building, entry)
	}
	return report, nil
}
