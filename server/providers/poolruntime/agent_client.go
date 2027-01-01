package poolruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-faster/jx"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/sourcecache"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/auditid"
	"github.com/discobox-ai/discobox/pkg/callbudget"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	poolclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/proxy/gateway"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/transport"
)

const defaultPoolBaseURL = "https://pool"

// poolAgentClient adapts one pool's pool-agent API to the sandbox
// operations the pool needs. It is created per operation around a single
// pool-agent HTTP client lease; each call consumes and releases the lease.
type poolAgentClient struct {
	poolID      string
	tokenIssuer poolAgentTokenIssuer
	lease       *transport.HTTPClientLease
	// holdsGrants is whether the pool's agent declared it holds sentinels
	// to grants (model.Pool.SentinelGrants, ADR 26-11-03-329 §3): it is sent
	// sentinelGrants, and any other is sent sentinelRoutes.
	holdsGrants bool
	// holdsGenerations is whether it declared it takes each sentinel's value
	// generation (model.Pool.SentinelGenerations, #1022): it is sent
	// sentinelGenerations, and any other is sent none, since its decoder
	// refuses a field it does not know.
	holdsGenerations bool
	// takes is which of a route's place blocks it declared it takes.
	takes sentinelShape
	// takesDefaultBranch is whether it declared it takes a git source's
	// defaultBranch (model.Pool.SourceDefaultBranch, #245): any other is sent
	// none, since its decoder refuses a field it does not know, and its
	// sandbox's origin/HEAD is left unset as before.
	takesDefaultBranch bool
	// takesSourceSSH is whether it declared it takes a git source's ssh
	// block (model.Pool.SourceSSH, ADR 26-12-12-398 §3): any other is sent
	// none, since its decoder refuses a field it does not know.
	takesSourceSSH bool
	// takesListAge is whether it declared it takes a pool-sync's
	// knownPoolsAgeMs (model.Pool.PoolSyncListAge, #1643): any other is sent
	// the bare set, which is all its decoder accepts.
	takesListAge bool
	// takesSecretMetadata is whether it declared it takes each secret-bound
	// variable's recorded scopes and plan (model.Pool.SecretMetadata, ADR
	// 26-12-03-730): any other is sent none, since its decoder refuses a
	// field it does not know.
	takesSecretMetadata bool
	// takesSignIns is whether it declared it takes what that metadata says of
	// a sign-in (model.Pool.SignIns, ADR 26-12-15-359 §5): any other is sent
	// the metadata without it.
	takesSignIns bool
	// takesWakeAt is whether it declared it takes a scheduled wake's start
	// with the wake's time (model.Pool.WakeStarts, ADR 26-12-05-903 §1): any
	// other is sent the start without it, since its decoder refuses a field
	// it does not know.
	takesWakeAt bool
	// takesUsage is whether it declared it takes a sandbox's usage routes
	// (model.Pool.UsageRoutes, ADR 26-12-01-953 §3): any other is sent none,
	// since its decoder refuses a field it does not know, and counts nothing.
	takesUsage bool
	// takesDestinations is whether it declared it takes a limit on the
	// addresses its proxy connects to (model.Pool.DestinationRules). A
	// sandbox that must be held to one is not placed where it does not.
	takesDestinations bool
}

// sentinelShape is what of a sentinel's grants a pool's agent declared it
// takes: of a route's place blocks, its body block
// (model.Pool.SentinelBodyPlaces, #1012), the form places in one
// (model.Pool.SentinelFormPlaces, #1577), and its WebSocket block
// (model.Pool.SentinelWebSocket, ADR 26-11-06-442); of a route's Git block
// (model.Pool.SentinelGit, ADR 26-12-21-520 §1); and of a grant, the
// binding and revision that mark it (model.Pool.SentinelGrantMarks, ADR
// 26-12-04-514 §2); and a route's ssh block with the sandbox's SSH
// identities (model.Pool.SentinelSSH, ADR 26-12-12-398 §§4-5). An agent is sent no route with a block it has not
// declared, and no grant mark, since its decoder refuses a field it does not
// know, and no form place it has not, since it holds a route naming one as a
// route it cannot read.
type sentinelShape struct {
	bodyPlaces    bool
	formPlaces    bool
	strictMethods bool
	webSocket     bool
	git           bool
	grantMarks    bool
	ssh           bool
}

// sentinelShapeOf is what a pool's agent last declared it takes.
func sentinelShapeOf(pool *model.Pool) sentinelShape {
	return sentinelShape{bodyPlaces: pool.SentinelBodyPlaces, formPlaces: pool.SentinelFormPlaces, strictMethods: pool.SentinelStrictMethods, webSocket: pool.SentinelWebSocket, grantMarks: pool.SentinelGrantMarks, ssh: pool.SentinelSSH, git: pool.SentinelGit}
}

// newPoolAgentClient is a client of one pool's agent over lease, speaking
// what that agent last declared it takes.
func newPoolAgentClient(pool *model.Pool, issuer poolAgentTokenIssuer, lease *transport.HTTPClientLease) *poolAgentClient {
	return &poolAgentClient{poolID: pool.ID, tokenIssuer: issuer, lease: lease, holdsGrants: pool.SentinelGrants, holdsGenerations: pool.SentinelGenerations, takes: sentinelShapeOf(pool), takesDefaultBranch: pool.SourceDefaultBranch, takesSourceSSH: pool.SourceSSH, takesListAge: pool.PoolSyncListAge, takesSecretMetadata: pool.SecretMetadata, takesSignIns: pool.SignIns, takesWakeAt: pool.WakeStarts, takesUsage: pool.UsageRoutes, takesDestinations: pool.DestinationRules}
}

type poolAgentTokenIssuer interface {
	CreateAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error)
	CreateSandboxAgentToken(ctx context.Context, claims poolagentauth.TokenClaims) (string, error)
}

func (p *poolAgentClient) Create(ctx context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.CreateOptions) (*sandbox.Sandbox, []byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return nil, state, err
	}
	defer release()
	if opts.Destinations.PublicOnly && !p.takesDestinations {
		return nil, state, errDestinationsNotTaken
	}
	request := poolCreateRequestFromOptions(ref.SandboxID, opts, p.holdsGrants, p.holdsGenerations, p.takes, p.takesDefaultBranch, p.takesSecretMetadata, p.takesSignIns, p.takesUsage, p.takesSourceSSH)
	if opts.Start && ref.StartEpoch != nil {
		request.StartEpoch.SetTo(*ref.StartEpoch)
	}
	poolSandbox, err := client.PoolCreateSandbox(ctx, request, poolclient.PoolCreateSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID})
	if err != nil {
		mapped := mapPoolClientError(err)
		if errors.Is(mapped, sandbox.ErrAlreadyExists) {
			poolSandbox, err = client.PoolGetSandbox(ctx, poolclient.PoolGetSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
			if err != nil {
				return nil, state, mapPoolClientError(err)
			}
		} else {
			return nil, state, mapped
		}
	}
	runtimeSandbox := sandboxFromPool(poolSandbox, p.poolID)
	state, err = json.Marshal(runtimeSandbox)
	if err != nil {
		return nil, state, err
	}
	return runtimeSandbox, state, nil
}

// SyncKnownPools tells the pool-agent the authoritative set of pools this host
// should have, so it can reap the agent-created footprint of any other pool it
// observes on a shared daemon. It is a no-op on backends where each pool has its
// own isolated daemon (the agent simply sees no other pools).
//
// listedAt is when the read of knownPoolIDs began. The set goes with its age,
// taken here as the request is made, not with listedAt itself: the agent
// subtracts the age from its own clock, so skew between the two clocks never
// moves its "made since the list" cutoff. The age is read on the wall clock,
// not the monotonic one, which stands still while the machine sleeps: across a
// suspend mid-sync it would leave the sleep out, and the agent would reap a
// sibling committed after the read but before the suspend. The wall clock
// overstates the age across a sleep instead, which spares more.
// An agent that has not declared it takes the age is sent the bare set, and
// reaps as it always did.
func (p *poolAgentClient) SyncKnownPools(ctx context.Context, projectID string, knownPoolIDs []string, listedAt time.Time) error {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID}, poolagentauth.ScopePoolSync)
	if err != nil {
		return err
	}
	defer release()
	req := &poolapimodel.PoolSyncRequest{KnownPoolIds: knownPoolIDs}
	if p.takesListAge {
		req.KnownPoolsAgeMs = poolclient.NewOptInt64(max(time.Now().Round(0).Sub(listedAt.Round(0)), 0).Milliseconds())
	}
	if err := client.PoolSync(ctx, req, poolclient.PoolSyncParams{ProjectId: projectID, PoolId: p.poolID}); err != nil {
		return mapPoolClientError(err)
	}
	return nil
}

// ClearCache asks the pool agent to stop every running sandbox on the pool and
// empty the pool's caches. The agent does all of it and answers once they are
// empty, with the sandboxes it stopped.
func (p *poolAgentClient) ClearCache(ctx context.Context, projectID string) ([]string, error) {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID}, poolagentauth.ScopePoolCacheClear)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := client.PoolClearCache(ctx, poolclient.PoolClearCacheParams{ProjectId: projectID, PoolId: p.poolID})
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	return res.StoppedSandboxIds, nil
}

// ListDNSAudit asks the pool agent for the DNS queries it answered, with the
// sandbox in the token as well as the filter, as ListHTTPAudit does.
func (p *poolAgentClient) ListDNSAudit(ctx context.Context, projectID string, filter sandbox.DNSAuditFilter) ([]sandbox.DNSAuditQuery, error) {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID, SandboxID: filter.SandboxID}, poolagentauth.ScopeAuditRead)
	if err != nil {
		return nil, err
	}
	defer release()
	params := poolclient.PoolListDNSAuditParams{ProjectId: projectID, PoolId: p.poolID}
	if filter.SandboxID != "" {
		params.SandboxId = poolclient.NewOptString(filter.SandboxID)
	}
	if filter.Name != "" {
		params.Name = poolclient.NewOptString(filter.Name)
	}
	if filter.ID > 0 {
		params.ID = poolclient.NewOptString(filter.ID.String())
	}
	if !filter.Since.IsZero() {
		params.Since = poolclient.NewOptDateTime(filter.Since)
	}
	if !filter.Until.IsZero() {
		params.Until = poolclient.NewOptDateTime(filter.Until)
	}
	if filter.Limit > 0 {
		params.Limit = poolclient.NewOptInt(filter.Limit)
	}
	if filter.Ascending {
		params.Order = poolclient.NewOptPoolListDNSAuditOrder(poolclient.PoolListDNSAuditOrderAsc)
	}
	if filter.AfterID > 0 {
		params.AfterId = poolclient.NewOptString(filter.AfterID.String())
	}
	res, err := client.PoolListDNSAudit(ctx, params)
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	out := make([]sandbox.DNSAuditQuery, 0, len(res.Queries))
	for _, q := range res.Queries {
		id, err := auditid.ParseDNSQuery(q.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, sandbox.DNSAuditQuery{
			ID:             id,
			CreatedAt:      q.CreatedAt,
			SandboxID:      q.SandboxId,
			Name:           q.Name,
			Type:           q.Type,
			RCode:          q.Rcode,
			Answers:        append([]string{}, q.Answers...),
			DurationMillis: q.DurationMillis.Or(0),
			Error:          q.Error.Or(""),
		})
	}
	return out, nil
}

// ListSOCKSAudit asks the pool agent for its proxy's SOCKS and SSH audit, with
// the sandbox in the token as well as the filter, as ListHTTPAudit does.
func (p *poolAgentClient) ListSOCKSAudit(ctx context.Context, projectID string, filter sandbox.SOCKSAuditFilter) ([]sandbox.SOCKSAuditEvent, error) {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID, SandboxID: filter.SandboxID}, poolagentauth.ScopeAuditRead)
	if err != nil {
		return nil, err
	}
	defer release()
	params := poolclient.PoolListSocksAuditParams{ProjectId: projectID, PoolId: p.poolID}
	if filter.SandboxID != "" {
		params.SandboxId = poolclient.NewOptString(filter.SandboxID)
	}
	if filter.Host != "" {
		params.Host = poolclient.NewOptString(filter.Host)
	}
	if filter.Blocked != nil {
		params.Blocked = poolclient.NewOptBool(*filter.Blocked)
	}
	if filter.ID > 0 {
		params.ID = poolclient.NewOptString(filter.ID.String())
	}
	if !filter.Since.IsZero() {
		params.Since = poolclient.NewOptDateTime(filter.Since)
	}
	if !filter.Until.IsZero() {
		params.Until = poolclient.NewOptDateTime(filter.Until)
	}
	if filter.Limit > 0 {
		params.Limit = poolclient.NewOptInt(filter.Limit)
	}
	if filter.Ascending {
		params.Order = poolclient.NewOptPoolListSocksAuditOrder(poolclient.PoolListSocksAuditOrderAsc)
	}
	if filter.AfterID > 0 {
		params.AfterId = poolclient.NewOptString(filter.AfterID.String())
	}
	res, err := client.PoolListSocksAudit(ctx, params)
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	out := make([]sandbox.SOCKSAuditEvent, 0, len(res.Events))
	for _, event := range res.Events {
		id, err := auditid.ParseSOCKSEvent(event.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, sandbox.SOCKSAuditEvent{
			ID:                 id,
			CreatedAt:          event.CreatedAt,
			SandboxID:          event.SandboxId,
			Operation:          event.Operation,
			Host:               event.Host,
			Port:               event.Port,
			Allowed:            event.Allowed,
			BlockedReason:      event.BlockedReason.Or(""),
			Detail:             event.Detail.Or(""),
			HostKeyFingerprint: event.HostKeyFingerprint.Or(""),
			BindingID:          event.BindingId.Or(""),
			ConnectionID:       event.ConnectionId.Or(""),
		})
	}
	return out, nil
}

// ListHTTPAudit asks the pool agent for its proxy's HTTP audit. The sandbox a
// query names goes into the token as well as the filter: the agent narrows to
// the token's sandbox, so a scoped read cannot come back wider than it asked.
func (p *poolAgentClient) ListHTTPAudit(ctx context.Context, projectID string, query sandbox.HTTPAuditQuery) ([]sandbox.HTTPAuditExchange, error) {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID, SandboxID: query.SandboxID}, poolagentauth.ScopeAuditRead)
	if err != nil {
		return nil, err
	}
	defer release()
	params := poolclient.PoolListHTTPAuditParams{ProjectId: projectID, PoolId: p.poolID}
	if query.SandboxID != "" {
		params.SandboxId = poolclient.NewOptString(query.SandboxID)
	}
	if query.Host != "" {
		params.Host = poolclient.NewOptString(query.Host)
	}
	if !query.Since.IsZero() {
		params.Since = poolclient.NewOptDateTime(query.Since)
	}
	if !query.Until.IsZero() {
		params.Until = poolclient.NewOptDateTime(query.Until)
	}
	if query.Limit > 0 {
		params.Limit = poolclient.NewOptInt(query.Limit)
	}
	if query.MinStatus > 0 {
		params.MinStatus = poolclient.NewOptInt(query.MinStatus)
	}
	if query.MaxStatus > 0 {
		params.MaxStatus = poolclient.NewOptInt(query.MaxStatus)
	}
	if query.Blocked != nil {
		params.Blocked = poolclient.NewOptBool(*query.Blocked)
	}
	if query.Ascending {
		params.Order = poolclient.NewOptPoolListHTTPAuditOrder(poolclient.PoolListHTTPAuditOrderAsc)
	}
	if query.AfterID > 0 {
		params.AfterId = poolclient.NewOptString(query.AfterID.String())
	}
	res, err := client.PoolListHTTPAudit(ctx, params)
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	out := make([]sandbox.HTTPAuditExchange, 0, len(res.Exchanges))
	for _, e := range res.Exchanges {
		id, err := auditid.ParseExchange(e.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, sandbox.HTTPAuditExchange{
			ID:               id,
			CreatedAt:        e.CreatedAt,
			SandboxID:        e.SandboxId,
			Method:           e.Method,
			URL:              e.URL,
			Host:             e.Host,
			Status:           e.Status,
			DurationMillis:   e.DurationMillis.Or(0),
			Blocked:          e.Blocked,
			BlockedReason:    e.BlockedReason.Or(""),
			CacheHit:         e.CacheHit.Or(false),
			SwappedSecretIDs: append([]string{}, e.SwappedSecretIds...),
			RawBindingIDs:    append([]string{}, e.RawBindingIds...),
			RequestBodyBytes: e.RequestBodyBytes.Or(0),
			ResponseBytes:    e.ResponseBytes.Or(0),
			Upgrade:          e.Upgrade.Or(false),
			UpgradeType:      e.UpgradeType.Or(""),
			Tunnel:           httpAuditTunnel(e.Tunnel),
			Usage:            httpAuditUsage(e.Usage),
		})
	}
	return out, nil
}

// GetHTTPAudit reads one audited exchange in full from the pool that recorded
// it. As with the list, a sandbox the caller names goes into the token as well
// as the query.
func (p *poolAgentClient) GetHTTPAudit(ctx context.Context, projectID, sandboxID string, id auditid.ExchangeID) (*sandbox.HTTPAuditExchangeDetail, error) {
	client, release, err := p.poolClient(sandbox.SandboxRef{ProjectID: projectID, SandboxID: sandboxID}, poolagentauth.ScopeAuditRead)
	if err != nil {
		return nil, err
	}
	defer release()
	params := poolclient.PoolGetHTTPAuditParams{ProjectId: projectID, PoolId: p.poolID, ExchangeId: id.String()}
	if sandboxID != "" {
		params.SandboxId = poolclient.NewOptString(sandboxID)
	}
	res, err := client.PoolGetHTTPAudit(ctx, params)
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	return httpAuditExchangeDetail(res)
}

// httpAuditTunnel is a relayed passthrough tunnel's record, nil when the row
// is no tunnel's.
func httpAuditTunnel(opt poolclient.OptPoolHTTPAuditTunnel) *sandbox.HTTPAuditTunnel {
	t, ok := opt.Get()
	if !ok {
		return nil
	}
	return &sandbox.HTTPAuditTunnel{
		ID:                 t.ID,
		Phase:              t.Phase,
		Entry:              t.Entry.Or(""),
		DialedAddress:      t.DialedAddress.Or(""),
		UpstreamProxy:      t.UpstreamProxy.Or(""),
		TLS:                t.TLS.Or(false),
		ServerName:         t.ServerName.Or(""),
		ALPN:               append([]string(nil), t.Alpn...),
		TLSVersions:        append([]string(nil), t.TlsVersions...),
		ServerNameMismatch: t.ServerNameMismatch.Or(false),
		C2SBytes:           t.C2sBytes.Or(0),
		S2CBytes:           t.S2cBytes.Or(0),
		ClosedBy:           t.ClosedBy.Or(""),
		Error:              t.Error.Or(""),
	}
}

// httpAuditExchangeDetail is the relayed row as the control plane's own type.
func httpAuditExchangeDetail(res *poolapimodel.PoolHTTPAuditExchangeDetail) (*sandbox.HTTPAuditExchangeDetail, error) {
	id, err := auditid.ParseExchange(res.ID)
	if err != nil {
		return nil, err
	}
	var responses []sandbox.HTTPAuditWebSocketResponse
	for _, r := range res.Responses {
		responses = append(responses, sandbox.HTTPAuditWebSocketResponse{CreatedAt: r.CreatedAt, Position: r.Position, Usage: auditUsage(r.Usage)})
	}
	return &sandbox.HTTPAuditExchangeDetail{
		HTTPAuditExchange: sandbox.HTTPAuditExchange{
			ID:               id,
			CreatedAt:        res.CreatedAt,
			SandboxID:        res.SandboxId,
			Method:           res.Method,
			URL:              res.URL,
			Host:             res.Host,
			Status:           res.Status,
			DurationMillis:   res.DurationMillis.Or(0),
			Blocked:          res.Blocked,
			BlockedReason:    res.BlockedReason.Or(""),
			CacheHit:         res.CacheHit.Or(false),
			SwappedSecretIDs: append([]string{}, res.SwappedSecretIds...),
			RawBindingIDs:    append([]string{}, res.RawBindingIds...),
			RequestBodyBytes: res.RequestBodyBytes.Or(0),
			ResponseBytes:    res.ResponseBytes.Or(0),
			Upgrade:          res.Upgrade.Or(false),
			UpgradeType:      res.UpgradeType.Or(""),
			Tunnel:           httpAuditTunnel(res.Tunnel),
			Usage:            httpAuditUsage(res.Usage),
		},
		EnqueuedAt:               res.EnqueuedAt.Or(time.Time{}),
		WrittenAt:                res.WrittenAt.Or(time.Time{}),
		RequestHeaders:           res.RequestHeaders,
		ResponseHeaders:          res.ResponseHeaders,
		RequestHeadersTruncated:  res.RequestHeadersTruncated.Or(false),
		ResponseHeadersTruncated: res.ResponseHeadersTruncated.Or(false),
		RequestLineTruncated:     res.RequestLineTruncated.Or(false),
		AppliedRuleID:            res.AppliedRuleId.Or(""),
		AppliedPattern:           res.AppliedPattern.Or(""),
		ForwardedURL:             res.ForwardedUrl.Or(""),
		AppliedHeaders:           append([]string{}, res.AppliedHeaders...),
		CacheKey:                 res.CacheKey.Or(""),
		CacheStored:              res.CacheStored.Or(false),
		CacheError:               res.CacheError.Or(""),
		RequestBodyFormat:        res.RequestBodyFormat.Or(""),
		RequestBodyError:         res.RequestBodyError.Or(""),
		RequestBodyRecorded:      res.RequestBodyRecorded.Or(false),
		ResponseBodyFormat:       res.ResponseBodyFormat.Or(""),
		ResponseBodyError:        res.ResponseBodyError.Or(""),
		ResponseBodyRecorded:     res.ResponseBodyRecorded.Or(false),
		UpgradeC2SBytes:          res.UpgradeC2sBytes.Or(0),
		UpgradeInspected:         res.UpgradeInspected.Or(false),
		UpgradeC2SSentBytes:      res.UpgradeC2sSentBytes.Or(0),
		UpgradeS2CBytes:          res.UpgradeS2cBytes.Or(0),
		StreamSessionID:          res.StreamSessionId.Or(""),
		StreamFormat:             res.StreamFormat.Or(""),
		StreamRecorded:           res.StreamRecorded.Or(false),
		StreamDroppedChunks:      res.StreamDroppedChunks.Or(0),
		StreamDroppedBytes:       res.StreamDroppedBytes.Or(0),
		Responses:                responses,
	}, nil
}

// httpAuditUsage is a relayed record's tokens, nil when the pool read none
// for it.
func httpAuditUsage(opt poolclient.OptPoolAuditUsage) *sandbox.HTTPAuditUsage {
	u, ok := opt.Get()
	if !ok {
		return nil
	}
	usage := auditUsage(u)
	return &usage
}

func auditUsage(u poolapimodel.PoolAuditUsage) sandbox.HTTPAuditUsage {
	return sandbox.HTTPAuditUsage{
		State:            u.State,
		Format:           u.Format.Or(""),
		Reason:           u.Reason.Or(""),
		Model:            u.Model.Or(""),
		ResponseID:       u.ResponseId.Or(""),
		InputTokens:      u.InputTokens.Or(0),
		CacheReadTokens:  u.CacheReadTokens.Or(0),
		CacheWriteTokens: u.CacheWriteTokens.Or(0),
		OutputTokens:     u.OutputTokens.Or(0),
		ReasoningTokens:  u.ReasoningTokens.Or(0),
	}
}

// OpenHTTPAuditArtifact streams one recorded body or upgraded stream from the
// pool agent's hand-wired relay. As with ListHTTPAudit, a sandbox the caller
// names goes into the token as well as the query.
func (p *poolAgentClient) OpenHTTPAuditArtifact(ctx context.Context, projectID, sandboxID string, id auditid.ExchangeID, artifact string) (*sandbox.HTTPAuditArtifact, error) {
	lease, err := p.treeLease(sandbox.SandboxRef{ProjectID: projectID, SandboxID: sandboxID}, poolagentauth.ScopeAuditRead)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/api/project/%s/pool/%s/audit/http/%s/%s",
		url.PathEscape(projectID), url.PathEscape(p.poolID), id, url.PathEscape(artifact))
	if sandboxID != "" {
		path += "?" + url.Values{"sandboxId": []string{sandboxID}}.Encode()
	}
	resp, err := p.agentRequest(ctx, http.MethodGet, path, lease, nil)
	if err != nil {
		lease.Release()
		return nil, poolAgentTransportError("read the HTTP audit from", p.poolID, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		lease.Release()
		return nil, auditArtifactStatusError(resp)
	}
	// The lease holds the transport this body is being read over, so it is
	// released when the body is closed and not when this returns.
	truncatedFrom, _ := strconv.ParseInt(resp.Header.Get(auditArtifactTruncatedHeader), 10, 64)
	return &sandbox.HTTPAuditArtifact{
		Body:          &leasedReader{ReadCloser: resp.Body, lease: lease},
		Format:        resp.Header.Get(auditArtifactFormatHeader),
		ContentType:   resp.Header.Get("Content-Type"),
		TruncatedFrom: truncatedFrom,
	}, nil
}

// OpenPprof fetches one profile from the pool agent's relay, signed with the
// scope nothing else carries (ADR 26-11-24-418 §3).
func (p *poolAgentClient) OpenPprof(ctx context.Context, projectID, process, profile string, seconds int) (*sandbox.PoolProfile, error) {
	lease, err := p.treeLease(sandbox.SandboxRef{ProjectID: projectID}, poolagentauth.ScopePoolPprof)
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/api/project/%s/pool/%s/pprof/%s/%s",
		url.PathEscape(projectID), url.PathEscape(p.poolID), url.PathEscape(process), url.PathEscape(profile))
	if seconds > 0 {
		path += "?" + url.Values{"seconds": []string{strconv.Itoa(seconds)}}.Encode()
	}
	resp, err := p.agentRequest(ctx, http.MethodGet, path, lease, nil)
	if err != nil {
		lease.Release()
		return nil, poolAgentTransportError("profile", p.poolID, err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		lease.Release()
		return nil, pprofStatusError(resp)
	}
	// Released with the body, which is read over the lease's transport.
	return &sandbox.PoolProfile{
		Body:        &leasedReader{ReadCloser: resp.Body, lease: lease},
		ContentType: resp.Header.Get("Content-Type"),
	}, nil
}

// pprofStatusError is the relay's refusal, or the profiled process's, as the
// status it answered and what it said. A text/plain 404 is the router's, from
// an agent too old to have the relay; the relay's own refusals are
// problem+json.
func pprofStatusError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxUnexpectedBody))
	mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if resp.StatusCode == http.StatusNotFound && mediaType != "application/problem+json" {
		return fmt.Errorf("%w: the pool agent has no profiling relay", sandbox.ErrPoolAgentUnsupported)
	}
	message := strings.TrimSpace(string(body))
	if mediaType == "application/problem+json" {
		var problem struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(body, &problem) == nil && strings.TrimSpace(problem.Detail) != "" {
			message = strings.TrimSpace(problem.Detail)
		}
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}
	return apperrors.NewStatusError(resp.StatusCode, message)
}

// auditArtifactStatusError separates the two 404s this route can answer.
//
// The agent writes its own refusals as problem+json, as the API says every
// error is; the router's 404 for a route an agent too old to have it never
// reaches is text/plain. Reading the second as "no such recording" would report
// a pool that recorded the body perfectly well as one that recorded nothing,
// which is the answer ADR 0130 rules out — the pool is named as unreadable
// instead.
func auditArtifactStatusError(resp *http.Response) error {
	if resp.StatusCode == http.StatusNotFound {
		mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != "application/problem+json" {
			return fmt.Errorf("%w: the pool agent has no audit recording route", sandbox.ErrPoolAgentUnsupported)
		}
	}
	return treeStatusError(resp)
}

func (p *poolAgentClient) Update(ctx context.Context, ref sandbox.SandboxRef, state []byte, opts sandbox.UpdateOptions) (*sandbox.Sandbox, []byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return nil, state, err
	}
	defer release()
	// What the agent does take is sent either way: an egress narrowed or a
	// gateway removed must reach the pool though the rule cannot. The refusal
	// follows, so the sandbox's condition says the rule was not delivered and
	// the update is tried again.
	ruleNotTaken := opts.Destinations != nil && opts.Destinations.PublicOnly && !p.takesDestinations
	req := p.updateRequest(opts)
	poolSandbox, err := client.PoolUpdateSandbox(ctx, req, poolclient.PoolUpdateSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
	if err != nil {
		return nil, state, mapPoolClientError(err)
	}
	runtimeSandbox := sandboxFromPool(poolSandbox, p.poolID)
	state, err = json.Marshal(runtimeSandbox)
	if err != nil {
		return nil, state, err
	}
	if ruleNotTaken {
		return runtimeSandbox, state, errDestinationsNotTaken
	}
	return runtimeSandbox, state, nil
}

// updateRequest is opts as this pool's agent takes them: a field it has not
// declared is left out, since its decoder refuses the whole request over one
// it does not know.
func (p *poolAgentClient) updateRequest(opts sandbox.UpdateOptions) *poolapimodel.PoolSandboxUpdateRequest {
	req := &poolapimodel.PoolSandboxUpdateRequest{}
	if opts.ReserveHarnessChange != "" {
		req.ReserveHarnessChange = poolclient.NewOptString(opts.ReserveHarnessChange)
	}
	if opts.Sentinels != nil {
		req.Sentinels = poolclient.NewOptNilStringArray(opts.Sentinels)
	}
	if opts.Egress != nil {
		req.Egress = poolclient.NewOptEgressPolicy(poolEgressPolicy(*opts.Egress))
	}
	if opts.Gateways != nil {
		req.Gateways = poolclient.NewOptNilGatewayArray(poolGateways(opts.Gateways))
	}
	if opts.Destinations != nil && p.takesDestinations {
		req.Destinations = poolclient.NewOptDestinations(poolDestinations(*opts.Destinations))
	}
	if opts.UsageRoutes != nil && p.takesUsage {
		req.UsageRoutes = poolclient.NewOptNilUsageRouteArray(poolUsageRoutes(opts.UsageRoutes))
	}
	// The pool reads a sentinel with no route lists as sent nowhere, so the
	// lists ride with every sentinel push, never left out or null.
	if opts.Sentinels != nil || opts.SentinelGrants != nil {
		if p.holdsGrants {
			req.SentinelGrants = poolclient.NewOptNilPoolSandboxUpdateRequestSentinelGrants(poolSentinelGrants(opts.SentinelGrants, p.takes))
		} else {
			req.SentinelRoutes = poolclient.NewOptNilPoolSandboxUpdateRequestSentinelRoutes(poolSentinelRoutes(opts.SentinelGrants, p.takes))
		}
		// Replacing the whole map, as the grants do: one left out would
		// leave the proxy holding the last push's generations.
		if p.holdsGenerations {
			generations := opts.SentinelGenerations
			if generations == nil {
				generations = map[string]string{}
			}
			req.SentinelGenerations = poolclient.NewOptNilPoolSandboxUpdateRequestSentinelGenerations(poolclient.PoolSandboxUpdateRequestSentinelGenerations(generations))
		}
	}
	// Raw bindings ride with the sentinels and are sent only when there are
	// any, so a pool that predates them is not sent a field it refuses; one
	// absent beside sentinels removes them (ADR 26-10-27-840).
	if opts.Sentinels != nil && len(opts.RawSecrets) > 0 {
		req.RawSecrets = poolclient.NewOptNilPoolSandboxUpdateRequestRawSecrets(poolclient.PoolSandboxUpdateRequestRawSecrets(poolRawSecrets(opts.RawSecrets)))
	}
	if opts.SecretEnv != nil {
		req.SecretEnv = poolclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(poolclient.PoolSandboxUpdateRequestSecretEnv(opts.SecretEnv))
		// Sent with it, empty rather than left out, to a pool that takes it:
		// a pool keeps what it was last sent of a field left out.
		if p.takes.ssh {
			req.SshIdentities = poolclient.NewOptNilPoolSandboxUpdateRequestSshIdentities(poolclient.PoolSandboxUpdateRequestSshIdentities(poolSSHIdentities(opts.SSHIdentities)))
		}
		if p.takesSecretMetadata {
			req.SecretMetadata = poolclient.NewOptNilPoolSandboxUpdateRequestSecretMetadata(poolclient.PoolSandboxUpdateRequestSecretMetadata(poolSecretMetadata(opts.SecretMetadata, p.takesSignIns)))
		}
	}
	return req
}

// Start, Stop, and Restart deliver an instruction and return only the sealed
// state: the pool agent answers them when the operation it accepted ends, or,
// when the call's deadline ends first, with ErrPoolOperationRunning, since an
// accepted operation goes on past its request (ADR 26-12-12-825). What became
// of it arrives on the sandbox's state-reporting channel (ADR 0017 §§9–10).
func (p *poolAgentClient) Start(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	return p.instruct(ctx, ref, state, func(ctx context.Context, client *poolclient.Client) error {
		if ref.StartEpoch == nil {
			_, err := client.PoolStartSandbox(ctx, &poolapimodel.PoolSandboxOperationRequest{}, poolclient.PoolStartSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
			return err
		}
		request := &poolapimodel.PoolSandboxOperationRequest{}
		request.StartEpoch.SetTo(*ref.StartEpoch)
		if ref.WakeAt != nil && p.takesWakeAt {
			request.WakeAt.SetTo(ref.WakeAt.UTC())
		}
		_, err := client.PoolStartAdmittedSandbox(ctx, request, poolclient.PoolStartAdmittedSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
		var unexpected *unexpectedPoolAgentResponse
		if errors.As(err, &unexpected) && unexpected.StatusCode == http.StatusNotFound {
			// The old agent cannot safely execute this instruction. Its replacement
			// gains this route; never fall back to the unfenced start.
			return fmt.Errorf("%w: waiting for pool %s to upgrade its agent for explicit starts", sandbox.ErrPoolNotReachable, p.poolID)
		}
		return err
	})
}

func (p *poolAgentClient) Stop(ctx context.Context, ref sandbox.SandboxRef, state []byte, _ time.Duration) ([]byte, error) {
	return p.instruct(ctx, ref, state, func(ctx context.Context, client *poolclient.Client) error {
		_, err := client.PoolStopSandbox(ctx, &poolapimodel.PoolSandboxOperationRequest{}, poolclient.PoolStopSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
		return err
	})
}

func (p *poolAgentClient) Restart(ctx context.Context, ref sandbox.SandboxRef, state []byte, _ time.Duration) ([]byte, error) {
	return p.instruct(ctx, ref, state, func(ctx context.Context, client *poolclient.Client) error {
		_, err := client.PoolRestartSandbox(ctx, &poolapimodel.PoolSandboxOperationRequest{}, poolclient.PoolRestartSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
		return err
	})
}

// Suspend asks the pool agent to freeze the sandbox whole (ADR 26-10-16-420
// §3). A pool agent from before the route answers 404, which is
// sandbox.ErrPoolAgentUnsupported: that pool cannot suspend, and nothing
// changed.
func (p *poolAgentClient) Suspend(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	request := &poolapimodel.PoolSandboxOperationRequest{}
	if ref.SuspendID != "" {
		request.SuspendId.SetTo(ref.SuspendID)
		request.SuspendEpoch.SetTo(ref.SuspendEpoch)
	}
	return p.instruct(ctx, ref, state, func(ctx context.Context, client *poolclient.Client) error {
		_, err := client.PoolSuspendSandbox(ctx, request, poolclient.PoolSuspendSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
		return err
	})
}

// PowerDown asks the pool agent to power the sandbox down once the sandbox
// confirms it (ADR 26-10-16-337 §5). The pool decides what powering down is:
// a stop for idle, and for a sleep a freeze where it can (ADR 26-10-16-420 §2).
func (p *poolAgentClient) PowerDown(ctx context.Context, ref sandbox.SandboxRef, state []byte, reason sandbox.PowerDownReason) (sandbox.Wake, []byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return sandbox.Wake{}, state, err
	}
	defer release()
	result, err := client.PoolPowerDownSandbox(ctx,
		&poolapimodel.PoolSandboxPowerDownRequest{Reason: poolclient.PoolSandboxPowerDownRequestReason(reason)},
		poolclient.PoolPowerDownSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
	if err != nil {
		return sandbox.Wake{}, state, mapPoolClientError(err)
	}
	if result.Unconfirmed.Or(false) {
		return sandbox.Wake{Unconfirmed: true}, state, nil
	}
	wakeAt, ok := result.WakeAt.Get()
	if !ok {
		return sandbox.Wake{}, state, nil
	}
	name, _ := result.Wake.Get()
	return sandbox.Wake{At: wakeAt.UTC(), Name: name}, state, nil
}

func (p *poolAgentClient) instruct(ctx context.Context, ref sandbox.SandboxRef, state []byte, call func(context.Context, *poolclient.Client) error) ([]byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return state, err
	}
	defer release()
	if err := call(ctx, client); err != nil {
		mapped := mapPoolClientError(err)
		if errors.Is(mapped, sandbox.ErrPoolNotReachable) {
			return state, fmt.Errorf("pool %s: %w", p.poolID, mapped)
		}
		return state, mapped
	}
	return state, nil
}

// Archive keeps the runtime state: the sandbox still belongs to this pool, and
// unarchiving must reach the same agent to find its data.
func (p *poolAgentClient) Archive(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return state, err
	}
	defer release()
	if err := client.PoolArchiveSandbox(ctx, poolclient.PoolArchiveSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID}); err != nil {
		return state, mapPoolClientError(err)
	}
	return state, nil
}

// Remove returns nil state: the sandbox no longer exists anywhere, so there is
// no pool binding left to remember. The agent answers only once the container
// and the durable tree are both gone (ADR 0022 §3), so a nil error here is the
// confirmation the reconciler deletes the row on.
func (p *poolAgentClient) Remove(ctx context.Context, ref sandbox.SandboxRef, state []byte) ([]byte, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return state, err
	}
	defer release()
	if err := client.PoolDeleteSandbox(ctx, poolclient.PoolDeleteSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID}); err != nil {
		return state, mapPoolClientError(err)
	}
	return nil, nil
}

func (p *poolAgentClient) Get(ctx context.Context, ref sandbox.SandboxRef, _ []byte) (*sandbox.Sandbox, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxRead)
	if err != nil {
		return nil, err
	}
	defer release()
	poolSandbox, err := client.PoolGetSandbox(ctx, poolclient.PoolGetSandboxParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID})
	if err != nil {
		return nil, mapPoolClientError(err)
	}
	return sandboxFromPool(poolSandbox, p.poolID), nil
}

// EnsureRunning asks the pool agent to have the sandbox running and its agent
// answering before a request is forwarded into it (ADR 26-10-12-711 §2).
func (p *poolAgentClient) EnsureRunning(ctx context.Context, ref sandbox.SandboxRef) error {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return err
	}
	defer release()
	if _, err := client.PoolEnsureSandboxRunning(ctx, &poolapimodel.PoolSandboxOperationRequest{}, poolclient.PoolEnsureSandboxRunningParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID}); err != nil {
		return mapPoolClientError(err)
	}
	return nil
}

// AcquireHTTPClient hands the lease to the caller with per-request token
// providers attached; the caller owns releasing it. Every pool token it mints
// is marked with use, and every sandbox agent token names caller.
func (p *poolAgentClient) AcquireHTTPClient(_ context.Context, ref sandbox.SandboxRef, _ []byte, scopes []string, use sandbox.Use, caller execcaller.Caller) (*transport.HTTPClientLease, error) {
	lease := p.lease
	p.lease = nil
	if lease != nil && lease.AuthTokenProvider == nil {
		lease.AuthTokenProvider = p.usePoolTokenProvider(ref, use, scopes...)
	}
	if lease != nil && lease.ForwardAuthTokenProvider == nil && requiresSandboxAgentToken(scopes) {
		lease.ForwardAuthTokenProvider = p.sandboxAgentAuthTokenProvider(ref, caller, scopes...)
	}
	return lease, nil
}

func (p *poolAgentClient) poolClient(ref sandbox.SandboxRef, scopes ...string) (*poolclient.Client, func(), error) {
	lease := p.lease
	p.lease = nil
	// The lease is single-use and this is what spends it, so a second call on
	// one poolAgentClient arrives with nothing to dial. Say so: without the
	// transport the client below falls back to http.DefaultClient and the
	// literal `https://pool`, which resolves nowhere -- reporting a DNS failure
	// for what is really a caller reusing a spent client.
	if lease == nil {
		return nil, nil, fmt.Errorf("pool-agent client for pool %s is spent; acquire one per call", p.poolID)
	}
	if lease.AuthTokenProvider == nil {
		lease.AuthTokenProvider = p.authTokenProvider(ref, scopes...)
	}
	client, err := newWorkerAgentClient(lease)
	if err != nil {
		lease.Release()
		return nil, nil, err
	}
	return client, lease.Release, nil
}

func (p *poolAgentClient) authTokenProvider(ref sandbox.SandboxRef, scopes ...string) func(context.Context) (string, error) {
	return p.usePoolTokenProvider(ref, "", scopes...)
}

// usePoolTokenProvider mints pool tokens marked with what the request is for.
// The control operations pass no use: none of them is a route into a sandbox.
func (p *poolAgentClient) usePoolTokenProvider(ref sandbox.SandboxRef, use sandbox.Use, scopes ...string) func(context.Context) (string, error) {
	tokenScopes := append([]string(nil), scopes...)
	return func(ctx context.Context) (string, error) {
		if p.tokenIssuer == nil {
			return "", fmt.Errorf("pool-agent token issuer is required")
		}
		return p.tokenIssuer.CreateAgentToken(ctx, poolagentauth.TokenClaims{
			ProjectID: ref.ProjectID,
			PoolID:    p.poolID,
			SandboxID: ref.SandboxID,
			Scopes:    tokenScopes,
			Use:       string(use),
		})
	}
}

func (p *poolAgentClient) sandboxAgentAuthTokenProvider(ref sandbox.SandboxRef, caller execcaller.Caller, scopes ...string) func(context.Context) (string, error) {
	tokenScopes := append([]string(nil), scopes...)
	return func(ctx context.Context) (string, error) {
		if p.tokenIssuer == nil {
			return "", fmt.Errorf("pool-agent token issuer is required")
		}
		return p.tokenIssuer.CreateSandboxAgentToken(ctx, poolagentauth.TokenClaims{
			ProjectID: ref.ProjectID,
			PoolID:    p.poolID,
			SandboxID: ref.SandboxID,
			Scopes:    tokenScopes,
			Caller:    caller,
		})
	}
}

func requiresSandboxAgentToken(scopes []string) bool {
	for _, scope := range scopes {
		switch scope {
		case poolagentauth.ScopeTerminalRead, poolagentauth.ScopeTerminalWrite, poolagentauth.ScopeExecRead, poolagentauth.ScopeExecWrite,
			poolagentauth.ScopeFilesRead, poolagentauth.ScopeFilesWrite, poolagentauth.ScopeStatusRead,
			poolagentauth.ScopeTCPConnect, poolagentauth.ScopeUDPConnect, poolagentauth.ScopeUnixConnect,
			// The worktree's Git route is served by the sandbox agent, which
			// checks these itself (ADR 0126 §4).
			poolagentauth.ScopeSandboxRead, poolagentauth.ScopeSandboxWrite,
			"terminal:*", "exec:*", "files:*", "tcp:*", "udp:*", "unix:*", "sandbox:*", "*":
			return true
		}
	}
	return false
}

// newWorkerAgentClient builds the pool-agent client for one call. The lease is
// required: it carries the transport that makes `https://pool` mean this pool's
// agent, and nothing routes that name without it.
func newWorkerAgentClient(lease *transport.HTTPClientLease) (*poolclient.Client, error) {
	if lease == nil {
		return nil, fmt.Errorf("pool-agent client requires a transport lease")
	}
	httpClient, baseURL := leasedAgent(lease)
	return poolclient.NewClient(baseURL, workerSecuritySource{lease: lease}, poolclient.WithClient(contractClient{client: httpClient}))
}

// leasedAgent is how lease reaches the pool's agent: the HTTP client to send
// with, and the agent's base URL, without a trailing slash. A lease that
// names neither is reached by http.DefaultClient at defaultPoolBaseURL.
func leasedAgent(lease *transport.HTTPClientLease) (*http.Client, string) {
	client := http.DefaultClient
	if lease.Client != nil {
		client = lease.Client
	}
	baseURL := defaultPoolBaseURL
	if strings.TrimSpace(lease.BaseURL) != "" {
		baseURL = lease.BaseURL
	}
	return client, strings.TrimRight(baseURL, "/")
}

// poolAgentHealthPath mirrors the pool agent's health route, the one its
// container's own healthcheck asks; stated here, as treeMediaType is, so the
// server module does not reach into the agent's HTTP package for it.
const poolAgentHealthPath = "/healthz"

// errAgentUnhealthy is a health probe that something answered, but not the
// agent: a status other than the 2xx its health route gives.
var errAgentUnhealthy = errors.New("the pool's agent is not healthy")

// Healthy asks the agent's health route, unauthenticated, and answers nil
// only for a 2xx, which the agent's route always gives. Anything else is
// errAgentUnhealthy: on a driver whose URLs are its provider's HTTPS edge
// (boxd, archil), it is that edge that answers a 502, 503 or 504 for an
// agent that is gone. It spends the client's lease.
func (p *poolAgentClient) Healthy(ctx context.Context) error {
	lease := p.lease
	p.lease = nil
	if lease == nil {
		return fmt.Errorf("pool-agent client for pool %s is spent; acquire one per call", p.poolID)
	}
	defer lease.Release()
	client, baseURL := leasedAgent(lease)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+poolAgentHealthPath, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%w: its health route answered %s", errAgentUnhealthy, resp.Status)
	}
	return nil
}

// contractClient turns a pool-agent response the API contract cannot describe
// into an error that says what it was.
//
// Every error the pool agent's own handlers return is application/problem+json.
// Anything else in an error status came from outside them — above all the
// router's plain-text 404 for a route the agent does not have, which is how an
// agent older than the control plane answers an operation added since. The
// generated client can only report that as a body it failed to decode, which
// hides the status that says what happened.
type contractClient struct {
	client *http.Client
}

// maxUnexpectedBody bounds how much of a response outside the contract is kept
// for the error: enough for a router's message, not a page of HTML.
const maxUnexpectedBody = 512

func (c contractClient) Do(req *http.Request) (*http.Response, error) {
	// A call the provider bounded tells the agent how long it will wait.
	callbudget.Set(req)
	resp, err := c.client.Do(req)
	if err != nil || resp.StatusCode < http.StatusBadRequest {
		return resp, err
	}
	if mediaType, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mediaType == "application/problem+json" {
		return resp, nil
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxUnexpectedBody))
	return nil, &unexpectedPoolAgentResponse{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(body))}
}

// unexpectedPoolAgentResponse is an error status from the pool agent that none
// of its handlers produced.
type unexpectedPoolAgentResponse struct {
	StatusCode int
	Body       string
}

func (e *unexpectedPoolAgentResponse) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("status %d", e.StatusCode)
	}
	return fmt.Sprintf("status %d: %s", e.StatusCode, e.Body)
}

// refusesAnUnknownField reports whether this is the pool agent's generated
// server refusing a request for a field it does not declare: a 400 in the
// generator's own error body, from its decoder. Every request schema is closed
// (ADR 0118 §1), so that is an agent older than the field, which is the window
// of every upgrade: the server restarts first and a pool's agent is replaced
// after it. The rest of that server's 400s, a value its validators refuse, can
// come from an agent as current as the server, and stay ordinary failures.
func (e *unexpectedPoolAgentResponse) refusesAnUnknownField() bool {
	return e.StatusCode == http.StatusBadRequest &&
		strings.Contains(e.Body, `"error_message"`) &&
		strings.Contains(e.Body, "decode request") &&
		strings.Contains(e.Body, "unexpected field")
}

// poolHarnessConfigSecrets forwards the harness's declared credentials. Only
// the declaration crosses here -- never a value: what the sandbox needs is
// Delivery, which says whether the sentinel is exported as an environment
// variable or withheld because the harness reads it from a file.
func poolHarnessConfigSecrets(secrets []model.HarnessConfigSecret) poolclient.OptNilHarnessSecretArray {
	if len(secrets) == 0 {
		return poolclient.OptNilHarnessSecretArray{}
	}
	out := make([]poolapimodel.HarnessSecret, 0, len(secrets))
	for _, secret := range secrets {
		entry := poolapimodel.HarnessSecret{
			Name:     secret.Name,
			Required: poolclient.NewOptBool(secret.Required),
		}
		if secret.OneOfGroup != "" {
			entry.OneOfGroup = poolclient.NewOptString(secret.OneOfGroup)
		}
		if secret.Delivery != "" {
			entry.Delivery = poolclient.NewOptString(secret.Delivery)
		}
		out = append(out, entry)
	}
	return poolclient.NewOptNilHarnessSecretArray(out)
}

func poolHarnessConfigFiles(files []model.HarnessConfigFile) poolclient.OptNilHarnessConfigFileArray {
	if len(files) == 0 {
		return poolclient.OptNilHarnessConfigFileArray{}
	}
	out := make([]poolapimodel.HarnessConfigFile, 0, len(files))
	for _, file := range files {
		out = append(out, poolapimodel.HarnessConfigFile{
			Path:       file.Path,
			Content:    file.Content,
			CreateOnly: poolclient.NewOptBool(file.CreateOnly),
		})
	}
	return poolclient.NewOptNilHarnessConfigFileArray(out)
}

func poolHarnessVolumes(volumes []harness.Volume) []poolapimodel.HarnessVolume {
	if len(volumes) == 0 {
		return nil
	}
	out := make([]poolapimodel.HarnessVolume, 0, len(volumes))
	for _, v := range volumes {
		volume := poolapimodel.HarnessVolume{
			Path:   v.Path,
			Volume: poolclient.HarnessVolumeVolume(v.Volume),
		}
		// Absent stays absent rather than becoming "user": the sandbox agent
		// defaults an unset scope itself (ADR 0094 §3, pool cache), and sending a value the
		// image did not state would make an image built before the field
		// indistinguishable from one that chose the default.
		if scope := string(v.Scope); scope != "" {
			volume.Scope = poolclient.NewOptHarnessVolumeScope(poolclient.HarnessVolumeScope(scope))
		}
		// Only ever true: false and absent both mean the path travels.
		if v.ExcludeFromExport {
			volume.ExcludeFromExport = poolclient.NewOptBool(true)
		}
		if uid := string(v.UID); uid != "" {
			volume.UID = poolclient.NewOptString(uid)
		}
		if gid := string(v.GID); gid != "" {
			volume.Gid = poolclient.NewOptString(gid)
		}
		if v.Mode != "" {
			volume.Mode = poolclient.NewOptString(v.Mode)
		}
		out = append(out, volume)
	}
	return out
}

func poolCreateRequestFromOptions(sandboxID string, opts sandbox.CreateOptions, holdsGrants, holdsGenerations bool, takes sentinelShape, takesDefaultBranch, takesSecretMetadata, takesSignIns, takesUsage, takesSourceSSH bool) *poolapimodel.PoolSandboxCreateRequest {
	out := &poolapimodel.PoolSandboxCreateRequest{SandboxId: sandboxID, PullSources: poolclient.NewOptBool(opts.PullSources)}
	if opts.HarnessChangeID != "" {
		out.HarnessChangeId = poolclient.NewOptString(opts.HarnessChangeID)
	}
	config := &out.Config
	if opts.SpecFingerprint != "" {
		config.SpecFingerprint = poolclient.NewOptString(opts.SpecFingerprint)
	}
	if delivered := opts.Delivery; len(delivered.Bundles) > 0 {
		out.Agent = poolclient.NewOptBundlePin(poolapimodel.BundlePin{Name: delivered.Agent.Name, Digest: delivered.Agent.Digest})
		bundles := make([]poolapimodel.BundlePin, 0, len(delivered.Bundles))
		for _, pin := range delivered.Bundles {
			bundles = append(bundles, poolapimodel.BundlePin{Name: pin.Name, Digest: pin.Digest})
		}
		out.Bundles = poolclient.NewOptNilBundlePinArray(bundles)
	}
	config.Start = poolclient.NewOptBool(opts.Start)
	if !opts.Size.IsZero() {
		size := poolapimodel.SandboxSize{}
		if opts.Size.CPUVCPUs > 0 {
			size.CpuVcpus = poolclient.NewOptFloat64(opts.Size.CPUVCPUs)
		}
		if opts.Size.MemoryBytes > 0 {
			size.MemoryBytes = poolclient.NewOptInt64(opts.Size.MemoryBytes)
		}
		out.Size = poolclient.NewOptSandboxSize(size)
	}
	if opts.Env != nil {
		config.Env = poolclient.NewOptSandboxConfigEnv(poolclient.SandboxConfigEnv(opts.Env))
	}
	if len(opts.Sentinels) > 0 {
		out.Sentinels = poolclient.NewOptNilStringArray(opts.Sentinels)
	}
	if len(opts.Sentinels) > 0 || len(opts.SentinelGrants) > 0 {
		if holdsGrants {
			out.SentinelGrants = poolclient.NewOptNilPoolSandboxCreateRequestSentinelGrants(poolSentinelGrants(opts.SentinelGrants, takes))
		} else {
			out.SentinelRoutes = poolclient.NewOptNilPoolSandboxCreateRequestSentinelRoutes(poolSentinelRoutes(opts.SentinelGrants, takes))
		}
	}
	if holdsGenerations && len(opts.SentinelGenerations) > 0 {
		out.SentinelGenerations = poolclient.NewOptNilPoolSandboxCreateRequestSentinelGenerations(poolclient.PoolSandboxCreateRequestSentinelGenerations(opts.SentinelGenerations))
	}
	if len(opts.RawSecrets) > 0 {
		out.RawSecrets = poolclient.NewOptNilPoolSandboxCreateRequestRawSecrets(poolclient.PoolSandboxCreateRequestRawSecrets(poolRawSecrets(opts.RawSecrets)))
	}
	out.Egress = poolclient.NewOptEgressPolicy(poolEgressPolicy(opts.Egress))
	out.ProvisionEgress = poolclient.NewOptEgressPolicy(poolEgressPolicy(opts.ProvisionEgress))
	if opts.Destinations.PublicOnly {
		out.Destinations = poolclient.NewOptDestinations(poolDestinations(opts.Destinations))
	}
	if len(opts.Gateways) > 0 {
		out.Gateways = poolclient.NewOptNilGatewayArray(poolGateways(opts.Gateways))
	}
	if len(opts.SecretEnv) > 0 {
		out.SecretEnv = poolclient.NewOptNilPoolSandboxCreateRequestSecretEnv(poolclient.PoolSandboxCreateRequestSecretEnv(opts.SecretEnv))
	}
	if takes.ssh && len(opts.SSHIdentities) > 0 {
		out.SshIdentities = poolclient.NewOptNilPoolSandboxCreateRequestSshIdentities(poolclient.PoolSandboxCreateRequestSshIdentities(poolSSHIdentities(opts.SSHIdentities)))
	}
	if metadata := poolSecretMetadata(opts.SecretMetadata, takesSignIns); takesSecretMetadata && len(metadata) > 0 {
		out.SecretMetadata = poolclient.NewOptNilPoolSandboxCreateRequestSecretMetadata(poolclient.PoolSandboxCreateRequestSecretMetadata(metadata))
	}
	if takesUsage && len(opts.UsageRoutes) > 0 {
		out.UsageRoutes = poolclient.NewOptNilUsageRouteArray(poolUsageRoutes(opts.UsageRoutes))
	}
	if opts.Name != "" {
		config.Name = poolclient.NewOptString(opts.Name)
	}
	if opts.Description != nil {
		config.Description = poolclient.NewOptString(*opts.Description)
	}
	if len(opts.Tags) > 0 {
		config.Tags = poolclient.NewOptSandboxConfigTags(poolclient.SandboxConfigTags(maps.Clone(opts.Tags)))
	}
	if opts.MetaName != nil && *opts.MetaName != "" {
		config.MetaName = poolclient.NewOptString(*opts.MetaName)
	}
	if opts.HarnessConfigID != nil {
		config.HarnessConfigId = poolclient.NewOptString(*opts.HarnessConfigID)
	}
	if opts.ResolvedHarnessConfig != nil {
		rhc := opts.ResolvedHarnessConfig
		resolved := poolapimodel.ResolvedHarnessConfig{
			ID: rhc.ID, Name: rhc.Name,
			Files:           poolHarnessConfigFiles(rhc.Files),
			ConfiguredFiles: poolHarnessConfigFiles(rhc.ConfiguredFiles),
			FileOverrides:   poolHarnessConfigFiles(rhc.FileOverrides),
			Secrets:         poolHarnessConfigSecrets(rhc.Secrets),
		}
		if rhc.Description != "" {
			resolved.Description = poolclient.NewOptString(rhc.Description)
		}
		if len(rhc.RunCommand) > 0 {
			resolved.RunCommand = poolclient.NewOptNilStringArray(rhc.RunCommand)
		}
		if len(rhc.RelaunchCommand) > 0 {
			resolved.RelaunchCommand = poolclient.NewOptNilStringArray(rhc.RelaunchCommand)
		}
		if len(rhc.Env) > 0 {
			resolved.Env = poolclient.NewOptNilResolvedHarnessConfigEnv(poolclient.ResolvedHarnessConfigEnv(rhc.Env))
		}
		if volumes := poolHarnessVolumes(rhc.Volumes); len(volumes) > 0 {
			resolved.Volumes = poolclient.NewOptNilHarnessVolumeArray(volumes)
		}
		if len(rhc.AdditionalGroups) > 0 {
			resolved.AdditionalGroups = poolclient.NewOptNilStringArray(rhc.AdditionalGroups)
		}
		if files := rhc.Credentials.CredentialFiles; len(files) > 0 {
			resolved.CredentialFiles = poolclient.NewOptNilStringArray(files)
		}
		if command := rhc.Credentials.CredentialRestoreCommand; len(command) > 0 {
			resolved.CredentialRestoreCommand = poolclient.NewOptNilStringArray(command)
		}
		if settings := poolCredentialSettings(rhc.Credentials.CredentialSettings); len(settings) > 0 {
			resolved.CredentialSettings = poolclient.NewOptNilHarnessCredentialSettingArray(settings)
		}
		out.ResolvedHarnessConfig = poolclient.NewOptResolvedHarnessConfig(resolved)
	}
	if opts.Model != nil {
		config.Model = poolclient.NewOptString(*opts.Model)
	}
	if opts.ModelServiceTier != nil {
		config.ModelServiceTier = poolclient.NewOptString(*opts.ModelServiceTier)
	}
	if opts.ModelReasoningLevel != nil {
		config.ModelReasoningLevel = poolclient.NewOptString(*opts.ModelReasoningLevel)
	}
	if len(opts.Prompt) > 0 {
		config.Prompt = opts.Prompt
	}
	if opts.Source != nil {
		workerSource, err := poolGitSource(*opts.Source, opts.SourceDataKey, takesDefaultBranch, takesSourceSSH)
		if err == nil {
			config.Source = poolclient.NewOptGitSource(workerSource)
		}
	}
	if opts.SourceCodeReferences != nil {
		config.SourceCodeReferences = poolclient.NewOptSandboxConfigSourceCodeReferences(poolSourceCodeReferences(opts.SourceCodeReferences, opts.SourceCodeReferenceDataKeys, takesDefaultBranch, takesSourceSSH))
	}
	user := poolapimodel.SandboxUser{}
	user.SetName(poolOptStringPtr(opts.UserName))
	if opts.UserUID != nil {
		user.SetUID(poolclient.NewOptInt64(int64(*opts.UserUID)))
	}
	if opts.UserGID != nil {
		user.SetGid(poolclient.NewOptInt64(int64(*opts.UserGID)))
	}
	user.SetGroupName(poolOptStringPtr(opts.UserGroupName))
	if len(opts.UserAdditionalGroups) > 0 {
		user.SetAdditionalGroups(append([]string(nil), opts.UserAdditionalGroups...))
	}
	user.SetHomeDirectory(poolOptStringPtr(opts.HomeDirectory))
	if user.Name.Set || user.UID.Set || user.Gid.Set || user.GroupName.Set || user.HomeDirectory.Set || len(user.AdditionalGroups) > 0 {
		config.User = poolclient.NewOptSandboxUser(user)
	}
	git := poolapimodel.SandboxGitIdentity{}
	git.SetUserName(poolOptStringPtr(opts.GitUserName))
	git.SetUserEmail(poolOptStringPtr(opts.GitUserEmail))
	if git.UserName.Set || git.UserEmail.Set {
		config.Git = poolclient.NewOptSandboxGitIdentity(git)
	}
	if len(opts.Skills) > 0 {
		config.Skills = poolclient.NewOptSandboxConfigSkills(poolSkills(opts.Skills))
	}
	for _, skills := range opts.SkillsSources {
		config.SkillsSources = append(config.SkillsSources, poolapimodel.SandboxSkillsSource{Source: skills.Source, Directory: skills.Directory})
	}
	if len(opts.Features) > 0 {
		features := make(poolclient.SandboxConfigFeatures, len(opts.Features))
		for name, feature := range opts.Features {
			features[name] = poolclient.SandboxFeature{Enabled: feature.Enabled}
		}
		config.Features = poolclient.NewOptSandboxConfigFeatures(features)
	}
	return out
}

func poolSkills(skills sandboxconfig.Skills) poolclient.SandboxConfigSkills {
	out := make(poolclient.SandboxConfigSkills, len(skills))
	for name, skill := range skills {
		files := make([]poolapimodel.SandboxSkillFile, 0, len(skill.Files))
		for _, file := range skill.Files {
			poolFile := poolapimodel.SandboxSkillFile{Path: file.Path, Content: file.Content}
			if file.Executable {
				poolFile.Executable = poolclient.NewOptBool(true)
			}
			files = append(files, poolFile)
		}
		out[name] = poolapimodel.SandboxSkill{Skill: skill.Skill, Files: files}
	}
	return out
}

func poolOptStringPtr(value *string) poolclient.OptString {
	if value == nil {
		return poolclient.OptString{}
	}
	return poolclient.NewOptString(*value)
}

func poolSourceCodeReferences(in model.SourceCodeReferences, dataKeys map[string]string, takesDefaultBranch, takesSourceSSH bool) poolclient.SandboxConfigSourceCodeReferences {
	out := make(poolclient.SandboxConfigSourceCodeReferences, len(in))
	for key, ref := range in {
		workerRef, err := poolGitSource(ref, dataKeys[key], takesDefaultBranch, takesSourceSSH)
		if err != nil {
			continue
		}
		out[key] = workerRef
	}
	return out
}

func poolGitSource(in model.GitSource, dataKey string, takesDefaultBranch, takesSourceSSH bool) (poolapimodel.GitSource, error) {
	out := poolapimodel.GitSource{Kind: poolclient.GitSourceKind(in.Kind)}
	if dataKey != "" {
		out.DataKey = poolclient.NewOptString(dataKey)
	}
	// The slug is how every other component addresses this source -- the git
	// route a client fetches from, the directory the pool materializes it in --
	// so the pool has to be told the one the control plane assigned. Left out,
	// it derives its own from the reference key and the two disagree for any
	// source whose slug is not its key.
	if in.Slug != nil && *in.Slug != "" {
		out.Slug = poolclient.NewOptString(*in.Slug)
	}
	if out.Kind == "" {
		out.Kind = poolclient.GitSourceKindGit
	}
	// A source a client delivers names nothing this pool is asked to reach,
	// so the client's directory is not forwarded. A cache-delivered source
	// says which cache; its URL, when it is a remote-URL source, is forwarded
	// as what to call it while a person waits on it, and as its remote.
	switch in.Delivery {
	case model.GitSourceDeliveryCache:
		out.Delivery = poolclient.NewOptGitSourceDelivery(poolclient.GitSourceDeliveryCache)
		if in.CacheKey != nil && *in.CacheKey != "" {
			out.CacheKey = poolclient.NewOptString(*in.CacheKey)
		}
		if in.LocalDirectory == nil || strings.TrimSpace(*in.LocalDirectory) == "" {
			if in.URL != nil && *in.URL != "" {
				out.UpstreamUrl = poolclient.NewOptString(*in.URL)
			}
		} else {
			// Only the name a person knows the checkout by: the pool reaches
			// nothing at this path.
			out.LocalDirectory = poolclient.NewOptString(*in.LocalDirectory)
		}
	case model.GitSourceDeliveryPush:
		out.Delivery = poolclient.NewOptGitSourceDelivery(poolclient.GitSourceDeliveryPush)
	default:
		if in.URL != nil && *in.URL != "" {
			parsed, err := url.Parse(*in.URL)
			if err != nil {
				return out, err
			}
			out.URL = poolclient.NewOptURI(*parsed)
		}
		if in.LocalDirectory != nil {
			out.LocalDirectory = poolclient.NewOptString(*in.LocalDirectory)
		}
	}
	// Forwarded however the source is delivered: it is a network remote the
	// sandbox itself fetches from, not a location the pool is asked to reach.
	if in.UpstreamURL != nil && *in.UpstreamURL != "" {
		out.UpstreamUrl = poolclient.NewOptString(*in.UpstreamURL)
	}
	if takesDefaultBranch && in.DefaultBranch != nil && *in.DefaultBranch != "" {
		out.DefaultBranch = poolclient.NewOptString(*in.DefaultBranch)
	}
	if meta := in.SSH; takesSourceSSH && meta != nil {
		ssh := poolapimodel.GitSourceSSH{Alias: meta.Alias, KnownHosts: meta.KnownHosts}
		if meta.Hostname != "" {
			ssh.Hostname = poolclient.NewOptString(meta.Hostname)
		}
		if meta.User != "" {
			ssh.User = poolclient.NewOptString(meta.User)
		}
		if meta.Port != 0 {
			ssh.Port = poolclient.NewOptInt(meta.Port)
		}
		out.SSH = poolclient.NewOptGitSourceSSH(ssh)
	}
	if in.Checkout != nil {
		checkout := poolapimodel.GitSourceCheckout{}
		if in.Checkout.Commit != nil {
			checkout.Commit = poolclient.NewOptString(*in.Checkout.Commit)
		}
		if in.Checkout.RefName != nil {
			checkout.RefName = poolclient.NewOptString(*in.Checkout.RefName)
		}
		if in.Checkout.RefType != nil {
			checkout.RefType = poolclient.NewOptString(*in.Checkout.RefType)
		}
		out.Checkout = poolclient.NewOptGitSourceCheckout(checkout)
	}
	// A dirty workspace still has to be restored on the push path: its semantics
	// are the base commit checked out with uncommitted changes on top, which the
	// snapshot ref describes. Only the fetch differs — the client pushes the
	// snapshot ref in, so the pool already has the objects.
	if in.Workspace != nil {
		workspace := poolapimodel.GitSourceWorkspace{}
		if in.Workspace.Mode != "" {
			workspace.Mode = poolclient.NewOptGitSourceWorkspaceMode(poolclient.GitSourceWorkspaceMode(in.Workspace.Mode))
		}
		if in.Workspace.SnapshotRef != nil {
			workspace.SnapshotRef = poolclient.NewOptString(*in.Workspace.SnapshotRef)
		}
		if in.Workspace.BaseCommit != nil {
			workspace.BaseCommit = poolclient.NewOptString(*in.Workspace.BaseCommit)
		}
		out.Workspace = poolclient.NewOptGitSourceWorkspace(workspace)
	}
	if in.Destination != nil {
		destination := poolapimodel.GitSourceDestination{}
		if in.Destination.Directory != nil {
			destination.Directory = poolclient.NewOptString(*in.Destination.Directory)
		}
		if in.Destination.WorkingDirectory != nil {
			destination.WorkingDirectory = poolclient.NewOptString(*in.Destination.WorkingDirectory)
		}
		out.Destination = poolclient.NewOptGitSourceDestination(destination)
	}
	return out, nil
}

func sandboxFromPool(in *poolapimodel.PoolSandboxInstance, poolID string) *sandbox.Sandbox {
	if in == nil {
		return nil
	}
	deliveries := map[string]sourcecache.Delivery{}
	for slug, d := range in.SourceDeliveries.Or(nil) {
		deliveries[slug] = deliveryFromPool(d)
	}
	runtime := in.Runtime
	metadata := map[string]string(runtime.Metadata)
	if metadata == nil {
		metadata = map[string]string{}
	}
	metadata["pool_id"] = poolID
	return &sandbox.Sandbox{
		SourceDeliveries: deliveries,
		ID:               runtime.InstanceId,
		SandboxID:        in.SandboxId,
		Status:           sandbox.Status(runtime.Status),
		Image:            runtime.Image,
		CreatedAt:        runtime.CreatedAt,
		StartedAt:        timePtrFromPool(runtime.StartedAt),
		StoppedAt:        timePtrFromPool(runtime.StoppedAt),
		Error:            runtime.Error,
		Metadata:         metadata,
		Ports:            portsFromPool(runtime.Ports),
		Env:              map[string]string(runtime.Env),
	}
}

func timePtrFromPool(in poolclient.NilDateTime) *time.Time {
	if in.Null {
		return nil
	}
	return &in.Value
}

func portsFromPool(in []poolapimodel.PoolSandboxPort) []sandbox.AssignedPort {
	if in == nil {
		return nil
	}
	out := make([]sandbox.AssignedPort, 0, len(in))
	for _, port := range in {
		out = append(out, sandbox.AssignedPort{
			ContainerPort: int(port.ContainerPort),
			HostPort:      int(port.HostPort),
			HostIP:        port.HostIp,
			Protocol:      port.Protocol,
		})
	}
	return out
}

func mapPoolClientError(err error) error {
	if err == nil {
		return nil
	}
	var statusErr *poolclient.ErrorModelStatusCode
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusServiceUnavailable {
		// Read before any other 503: the pool answered, and does not know
		// how the operation ended, which is not the pool unreachable (ADR
		// 26-12-12-853 §3).
		if poolErrorType(statusErr) == poolapimodel.ErrorTypeOperationStalled {
			return fmt.Errorf("%w: %s", sandbox.ErrPoolOperationStalled, poolClientErrorMessage(statusErr))
		}
		// The pool accepted the operation and goes on with it, or a stop waited
		// behind one (ADR 26-12-12-825 §3): the pool answered, and is not
		// unreachable.
		if poolErrorType(statusErr) == poolapimodel.ErrorTypeOperationRunning {
			return fmt.Errorf("%w: %s", sandbox.ErrPoolOperationRunning, poolClientErrorMessage(statusErr))
		}
		if poolErrorType(statusErr) == poolapimodel.ErrorTypeBehindOperation {
			return fmt.Errorf("%w: %s", sandbox.ErrPoolBehindOperation, poolClientErrorMessage(statusErr))
		}
		if poolErrorType(statusErr) == poolapimodel.ErrorTypeCallBudgetSpent {
			return fmt.Errorf("%w: %w", sandbox.ErrPoolNotReachable, errAgentBudgetSpent)
		}
		return fmt.Errorf("%w: %s", sandbox.ErrPoolNotReachable, poolClientErrorMessage(statusErr))
	}
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusNotFound {
		return sandbox.ErrNotFound
	}
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnprocessableEntity &&
		poolErrorType(statusErr) == poolapimodel.ErrorTypeSandboxImageUnavailable {
		return &sandbox.ImageUnavailableError{Message: poolClientErrorMessage(statusErr)}
	}
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusTooEarly &&
		poolErrorType(statusErr) == poolapimodel.ErrorTypeSandboxSnapshotPending {
		return &sandbox.SnapshotPendingError{Reason: poolClientErrorMessage(statusErr)}
	}
	var unexpected *unexpectedPoolAgentResponse
	if errors.As(err, &unexpected) {
		// The front answers 503 while its agent is starting. The HTTP listener
		// is reachable, but the pool cannot yet accept the instruction.
		if unexpected.StatusCode == http.StatusServiceUnavailable {
			return fmt.Errorf("%w: %w", sandbox.ErrPoolNotReachable, unexpected)
		}
		if unexpected.StatusCode == http.StatusNotFound || unexpected.refusesAnUnknownField() {
			return fmt.Errorf("%w: %w", sandbox.ErrPoolAgentUnsupported, unexpected)
		}
		return fmt.Errorf("pool-agent request failed: %w", unexpected)
	}
	if errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusConflict {
		// Several conditions share this status, and only the type tells them
		// apart. Archived means the pool agent did nothing and will keep doing
		// nothing until someone unarchives the sandbox; no container means the
		// same until someone repairs it; already-exists means the caller's
		// work is done. Reporting either of the first two as the third let a
		// refused create settle as a converged, healthy sandbox that had no
		// container at all.
		switch poolErrorType(statusErr) {
		case poolapimodel.ErrorTypeSandboxStartNotAuthorized:
			return fmt.Errorf("%w: %s", sandbox.ErrStartNotAuthorized, poolClientErrorMessage(statusErr))
		case poolapimodel.ErrorTypeHarnessChangeRefused:
			return fmt.Errorf("%w: %s", sandbox.ErrHarnessChangeRefused, poolClientErrorMessage(statusErr))
		case poolapimodel.ErrorTypeSandboxArchived:
			return sandbox.ErrArchived
		case poolapimodel.ErrorTypeSandboxNoContainer:
			return sandbox.ErrNoContainer
		case poolapimodel.ErrorTypeSandboxPowerDownRefused:
			return sandbox.ErrPowerDownRefused
		case poolapimodel.ErrorTypeSandboxNotRunning:
			return fmt.Errorf("%w: %s", sandbox.ErrNotRunning, poolClientErrorMessage(statusErr))
		}
		return sandbox.ErrAlreadyExists
	}
	if errors.As(err, &statusErr) {
		// A failed start like any other, but one a repair cannot help: its
		// type keeps the repair advice off it.
		if poolErrorType(statusErr) == poolapimodel.ErrorTypeSandboxRootLost {
			return fmt.Errorf("pool-agent request failed: %w", &sandbox.RootLostError{Message: poolClientErrorMessage(statusErr)})
		}
		return fmt.Errorf("pool-agent request failed: %s", poolClientErrorMessage(statusErr))
	}
	return err
}

// poolErrorType reads the RFC 7807 `type` off a pool-agent error, empty when it
// carries none. It is the only part of an error response this package treats as
// a contract; title and detail are for people.
func poolErrorType(statusErr *poolclient.ErrorModelStatusCode) string {
	if statusErr == nil {
		return ""
	}
	errorType, ok := statusErr.Response.Type.Get()
	if !ok {
		return ""
	}
	return errorType.String()
}

func poolClientErrorMessage(statusErr *poolclient.ErrorModelStatusCode) string {
	if statusErr == nil {
		return ""
	}
	if detail, ok := statusErr.Response.Detail.Get(); ok && strings.TrimSpace(detail) != "" {
		return strings.TrimSpace(detail)
	}
	if title, ok := statusErr.Response.Title.Get(); ok && strings.TrimSpace(title) != "" {
		if statusErr.StatusCode != 0 {
			return fmt.Sprintf("status %d: %s", statusErr.StatusCode, strings.TrimSpace(title))
		}
		return strings.TrimSpace(title)
	}
	if statusErr.StatusCode != 0 {
		return fmt.Sprintf("status %d", statusErr.StatusCode)
	}
	return statusErr.Error()
}

type workerSecuritySource struct {
	lease *transport.HTTPClientLease
}

func (s workerSecuritySource) PoolBearerAuth(ctx context.Context, _ poolclient.OperationName) (poolclient.PoolBearerAuth, error) {
	token, err := s.lease.AuthorizationToken(ctx)
	if err != nil {
		return poolclient.PoolBearerAuth{}, err
	}
	return poolclient.PoolBearerAuth{Token: strings.TrimSpace(token)}, nil
}

func poolSSHIdentities(in map[string]sandboxconfig.SSHIdentity) map[string]poolclient.SSHIdentity {
	out := make(map[string]poolclient.SSHIdentity, len(in))
	for handle, identity := range in {
		entry := poolclient.SSHIdentity{PublicKey: identity.PublicKey}
		if identity.RawFile != "" {
			entry.RawFile = poolclient.NewOptString(identity.RawFile)
		}
		if identity.BindingID != "" {
			entry.BindingId = poolclient.NewOptString(identity.BindingID)
		}
		out[handle] = entry
	}
	return out
}

// poolSecretMetadata states each secret-bound variable's recorded scopes and
// plan (ADR 26-12-03-730), and to an agent that takes them its sign-in (ADR
// 26-12-15-359 §5).
func poolSecretMetadata(in map[string]sandboxconfig.SecretMetadata, takesSignIns bool) map[string]poolclient.SecretMetadata {
	if !takesSignIns {
		in = sandboxconfig.WithoutSignIns(in)
	}
	out := make(map[string]poolclient.SecretMetadata, len(in))
	for name, metadata := range in {
		entry := poolclient.SecretMetadata{Scopes: metadata.Scopes}
		if metadata.SubscriptionType != "" {
			entry.SubscriptionType = poolclient.NewOptString(metadata.SubscriptionType)
		}
		if signIn := metadata.SignIn; signIn != nil {
			entry.SignIn = poolclient.NewOptSecretSignIn(poolclient.SecretSignIn{Provider: signIn.Provider, Type: signIn.Type, Displaces: signIn.Displaces})
			if len(signIn.Claims) > 0 {
				entry.SignIn.Value.Claims = poolclient.NewOptSecretSignInClaims(poolclient.SecretSignInClaims(signIn.Claims))
			}
		}
		out[name] = entry
	}
	return out
}

// poolRawSecrets states each raw binding's delivery, by its sentinel.
func poolRawSecrets(in map[string]sandbox.RawSecret) map[string]poolclient.RawSentinel {
	out := make(map[string]poolclient.RawSentinel, len(in))
	for sentinel, raw := range in {
		out[sentinel] = poolclient.RawSentinel{EnvName: raw.EnvName, Delivery: poolclient.RawSentinelDelivery(raw.Delivery)}
	}
	return out
}

// poolSentinelGrants states each sentinel's grants (ADR 26-11-03-329 §3)
// the way an agent that declared sentinelGrants reads them; never nil, and an
// empty list stays empty, refusing everything. takes is poolRouteLists'.
func poolSentinelGrants(in map[string][]secretroute.Grant, takes sentinelShape) map[string][]poolclient.SentinelGrant {
	out := make(map[string][]poolclient.SentinelGrant, len(in))
	for sentinel, grants := range in {
		poolGrants := make([]poolclient.SentinelGrant, 0, len(grants))
		for _, grant := range grants {
			item := poolclient.SentinelGrant{Lists: poolRouteLists(grant.Lists, takes)}
			if grant.ExpiresAt != nil {
				item.ExpiresAt = poolclient.NewOptDateTime(*grant.ExpiresAt)
			}
			if takes.grantMarks && grant.Binding != "" {
				item.Binding = poolclient.NewOptString(grant.Binding)
				item.Revision = poolclient.NewOptString(grant.Revision)
			}
			poolGrants = append(poolGrants, item)
		}
		out[sentinel] = poolGrants
	}
	return out
}

// poolSentinelRoutes states each sentinel's first grant as the route lists
// an agent from before grants holds it to (ADR 26-10-27-880 §4): the plain
// binding its row was materialized for. Every addition is left out, so there
// it is not in effect and allows nothing (ADR 26-11-03-329, "Open for
// implementation"): one beside the plain binding, and one that is the row's
// binding because the variable has nothing else, which goes as one empty
// list, sent nowhere, since such an agent would hold it with no expiry.
// Never nil, and an empty list stays empty. Such an agent predates body
// and message places too, and is sent neither.
func poolSentinelRoutes(in map[string][]secretroute.Grant, takes sentinelShape) map[string][][]poolclient.SentinelRoute {
	out := make(map[string][][]poolclient.SentinelRoute, len(in))
	for sentinel, grants := range in {
		if len(grants) == 0 || grants[0].Adds {
			out[sentinel] = [][]poolclient.SentinelRoute{{}}
			continue
		}
		out[sentinel] = poolRouteLists(grants[0].Lists, takes)
	}
	return out
}

// poolRouteLists states route lists the way the pool agent reads them. An
// agent that has not declared it takes body places is sent no route with a
// body block, and one that has not declared it takes WebSocket places none
// with a WebSocket block, and one that has not declared Git blocks none with
// a Git block (takes). One that takes body places but has not
// declared form places is sent each body route without its form places, and
// not at all when it names nothing else. That only narrows: such an agent
// swaps nothing in a body, form or message, so an open one allowed it
// nothing, and a route allows only what it names. An agent that has not
// declared strict methods is sent no POST on a method-scoped route (takes), as
// it cannot read a body for a method override. A route naming no host, the
// refusal a retired blocked route became, is not sent. A list left with no
// route refuses everything, as an empty list does.
func poolRouteLists(lists [][]secretroute.Route, takes sentinelShape) [][]poolclient.SentinelRoute {
	poolLists := make([][]poolclient.SentinelRoute, 0, len(lists))
	for _, routes := range lists {
		list := make([]poolclient.SentinelRoute, 0, len(routes))
		for _, route := range routes {
			if len(route.Hosts) == 0 || route.Body != nil && !takes.bodyPlaces || route.WebSocket != nil && !takes.webSocket || route.SSH != nil && !takes.ssh || route.Git != nil && !takes.git {
				continue
			}
			if !takes.strictMethods && slices.Contains(route.Methods, http.MethodPost) {
				route.Methods = slices.DeleteFunc(slices.Clone(route.Methods), func(method string) bool { return method == http.MethodPost })
				if len(route.Methods) == 0 {
					continue
				}
			}
			if route.Body != nil && !takes.formPlaces {
				places := slices.DeleteFunc(slices.Clone(route.Body.Places), func(place string) bool {
					_, form := secretroute.FormPlace(place)
					return form
				})
				if len(places) == 0 {
					continue
				}
				route.Body = &secretroute.Body{Places: places}
			}
			item := poolclient.SentinelRoute{Hosts: route.Hosts, Methods: route.Methods, Paths: route.Paths}
			if route.GraphQL != nil {
				block := poolclient.SentinelRouteGraphQL{Fields: route.GraphQL.Fields}
				for _, operation := range route.GraphQL.Operations {
					block.Operations = append(block.Operations, poolclient.SentinelRouteGraphQLOperationsItem(operation))
				}
				item.Graphql = poolclient.NewOptSentinelRouteGraphQL(block)
			}
			if route.MCP != nil {
				item.Mcp = poolclient.NewOptSentinelRouteMCP(poolclient.SentinelRouteMCP{Tools: route.MCP.Tools})
			}
			if route.Body != nil {
				item.Body = poolclient.NewOptSentinelRouteBody(poolclient.SentinelRouteBody{Places: route.Body.Places})
			}
			if route.SSH != nil {
				item.SSH = poolclient.NewOptSentinelRouteSSH(poolclient.SentinelRouteSSH{Ports: route.SSH.Ports})
			}
			if route.WebSocket != nil {
				item.Websocket = poolclient.NewOptSentinelRouteWebSocket(poolSentinelWebSocket(route.WebSocket))
			}
			if route.Git != nil {
				block := poolclient.SentinelRouteGit{Operations: make([]poolclient.SentinelRouteGitOperationsItem, 0, len(route.Git.Operations))}
				for _, operation := range route.Git.Operations {
					block.Operations = append(block.Operations, poolclient.SentinelRouteGitOperationsItem(operation))
				}
				item.Git = poolclient.NewOptSentinelRouteGit(block)
			}

			list = append(list, item)
		}
		poolLists = append(poolLists, list)
	}
	return poolLists
}

// poolSentinelWebSocket is a route's WebSocket block as the pool agent reads
// it, each condition's value as the route holds it.
func poolSentinelWebSocket(block *secretroute.WebSocket) poolclient.SentinelRouteWebSocket {
	out := poolclient.SentinelRouteWebSocket{Places: make([]poolclient.SentinelRouteMessagePlace, 0, len(block.Places))}
	for _, place := range block.Places {
		next := poolclient.SentinelRouteMessagePlace{At: place.At}
		if len(place.When) > 0 {
			when := make(poolclient.SentinelRouteMessagePlaceWhen, len(place.When))
			for name, value := range place.When {
				when[name] = jx.Raw(value)
			}
			next.When = poolclient.NewOptSentinelRouteMessagePlaceWhen(when)
		}
		out.Places = append(out.Places, next)
	}
	return out
}

// errDestinationsNotTaken refuses a delivery that would leave a sandbox able
// to reach addresses it must not: the pool's agent is older than the rule.
var errDestinationsNotTaken = errors.New("this pool's agent cannot limit the addresses its discoboxes reach, which this project requires; the pool needs the server's current agent")

func poolDestinations(rule egress.Destinations) poolclient.Destinations {
	return poolclient.Destinations{
		PublicOnly:    poolclient.NewOptBool(rule.PublicOnly),
		Allowed:       slices.Clone(rule.Allowed),
		CheckUpstream: poolclient.NewOptBool(rule.CheckUpstream),
	}
}

// poolUsageRoutes is the pool's shape of a sandbox's usage routes; never nil,
// so an update carrying none removes what the pool holds.
func poolUsageRoutes(routes []modelusage.Route) []poolclient.UsageRoute {
	out := make([]poolclient.UsageRoute, 0, len(routes))
	for _, route := range routes {
		next := poolclient.UsageRoute{Hosts: slices.Clone(route.Hosts), Format: route.Format}
		if len(route.Paths) > 0 {
			next.Paths = poolclient.NewOptNilStringArray(slices.Clone(route.Paths))
		}
		out = append(out, next)
	}
	return out
}

// poolGateways is the pool's shape of a sandbox's gateways; never nil, so an
// update carrying none removes what the pool holds.
func poolGateways(routes []gateway.Route) []poolclient.Gateway {
	out := make([]poolclient.Gateway, 0, len(routes))
	for _, route := range routes {
		headers := route.RequestHeaders
		out = append(out, poolclient.Gateway{
			Name:   route.Name,
			Match:  route.Match,
			Target: route.Target,
			RequestHeaders: poolclient.NewOptGatewayHeaderModifier(poolclient.GatewayHeaderModifier{
				Remove: headers.Remove,
				Set:    poolGatewayHeaders(headers.Set),
				Add:    poolGatewayHeaders(headers.Add),
			}),
		})
	}
	return out
}

func poolGatewayHeaders(headers []gateway.Header) []poolclient.GatewayHeader {
	var out []poolclient.GatewayHeader
	for _, header := range headers {
		item := poolclient.GatewayHeader{Name: header.Name}
		if header.Value != "" {
			item.Value = poolclient.NewOptString(header.Value)
		}
		if header.Env != "" {
			item.Env = poolclient.NewOptString(header.Env)
		}
		out = append(out, item)
	}
	return out
}

// poolEgressPolicy is the policy as the pool takes it. Passthrough is sent
// only when there is some, so a pool agent that predates it, and refuses a
// field it does not know, is sent what it was before (ADR 26-10-31-819 §6).
func poolEgressPolicy(policy egress.Policy) poolclient.EgressPolicy {
	out := poolclient.EgressPolicy{
		Allow:         poolclient.NewOptNilStringArray(policy.Allow),
		DenyByDefault: poolclient.NewOptBool(policy.DenyByDefault),
	}
	if len(policy.Passthrough) > 0 {
		out.Passthrough = poolclient.NewOptNilStringArray(policy.Passthrough)
	}
	return out
}

func (p *poolAgentClient) PullSource(ctx context.Context, ref sandbox.SandboxRef, request sourcecache.PullRequest) (sourcecache.Delivery, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return sourcecache.Delivery{}, err
	}
	defer release()
	body := &poolapimodel.PoolSourcePullRequest{Key: request.Key, Remote: request.Remote, Commit: request.Commit, Branch: request.Branch, Snapshot: poolclient.NewOptBool(request.Snapshot), WorkingPath: poolclient.NewOptString(request.WorkingPath)}
	if c := request.Credential; c != nil {
		body.Credential = poolclient.NewOptGitCredential(poolapimodel.GitCredential{Username: c.Username, Password: c.Password})
	}
	result, err := client.PoolPullSandboxSource(ctx, body, poolclient.PoolPullSandboxSourceParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID, Slug: request.Slug})
	if err != nil {
		return sourcecache.Delivery{}, mapPoolClientError(err)
	}
	return deliveryFromPool(*result), nil
}

// deliveryFromPool is a pool's answer for one source, as the control plane
// records it.
func deliveryFromPool(d poolapimodel.SourceDelivery) sourcecache.Delivery {
	return sourcecache.Delivery{Status: d.Status, Protocol: d.Protocol.Or(""), Host: d.Host.Or(""), Path: d.Path.Or(""), Bindings: bindingsFromPool(d.Bindings), Answer: d.Answer.Or("")}
}

func bindingsFromPool(in []poolapimodel.SourceBinding) []sourcecache.Binding {
	var out []sourcecache.Binding
	for _, b := range in {
		out = append(out, sourcecache.Binding{ID: b.ID, Env: b.Env})
	}
	return out
}

func (p *poolAgentClient) RefreshSource(ctx context.Context, ref sandbox.SandboxRef, request sourcecache.RefreshRequest) (sourcecache.Refresh, error) {
	client, release, err := p.poolClient(ref, poolagentauth.ScopeSandboxWrite)
	if err != nil {
		return sourcecache.Refresh{}, err
	}
	defer release()
	body := &poolapimodel.PoolSourceRefreshRequest{Key: request.Key, Remote: request.Remote}
	if request.Branch != "" {
		body.Branch = poolclient.NewOptString(request.Branch)
	}
	if c := request.Credential; c != nil {
		body.Credential = poolclient.NewOptGitCredential(poolapimodel.GitCredential{Username: c.Username, Password: c.Password})
	}
	result, err := client.PoolRefreshSandboxSource(ctx, body, poolclient.PoolRefreshSandboxSourceParams{ProjectId: ref.ProjectID, PoolId: p.poolID, SandboxId: ref.SandboxID, Slug: request.Slug})
	if err != nil {
		return sourcecache.Refresh{}, mapPoolClientError(err)
	}
	out := sourcecache.Refresh{Delivery: sourcecache.Delivery{Status: result.Status, Protocol: result.Protocol.Or(""), Host: result.Host.Or(""), Path: result.Path.Or(""), Bindings: bindingsFromPool(result.Bindings), Answer: result.Answer.Or("")}}
	for _, update := range result.Updates {
		out.Updates = append(out.Updates, sourcecache.RefUpdate{Ref: update.Ref, Old: update.Old.Or(""), New: update.New.Or("")})
	}
	return out, nil
}

// poolCredentialSettings is the harness's credential document schemas in the
// pool API's shape.
func poolCredentialSettings(settings []harnesscred.Setting) []poolclient.HarnessCredentialSetting {
	out := make([]poolclient.HarnessCredentialSetting, 0, len(settings))
	for _, setting := range settings {
		converted := poolclient.HarnessCredentialSetting{Path: setting.Path, Format: setting.Format, Exclude: setting.Exclude,
			Competing: setting.Competing, Derived: setting.Derived}
		if setting.Fields != nil {
			converted.Fields = poolclient.NewOptHarnessCredentialSettingFields(poolclient.HarnessCredentialSettingFields(setting.Fields))
		}
		if setting.CreateOnly {
			converted.CreateOnly = poolclient.NewOptBool(true)
		}
		out = append(out, converted)
	}
	return out
}
