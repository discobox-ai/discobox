package audit

import (
	"context"
	"fmt"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"gorm.io/gorm"
)

// DefaultClientBytes is the most one client's rows may hold of the database
// when a pool sets no other bound (ADR 26-12-21-741 §1).
const DefaultClientBytes = 2 << 30

// rowKind is what a client's rows are counted by. Each kind but rowSent has a
// share of the client's bound (ledger.share).
type rowKind int

const (
	// rowSent is a request, a SOCKS connect or an SSH operation that was
	// admitted (Admission).
	rowSent rowKind = iota
	// rowRefused is one refused before it was admitted.
	rowRefused
	// rowDNS is a DNS lookup.
	rowDNS
	// rowWebSocket is a model response a WebSocket connection carried.
	rowWebSocket
	rowKinds
)

// countedTable is a table whose rows are charged to their client.
type countedTable int

const (
	httpTable countedTable = iota
	socksTable
	dnsTable
	webSocketTable
	countedTables
)

// countedModels is each counted table's name and model, and the kind of its
// rows: for the HTTP and SOCKS tables, of a row that was not admitted.
var countedModels = [countedTables]struct {
	name     string
	model    any
	kind     rowKind
	admitted bool
}{
	httpTable:      {name: "http_exchanges", model: &HTTPExchange{}, kind: rowRefused, admitted: true},
	socksTable:     {name: "socks_connects", model: &SOCKSConnect{}, kind: rowRefused, admitted: true},
	dnsTable:       {name: "dns_queries", model: &DNSQuery{}, kind: rowDNS},
	webSocketTable: {name: "web_socket_responses", model: &WebSocketResponse{}, kind: rowWebSocket},
}

func (t countedTable) kindOf(admitted bool) rowKind {
	if admitted && countedModels[t].admitted {
		return rowSent
	}
	return countedModels[t].kind
}

// admittedColumn is the expression that reads whether a row was admitted. The
// column is missing from the tables whose rows have one kind.
func (t countedTable) admittedColumn() string {
	if countedModels[t].admitted {
		return "admitted"
	}
	return "0"
}

// ledger is what each client's rows hold of the database, and what is reserved
// for rows still to be written (ADR 26-12-21-741). A request is admitted from
// it in memory and never waits on SQLite.
//
// What the rows hold is the sum of their charges. Every transaction that adds,
// changes or deletes counted rows runs through Recorder.settle, which applies
// the change here once it has committed.
type ledger struct {
	mu sync.Mutex
	// bound is the most one client's rows may hold, zero for no bound.
	bound    int64
	accounts map[string]*account

	// settling is held through each transaction that changes counted rows and
	// the change it makes here, so the two are seen in one order. The request
	// path never takes it. It guards tables.
	settling sync.Mutex
	tables   [countedTables]tableCount
}

// account is one client's bytes, by kind.
type account struct {
	// held is the charges of the client's committed rows.
	held [rowKinds]int64
	// reserved is the room taken for rows not yet committed.
	reserved [rowKinds]int64
	// noticed is the notices written since the last sweep (noticeKind).
	noticed [noticeKinds]bool
}

func (a *account) total() int64 {
	var total int64
	for kind := range rowKinds {
		total += a.held[kind] + a.reserved[kind]
	}
	return total
}

// tableCount is which rows of a table the ledger has counted: those up to
// loaded, which loadLedger moves up to opened, and those after opened up to
// cursor. A row ID is never used twice, so a row another proxy commits during a
// handover is always past the cursor (settlement.catchUp).
type tableCount struct {
	loaded, opened, cursor int64
	tail                   leafTail
}

func (t tableCount) counted(id int64) bool {
	return id <= t.loaded || (id > t.opened && id <= t.cursor)
}

// share is the most of the bound a kind's rows may hold. The rest, at least
// three eighths, is only for admitted exchanges.
func (l *ledger) share(kind rowKind) int64 {
	switch kind {
	case rowRefused:
		return l.bound/4 - l.noticeRoom()
	case rowDNS:
		return l.bound / 4
	case rowWebSocket:
		return l.bound / 8
	default:
		return l.bound
	}
}

// noticeRoom is the part of the bound kept free for notices (Recorder.notice).
func (l *ledger) noticeRoom() int64 { return l.bound / 256 }

// account is clientID's account. The caller holds mu.
func (l *ledger) account(clientID string) *account {
	if l.accounts == nil {
		l.accounts = map[string]*account{}
	}
	a, ok := l.accounts[clientID]
	if !ok {
		a = &account{}
		l.accounts[clientID] = a
	}
	return a
}

// reserve takes n bytes of the client's bound for rows of kind, and reports
// whether they fit the bound and the kind's share.
func (l *ledger) reserve(clientID string, kind rowKind, n int64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := l.account(clientID)
	if l.bound > 0 && (a.total()+n > l.bound-l.noticeRoom() || a.held[kind]+a.reserved[kind]+n > l.share(kind)) {
		return false
	}
	a.reserved[kind] += n
	return true
}

// force takes n bytes whether or not they fit: for a row of traffic that has
// gone out, which is never dropped for the bound.
func (l *ledger) force(clientID string, kind rowKind, n int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.account(clientID).reserved[kind] += n
}

// release gives back n reserved bytes.
func (l *ledger) release(clientID string, kind rowKind, n int64) {
	if n == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.account(clientID).reserved[kind] -= n
}

// forget drops the account of a client that has no rows and nothing reserved:
// one that was purged.
func (l *ledger) forget(clientID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a, ok := l.accounts[clientID]; ok && a.held == [rowKinds]int64{} && a.reserved == [rowKinds]int64{} {
		delete(l.accounts, clientID)
	}
}

// clearNotices lets each client's notices be written again.
func (l *ledger) clearNotices() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, a := range l.accounts {
		a.noticed = [noticeKinds]bool{}
	}
}

// Admission is the room reserved for every row an exchange can write, taken
// before its traffic goes out (ADR 26-12-21-741 §2). Each event of the exchange
// carries it, and its row takes its room from it. Release gives back what is
// left once the exchange has ended. A nil Admission holds nothing.
type Admission struct {
	ledger   *ledger
	clientID string
	kind     rowKind
	// left is guarded by the ledger's mu.
	left int64
}

// take moves n bytes from the admission to a row. A row larger than what is
// left takes the difference from the bound without a check, because the traffic
// it records has gone out.
func (a *Admission) take(n int64) {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	from := min(n, a.left)
	a.left -= from
	a.ledger.account(a.clientID).reserved[a.kind] += n - from
}

// Release gives back the room no row of the exchange took. It may be called
// more than once.
func (a *Admission) Release() {
	if a == nil {
		return
	}
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	a.ledger.account(a.clientID).reserved[a.kind] -= a.left
	a.left = 0
}

// settlement is the change one transaction makes to the ledger.
type settlement struct {
	tables [countedTables]tableCount
	held   map[string]*[rowKinds]int64
	// rows is the queued rows the transaction wrote, whose reservations their
	// charges replace.
	rows []*auditRow
	// taken is what the transaction itself reserved (reserve). It is given
	// back whether or not the transaction commits: a committed row's charge
	// replaces it.
	taken []reservation
}

type reservation struct {
	clientID string
	kind     rowKind
	bytes    int64
}

func (s *settlement) add(clientID string, kind rowKind, n int64) {
	held, ok := s.held[clientID]
	if !ok {
		held = &[rowKinds]int64{}
		s.held[clientID] = held
	}
	held[kind] += n
}

// catchUp counts the rows committed since the last settled transaction, which
// another proxy wrote during a handover. The transaction holds the write lock,
// so no row can come between these and its own. It runs in every transaction, so
// a table with no such rows costs one seek.
func (s *settlement) catchUp(tx *gorm.DB) error {
	for table := range countedTables {
		last, err := lastRow(tx, table)
		if err != nil {
			return err
		}
		if last <= s.tables[table].cursor {
			continue
		}
		if err := s.count(tx, table, s.tables[table].cursor, last); err != nil {
			return err
		}
		s.tables[table].cursor = last
	}
	return nil
}

// lastRow is the highest row ID in table, zero when it is empty.
func lastRow(db *gorm.DB, table countedTable) (int64, error) {
	var last *int64
	if err := db.Table(countedModels[table].name).Select("MAX(id)").Scan(&last).Error; err != nil {
		return 0, fmt.Errorf("read the last row of %s: %w", countedModels[table].name, err)
	}
	if last == nil {
		return 0, nil
	}
	return *last, nil
}

// chargeSum is the charges of one client's rows of one kind.
type chargeSum struct {
	ClientID string
	Admitted bool
	Charge   int64
}

// chargeSums sums the charges of table's rows after the ID after, up to upTo.
// The range is closed at both ends because SQLite otherwise scans a whole client
// index for the grouping, under the write lock.
func chargeSums(db *gorm.DB, table countedTable, after, upTo int64) *gorm.DB {
	return db.Table(countedModels[table].name).
		Select("client_id, "+table.admittedColumn()+" AS admitted, SUM(charge) AS charge").
		Where("id > ? AND id <= ?", after, upTo).
		Group("1, 2")
}

// count adds the charges of table's rows after the ID after, up to upTo.
func (s *settlement) count(db *gorm.DB, table countedTable, after, upTo int64) error {
	var sums []chargeSum
	if err := chargeSums(db, table, after, upTo).Scan(&sums).Error; err != nil {
		return fmt.Errorf("count the charges of %s: %w", countedModels[table].name, err)
	}
	for _, sum := range sums {
		s.add(sum.ClientID, table.kindOf(sum.Admitted), sum.Charge)
	}
	return nil
}

// settle runs change in one transaction on the write handle and, once it has
// committed, applies what it did to the counted rows to the ledger.
func (r *Recorder) settle(ctx context.Context, change func(tx *gorm.DB, s *settlement) error) error {
	r.ledger.settling.Lock()
	defer r.ledger.settling.Unlock()
	s := &settlement{tables: r.ledger.tables, held: map[string]*[rowKinds]int64{}}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.catchUp(tx); err != nil {
			return err
		}
		return change(tx, s)
	})
	r.ledger.apply(s, err == nil)
	return err
}

func (l *ledger) apply(s *settlement, committed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, t := range s.taken {
		l.account(t.clientID).reserved[t.kind] -= t.bytes
	}
	if !committed {
		return
	}
	l.tables = s.tables
	for _, row := range s.rows {
		l.account(row.clientID).reserved[row.kind] -= row.reserved
		row.reserved = 0
	}
	for clientID, held := range s.held {
		a := l.account(clientID)
		for kind, n := range held {
			a.held[kind] += n
		}
	}
}

// charge places a new row on its table's last page and returns what it adds to
// the file. A row the usage extractor will rewrite is charged its ceiling.
func (s *settlement) charge(table countedTable, f footprint, rewritten bool) int64 {
	charge := s.tables[table].tail.place(f)
	if rewritten {
		return f.ceiling()
	}
	return charge
}

// loadChunk is how many row IDs loadLedger counts at a time. The writer waits
// for a chunk, so it is a few milliseconds of reading.
const loadChunk = 500

// openLedger notes where each counted table ends, before anything is written.
func (r *Recorder) openLedger(ctx context.Context) error {
	for table := range countedTables {
		last, err := lastRow(r.db.WithContext(ctx), table)
		if err != nil {
			return err
		}
		r.ledger.tables[table].opened, r.ledger.tables[table].cursor = last, last
	}
	return nil
}

// recount starts the totals again from the rows, once another proxy has stopped
// writing them. catchUp sees the rows that proxy added, but not those it deleted
// or the charges its usage extractor changed. What is reserved stays. As after a
// start, requests are admitted against what has been counted so far.
func (r *Recorder) recount() {
	r.ledger.settling.Lock()
	r.ledger.mu.Lock()
	for _, a := range r.ledger.accounts {
		a.held = [rowKinds]int64{}
	}
	for table := range countedTables {
		count := &r.ledger.tables[table]
		count.loaded, count.opened = 0, count.cursor
	}
	r.ledger.mu.Unlock()
	r.ledger.settling.Unlock()
	r.wg.Add(1)
	go r.loadLedger(r.closing)
}

// loadLedger counts the rows that were there when the recorder opened, or when
// a handover ended (recount). It runs
// beside the proxy, on the read handle and in chunks, because reading the whole
// table can take minutes on a slow disk. Until a client's rows are counted, its
// requests are admitted against what has been counted so far: their rows are
// written and charged as ever, so the client can pass its bound only by what it
// sends in that time.
func (r *Recorder) loadLedger(ctx context.Context) {
	defer r.wg.Done()
	for table := range countedTables {
		for ctx.Err() == nil {
			done, err := r.loadCharges(ctx, table)
			if done {
				break
			}
			if err != nil {
				_, span := tracer().Start(ctx, "proxy.audit.ledger.load")
				span.SetAttributes(attribute.String("proxy.audit.table", countedModels[table].name))
				recordError(span, err)
				span.End()
				select {
				case <-ctx.Done():
				case <-time.After(time.Second):
				}
			}
		}
	}
}

// loadCharges counts the next chunk of table's rows, and reports whether all of
// them are counted.
func (r *Recorder) loadCharges(ctx context.Context, table countedTable) (bool, error) {
	r.ledger.settling.Lock()
	defer r.ledger.settling.Unlock()
	count := r.ledger.tables[table]
	if count.loaded >= count.opened {
		return true, nil
	}
	db := r.pools.Read.WithContext(ctx)
	// The IDs below the first row left were deleted.
	var first *int64
	if err := db.Table(countedModels[table].name).Select("MIN(id)").Where("id > ?", count.loaded).Scan(&first).Error; err != nil {
		return false, err
	}
	s := &settlement{tables: r.ledger.tables, held: map[string]*[rowKinds]int64{}}
	if first == nil || *first > count.opened {
		s.tables[table].loaded = count.opened
	} else {
		upTo := min(*first+loadChunk-1, count.opened)
		if err := s.count(db, table, count.loaded, upTo); err != nil {
			return false, err
		}
		s.tables[table].loaded = upTo
	}
	r.ledger.apply(s, true)
	return s.tables[table].loaded >= count.opened, nil
}

// ClientBytes is what a client's rows hold of the database, by kind.
type ClientBytes struct {
	// Sent is requests, SOCKS connects and SSH operations that were admitted, and Refused
	// those refused before that.
	Sent    int64 `json:"sent"`
	Refused int64 `json:"refused"`
	// DNS is lookups, and WebSocketResponses the model responses WebSocket
	// connections carried.
	DNS                int64 `json:"dns"`
	WebSocketResponses int64 `json:"webSocketResponses"`
}

// Total is the bytes of every kind.
func (b ClientBytes) Total() int64 { return b.Sent + b.Refused + b.DNS + b.WebSocketResponses }

// BoundStatus is where a client stands against the bound on its rows, or the
// whole pool's bytes and refusals against each client's bound.
type BoundStatus struct {
	// RefusedRequests is requests, SOCKS connects and SSH operations refused because their
	// rows would not fit, and RefusedLookups DNS lookups refused so. Neither
	// is in Drops, which counts rows.
	RefusedRequests uint64      `json:"refusedRequests"`
	RefusedLookups  uint64      `json:"refusedLookups"`
	Bytes           ClientBytes `json:"bytes"`
	// MaxBytes is the most one client's rows may hold, zero for no bound.
	MaxBytes int64 `json:"maxBytes"`
}

// Bound returns clientID's standing, or the pool's when clientID is empty.
func (r *Recorder) Bound(clientID string) BoundStatus {
	if r == nil || !r.enabled {
		return BoundStatus{}
	}
	var status BoundStatus
	if clientID == "" {
		status.RefusedRequests, status.RefusedLookups = r.refusedRequests.Load(), r.refusedLookups.Load()
	} else {
		r.clientsMu.Lock()
		client := r.clients[clientID]
		r.clientsMu.Unlock()
		if client != nil {
			status.RefusedRequests, status.RefusedLookups = client.refusedRequests.Load(), client.refusedLookups.Load()
		}
	}
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	status.MaxBytes = r.ledger.bound
	var held [rowKinds]int64
	for id, a := range r.ledger.accounts {
		if clientID != "" && id != clientID {
			continue
		}
		for kind := range rowKinds {
			held[kind] += a.held[kind]
		}
	}
	status.Bytes = ClientBytes{Sent: held[rowSent], Refused: held[rowRefused], DNS: held[rowDNS], WebSocketResponses: held[rowWebSocket]}
	return status
}

// ConfigureBound sets the most one client's rows may hold of the database, zero
// for no bound. Set before the proxy serves.
func (r *Recorder) ConfigureBound(bytes int64) {
	if r == nil || !r.enabled {
		return
	}
	r.ledger.mu.Lock()
	defer r.ledger.mu.Unlock()
	r.ledger.bound = bytes
}
