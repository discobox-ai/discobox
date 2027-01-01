// Package cluster is what lets two or three servers share one database: each
// server process is a member, known to the others by a lease it keeps renewed,
// and a duty only one server may do at a time (a pool's control-plane channel,
// an OAuth secret's refresh) is a named lease one member holds. See DESIGN.md.
package cluster

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
)

// DefaultTTL is how long a lease outlives its holder's last renewal. A lease
// is renewed every third of it, so a holder that dies is replaced within
// DefaultTTL. Each renewal is given a sixth of it (2.5s), so one that hangs
// on a dead connection fails and the next goes out on another; a renewal
// that fails is tried again every fifteenth of it (1s), so a database that
// is out for a few seconds costs no lease. A holder that has renewed nothing
// for two thirds of it gives the lease up, a third of it before it expires;
// on a database no other server shares, it never does.
const DefaultTTL = 15 * time.Second

// acquirePoll is how often Acquire asks again for a lease another member
// holds. Short, for a duty a request waits on (a secret's renewal); a duty
// nothing waits on polls TryAcquire at its own pace.
const acquirePoll = 500 * time.Millisecond

// memberPrefix names the lease each member keeps while it runs.
const memberPrefix = "member/"

// idFile is where a server's member id is kept in its data directory.
const idFile = "server-id"

// leaseRow is one named lease: which member holds it, under which hold, until
// when.
type leaseRow struct {
	Name string `gorm:"primaryKey;size:191"`
	// Member is the holding member's id: a member that joins again after a
	// crash clears its earlier run's leases by it.
	Member string `gorm:"size:128;not null;index"`
	// Holder is the hold's own token, so a hold released late cannot delete
	// a newer hold of the same name, by the same member or another.
	Holder string `gorm:"size:191;not null"`
	// Not indexed: nothing ranges over it but the member sweep at a join,
	// and an index on it would make every renewal rewrite one.
	ExpiresAt time.Time `gorm:"not null"`
	// Level is the holder's Options.Level, written with every hold. A server
	// from before the column writes rows without it, which read as 0.
	Level     int `gorm:"not null;default:0"`
	UpdatedAt time.Time
}

func (leaseRow) TableName() string { return "server_leases" }

// Migrate creates the lease table. The database upgrade runs it, under the
// startup lock, so a member always finds it.
func Migrate(db *gorm.DB) error {
	return db.AutoMigrate(&leaseRow{})
}

// Options configure a member.
type Options struct {
	// ID is this member's identity, unique among the servers sharing the
	// database and the same across restarts of one server (DataDirID), so a
	// server that crashed and comes back is not taken for a peer. Empty
	// makes a random one, for tests.
	ID string
	// Level is what this server's build can be relied on for, recorded on
	// its leases. A rule that needs every server sharing the database to
	// apply it asks MembersBelow.
	Level int
	// SingleNode is a database no other server can share (SQLite): every
	// lease in it was held by an earlier run of this server, so Join clears
	// them rather than waiting them out.
	SingleNode bool
	// TTL overrides DefaultTTL, for tests.
	TTL time.Duration
	// Now overrides the clock, for tests.
	Now func() time.Time
}

// Member is this server process among those sharing the database.
type Member struct {
	db         *gorm.DB
	id         string
	level      int
	runID      string
	ttl        time.Duration
	now        func() time.Time
	othersLive bool
	// single is a database no other server can share: no peer can take a
	// lease there, so a hold whose renewals fail is kept, not given up.
	single bool

	// ctx is what every hold renews on: it ends at Leave.
	ctx    context.Context
	cancel context.CancelFunc
	// selfDone closes once the member's own lease is let go at Leave.
	selfDone chan struct{}
	// draining closes at Drain: the server has stopped serving, and its
	// duties hand over while its services drain.
	draining  chan struct{}
	drainOnce sync.Once
}

// DataDirID is the member id of the server whose data directory is dir: made
// on its first start and kept there. ADR 0019's lock keeps one server per data
// directory, so when a member with this id joins, any earlier holder of it is
// a run of the same server that has died.
func DataDirID(dir string) (string, error) {
	path := filepath.Join(dir, idFile)
	if b, err := os.ReadFile(path); err == nil {
		if id := strings.TrimSpace(string(b)); id != "" {
			return id, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read the server id: %w", err)
	}
	id := randomID()
	if err := fsdurable.WriteFile(path, []byte(id+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("write the server id: %w", err)
	}
	return id, nil
}

// randomID is a member identity: the hostname, so a log line names the host,
// and a random suffix, so two servers on one host differ.
func randomID() string {
	host, _ := os.Hostname()
	return host + "-" + token(4)
}

func token(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Join makes this process a member: it clears what an earlier run of the same
// member left, records whether another member was live when it joined, and
// holds its own member lease until Leave.
func Join(ctx context.Context, db *gorm.DB, opts Options) (*Member, error) {
	if db == nil {
		return nil, errors.New("cluster: a database is required")
	}
	m := &Member{db: db, id: opts.ID, level: opts.Level, ttl: opts.TTL, now: opts.Now, single: opts.SingleNode}
	if m.id == "" {
		m.id = randomID()
	}
	m.runID = m.id + "-" + token(4)
	if m.ttl <= 0 {
		m.ttl = DefaultTTL
	}
	if m.now == nil {
		m.now = time.Now
	}
	write := db.WithContext(ctx)
	stale := write.Where("member = ?", m.id)
	if opts.SingleNode {
		stale = write.Where("1 = 1")
	} else if err := m.refuseLiveTwin(ctx); err != nil {
		return nil, err
	}
	// An earlier run of this member died holding these: its duties are free
	// at once, not when they expire.
	if err := stale.Delete(&leaseRow{}).Error; err != nil {
		return nil, fmt.Errorf("clear the leases of an earlier run: %w", err)
	}
	// A member that died and never came back left its lease behind: sweep
	// those, so a lost server costs a row only until the next one joins.
	if err := write.Where("name LIKE ? AND expires_at < ?", memberPrefix+"%", m.now().UTC()).
		Delete(&leaseRow{}).Error; err != nil {
		return nil, fmt.Errorf("sweep the leases of servers that died: %w", err)
	}
	live, err := m.LiveMembers(ctx)
	if err != nil {
		return nil, err
	}
	m.othersLive = len(live) > 0
	m.draining = make(chan struct{})
	m.ctx, m.cancel = context.WithCancel(context.Background())
	self, held, err := m.TryAcquire(ctx, memberPrefix+m.id)
	if err != nil {
		m.cancel()
		return nil, err
	}
	if !held {
		m.cancel()
		return nil, fmt.Errorf("cluster: member %s joined at the same time from elsewhere", m.id)
	}
	m.selfDone = make(chan struct{})
	go m.keepSelf(self)
	return m, nil
}

// refuseLiveTwin refuses to join while another run under this id is live and
// renewing: two servers on one data directory's id, which only a copied data
// directory makes (ADR 0019's lock rules out two on one directory). A row
// still unexpired but no longer renewed is this server's own run that died:
// its leases are cleared, not waited out. Telling the two apart takes two
// renewal intervals (two thirds of a TTL), and only when the row is unexpired:
// a fast restart after a crash.
func (m *Member) refuseLiveTwin(ctx context.Context) error {
	read := func() (*leaseRow, error) {
		var rows []leaseRow
		if err := m.db.WithContext(ctx).Where("name = ? AND expires_at >= ?", memberPrefix+m.id, m.now().UTC()).
			Limit(1).Find(&rows).Error; err != nil {
			return nil, fmt.Errorf("read this server's member lease: %w", err)
		}
		if len(rows) == 0 {
			return nil, nil
		}
		return &rows[0], nil
	}
	before, err := read()
	if err != nil || before == nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * m.ttl / 3):
	}
	after, err := read()
	if err != nil || after == nil {
		return err
	}
	if after.Holder != before.Holder || !after.UpdatedAt.Equal(before.UpdatedAt) {
		return fmt.Errorf("cluster: another server is live under this server's id %s; a copied data directory must delete its %s", m.id, idFile)
	}
	return nil
}

// keepSelf holds the member's own lease until Leave, and takes it again
// whenever it is lost (the database out for longer than a hold lasts): a
// member whose lease lapsed is invisible to the servers that join after it,
// which would take it for gone and reset what it observes.
func (m *Member) keepSelf(self *Lease) {
	defer close(m.selfDone)
	for {
		select {
		case <-m.ctx.Done():
			self.Release()
			return
		case <-self.Lost():
		}
		slog.WarnContext(m.ctx, "this server's member lease lapsed; taking it again", "member", m.id)
		next, err := m.Acquire(m.ctx, memberPrefix+m.id)
		if err != nil {
			return
		}
		self = next
	}
}

// ID is this member's identity, the same across its restarts.
func (m *Member) ID() string { return m.id }

// RunID is this run's identity: ID and a suffix of its own. Work claimed by
// run (the reconcile engine's claims) names it, so a run never takes an
// earlier one's claims for its own.
func (m *Member) RunID() string { return m.runID }

// SingleNode reports whether the database is one no other server can share
// (Options.SingleNode): nothing another server does reaches this one.
func (m *Member) SingleNode() bool { return m.single }

// TTL is how long a lease outlives its holder's last renewal.
func (m *Member) TTL() time.Duration { return m.ttl }

// renewalTimeout bounds one renewal: a statement on a connection that died
// without a word (a failover, a dropped idle connection) hangs until TCP
// gives up. A sixth of the TTL lets a renewal that hung be tried again, on
// another connection, before the hold lapses.
func (m *Member) renewalTimeout() time.Duration { return max(m.ttl/6, 20*time.Millisecond) }

// OthersLiveAtJoin reports whether another server was live on the database
// when this one joined. Startup work that resets what the running servers
// observe (pool health, the upgrade watch) is done only by a server that
// starts alone.
func (m *Member) OthersLiveAtJoin() bool { return m.othersLive }

// LiveMembers lists the other members whose leases have not expired.
func (m *Member) LiveMembers(ctx context.Context) ([]string, error) {
	return m.liveMembers(m.db.WithContext(ctx))
}

// MembersBelow lists the other live members whose level is under level,
// including every one from before servers recorded a level.
func (m *Member) MembersBelow(ctx context.Context, level int) ([]string, error) {
	return m.liveMembers(m.db.WithContext(ctx).Where("level < ?", level))
}

// OlderServersLive reports whether a server whose level is under level is live
// on the database. It is MembersBelow for code that has a transaction and no
// Member, such as a store method that must use the old or the new place of a
// row. Only Postgres is shared by several servers, so on any other database
// the answer is no, without a query.
func OlderServersLive(db *gorm.DB, level int) (bool, error) {
	if db.Name() != "postgres" {
		return false, nil
	}
	var live int64
	err := db.Session(&gorm.Session{NewDB: true}).Model(&leaseRow{}).
		Where("name LIKE ? AND level < ? AND expires_at >= ?", memberPrefix+"%", level, time.Now().UTC()).
		Count(&live).Error
	if err != nil {
		return false, fmt.Errorf("look for older live servers: %w", err)
	}
	return live > 0, nil
}

func (m *Member) liveMembers(db *gorm.DB) ([]string, error) {
	var rows []leaseRow
	err := db.
		Where("name LIKE ? AND member <> ? AND expires_at >= ?", memberPrefix+"%", m.id, m.now().UTC()).
		Order("name").Find(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("list live servers: %w", err)
	}
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, strings.TrimPrefix(row.Name, memberPrefix))
	}
	return ids, nil
}

// ErrDraining is what asking for a lease answers once the member drains.
var ErrDraining = errors.New("cluster: the server is stopping")

// Drain says the server has stopped serving and is stopping: no lease is
// given to it from now on, an Acquire waiting for one returns ErrDraining,
// and a duty that cannot run without the server serving (a pool's channel,
// whose streams the server no longer takes) lets its lease go on Draining,
// so another server takes it while this one's services finish. Holds it
// keeps are renewed until they are released or the member leaves.
func (m *Member) Drain() {
	m.drainOnce.Do(func() { close(m.draining) })
}

// Draining closes at Drain.
func (m *Member) Draining() <-chan struct{} { return m.draining }

// Leave releases this member's own lease, so the others see it gone at once
// rather than at its expiry, and stops renewing every hold it has. Duties
// release their own holds first, as they stop.
func (m *Member) Leave() {
	m.cancel()
	<-m.selfDone
}

// TryAcquire takes the named lease if nobody holds it, and reports whether it
// did. ctx bounds the attempt only: a hold is renewed until it is released or
// the member leaves, and its Lost channel closes when renewal finds another
// holder, or cannot reach the database before the lease expires (Lost). Each
// hold is its own, so the same member asking twice gets the lease once. A
// lease held is found by a read, so asking for it writes nothing.
func (m *Member) TryAcquire(ctx context.Context, name string) (*Lease, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if m.ctx.Err() != nil {
		return nil, false, errors.New("cluster: the member has left")
	}
	select {
	case <-m.draining:
		return nil, false, ErrDraining
	default:
	}
	now := m.now().UTC()
	// Read first: every server asks for every pool's channel lease each poll,
	// and a write to find a lease held would lock the holder's row each
	// time. Only a lease absent or expired is written for.
	var current leaseRow
	switch err := m.db.WithContext(ctx).Select("expires_at").Where("name = ?", name).Take(&current).Error; {
	case err == nil && !current.ExpiresAt.Before(now):
		return nil, false, nil
	case err != nil && !errors.Is(err, gorm.ErrRecordNotFound):
		return nil, false, fmt.Errorf("read lease %s: %w", name, err)
	}
	holder := m.id + "/" + token(8)
	// One statement: inserted if absent, taken over if expired, untouched
	// otherwise. Two (an insert, then a guarded update) left a row that no
	// hold renews or releases when the context ended between them, and every
	// member waited out its TTL.
	res := m.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "name"}},
		DoUpdates: clause.AssignmentColumns([]string{"member", "holder", "level", "expires_at", "updated_at"}),
		Where: clause.Where{Exprs: []clause.Expression{
			clause.Lt{Column: clause.Column{Table: leaseRow{}.TableName(), Name: "expires_at"}, Value: now},
		}},
	}).Create(&leaseRow{Name: name, Member: m.id, Holder: holder, Level: m.level, ExpiresAt: now.Add(m.ttl), UpdatedAt: now})
	if res.Error != nil {
		return nil, false, fmt.Errorf("acquire lease %s: %w", name, res.Error)
	}
	if res.RowsAffected != 1 {
		return nil, false, nil
	}
	return m.hold(name, holder, now), true, nil
}

// Acquire waits until it holds the named lease, or ctx ends. Each try is
// bounded by a third of the TTL, so one on a connection that died without a
// word fails and the next goes out on another.
func (m *Member) Acquire(ctx context.Context, name string) (*Lease, error) {
	for {
		try, cancel := context.WithTimeout(ctx, m.ttl/3)
		lease, held, err := m.TryAcquire(try, name)
		cancel()
		if err != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, ErrDraining) {
			return nil, err
		}
		if held {
			return lease, nil
		}
		if err != nil {
			slog.DebugContext(ctx, "lease not acquired; asking again", "lease", name, "error", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-m.draining:
			return nil, ErrDraining
		case <-time.After(acquirePoll):
		}
	}
}

// Lease is one hold of a named lease by this member.
type Lease struct {
	m      *Member
	name   string
	holder string

	lost chan struct{}
	stop context.CancelFunc
	done chan struct{}
	once sync.Once
}

func (m *Member) hold(name, holder string, renewed time.Time) *Lease {
	renewCtx, stop := context.WithCancel(m.ctx)
	l := &Lease{m: m, name: name, holder: holder, lost: make(chan struct{}), stop: stop, done: make(chan struct{})}
	go l.renew(renewCtx, renewed)
	return l
}

// Lost closes when this member no longer holds the lease: another member
// took it, or no renewal succeeded within two thirds of the TTL, a third of
// it before another member may take it. On a database no other server
// shares (Options.SingleNode) only the first can happen: a hold there is
// kept while its renewals fail, as no peer can take it. A duty stops when it
// closes. A lease released is not lost.
func (l *Lease) Lost() <-chan struct{} { return l.lost }

// Release stops renewing the lease and gives it up, unless another holder
// has it by now. It is safe to call more than once.
func (l *Lease) Release() {
	l.once.Do(func() {
		l.stop()
		<-l.done
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := l.m.db.WithContext(ctx).Where("name = ? AND holder = ?", l.name, l.holder).Delete(&leaseRow{}).Error; err != nil {
			slog.WarnContext(ctx, "release lease; it expires on its own", "lease", l.name, "error", err)
		}
	})
}

func (l *Lease) renew(ctx context.Context, renewed time.Time) {
	defer close(l.done)
	every := max(l.m.ttl/3, 10*time.Millisecond)
	// retry is how soon a failed renewal is tried again: a blip of a second
	// or two must not cost the lease, and a renewal a whole tick later lands
	// as the hold lapses.
	retry := max(every/5, 10*time.Millisecond)
	// held is how long a hold counts as this member's after the renewal
	// that wrote its expiry began: a margin short of the TTL, so a holder
	// that cannot renew stops before another member can take the lease,
	// with the margin left over for the servers' clocks to disagree by.
	held := l.m.ttl - l.m.ttl/3
	until := time.Now().Add(held - l.m.now().Sub(renewed))
	lapse := time.NewTimer(time.Until(until))
	defer lapse.Stop()
	if l.m.single {
		// No peer can take it: a hold lapsing would only close every duty
		// on a server whose one writer is busy.
		lapse.Stop()
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-lapse.C:
			slog.WarnContext(ctx, "lease not renewed in time; giving it up before it expires", "lease", l.name)
			close(l.lost)
			return
		case <-ticker.C:
		}
		started := time.Now()
		now := l.m.now().UTC()
		// A renewal that has not answered in a statement's time has failed,
		// and is tried again on another connection; none outlasts the hold.
		deadline := started.Add(l.m.renewalTimeout())
		if !l.m.single && until.Before(deadline) {
			deadline = until
		}
		attempt, cancel := context.WithDeadline(ctx, deadline)
		res := l.m.db.WithContext(attempt).Model(&leaseRow{}).
			Where("name = ? AND holder = ?", l.name, l.holder).
			Updates(map[string]any{"expires_at": now.Add(l.m.ttl), "updated_at": now})
		cancel()
		switch {
		case res.Error != nil && ctx.Err() != nil:
			return
		case res.Error != nil:
			// Still ours until the hold lapses: the lapse timer ends it
			// then, unless a renewal tried again soon gets through.
			slog.WarnContext(ctx, "renew lease; trying again", "lease", l.name, "error", res.Error, "retry_in", retry)
			ticker.Reset(retry)
		case res.RowsAffected != 1:
			slog.WarnContext(ctx, "lease taken by another server", "lease", l.name)
			close(l.lost)
			return
		default:
			until = started.Add(held)
			if !l.m.single {
				lapse.Reset(time.Until(until))
			}
			ticker.Reset(every)
		}
	}
}
