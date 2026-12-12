package cli

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// relistEvery is how often a followed server is listed whole anyway: what
// no event carries — a box's title, diff stat, ports, upgrade — is at most
// this old on a box out of focus (ADR 26-12-03-793 §2).
const relistEvery = 60 * time.Second

// relistMarks is how many boxes an event may mark before one listing is
// cheaper than reading each (§2). A pool coming back up marks every box on
// it at once.
const relistMarks = 16

// followRetryLongest bounds the wait before a dropped stream is dialed again
// (§4). The first wait is the server's own `retry:`, as `discobox events`
// takes it, and each failure in a row doubles it up to this. The window lists
// every beat meanwhile, so the wait costs only what polling costs.
const followRetryLongest = time.Minute

// sandboxFollow is one server's copy of its project's sandboxes, as the API
// serves them, kept current by that server's event stream
// (ADR 26-12-03-793). The stream says which box moved; a read of the box says
// what it is now, so every row is the row a listing would draw.
//
// While the stream is not open and caught up, the copy is listed whole on
// every read, which is the polling the window did before there was a
// stream: nothing on screen is ever kept by a stream that is not there.
type sandboxFollow struct {
	// ctx is the window's life: the stream ends with it.
	ctx       context.Context
	app       *App
	projectID string
	// notify wakes the window (tui.DataSource.ListingChanged).
	notify func()

	mu      sync.Mutex
	started bool
	// following is a stream open and caught up, whose events are every
	// change from here on.
	following bool
	// relist is a whole listing owed: the stream caught up from a start or a
	// reset, and what it replayed is not read box by box.
	relist   bool
	listedAt time.Time
	boxes    map[string]apimodel.Sandbox
	// marked is the boxes an event named since they were last read.
	marked map[string]bool
	// harness is each box's last harness-change answer, kept for as long as
	// its candidate is the same (§5).
	harness map[string]harnessAnswer
	// plans is each login's plan windows as last read, by secret ID: from a
	// whole listing, or from a followed beat's read of a row's login.
	plans map[string]tui.SecretPlan
}

// harnessAnswer is whether a box's harness change was worth offering, when
// its candidate was candidate.
type harnessAnswer struct {
	candidate string
	pending   bool
}

func newSandboxFollow(ctx context.Context, app *App, projectID string, notify func()) *sandboxFollow {
	return &sandboxFollow{ctx: ctx, app: app, projectID: projectID, notify: notify}
}

// read is what one listing must ask the server: everything, or the boxes
// named. Starting the stream is the first listing's, so a window that never
// lists never dials it.
func (f *sandboxFollow) read(now time.Time, focus string) (whole bool, boxes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.started {
		f.started = true
		go f.run()
	}
	if !f.following || f.relist || f.listedAt.IsZero() || now.Sub(f.listedAt) >= relistEvery || len(f.marked) > relistMarks {
		// Marks made from here on arrive after the listing is asked for, and
		// are read on the next one.
		f.relist, f.marked = false, nil
		return true, nil
	}
	if focus != "" {
		f.mark(focus)
	}
	boxes = slices.Sorted(maps.Keys(f.marked))
	f.marked = nil
	return false, boxes
}

// failed puts back what a read that failed was to answer, so the next one
// asks again.
func (f *sandboxFollow) failed(whole bool, boxes []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if whole {
		f.relist = true
		return
	}
	for _, id := range boxes {
		f.mark(id)
	}
}

// listed replaces the copy with a whole listing asked for at at.
func (f *sandboxFollow) listed(sandboxes []apimodel.Sandbox, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boxes = make(map[string]apimodel.Sandbox, len(sandboxes))
	for _, sb := range sandboxes {
		f.boxes[sb.ID] = sb
	}
	f.listedAt = at
}

// got replaces one box in the copy; a box the server no longer has drops.
func (f *sandboxFollow) got(id string, sb *apimodel.Sandbox) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if sb == nil {
		delete(f.boxes, id)
		return
	}
	if f.boxes == nil {
		f.boxes = map[string]apimodel.Sandbox{}
	}
	f.boxes[id] = *sb
}

// sandboxes is the copy, in no order.
func (f *sandboxFollow) sandboxes() []apimodel.Sandbox {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Values(f.boxes))
}

// harnessAnswerFor is a box's kept harness answer, when its candidate is
// still the one it answered for.
func (f *sandboxFollow) harnessAnswerFor(id, candidate string) (bool, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer, ok := f.harness[id]
	if !ok || answer.candidate != candidate {
		return false, false
	}
	return answer.pending, true
}

// keepHarness records the answers just read, and forgets the boxes the copy
// no longer holds.
func (f *sandboxFollow) keepHarness(answers map[string]harnessAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.harness == nil {
		f.harness = map[string]harnessAnswer{}
	}
	maps.Copy(f.harness, answers)
	maps.DeleteFunc(f.harness, func(id string, _ harnessAnswer) bool {
		_, ok := f.boxes[id]
		return !ok
	})
}

// keepPlans replaces the kept plans with a whole listing's.
func (f *sandboxFollow) keepPlans(plans map[string]tui.SecretPlan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans = maps.Clone(plans)
}

// keepLoginPlans records the logins a followed beat read, and returns every
// login's kept plan. A read that failed (nil) keeps what was kept; a login
// read with no windows, or gone, drops it.
func (f *sandboxFollow) keepLoginPlans(read map[string]*tui.SecretPlan) map[string]tui.SecretPlan {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.plans == nil {
		f.plans = map[string]tui.SecretPlan{}
	}
	for id, plan := range read {
		switch {
		case plan == nil:
		case len(plan.Windows) == 0:
			delete(f.plans, id)
		default:
			f.plans[id] = *plan
		}
	}
	return maps.Clone(f.plans)
}

// touch marks a box the window itself just changed (apiDataSource.changedBox).
func (f *sandboxFollow) touch(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mark(id)
}

// mark records that a box moved. The caller holds mu.
func (f *sandboxFollow) mark(id string) {
	if f.marked == nil {
		f.marked = map[string]bool{}
	}
	f.marked[id] = true
}

// run follows the stream for the window's life, resuming from the last event
// it had when the stream drops (ADR 26-10-29-316 §4). A server that refuses
// the stream has none to follow, and is listed on every beat.
func (f *sandboxFollow) run() {
	cursor := ""
	first := defaultEventsRetry
	retry := first
	for {
		resumed := cursor != ""
		_, err := f.app.readSandboxEvents(f.ctx, f.projectID, cursor, func(field, value string) {
			if field == "retry" {
				if ms, err := strconv.Atoi(value); err == nil && ms > 0 {
					first = time.Duration(ms) * time.Millisecond
				}
			}
		}, func() {
			if resumed {
				f.resume()
			}
		}, func(event sandboxEvent) error {
			if event.ID != "" {
				cursor = event.ID
			}
			if f.event(event) {
				// A stream that got as far as following has worked; one
				// that opens and drops at once has not, and keeps backing
				// off.
				retry = first
			}
			return nil
		})
		f.drop()
		if f.ctx.Err() != nil {
			return
		}
		var refused *sandboxEventsRefused
		if errors.As(err, &refused) {
			return
		}
		select {
		case <-f.ctx.Done():
			return
		case <-time.After(retry):
		}
		retry = min(2*max(retry, first), followRetryLongest)
	}
}

// resume is a stream reopened from its cursor: it replays every event since,
// so from here each one is a change again. The window listed whole while it
// was down.
func (f *sandboxFollow) resume() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.following = true
}

// drop is the stream gone: until it is back, every read is a whole listing.
func (f *sandboxFollow) drop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.following = false
}

// event takes one event off the stream, and reports whether the stream is
// following after it.
//
// A start or a reset replays every box's current state, ended by an event
// with only an ID: what is replayed is read as one listing when it ends, not
// box by box. After that, each event marks its box.
//
// A deleted box is dropped from the copy at once, and marked too: a read
// already in flight — a whole listing, or the box's own read — was answered
// before the delete and puts it back when it lands, and the mark is what
// reads it again, to the server's 404. An event never takes a mark away.
func (f *sandboxFollow) event(event sandboxEvent) bool {
	f.mu.Lock()
	switch {
	case event.Event == sandboxEventReset:
		f.following = false
		f.mu.Unlock()
		return false
	case event.Event == "":
		if f.following {
			f.mu.Unlock()
			return true
		}
		f.following, f.relist = true, true
	case !f.following || event.Data.SandboxID == "":
		following := f.following
		f.mu.Unlock()
		return following
	case event.Event == "sandbox.deleted":
		delete(f.boxes, event.Data.SandboxID)
		f.mark(event.Data.SandboxID)
	default:
		f.mark(event.Data.SandboxID)
	}
	f.mu.Unlock()
	f.notify()
	return true
}
