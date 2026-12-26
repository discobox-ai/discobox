package poolruntime

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/goroutinedump"
	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
	"github.com/discobox-ai/discobox/pool-agent/cpmux"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	poolagentauth "github.com/discobox-ai/discobox/server/internal/auth/poolagent"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// StreamSink receives the connections a pool's guest opens toward the control
// plane, with the pool they belong to: the server's carrier hub, which holds
// every request on one to that pool's routes (ADR 26-10-30-875 §3).
type StreamSink interface {
	Push(poolID string, conn net.Conn, cancel <-chan struct{}) error
}

// channelRedial is how long the holder waits before dialing a pool's channel
// again, doubling to channelRedialMax (after channelRedialGrace, for a
// channel that had settled): short at first, because a pool's agent
// waits for its first channel before it can report, and the dial that finds
// it listening is the one its boot is waiting on.
const (
	channelRedial    = time.Second
	channelRedialMax = 15 * time.Second
	// channelSettled is how long a channel must have stayed open for the next
	// drop to start the backoff over: one that lasted is not the failure the
	// backoff is for.
	channelSettled = time.Minute
	// channelWarnEvery is how often a channel that keeps failing is logged
	// as a warning. The drop of a settled one is always logged.
	channelWarnEvery = time.Minute
	// channelRedialGrace is how long after a settled channel drops the holder
	// keeps redialing every channelRedial before it starts backing off. Such
	// a drop is a hop between the two ends cutting every connection to the
	// pool at once (an edge restarting, #1218), which comes back within
	// seconds: doubling from the first failed dial left the pool unreached
	// for up to twice as long as the hop was down.
	channelRedialGrace = 30 * time.Second
)

// controlPlaneChannels holds a control-plane channel open to each pool of a
// provider whose pools do not dial their control plane (ADR 26-10-30-875
// §1): from before the pool's box is made, so its agent finds one waiting,
// until the pool is removed or the provider closed.
//
// Of the servers sharing the database, the one holding the pool's channel
// lease dials it; the others wait for the lease (ADR 26-12-08-417 §3). A
// pool's agent keeps only its newest channel, so two servers dialing would
// replace each other's every redial.
type controlPlaneChannels struct {
	runtime RuntimeProvider
	manager PoolManager
	streams StreamSink
	members *cluster.Member
	// dumps takes a goroutine dump while a channel is stalled; nil takes
	// none.
	dumps *goroutinedump.Writer

	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	held map[string]context.CancelFunc
	// watching is set once a watch of the provider's pools has started.
	watching bool
	// loops counts the pools' lease loops, so close returns once each has
	// let its lease go, and the other servers take the channels at once.
	loops sync.WaitGroup
}

func newControlPlaneChannels(runtime RuntimeProvider, manager PoolManager, streams StreamSink, members *cluster.Member, dumps *goroutinedump.Writer) *controlPlaneChannels {
	if members == nil {
		panic("poolruntime: a provider that holds control-plane channels needs the cluster member that leases them")
	}
	ctx, cancel := context.WithCancel(context.Background())
	// A server stopping on purpose stops serving first, and a channel it
	// keeps then drops every stream its pool opens: its leases go as it
	// drains, not once its services have, so another server takes them at
	// once.
	go func() {
		select {
		case <-members.Draining():
			cancel()
		case <-ctx.Done():
		}
	}()
	return &controlPlaneChannels{
		runtime: runtime,
		manager: manager,
		streams: streams,
		members: members,
		dumps:   dumps,
		ctx:     ctx,
		cancel:  cancel,
		held:    map[string]context.CancelFunc{},
	}
}

// hold keeps pool's channel open. Holding one already held does nothing.
func (c *controlPlaneChannels) hold(pool *model.Pool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.held[pool.ID]; ok || c.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(c.ctx)
	c.held[pool.ID] = cancel
	c.loops.Go(func() { c.lease(ctx, pool.ProjectID, pool.ID) })
}

// watch holds the channel of every pool of the provider that isn't being
// deleted, listing them now and every third of a lease's TTL, until the
// provider closes. Every server holds every pool's channel lease loop, not
// only the pools its engine reconciled, so when the server dialing one goes,
// another takes it within a TTL and a poll (ADR 26-12-08-417 §3). Watching an
// already watched provider does nothing.
func (c *controlPlaneChannels) watch(projectID, providerID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.watching || c.ctx.Err() != nil {
		return
	}
	c.watching = true
	c.loops.Go(func() {
		poll := c.members.TTL() / 3
		for {
			// Each statement is bounded by a poll, here and in each pool's
			// loop: one on a connection that died without a word would hang
			// until TCP gives up, and no channel would fail over meanwhile.
			list, cancel := context.WithTimeout(c.ctx, poll)
			pools, err := c.manager.ListPoolsForProviderInstance(list, projectID, providerID)
			cancel()
			if err != nil && c.ctx.Err() == nil {
				slog.WarnContext(c.ctx, "list the provider's pools to hold their control-plane channels", "provider_id", providerID, "error", err)
			}
			for i := range pools {
				if pools[i].DesiredState != model.DesiredStateDeleted {
					c.hold(&pools[i])
				}
			}
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(poll):
			}
		}
	})
}

// channelLeasePrefix names the lease whose holder dials a pool's channel.
const channelLeasePrefix = "pool-channel/"

// lease keeps the pool's channel while this server holds its lease, and
// waits for the lease while another server holds it, until ctx ends or the
// pool is gone. A lost lease closes the channel: its new holder is dialing one
// of its own.
//
// The wait asks every third of the lease's TTL, not as often as a request
// waiting on a lease does: nothing waits on it but the pool, which a holder
// that stopped on purpose released at once and one that died left for a TTL.
// It is also where a server learns another removed the pool: only the server
// whose reconcile removed it is told.
func (c *controlPlaneChannels) lease(ctx context.Context, projectID, poolID string) {
	poll := c.members.TTL() / 3
	for ctx.Err() == nil {
		// Asked before each try, not only after one fails: a server whose
		// reconcile is removing the pool has let its lease go, and taking
		// it then would redial a pool mid-teardown.
		if c.gone(ctx, projectID, poolID) {
			c.forget(ctx, poolID)
			return
		}
		try, cancel := context.WithTimeout(ctx, poll)
		lease, held, err := c.members.TryAcquire(try, channelLeasePrefix+poolID)
		cancel()
		switch {
		case held:
			gone := c.holdLease(ctx, lease, projectID, poolID)
			lease.Release()
			if gone {
				c.forget(ctx, poolID)
				return
			}
			continue
		case err != nil && ctx.Err() == nil:
			slog.DebugContext(ctx, "pool control-plane channel lease not acquired; asking again", "pool_id", poolID, "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(poll):
		}
	}
}

// holdLease keeps the channel until ctx ends, the lease is lost, or the pool
// is gone, and reports whether it is gone.
func (c *controlPlaneChannels) holdLease(ctx context.Context, lease *cluster.Lease, projectID, poolID string) bool {
	held, release := context.WithCancel(ctx)
	defer release()
	go func() {
		select {
		case <-lease.Lost():
			// Taken by another server, or not renewed in time: the cluster
			// logs which.
			slog.WarnContext(ctx, "this server no longer holds the pool's control-plane channel lease; closing its channel", "pool_id", poolID)
			release()
		case <-held.Done():
		}
	}()
	return c.keep(held, projectID, poolID)
}

// gone reports whether the pool is gone or being removed: its row is gone,
// or it is marked deleted, which the API allows only for a pool with no
// sandboxes left to need its channel. Only the server whose reconcile
// removes it is told.
func (c *controlPlaneChannels) gone(ctx context.Context, projectID, poolID string) bool {
	ctx, cancel := context.WithTimeout(ctx, c.members.TTL()/3)
	defer cancel()
	pool, err := c.manager.GetPool(ctx, projectID, poolID)
	if errors.Is(err, apperrors.ErrNotFound) {
		return true
	}
	return err == nil && pool.DesiredState == model.DesiredStateDeleted
}

// forget stops holding a pool that is gone.
func (c *controlPlaneChannels) forget(ctx context.Context, poolID string) {
	slog.InfoContext(ctx, "pool removed or being removed; no longer holding its control-plane channel", "pool_id", poolID)
	c.release(poolID)
}

// release closes pool poolID's channel, and stops redialing it.
func (c *controlPlaneChannels) release(poolID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cancel, ok := c.held[poolID]; ok {
		cancel()
		delete(c.held, poolID)
	}
}

// close releases every channel, and returns once every lease is let go.
func (c *controlPlaneChannels) close() {
	c.cancel()
	c.loops.Wait()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = map[string]context.CancelFunc{}
}

// keep dials the pool's channel, serves it while it stays open, and dials
// again when it drops, until ctx ends or the pool is gone, which it reports.
func (c *controlPlaneChannels) keep(ctx context.Context, projectID, poolID string) bool {
	wait := channelRedial
	// dropped is when the last settled channel dropped: zero until one has,
	// so the dials a new pool's boot waits on back off from the first.
	var warned, dropped time.Time
	for ctx.Err() == nil {
		opened := time.Now()
		err := c.serve(ctx, projectID, poolID)
		if ctx.Err() != nil {
			return false
		}
		if c.gone(ctx, projectID, poolID) {
			return true
		}
		settled := time.Since(opened) > channelSettled
		if settled {
			wait = channelRedial
			dropped = time.Now()
		}
		// A pool whose channel will not open cannot report, and nothing else
		// says why: its agent only sees no channel arrive. So the cause is a
		// warning here, once a minute rather than once a redial. The drop of a
		// settled channel is always one: its error says where it stalled.
		if settled || time.Since(warned) >= channelWarnEvery {
			slog.WarnContext(ctx, "pool control-plane channel down; redialing", "pool_id", poolID, "error", err, "redial_in", wait)
			warned = time.Now()
		} else {
			slog.DebugContext(ctx, "pool control-plane channel down", "pool_id", poolID, "error", err, "redial_in", wait)
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = nextChannelRedial(wait, dropped, time.Now())
	}
	return false
}

// nextChannelRedial is the wait before the dial after one that failed after
// waiting wait: channelRedial again while within channelRedialGrace of a
// settled channel's drop at dropped, and otherwise double, up to
// channelRedialMax.
func nextChannelRedial(wait time.Duration, dropped, now time.Time) time.Duration {
	if !dropped.IsZero() && now.Sub(dropped) < channelRedialGrace {
		return channelRedial
	}
	return min(2*wait, channelRedialMax)
}

// serve opens one channel and hands every stream the pool opens on it to the
// carrier hub, as the pool's, until it closes.
func (c *controlPlaneChannels) serve(ctx context.Context, projectID, poolID string) error {
	conn, err := c.dial(ctx, projectID, poolID)
	if err != nil {
		return err
	}
	session, err := cpmux.Client(conn, cpmux.Monitor{Logger: slog.With("pool_id", poolID), Dumps: c.dumps})
	if err != nil {
		_ = conn.Close()
		return err
	}
	slog.InfoContext(ctx, "pool control-plane channel open", "pool_id", poolID)
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()
	defer func() { _ = session.Close() }()
	closed := make(chan struct{})
	defer close(closed)
	for {
		stream, target, err := session.Accept()
		if err != nil {
			return err
		}
		if target != cpmux.TargetControlPlane {
			slog.WarnContext(ctx, "pool opened a stream to an unexpected target", "pool_id", poolID, "target", target)
			_ = stream.Close()
			continue
		}
		if err := c.streams.Push(poolID, stream, closed); err != nil {
			_ = stream.Close()
		}
	}
}

// dial opens the pool's channel at its agent, as the runtime reaches it, with
// the pool's enrolled key pinned: a pool not yet enrolled has no channel yet.
func (c *controlPlaneChannels) dial(ctx context.Context, projectID, poolID string) (net.Conn, error) {
	pool, err := c.manager.GetPool(ctx, projectID, poolID)
	if err != nil {
		return nil, err
	}
	if pool.DesiredState == model.DesiredStateDeleted {
		return nil, errors.New("the pool is being removed")
	}
	if strings.TrimSpace(pool.PublicKey) == "" {
		return nil, errors.New("the pool is not enrolled yet")
	}
	poolKey, err := decodePoolKey(pool.PublicKey)
	if err != nil {
		return nil, err
	}
	serverKey, err := c.manager.AgentIssuerKey(ctx)
	if err != nil {
		return nil, err
	}
	token, err := c.manager.CreateAgentToken(ctx, poolagentauth.TokenClaims{ProjectID: projectID, PoolID: poolID, Scopes: []string{poolagentauth.ScopePoolControlPlaneChannel}})
	if err != nil {
		return nil, err
	}
	lease, err := c.runtime.AcquirePoolAgentChannelClient(ctx, pool)
	if err != nil {
		return nil, err
	}
	conn, err := cpchannel.Dial(ctx, leaseTransport(lease.Client), leaseBaseURL(lease.BaseURL), projectID, poolID, token, serverKey, poolKey)
	if err != nil {
		lease.Release()
		return nil, err
	}
	return releasingConn{Conn: conn, release: lease.Release}, nil
}

func leaseTransport(client *http.Client) http.RoundTripper {
	if client != nil && client.Transport != nil {
		return client.Transport
	}
	return http.DefaultTransport
}

func leaseBaseURL(baseURL string) string {
	if strings.TrimSpace(baseURL) != "" {
		return baseURL
	}
	return defaultPoolBaseURL
}

func decodePoolKey(text string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, fmt.Errorf("decode the pool's public key: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("the pool's public key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// releasingConn releases the agent lease it was dialed over when it closes:
// the lease's transport carries the channel for as long as it is open.
type releasingConn struct {
	net.Conn
	release func()
}

func (c releasingConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}
