package pools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-faster/jx"
	"gorm.io/gorm"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/platform"
	"github.com/discobox-ai/discobox/pkg/poolhealth"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// SandboxStateReporter records agent-observed sandbox states through the
// sandbox control plane, which owns the sandbox rows.
type SandboxStateReporter interface {
	CompleteSandboxSuspend(context.Context, string, string, string, int64) error
	ReportSandboxStates(ctx context.Context, batch store.SandboxStateReportBatch) error
	// ReportSandboxProgress records provisioning progress on sandboxes this
	// pool hosts (ADR 0060). It rides the same channel as state but is applied
	// separately: progress carries no observed state and takes no part in the
	// complete-sync rule.
	ReportSandboxProgress(ctx context.Context, poolID string, reportedAt time.Time, reports []store.SandboxProgressReport) error
	// SandboxAgentStatusReported is told each sandbox status as it is
	// recorded, for what the status asks the control plane to do: power the
	// sandbox down when it reports itself idle or asks to sleep
	// (ADR 26-10-16-337 §5).
	SandboxAgentStatusReported(ctx context.Context, projectID, sandboxID string, status json.RawMessage) error
	// SandboxAgentUnreachableReported is told each sandbox the pool reports
	// its agent unreachable on, once the report is recorded, for the
	// power-down the status still stored asks for (ADR 26-12-09-943 §1).
	SandboxAgentUnreachableReported(ctx context.Context, projectID, sandboxID string) error
}

// SetSandboxStateReporter wires the sandbox service dependency for
// agent-reported sandbox states.
func (s *Service) SetSandboxStateReporter(reporter SandboxStateReporter) {
	s.sandboxReporter = reporter
}

// declaredPlatform reads the platform a pool agent says its pool hosts (ADR
// 0145 §1). One that is not an os/arch pair is refused. None at all is an
// agent from before platforms, which still has to be able to report: the
// zero platform it returns is resolved by store.recordPoolPlatform.
func declaredPlatform(declared services.OptString) (platform.Platform, error) {
	hosts, err := platform.Parse(declared.Or(""))
	if err != nil {
		return platform.Platform{}, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return hosts, nil
}

// declaredImageKind reads the kind of image a pool agent says its pool runs
// (ADR 26-10-09-106 §4). One that is neither OCI nor a VM driver's is
// refused. None at all is an agent from before kinds, which runs OCI images:
// the zero kind it returns is resolved by store.recordPoolImageKind.
func declaredImageKind(declared services.OptString) (platform.ImageKind, error) {
	runs, err := platform.ParseImageKind(declared.Or(""))
	if err != nil {
		return platform.ImageKind{}, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	return runs, nil
}

// UpdatePoolStatus records an agent heartbeat. Only the authenticated pool
// principal for the same pool may report.
func (s *Service) UpdatePoolStatus(ctx context.Context, poolID string, input services.UpdatePoolStatusBody) (*model.Pool, error) {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to update this status")
	}
	hosts, err := declaredPlatform(input.Platform)
	if err != nil {
		return nil, err
	}
	runs, err := declaredImageKind(input.ImageKind)
	if err != nil {
		return nil, err
	}
	// An agent that now holds sentinels to grants or takes their value
	// generations, or no longer does, is sent its sandboxes' sentinels again in
	// the shape it takes, in the transaction that records it: nothing else
	// about them has changed, so nothing else would send them (ADR
	// 26-11-03-329 §3). A report that turns the pool active and ready has
	// its sandboxes' due wakes sent, in the same transaction (ADR
	// 26-11-15-829 §2), which is why the pool is read before it is written.
	var pool, before *model.Pool
	err = s.store.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		var err error
		if before, err = txStore.GetPoolByID(ctx, poolID); err != nil {
			return err
		}
		reported, sentinelsChanged, err := txStore.UpdatePoolStatus(ctx, poolID, hosts, runs, store.AgentDeclarations{
			Grants:              input.SentinelGrants.Or(false),
			Generations:         input.SentinelGenerations.Or(false),
			BodyPlaces:          input.SentinelBodyPlaces.Or(false),
			WebSocket:           input.SentinelWebSocket.Or(false),
			Git:                 input.SentinelGit.Or(false),
			FormPlaces:          input.SentinelFormPlaces.Or(false),
			GrantMarks:          input.SentinelGrantMarks.Or(false),
			StrictMethods:       input.SentinelStrictMethods.Or(false),
			SourceDefaultBranch: input.SourceDefaultBranch.Or(false),
			SourceSSH:           input.SourceSSH.Or(false),
			SSH:                 input.SentinelSSH.Or(false),
			PoolSyncListAge:     input.PoolSyncListAge.Or(false),
			WakeStarts:          input.WakeStarts.Or(false),
			SecretMetadata:      input.SecretMetadata.Or(false),
			SignIns:             input.SignIns.Or(false),
			UsageRoutes:         input.UsageRoutes.Or(false),
			DestinationRules:    input.DestinationRules.Or(false),
		}, input.Ready, input.Schedulable, healthConditions(input.HealthConditions), input.Degraded, input.AvailableCpuVcpus, input.AvailableMemoryBytes, input.AvailableStorageBytes, services.RawMessage(input.Conditions))
		if err != nil {
			return err
		}
		pool = reported
		if s.sandboxes == nil {
			return nil
		}
		if sentinelsChanged {
			if err := s.sandboxes.MarkPoolSentinelsTx(ctx, txStore, txDB, pool.ProjectID, pool.ID); err != nil {
				return err
			}
		}
		// An agent that now takes usage routes is sent each sandbox's with
		// its proxy policy, so the boxes it already hosts are counted too
		// (ADR 26-12-01-953 §3).
		if before.UsageRoutes != pool.UsageRoutes || before.DestinationRules != pool.DestinationRules {
			if err := s.sandboxes.MarkPoolProxyPolicyTx(ctx, txStore, txDB, pool.ProjectID, pool.ID); err != nil {
				return err
			}
		}
		return s.sandboxes.MarkPoolDueWakesTx(ctx, txStore, txDB, before, pool)
	})
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	// A ready first report of an agent process is what tells the upgrade
	// watch a restarted agent is the new one, however soon after the
	// recorded restart it lands (ADR 26-11-15-602 §2). It is read at the
	// time the report was stamped with, after the report is stored.
	if input.FirstReport.Or(false) && input.Ready && s.pools != nil && pool.StatusReportedAt != nil {
		s.pools.Upgrades().firstReported(pool.ID, *pool.StatusReportedAt)
	}
	// A pool that names its sandboxes' OS takes no sandbox while its agent
	// declares another (store.recordPoolPlatform, ADR 26-11-11-963 §1). Say
	// why, since nothing else on the pool does: an agent from before the
	// upgrade, or a provider-override bundle's, keeps declaring its own.
	if pool.SandboxOS != "" && hosts.OS != pool.SandboxOS {
		slog.WarnContext(ctx, "pool agent declares another platform than the OS its pool names; the pool takes no sandboxes until it declares that OS",
			"poolId", pool.ID, "sandboxOs", pool.SandboxOS, "declared", hosts.String())
	}
	// A heartbeat from a pool recorded `offline` is the observation that the
	// host is back, and one from a pool still `registering` that its agent
	// runs on the key its maker enrolled. Either reaches the reconciler as a
	// dirty mark rather than by writing State here (ADR 0017 §10); the mark is
	// what promotes the pool to `active` promptly instead of waiting for the
	// drift scan.
	// So is a report that newly finds the pool's edge refusing its sandboxes'
	// credential: the reconcile it marks places a new one (ADR 26-12-01-339
	// §4), rather than the drift scan.
	refused := newSandboxEdgeRefusal(before, pool)
	if refused {
		slog.WarnContext(ctx, "pool agent reports its edge refusing its sandboxes' credential; reconciling the pool to place a new one", "poolId", pool.ID)
	}
	if (refused || pool.State == model.PoolStateOffline || pool.State == model.PoolStateRegistering) && s.pools != nil {
		if err := s.pools.SchedulePoolReconciliation(ctx, pool.ProjectID, pool.ID); err != nil {
			return nil, err
		}
	}
	return pool, nil
}

// newSandboxEdgeRefusal reports whether after, a pool as its status report
// left it, carries a refusal of its sandboxes' edge credential that before did
// not carry for that credential, named by its expiry.
func newSandboxEdgeRefusal(before, after *model.Pool) bool {
	refusal, ok := after.SandboxEdgeRefusal()
	if !ok {
		return false
	}
	previous, was := before.SandboxEdgeRefusal()
	return !was || !previous.Expires.Equal(refusal.Expires)
}

// sandboxesOnPool is the set of sandbox IDs assigned to the pool. The handlers
// below read it once per request and skip every sandbox the pool names that is
// not in it. Loading each sandbox to check its pool instead cost a third of
// the server's CPU with 382 sandboxes (#3025). Agents report every few
// seconds, so the read must see every committed write without waiting for
// SQLite's write connection.
func (s *Service) sandboxesOnPool(ctx context.Context, pool *model.Pool) (map[string]bool, error) {
	ids, err := s.store.OnCurrentRead().ListSandboxIDsForPool(ctx, pool.ProjectID, pool.ID)
	if err != nil {
		return nil, err
	}
	hosted := make(map[string]bool, len(ids))
	for _, id := range ids {
		hosted[id] = true
	}
	return hosted, nil
}

// MintSandboxAgentStatusTokens mints short-lived sandbox-agent tokens for the
// sandboxes a pool agent requests, so its standing poll can read each
// sandbox agent's status (ADR 0030) and inventory (ADR 26-10-11-657) without
// discobox-server ever originating a call into a sandbox itself.
//
// The minted scopes are always exactly ScopeStatusRead and
// ScopeInventoryRead, Go literals never derived from the request: there is no
// code path here, buggy or malicious, by which this endpoint can mint
// anything broader.
func (s *Service) MintSandboxAgentStatusTokens(ctx context.Context, poolID string, input services.MintSandboxAgentStatusTokensBody) (*services.MintSandboxAgentStatusTokensResponseBody, error) {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to mint sandbox-agent status tokens")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	hosted, err := s.sandboxesOnPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	tokens := make([]services.SandboxAgentStatusToken, 0, len(input.SandboxIds))
	for _, sandboxID := range input.SandboxIds {
		sandboxID = strings.TrimSpace(sandboxID)
		if sandboxID == "" {
			continue
		}
		if !hosted[sandboxID] {
			// Skip sandboxes this pool doesn't host rather than failing the whole
			// batch: a pool cannot obtain a token for a sandbox it does not own.
			continue
		}
		token, err := s.pools.CreateSandboxAgentToken(ctx, poolagentauth.TokenClaims{
			ProjectID: pool.ProjectID,
			PoolID:    poolID,
			SandboxID: sandboxID,
			Scopes:    []string{poolagentauth.ScopeStatusRead, poolagentauth.ScopeInventoryRead},
		})
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, services.SandboxAgentStatusToken{
			SandboxId: sandboxID,
			Token:     token,
			ExpiresAt: time.Now().UTC().Add(poolagentauth.TokenTTL),
		})
	}
	return &services.MintSandboxAgentStatusTokensResponseBody{Tokens: tokens}, nil
}

// ReportSandboxAgentStatus records pool-agent-polled sandbox status (git
// status, harness session state, active connections — see ADR 0030, a
// distinct channel from ReportPoolSandboxStates below, which is pool-agent's
// own observed container power state, ADR 0017 §10). Entries
// naming a sandbox this pool does not host are skipped rather than failing
// the whole batch: a pool cannot write status onto a sandbox it doesn't own,
// but one bad entry must not block every other sandbox's update in the tick.
func (s *Service) ReportSandboxAgentStatus(ctx context.Context, poolID string, probeAt time.Time, input services.ReportSandboxAgentStatusBody) error {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to report sandbox agent status")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	hosted, err := s.sandboxesOnPool(ctx, pool)
	if err != nil {
		return err
	}
	for _, entry := range input.Sandboxes {
		sandboxID := strings.TrimSpace(entry.SandboxId)
		if sandboxID == "" {
			continue
		}
		if !hosted[sandboxID] {
			continue
		}
		observedAt, ok := model.ReportedTime(entry.ObservedAt)
		if !ok {
			continue
		}
		message := entry.Unreachable.Or("")
		sample, hasSample := entry.Status.Get()
		if message != "" {
			if probeAt.IsZero() || hasSample {
				continue
			}
		} else if !hasSample {
			continue
		}
		// The raw counters of every process, which the pool agent turns into
		// the rates of the resource report. Nothing reads them here, and they
		// are most of a status (ADR 26-12-31-025 §2).
		delete(sample, "resources")
		status, err := json.Marshal(sample)
		if err != nil {
			continue
		}
		report := store.SandboxAgentStatusReport{
			ProjectID: pool.ProjectID, PoolID: poolID, SandboxID: sandboxID,
			Status: status, ObservedAt: observedAt, LastActiveAt: reportedLastAccess(sample, observedAt),
			ProbeAt: probeAt, Unreachable: message,
		}
		if meta, ok := reportedMeta(sample); ok {
			report.Meta = &meta
		}
		err = s.store.UpdateSandboxAgentStatus(ctx, report)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if message != "" {
			if s.sandboxReporter != nil {
				if err := s.sandboxReporter.SandboxAgentUnreachableReported(ctx, pool.ProjectID, sandboxID); err != nil {
					return err
				}
			}
			continue
		}
		var skillsRevision int64
		if raw, supported := sample["managedSkillsRevision"]; supported && json.Unmarshal(raw, &skillsRevision) == nil {
			if err := s.store.ObserveSandboxSkills(ctx, pool.ProjectID, poolID, sandboxID, skillsRevision); err != nil {
				return err
			}
		}
		if raw, supported := sample["appliedSourceResets"]; supported {
			var resets map[string]int64
			if json.Unmarshal(raw, &resets) == nil {
				if err := s.store.ObserveSourceResets(ctx, pool.ProjectID, poolID, sandboxID, resets); err != nil {
					return err
				}
			}
		}
		if s.sandboxReporter != nil {
			if err := s.sandboxReporter.SandboxAgentStatusReported(ctx, pool.ProjectID, sandboxID, status); err != nil {
				return err
			}
		}
	}
	return nil
}

// maxSandboxInventoryBytes bounds one stored inventory. The pool agent posts
// nothing larger; this is the same bound held where the row is written.
const maxSandboxInventoryBytes = 4 << 20

// ReportSandboxInventories records the inventories a pool agent read from its
// sandboxes — what their list reads answer — so those reads can be answered
// while a sandbox is not running (ADR 26-10-11-657 §2).
//
// An entry with an inventory replaces the one held. An entry with a digest
// alone says the inventory held under that digest still stood at observedAt;
// when no inventory is held under it, the sandbox is named in the answer and
// the pool agent sends it in full next time. Entries naming a sandbox this
// pool does not host are skipped, as the status batch skips them.
func (s *Service) ReportSandboxInventories(ctx context.Context, poolID string, input services.ReportSandboxInventoriesBody) (*services.ReportSandboxInventoriesResponseBody, error) {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to report sandbox inventories")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	hosted, err := s.sandboxesOnPool(ctx, pool)
	if err != nil {
		return nil, err
	}
	response := &services.ReportSandboxInventoriesResponseBody{Wanted: []string{}}
	for _, entry := range input.Sandboxes {
		sandboxID := strings.TrimSpace(entry.SandboxId)
		digest := strings.TrimSpace(entry.Digest)
		if sandboxID == "" || digest == "" {
			continue
		}
		if !hosted[sandboxID] {
			continue
		}
		inventory, full := entry.Inventory.Get()
		if !full {
			held, err := s.store.ConfirmSandboxInventory(ctx, pool.ProjectID, sandboxID, digest, entry.ObservedAt)
			if err != nil {
				return nil, err
			}
			if !held {
				response.Wanted = append(response.Wanted, sandboxID)
			}
			continue
		}
		document, err := json.Marshal(inventory)
		if err != nil || len(document) > maxSandboxInventoryBytes {
			continue
		}
		// The store checks again that the pool still hosts the sandbox, in
		// the transaction that writes: it may have been deleted since the
		// look above.
		if err := s.store.PutSandboxInventory(ctx, pool.ProjectID, poolID, sandboxID, digest, document, entry.ObservedAt); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	return response, nil
}

// reportedMeta is the name, description and tags a status report carries
// (ADR 0136), and whether it carries them to record. A report with no meta —
// from an agent that could not read its meta file, or one older than meta —
// leaves the recorded copy as it was: absent is "not known", and recording it
// as empty would say the name and description were cleared and every tag
// removed. A meta that is there is the whole of what the file holds, and each
// of its fields is optional (ADR 26-10-12-026 §1): one it leaves out is unset.
// Meta that is not valid, or holds a field this server does not know, is not
// recorded either; the sandbox agent validates what it reports, so meta that
// fails here was not written by it.
func reportedMeta(status map[string]jx.Raw) (sandboxmeta.Meta, bool) {
	raw, ok := status["meta"]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return sandboxmeta.Meta{}, false
	}
	meta, err := sandboxmeta.Parse(raw)
	if err != nil {
		return sandboxmeta.Meta{}, false
	}
	return meta, true
}

// ListPoolHeldSandboxes answers the pool agent's volume reaper with every
// sandbox the control plane holds on the pool. The reaper collects a tree only
// once its sandbox has been outside this set for its retention window, so the
// set is every row in any state — archived, failed, and mid-delete included —
// and is exactly one pool wide, like the tree it is judged against
// (ADR 26-10-01-876).
func (s *Service) ListPoolHeldSandboxes(ctx context.Context, poolID string) ([]string, error) {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return nil, apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to list this pool's sandboxes")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	return s.store.ListSandboxIDsForPool(ctx, pool.ProjectID, pool.ID)
}

// ReportPoolResources records what a pool and its sandboxes are consuming
// (ADR 0071, resource accounting).
//
// The pool-wide half — the pool's own totals and its disk — lands on the pool
// row. Each sandbox's half lands on that sandbox's row, so a client looking at
// one sandbox does not have to fetch its pool to find out what it is using.
//
// Entries naming a sandbox this pool does not host are skipped rather than
// failing the whole report, for the same reason the status batch skips them: a
// pool cannot write onto a sandbox it does not own, but one stale entry must
// not discard every other sandbox's accounting for this tick.
func (s *Service) ReportPoolResources(ctx context.Context, poolID string, input services.ReportPoolResourcesBody) error {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to report pool resources")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	reportedAt := input.Report.ReportedAt
	if reportedAt.IsZero() {
		reportedAt = time.Now().UTC()
	}

	// The pool's own record carries the report without the per-sandbox array,
	// which is on the sandboxes themselves. Storing it in both places would
	// duplicate the largest part of the payload and leave two copies to
	// disagree the moment one write succeeded and the other did not.
	poolResources := encodePoolResourceReport(reportedAt, input)
	if err := s.store.RecordPoolResources(ctx, poolID, poolResources, reportedAt); err != nil {
		return apperrors.NotFound(err, "pool not found")
	}

	hosted, err := s.sandboxesOnPool(ctx, pool)
	if err != nil {
		return err
	}
	for _, entry := range input.Sandboxes {
		sandboxID := strings.TrimSpace(entry.SandboxId)
		if sandboxID == "" {
			continue
		}
		if !hosted[sandboxID] {
			continue
		}
		// The model tokens are not resources: they are summed over the
		// sandbox's series into a record of their own, which outlives any
		// one pool's report (ADR 26-12-01-953 §5).
		// A usage write that fails (a lock timeout, say) is logged and
		// skipped: it must not discard this sandbox's resources, or any later
		// sandbox's in the report.
		if usage, ok := entry.Models.Get(); ok {
			if err := s.recordModelUsage(ctx, pool.ProjectID, poolID, sandboxID, usage, reportedAt); err != nil {
				slog.WarnContext(ctx, "pool resource report: storing a sandbox's model usage or plan windows failed; its resources are stored regardless",
					"poolId", poolID, "sandboxId", sandboxID, "error", err)
			}
			entry.Models.Reset()
		}
		// Encoded through the generated encoder rather than encoding/json:
		// an ogen optional field writes nothing at all when it is unset, which
		// encoding/json rejects as truncated output. The entry is stored as the
		// contract defines it, so a reader decodes it with the same schema the
		// agent sent.
		var encoder jx.Encoder
		entry.Encode(&encoder)
		resources := model.RawJSON(encoder.Bytes())
		// A sandbox that reported no counters still reported its disk, and its
		// entry has no observation time of its own; the report's own time is
		// what makes it possible to tell fresh accounting from stale.
		// The same goes for a time the sandbox gave that cannot be used.
		observedAt, ok := model.ReportedTime(entry.ObservedAt.Or(reportedAt))
		if !ok || observedAt.IsZero() {
			observedAt = reportedAt
		}
		if err := s.store.UpdateSandboxResources(ctx, pool.ProjectID, sandboxID, resources, observedAt); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}

// recordModelUsage stores the tokens a pool's proxy counted for one of its
// sandboxes, and the plan windows its responses carried, which are kept on
// the secrets that spent them (ADR 26-12-01-953 §§5, 8). A sandbox the pool
// no longer hosts by the time the row is written is skipped, as the resource
// entry is.
//
// Only secrets delivered to the sandbox take a plan or are named as its
// logins: the store holds that rule, in the transaction of each write.
func (s *Service) recordModelUsage(ctx context.Context, projectID, poolID, sandboxID string, usage serverapi.SandboxModelUsageReport, reportedAt time.Time) error {
	report := store.SandboxModelUsageReport{
		SeriesID:   usage.SeriesId.Or(""),
		Models:     modelCounts(usage.Models),
		ReportedAt: reportedAt,
	}
	if task, ok := usage.Task.Get(); ok {
		report.Task = &modelusage.Task{Since: task.Since, Start: task.Start, Models: modelCounts(task.Models)}
	}
	var plans []modelusage.Plan
	for _, plan := range usage.Plans {
		if len(plan.Windows) == 0 {
			continue
		}
		windows := make([]modelusage.PlanWindow, 0, len(plan.Windows))
		for _, window := range plan.Windows {
			windows = append(windows, modelusage.PlanWindow{
				Name:        window.Name,
				Utilization: window.Utilization,
				ResetsAt:    window.ResetsAt.Or(time.Time{}),
				Status:      window.Status.Or(""),
			})
		}
		plans = append(plans, modelusage.Plan{SecretID: plan.SecretId, ObservedAt: plan.ObservedAt, Windows: windows})
		report.PlanSecretIDs = append(report.PlanSecretIDs, plan.SecretId)
	}
	if err := s.store.RecordSandboxModelUsage(ctx, projectID, poolID, sandboxID, report); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	var errs []error
	for _, plan := range plans {
		// Each secret's windows are their own write: one that fails leaves
		// the others, and the usage already stored, as they are.
		if err := s.store.RecordSecretPlan(ctx, projectID, sandboxID, plan); err != nil {
			errs = append(errs, fmt.Errorf("plan windows of secret %s: %w", plan.SecretID, err))
		}
	}
	return errors.Join(errs...)
}

func modelCounts(models []serverapi.ModelTokenCounts) []modelusage.ModelCounts {
	counts := make([]modelusage.ModelCounts, 0, len(models))
	for _, m := range models {
		counts = append(counts, modelusage.ModelCounts{
			Model:    m.Model,
			Requests: m.Requests,
			Counts: modelusage.Counts{
				Input:      m.InputTokens,
				CacheRead:  m.CacheReadTokens,
				CacheWrite: m.CacheWriteTokens,
				Output:     m.OutputTokens,
				Reasoning:  m.ReasoningTokens,
			},
		})
	}
	return counts
}

// encodePoolResourceReport is the pool's half of a resource report as it is
// stored: the report object exactly as the agent sent it. Per-sandbox figures
// are not in it — each rides its own sandbox row, so the figure lives in one
// place and two copies cannot disagree.
//
// Nothing is copied field by field. The agent sends this half as one object and
// it is stored as one object, so the stored shape cannot drift from the
// reported one as either evolves.
//
// Encoded through the generated encoder rather than encoding/json: an ogen
// optional field writes nothing at all when unset, which encoding/json rejects
// as truncated output.
func encodePoolResourceReport(reportedAt time.Time, input services.ReportPoolResourcesBody) model.RawJSON {
	report := input.Report
	report.ReportedAt = reportedAt
	var encoder jx.Encoder
	report.Encode(&encoder)
	return model.RawJSON(encoder.Bytes())
}

// reportedLastAccess is the newest client access the status payload carries:
// the max of the sessions' lastAccessedAt, taken as observedAt when any
// session has a client attached at observation. This is what makes the
// sandbox's LastActiveAt mean "a person touched it" — the shim under each
// terminal records attaches and keystrokes, the report carries them here,
// and the store only ever moves the column forward. The payload is opaque to
// this service (it is relayed as the sandbox-agent sent it), so the sessions
// are decoded here into the schema type they were sent as; a payload without
// them yields nil, which updates nothing.
func reportedLastAccess(status map[string]jx.Raw, observedAt time.Time) *time.Time {
	raw, ok := status["sessions"]
	if !ok {
		return nil
	}
	// A local struct, not the generated schema type: the payload is relayed
	// verbatim from whatever sandbox-agent version the sandbox runs, and the
	// generated type rejects any field it does not declare
	// (additionalProperties: false). Reading only the two fields this needs
	// keeps an agent on either side of a schema change from zeroing a
	// sandbox's last-active time.
	var sessions []struct {
		AttacherCount  int        `json:"attacherCount"`
		LastAccessedAt *time.Time `json:"lastAccessedAt"`
	}
	if err := json.Unmarshal(raw, &sessions); err != nil {
		return nil
	}
	var latest time.Time
	for _, session := range sessions {
		if session.AttacherCount > 0 && observedAt.After(latest) {
			latest = observedAt
		}
		if session.LastAccessedAt == nil {
			continue
		}
		if at, ok := model.ReportedTime(*session.LastAccessedAt); ok && at.After(latest) {
			latest = at
		}
	}
	if latest.IsZero() {
		return nil
	}
	return &latest
}

// powerOperationReports is the batch's power operation records (ADR
// 26-12-12-853 §5). Kind and step are the pool's words, stored and shown and
// never branched on; the schema bounds them and the message. A sandbox named
// twice keeps its last entry, as the agent holds at most one record each.
func powerOperationReports(in []services.PoolSandboxPowerOperation) []store.SandboxPowerOperationReport {
	if len(in) == 0 {
		return nil
	}
	out := make([]store.SandboxPowerOperationReport, 0, len(in))
	for _, entry := range in {
		sandboxID := strings.TrimSpace(entry.SandboxId)
		if sandboxID == "" {
			continue
		}
		report := store.SandboxPowerOperationReport{SandboxID: sandboxID}
		if operation, ok := entry.Operation.Get(); ok {
			report.Operation = &model.SandboxPowerOperation{
				Kind:        operation.Kind,
				Step:        operation.Step.Or(""),
				BeganAt:     operation.BeganAt.UTC(),
				LastMovedAt: operation.LastMovedAt.UTC(),
				Outcome:     string(operation.Outcome),
				Message:     operation.Message.Or(""),
			}
		}
		out = append(out, report)
	}
	return out
}

// ReportPoolSandboxStates records a batch of sandbox state observations from
// the agent hosting them (ADR 0017 §10).
//
// It writes observations only. Nothing here bumps a generation or touches
// desired state: what the agent saw is not a request for anything, and the
// control plane holds no opinion about whether a sandbox should be running.
func (s *Service) ReportPoolSandboxStates(ctx context.Context, poolID string, input services.ReportPoolSandboxStatesBody) error {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to report sandbox states")
	}
	if s.sandboxReporter == nil {
		return errors.New("sandbox state reporter is required")
	}
	reports := make([]store.SandboxStateReport, 0, len(input.States))
	for _, state := range input.States {
		sandboxID := strings.TrimSpace(state.SandboxId)
		if sandboxID == "" {
			continue
		}
		report := store.SandboxStateReport{
			SandboxID: sandboxID,
			State:     string(state.State),
		}
		if from, ok := state.StartedFrom.Get(); ok {
			// Stored in the client-facing shape, as progress is below: the
			// two are separate contracts. The enum crosses as a string, which
			// TestStartedFromVocabulariesMatch pins.
			observed := serverapi.SandboxStartedFrom{
				From:     serverapi.SandboxStartedFromFrom(from.From),
				Snapshot: from.Snapshot,
				Reason:   from.Reason,
			}
			payload, err := observed.MarshalJSON()
			if err != nil {
				return err
			}
			report.StartedFrom = payload
		}
		reports = append(reports, report)
	}
	unread := make([]string, 0, len(input.Unread))
	for _, sandboxID := range input.Unread {
		if sandboxID = strings.TrimSpace(sandboxID); sandboxID != "" {
			unread = append(unread, sandboxID)
		}
	}
	batch := store.SandboxStateReportBatch{
		PoolID:          poolID,
		BootID:          strings.TrimSpace(input.BootId),
		Sequence:        input.Sequence,
		ReportedAt:      input.ReportedAt,
		Complete:        input.Complete,
		Reports:         reports,
		Unread:          unread,
		PowerOperations: powerOperationReports(input.PowerOperations),
	}
	if err := s.sandboxReporter.ReportSandboxStates(ctx, batch); err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	progress := make([]store.SandboxProgressReport, 0, len(input.Progress))
	for _, entry := range input.Progress {
		sandboxID := strings.TrimSpace(entry.SandboxId)
		if sandboxID == "" {
			continue
		}
		// The stored blob is the client-facing shape, not the agent-facing one:
		// the two schemas are separate contracts, and SandboxProvisionProgress
		// forbids additional properties, so passing the agent's entry through
		// verbatim would embed a sandboxId that clients then fail to decode.
		// The phase crosses the two schemas as a bare string conversion because
		// ogen enums are string-typed, so unlike the pull struct below this one
		// would not stop compiling if the vocabularies diverged. That is what
		// TestProvisionPhaseVocabulariesMatch pins instead.
		observed := serverapi.SandboxProvisionProgress{
			Phase: serverapi.SandboxProvisionPhase(entry.Phase),
		}
		if pull, ok := entry.Pull.Get(); ok {
			// Field by field because the client-facing shape is the larger one:
			// extracted and layersExtracted describe a load from the server's
			// image cache, which a pool agent's pull never is.
			observed.Pull = serverapi.NewOptSandboxPullProgress(serverapi.SandboxPullProgress{
				Image:          pull.Image,
				Current:        pull.Current,
				Total:          pull.Total,
				Layers:         pull.Layers,
				LayersComplete: pull.LayersComplete,
				Done:           pull.Done,
			})
		}
		if clone, ok := entry.Clone.Get(); ok {
			// The two shapes are the same fields, so a conversion, which stops
			// compiling the day they are not.
			observed.Clone = serverapi.NewOptSandboxCloneProgress(serverapi.SandboxCloneProgress(clone))
		}
		// ogen's own encoder, not encoding/json. An unset ogen optional
		// marshals to zero bytes, which encoding/json rejects out of a
		// json.Marshaler with "unexpected end of JSON input" — so
		// json.Marshal(observed) worked for exactly as long as every report
		// carried a pull, and 500'd on the first phase that had nothing to
		// measure. Encode skips unset fields instead, which is what the wire
		// wants anyway.
		payload, err := observed.MarshalJSON()
		if err != nil {
			return err
		}
		progress = append(progress, store.SandboxProgressReport{SandboxID: sandboxID, Progress: payload})
	}
	if err := s.sandboxReporter.ReportSandboxProgress(ctx, poolID, input.ReportedAt, progress); err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	return nil
}

// ReconcilePool marks the pool dirty for a manual reconcile request.
func (s *Service) ReconcilePool(ctx context.Context, projectID, poolID string) (*model.Pool, error) {
	if s.pools == nil {
		return nil, fmt.Errorf("pool control plane is required")
	}
	pool, err := s.store.GetPool(ctx, strings.TrimSpace(projectID), strings.TrimSpace(poolID))
	if err != nil {
		return nil, apperrors.NotFound(err, "pool not found")
	}
	if err := s.pools.SchedulePoolReconciliation(ctx, pool.ProjectID, pool.ID); err != nil {
		return nil, err
	}
	return s.GetPool(ctx, pool.ProjectID, pool.ID)
}

// AuthorizePoolSandboxStart is read under the pool's power lock, immediately
// before a fenced start executes. It never takes the service's admission lock:
// the dispatch may still hold it while awaiting this callback.
func (s *Service) AuthorizePoolSandboxStart(ctx context.Context, poolID, sandboxID string, epoch int64) error {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized for this pool")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	sb, err := s.store.GetSandbox(ctx, pool.ProjectID, sandboxID, store.SandboxFromPrimary())
	if err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	if sb.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "sandbox is not on this pool")
	}
	if sb.WakeEpoch != epoch || sb.DesiredState != model.DesiredStatePresent {
		return apperrors.NewStatusError(http.StatusConflict, "start was superseded by a later instruction")
	}
	return nil
}

func (s *Service) CompletePoolSandboxSuspend(ctx context.Context, poolID, sandboxID, requestID string, epoch int64) error {
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized for this pool")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	sb, err := s.store.GetSandbox(ctx, pool.ProjectID, sandboxID, store.SandboxFromPrimary())
	if err != nil {
		return apperrors.NotFound(err, "sandbox not found")
	}
	if sb.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "sandbox is not on this pool")
	}
	if s.sandboxReporter == nil {
		return apperrors.NewStatusError(http.StatusServiceUnavailable, "sandbox service is unavailable")
	}
	return s.sandboxReporter.CompleteSandboxSuspend(ctx, pool.ProjectID, sb.ID, requestID, epoch)
}

// healthConditions is the agent's typed health conditions as the store keeps
// them (ADR 26-11-26-003). The schema has bounded them already.
func healthConditions(reported []serverapi.PoolHealthCondition) []poolhealth.Condition {
	if len(reported) == 0 {
		return nil
	}
	out := make([]poolhealth.Condition, 0, len(reported))
	for _, c := range reported {
		condition := poolhealth.Condition{Type: c.Type, Status: c.Status, Message: c.Message.Or("")}
		if since, ok := c.Since.Get(); ok {
			since = since.UTC()
			condition.Since = &since
		}
		out = append(out, condition)
	}
	return out
}
