package poolruntime

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

// leaseDatabase is the database the servers of one test share.
func leaseDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.ToSlash(filepath.Join(t.TempDir(), "discobox.db"))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := cluster.Migrate(db.Write); err != nil {
		t.Fatal(err)
	}
	return db.Write
}

// testMember is a server alone on a database of its own.
func testMember(t *testing.T) *cluster.Member {
	t.Helper()
	return joinTestMember(t, leaseDatabase(t), cluster.DefaultTTL)
}

func joinTestMember(t *testing.T, db *gorm.DB, ttl time.Duration) *cluster.Member {
	t.Helper()
	member, err := cluster.Join(context.Background(), db, cluster.Options{TTL: ttl})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(member.Leave)
	return member
}

// Of two servers sharing the database, one dials a pool's channel; the other,
// though it never reconciled the pool, dials it once the first lets it go (ADR
// 26-12-08-417 §3). Both dialing would have the pool's agent replace one
// channel with the other on every redial.
func TestOneOfTheServersSharingADatabaseHoldsAPoolsChannel(t *testing.T) {
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	poolPublic, poolKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, _ := serverKey.Public().(ed25519.PublicKey)
	channel, err := cpchannel.New(slog.New(slog.DiscardHandler), poolKey, serverPublic, nil)
	if err != nil {
		t.Fatal(err)
	}
	dials := make(chan struct{}, 16)
	mux := http.NewServeMux()
	mux.HandleFunc(cpchannel.Path("project-1", "pool-1"), func(w http.ResponseWriter, r *http.Request) {
		dials <- struct{}{}
		channel.ServeHTTP(w, r)
	})
	agentAPI := httptest.NewServer(mux)
	t.Cleanup(agentAPI.Close)
	socket := filepath.Join(shortTempDir(t), "cp.sock")
	var listen net.ListenConfig
	listener, err := listen.Listen(context.Background(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = channel.Serve(context.Background(), listener) }()

	pool := activePool("pool-1")
	pool.ProjectID = "project-1"
	pool.PublicKey = base64.StdEncoding.EncodeToString(poolPublic)
	db := leaseDatabase(t)
	const ttl = 600 * time.Millisecond
	sinkA := recordingSink{pushed: make(chan string, 4)}
	sinkB := recordingSink{pushed: make(chan string, 4)}
	memberA := joinTestMember(t, db, ttl)
	a := New(channelRuntime{url: agentAPI.URL}, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: pool, issuerKey: serverKey}, sinkA, memberA, nil)
	managerB := &fakePoolManager{issuerKey: serverKey}
	b := New(channelRuntime{url: agentAPI.URL}, sandbox.ProviderDefinition{Name: "test"}, managerB, sinkB, joinTestMember(t, db, ttl), nil)
	t.Cleanup(func() { _ = b.Close() })
	// b starts before the pool is made, and never reconciles it: its
	// provider's watch alone, finding the pool on a later listing, has it
	// compete for the channel, so it takes over when a goes.
	if err := b.Initialize(context.Background(), &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1"}); err != nil {
		t.Fatal(err)
	}

	a.holdChannel(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case <-dials:
	case <-ctx.Done():
		t.Fatal("no server dialed the pool's channel")
	}
	// The pool reaches b's listing only once a holds its channel: listed
	// sooner, b's watch can win the lease a was about to take.
	managerB.mu.Lock()
	managerB.pool = pool
	managerB.mu.Unlock()
	// Longer than b's redial and than the lease: a second holder would have
	// dialed by now.
	select {
	case <-dials:
		t.Fatal("a second server dialed a pool whose channel another holds")
	case <-time.After(3 * ttl):
	}
	if err := pingSocket(ctx, socket); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-sinkA.pushed:
		if got != "pool-1 /ping" {
			t.Fatalf("the holder's hub got %q, want pool-1's stream", got)
		}
	case got := <-sinkB.pushed:
		t.Fatalf("the waiting server's hub got %q while the other held the channel", got)
	case <-ctx.Done():
		t.Fatal("the pool's stream never reached the holder's hub")
	}

	// The holder stops (a server shutting down): its lease is let go by
	// the time Close returns, the other takes the channel, and the pool's
	// streams reach it.
	_ = a.Close()
	var holders []string
	if err := db.Table("server_leases").Where("name = ?", "pool-channel/pool-1").Pluck("member", &holders).Error; err != nil {
		t.Fatal(err)
	}
	if len(holders) == 1 && holders[0] == memberA.ID() {
		t.Fatal("a closed server still held the pool's channel lease")
	}
	select {
	case <-dials:
	case <-ctx.Done():
		t.Fatal("the other server never dialed the channel the first let go of")
	}
	for {
		if err := pingSocket(ctx, socket); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-sinkB.pushed:
			if got != "pool-1 /ping" {
				t.Fatalf("the new holder's hub got %q, want pool-1's stream", got)
			}
			return
		case <-sinkA.pushed:
			// The pool sent this one on the old channel before the new one
			// replaced it.
		case <-ctx.Done():
			t.Fatal("the pool's streams never reached the new holder")
		}
	}
}

// A server waiting for a pool's channel stops waiting once another server
// removed the pool: only the server that removed it is told.
func TestAServerWaitingForAChannelForgetsAPoolAnotherRemoved(t *testing.T) {
	db := leaseDatabase(t)
	const ttl = 300 * time.Millisecond
	holder := joinTestMember(t, db, ttl)
	if _, held, err := holder.TryAcquire(context.Background(), "pool-channel/pool-1"); err != nil || !held {
		t.Fatalf("acquire: held %v, %v", held, err)
	}
	pool := activePool("pool-1")
	manager := &fakePoolManager{pool: pool}
	p := New(channelRuntime{url: "http://127.0.0.1:1"}, sandbox.ProviderDefinition{Name: "test"}, manager, recordingSink{pushed: make(chan string, 4)}, joinTestMember(t, db, ttl), nil)
	t.Cleanup(func() { _ = p.Close() })
	p.holdChannel(pool)
	held := func() bool {
		p.channels.mu.Lock()
		defer p.channels.mu.Unlock()
		_, ok := p.channels.held["pool-1"]
		return ok
	}
	if !held() {
		t.Fatal("the pool's channel was never held")
	}
	manager.mu.Lock()
	manager.pool = nil
	manager.mu.Unlock()
	deadline := time.Now().Add(5 * time.Second)
	for held() {
		if time.Now().After(deadline) {
			t.Fatal("a server kept waiting for the channel of a pool that is gone")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A server whose pool-channel lease is taken from it (it could not renew in
// time, and another server took it over) closes its channel: the new holder
// dials its own, and the pool's agent keeps only the newest.
func TestAServerThatLosesAChannelsLeaseClosesTheChannel(t *testing.T) {
	agent := newChannelAgent(t)
	pool, open := agent.pool, agent.open
	db := leaseDatabase(t)
	p := New(channelRuntime{url: agent.url}, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: pool, issuerKey: agent.serverKey}, recordingSink{pushed: make(chan string, 4)}, joinTestMember(t, db, 600*time.Millisecond), nil)
	t.Cleanup(func() { _ = p.Close() })
	p.holdChannel(pool)
	waitUntil(t, "the server never opened the pool's channel", func() bool { return open.open.Load() == 1 })

	// Another server holds the lease now.
	if err := db.Exec("UPDATE server_leases SET member = ?, holder = ?, expires_at = ? WHERE name = ?",
		"other", "other/hold", time.Now().UTC().Add(time.Hour), "pool-channel/pool-1").Error; err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "a server kept the channel of a pool whose lease another server took", func() bool { return open.open.Load() == 0 })
}

// channelAgent is pool-1's agent, serving its control-plane channel to a
// server holding serverKey, and counting the channels open to it.
type channelAgent struct {
	url       string
	open      *countingListener
	pool      *model.Pool
	serverKey ed25519.PrivateKey
}

func newChannelAgent(t *testing.T) channelAgent {
	t.Helper()
	_, serverKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	poolPublic, poolKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serverPublic, _ := serverKey.Public().(ed25519.PublicKey)
	channel, err := cpchannel.New(slog.New(slog.DiscardHandler), poolKey, serverPublic, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle(cpchannel.Path("project-1", "pool-1"), channel)
	// The channel outlives its request (a WebSocket), so what is open is
	// counted by its connection, not its handler.
	agentAPI := httptest.NewUnstartedServer(mux)
	open := &countingListener{Listener: agentAPI.Listener}
	agentAPI.Listener = open
	agentAPI.Start()
	t.Cleanup(agentAPI.Close)
	var listen net.ListenConfig
	listener, err := listen.Listen(context.Background(), "unix", filepath.Join(shortTempDir(t), "cp.sock"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = channel.Serve(context.Background(), listener) }()
	pool := activePool("pool-1")
	pool.PublicKey = base64.StdEncoding.EncodeToString(poolPublic)
	return channelAgent{url: agentAPI.URL, open: open, pool: pool, serverKey: serverKey}
}

// countingListener counts the connections accepted through it that are still
// open.
type countingListener struct {
	net.Listener
	open atomic.Int32
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.open.Add(1)
	return &countedConn{Conn: conn, l: l}, nil
}

type countedConn struct {
	net.Conn
	l    *countingListener
	once sync.Once
}

func (c *countedConn) Close() error {
	c.once.Do(func() { c.l.open.Add(-1) })
	return c.Conn.Close()
}

// A pool being removed is not taken over: the server whose reconcile removes
// it lets its channel lease go, and a server waiting for that lease stops
// waiting rather than take it and redial a pool mid-teardown.
func TestAServerWaitingForAChannelDoesNotTakeOneWhosePoolIsBeingRemoved(t *testing.T) {
	db := leaseDatabase(t)
	const ttl = 300 * time.Millisecond
	holder := joinTestMember(t, db, ttl)
	lease, held, err := holder.TryAcquire(context.Background(), "pool-channel/pool-1")
	if err != nil || !held {
		t.Fatalf("acquire: held %v, %v", held, err)
	}
	pool := activePool("pool-1")
	manager := &fakePoolManager{pool: pool}
	waiter := joinTestMember(t, db, ttl)
	p := New(channelRuntime{url: "http://127.0.0.1:1"}, sandbox.ProviderDefinition{Name: "test"}, manager, recordingSink{pushed: make(chan string, 4)}, waiter, nil)
	t.Cleanup(func() { _ = p.Close() })
	p.holdChannel(pool)
	waiting := func() bool {
		p.channels.mu.Lock()
		defer p.channels.mu.Unlock()
		_, ok := p.channels.held["pool-1"]
		return ok
	}

	// The pool is deleted, and the holder's reconcile removes it: it lets
	// the channel's lease go as its RemovePool does.
	manager.mu.Lock()
	manager.pool.DesiredState = model.DesiredStateDeleted
	manager.mu.Unlock()
	lease.Release()

	deadline := time.Now().Add(5 * time.Second)
	for waiting() {
		var members []string
		if err := db.Table("server_leases").Where("name = ?", "pool-channel/pool-1").Pluck("member", &members).Error; err != nil {
			t.Fatal(err)
		}
		if len(members) == 1 && members[0] == waiter.ID() {
			t.Fatal("a server took the channel of a pool being removed")
		}
		if time.Now().After(deadline) {
			t.Fatal("a server kept waiting for the channel of a pool being removed")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A server stopping on purpose stops serving before its services drain, and
// from then on a channel it keeps drops every stream its pool opens. Its
// channels close and their leases go as it drains, before the provider is
// closed, so another server takes them at once rather than once this one's
// services have stopped (ADR 26-12-08-417 §7).
func TestADrainingServerHandsItsChannelsOverBeforeItsServicesStop(t *testing.T) {
	agent := newChannelAgent(t)
	db := leaseDatabase(t)
	// A TTL far longer than the test: only a release lets another server in.
	member := joinTestMember(t, db, time.Hour)
	p := New(channelRuntime{url: agent.url}, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: agent.pool, issuerKey: agent.serverKey}, recordingSink{pushed: make(chan string, 4)}, member, nil)
	t.Cleanup(func() { _ = p.Close() })
	p.holdChannel(agent.pool)
	waitUntil(t, "the server never opened the pool's channel", func() bool { return agent.open.open.Load() == 1 })

	member.Drain()
	waitUntil(t, "a draining server kept its pool's channel", func() bool { return agent.open.open.Load() == 0 })
	other := joinTestMember(t, db, time.Hour)
	waitUntil(t, "a draining server kept its pool's channel lease", func() bool {
		lease, held, err := other.TryAcquire(context.Background(), channelLeasePrefix+"pool-1")
		if held {
			lease.Release()
		}
		return held && err == nil
	})
	if _, _, err := member.TryAcquire(context.Background(), channelLeasePrefix+"pool-1"); !errors.Is(err, cluster.ErrDraining) {
		t.Fatalf("a draining server asked for a lease: %v, want ErrDraining", err)
	}
}
