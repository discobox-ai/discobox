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

type warmCreateKey struct{}

// WithWarmCreate marks a create authorized by the control plane as a member
// create. Older control planes and sandbox-principal creates do not opt in.
func WithWarmCreate(ctx context.Context) context.Context {
	return context.WithValue(ctx, warmCreateKey{}, true)
}

type warmPlan struct {
	Snapshot snapshotPlan
	Delivery assetcache.Delivery
	Features map[string]sandboxconfig.Feature
	Remote   string
	Target   string
	Account  sandboxuser.User
}

type warmIntent struct {
	Plan warmPlan
	Slug string
}

func (p warmPlan) key() string {
	body, _ := json.Marshal(struct {
		Snapshot, Remote, Target string
		Account                  sandboxuser.User
	}{p.Snapshot.Key(), p.Remote, p.Target, p.Account})
	hash := sha256.Sum256(body)
	return hex.EncodeToString(hash[:])
}

type warmReplacement struct {
	Name   string
	Origin StartedFrom
}

type warmRecord struct {
	Plan                   warmPlan
	Name, Instance, Commit string
	Built, LastUsed        time.Time
}

func (r *MachineSandboxRuntime) warmIntent(ctx context.Context, req *workerapimodel.PoolSandboxCreateRequest) *warmIntent {
	if req == nil || ctx.Value(warmCreateKey{}) != true || !req.ProvisionEgress.Set || !r.commits() || !req.Config.Source.Set {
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
	if account.UID == nil || account.GID == nil || account.Name == "" || account.HomeDirectory == "" {
		return nil
	}
	plan, err := r.newSnapshotPlan(r.snapshotBase(), req)
	if err != nil {
		return nil
	}
	plan.Size = requestedSize(req).machine().planSize()
	return &warmIntent{Plan: warmPlan{Snapshot: plan, Delivery: plan.delivered, Features: plan.features, Remote: remote, Target: source.target, Account: account}, Slug: source.slug}
}

// cachedWarmOptIn keeps the make-running fast path for ordinary creates.
func (r *MachineSandboxRuntime) cachedWarmOptIn(ctx context.Context, intent *warmIntent) bool {
	if intent == nil || r.poolEdge != nil {
		return false
	}
	path, release, err := r.gitCache.Use(ctx, intent.Plan.Remote)
	if err != nil {
		return false
	}
	defer release()
	_, opted, err := r.warmTip(ctx, path)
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

func (r *MachineSandboxRuntime) warmFor(ctx context.Context, sandboxID string, intent *warmIntent) (warmRecord, func()) {
	if intent == nil {
		return warmRecord{}, func() {}
	}
	p := intent.Plan
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	path, release, err := r.gitCache.Use(ctx, p.Remote)
	if err != nil {
		return warmRecord{}, func() {}
	}
	defer release()
	delivered, err := r.gitCache.HasBranches(ctx, path, sandboxID, intent.Slug)
	if err != nil || !delivered {
		return warmRecord{}, func() {}
	}
	tip, optedIn, err := r.warmTip(ctx, path)
	if err != nil || tip == "" {
		return warmRecord{}, func() {}
	}
	key := p.key()
	record, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return warmRecord{}, func() {}
	}
	if !optedIn {
		if err := r.unpublishWarm(ctx, key, record); err != nil {
			slog.WarnContext(ctx, "drop warm image", "error", err)
		}
		return warmRecord{}, func() {}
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
	if !use || !r.gitCache.DeliveryCovers(ctx, path, sandboxID, intent.Slug, record.Commit) {
		return warmRecord{}, func() {}
	}
	record.LastUsed = now
	if err := writeWarmJSON(r.warmPath(warmRecords, key), record); err != nil {
		slog.WarnContext(ctx, "stamp warm image use", "error", err)
	}
	return record, r.holdSnapshot(record.Name)
}

// Caller holds the records lock. A held image or one with dependent machine
// copies is left for the orphan sweep.
func (r *MachineSandboxRuntime) unpublishWarm(ctx context.Context, key string, record warmRecord) error {
	if record.Name == "" {
		return nil
	}
	if err := os.Remove(r.warmPath(warmRecords, key)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unpublish warm image: %w", err)
	}
	return r.dropWarmVM(ctx, record.Name)
}

func (r *MachineSandboxRuntime) dropWarmVM(ctx context.Context, name string) error {
	if r.snapshotInUse(name) {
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
	r.requestImageBuild(key, active, func() bool {
		failure, _ := readWarmJSON[FailedWarmSnapshot](r.warmPath(warmFailures, key))
		return failure.Commit == commit && time.Now().Before(failure.RetryAfter)
	}, func(ctx context.Context) error {
		err := r.buildWarm(ctx, active, plan, key, commit)
		switch {
		case err == nil:
			_ = os.Remove(r.warmPath(warmFailures, key))
		case errors.Is(ctx.Err(), context.Canceled), errors.Is(err, gitcache.ErrWarmTipMoved), errors.Is(err, errNoWarmBase), errors.Is(err, errSnapshotOpened):
			slog.Info("a warm build ended with no image; the next create asks again", "key", key, "commit", commit, "reason", err)
		default:
			slog.Warn("build a warm image", "key", key, "commit", commit, "error", err)
			r.recordWarmFailure(key, commit, err)
		}
		return err
	})
}

var errWarmEdge = errors.New("warm imaging requires a direct pool connection")

var errNoWarmBase = errors.New("no published plan snapshot for warming")

func (r *MachineSandboxRuntime) recordWarmFailure(key, commit string, err error) {
	now := time.Now().UTC()
	failure := FailedWarmSnapshot{Key: key, Commit: commit, FailedAt: now, RetryAfter: now.Add(snapshotRetryAfter), Error: boundText(err.Error(), snapshotErrorLimit)}
	if errors.Is(err, gitcache.ErrWarmCommitMissing) {
		// A permanently missing object cannot be repaired by repeating the
		// imaging operation. A new commit supersedes this failure.
		failure.RetryAfter = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	if writeErr := writeWarmJSON(r.warmPath(warmFailures, key), failure); writeErr != nil {
		slog.Warn("record warm failure", "key", key, "error", writeErr)
	}
}

func (r *MachineSandboxRuntime) buildWarm(ctx context.Context, build *snapshotBuild, p warmPlan, key, commit string) (result error) {
	if r.poolEdge != nil {
		return errWarmEdge
	}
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
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	digest := sha256.Sum256(append([]byte(key+commit), nonce[:]...))
	name := fmt.Sprintf("warm-%s-%x", time.Now().UTC().Format("20060102t150405z"), digest[:12])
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
		if old.Name != "" {
			_ = r.dropWarmVM(ctx, old.Name)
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
	if err := r.remakeMachine(ctx, sandboxID, replacement.Name, replacement.Origin); err != nil {
		if ctx.Err() != nil || replacement.Name == "" {
			return err
		}
		if replacement.Origin.Warm != "" {
			return r.remakeFromWarmBase(ctx, sandboxID, replacement.Origin.Snapshot)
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
			return r.replaceWarmRoot(ctx, sandboxID, record, warmReplacement{Name: snapshotMachineName(key), Origin: StartedFrom{Snapshot: key}})
		}
	}
	return r.replaceWarmRoot(ctx, sandboxID, record, warmReplacement{})
}

func (r *MachineSandboxRuntime) remakeFromFailedWarm(ctx context.Context, sandboxID string, record machineRecord, cause error, wake time.Time) error {
	r.snapshots.records.Lock()
	current, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, record.Warm))
	if err == nil && current.Name == record.WarmMachine {
		if err := r.unpublishWarm(ctx, record.Warm, current); err != nil {
			slog.WarnContext(ctx, "drop failed warm image", "error", err)
		}
		r.recordWarmFailure(record.Warm, record.WarmCommit, cause)
	}
	r.snapshots.records.Unlock()
	if err := r.remakeFromWarmBase(ctx, sandboxID, record.Snapshot); err != nil {
		return errors.Join(cause, err)
	}
	return r.startLocked(ctx, sandboxID, wake, false)
}

func warmMachineName(name string) bool {
	if len(name) != len("warm-20060102t150405z-")+24 || !strings.HasPrefix(name, "warm-") || name[21] != '-' {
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

func (r *MachineSandboxRuntime) sweepWarm(ctx context.Context, instances []machine.Instance, now time.Time) error {
	r.snapshots.records.Lock()
	defer r.snapshots.records.Unlock()
	keys, err := r.listWarmKeys(warmRecords)
	if err != nil {
		return err
	}
	current := make(map[string]string)
	for _, inst := range instances {
		if warmMachineName(inst.Name) {
			current[inst.Name] = inst.ID
		}
	}
	held := make(map[string]bool)
	for _, key := range keys {
		record, err := readWarmJSON[warmRecord](r.warmPath(warmRecords, key))
		if err != nil {
			return err
		}
		if current[record.Name] != record.Instance || now.Sub(record.LastUsed) >= snapshotRetention {
			if err := r.unpublishWarm(ctx, key, record); err != nil {
				return err
			}
			continue
		}
		if now.Sub(record.LastUsed) < warmRefreshAfter {
			path, release, err := r.gitCache.Use(ctx, record.Plan.Remote)
			if err == nil {
				tip, opted, err := r.warmTip(ctx, path)
				release()
				if err == nil && tip != "" {
					if !opted {
						if err := r.unpublishWarm(ctx, key, record); err != nil {
							return err
						}
						continue
					}
					if _, rebuild := warmImageAge(now, record.Built, tip, record.Commit); rebuild {
						r.requestWarm(record.Plan, tip)
					}
				}
			}
		}
		held[record.Name] = true
	}
	for name := range current {
		if !held[name] && !r.snapshotInUse(name) {
			if err := r.dropWarmVM(ctx, name); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *MachineSandboxRuntime) clearWarm(ctx context.Context) error {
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
		if err := r.unpublishWarm(ctx, key, record); err != nil {
			return err
		}
	}
	instances, err := r.engine.List(ctx)
	if err != nil {
		return err
	}
	for _, inst := range instances {
		if warmMachineName(inst.Name) {
			if err := r.dropWarmVM(ctx, inst.Name); err != nil {
				return err
			}
		}
	}
	return os.RemoveAll(filepath.Dir(r.warmPath(warmFailures, "")))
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
		f, err := readWarmJSON[FailedWarmSnapshot](r.warmPath(warmFailures, key))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if now.Before(f.RetryAfter) {
			report.Failed = append(report.Failed, f)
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
