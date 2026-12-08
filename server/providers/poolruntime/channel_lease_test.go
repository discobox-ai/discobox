package poolruntime

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pool-agent/cpchannel"
	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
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

// Of two servers sharing the database that both reconcile a pool reached over
// a channel, one dials it; the other dials it once the first lets it go (ADR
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
	channel, err := cpchannel.New(slog.New(slog.DiscardHandler), poolKey, serverPublic)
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
	a := New(channelRuntime{url: agentAPI.URL}, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: pool, issuerKey: serverKey}, sinkA, memberA)
	b := New(channelRuntime{url: agentAPI.URL}, sandbox.ProviderDefinition{Name: "test"}, &fakePoolManager{pool: pool, issuerKey: serverKey}, sinkB, joinTestMember(t, db, ttl))
	t.Cleanup(func() { _ = b.Close() })

	a.holdChannel(pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	select {
	case <-dials:
	case <-ctx.Done():
		t.Fatal("no server dialed the pool's channel")
	}
	b.holdChannel(pool)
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
	if got := <-sinkA.pushed; got != "pool-1 /ping" {
		t.Fatalf("the holder's hub got %q, want pool-1's stream", got)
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
	p := New(channelRuntime{url: "http://127.0.0.1:1"}, sandbox.ProviderDefinition{Name: "test"}, manager, recordingSink{pushed: make(chan string, 4)}, joinTestMember(t, db, ttl))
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
