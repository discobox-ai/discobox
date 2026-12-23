package gitcache

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// A fetchFlight is one fetch of a cache's remote branches, tags and HEAD into a
// scratch prefix of the cache (#2275). Every anonymous pull of the cache that
// arrives while one runs waits for it and reads that prefix, rather than
// running a fetch of its own: concurrent creates from one remote then fetch it
// once, and pay one connectivity walk of the cache's refs, not one each.
//
// An anonymous fetch is no request's own: it runs to its end, under a bound of
// its own, even once every pull that waited on it has given up. A create the
// server cut at its deadline, and the retry or repair that follows it, then
// meet one fetch that finishes, rather than each starting one that the next
// cut kills, which on a loaded pool only adds load (#2275). A fetch nobody
// reads still fills the cache and its record of the remote, so the next
// pull's fetch is only what moved since.
//
// Only anonymous pulls share. What an anonymous fetch brought is what the
// remote serves anyone, so a pull that reads it pins only what its remote
// supplied to an anonymous request while that pull waited (ADR 26-10-23-948
// §6). A credentialed pull's fetch may reach what no anonymous one can, so it
// runs alone, nobody reads its prefix, and it ends with its pull: the
// credential is lent for one request and outlives it nowhere. A flight is the
// cache's, keyed by its path and not by the URL fetched: that is sound only
// because remoteURL refuses a URL that is not the cache key's own.
type fetchFlight struct {
	store *Store
	// path is the cache the fetch is into.
	path string
	// done is closed once the fetch has ended, and the fields below it are
	// set.
	done chan struct{}
	// prefix holds what the fetch brought, until the last pull reading it
	// leaves.
	prefix string
	// challenged and fetchErr are why the remote refused or failed the
	// fetch, which a pull answers with a status.
	challenged bool
	fetchErr   error
	// err is a failure of the pool's own, or the fetch's context ending: a
	// pull that waited on it fetches again for itself.
	err error
	// trace is the fetch's own steps and counts, which the pull that started
	// it logs as its own.
	trace *pullTrace
	// users is the pulls reading it, and ended whether the fetch has, both
	// guarded by Store.mu. Whoever finds both, last, removes the prefix.
	users   int
	ended   bool
	cleanup func()
	// starterLeft is set, under Store.mu, when the pull that started the
	// fetch gave up on it: the fetch then logs its own end, which that pull
	// would have.
	starterLeft bool
	// shared is an anonymous fetch, which other pulls join and none stops.
	// stop ends the fetch's own context: a credentialed fetch's once its
	// pull has left, and any fetch's once it has ended. Both are set before
	// the flight is seen by anyone but its maker.
	shared bool
	stop   context.CancelFunc
	// watchers are told git's progress, each pull reading the flight its
	// own: a box that joined sees the shared fetch move as its own would.
	mu       sync.Mutex
	watchers []*func(gitprogress.Progress)
}

// sharedFetchTimeout bounds an anonymous fetch that no request bounds.
const sharedFetchTimeout = 30 * time.Minute

// ErrStopped is a fetch asked of a store whose fetches were stopped
// (StopFetches): the agent is going away, and the next one pulls.
var ErrStopped = errors.New("the pool agent is stopping its git cache fetches")

// DrainFetches is the start of an agent's drain: it stops every fetch no pull
// waits for, and has one whose last pull leaves from now on stop then. The
// agent accepts nothing more, so nothing can read such a fetch, and the
// creates it was for are retried on the next agent, which fetches for them:
// left to run, it is a second fetch of the remote beside that one, writing
// the same cache with no lock between the two processes (#2275). A fetch a
// pull still waits for runs on, for the request it serves.
func (s *Store) DrainFetches() {
	s.mu.Lock()
	s.draining = true
	var unwaited []*fetchFlight
	for flight := range s.fetches {
		if flight.users == 0 {
			unwaited = append(unwaited, flight)
		}
	}
	s.mu.Unlock()
	for _, flight := range unwaited {
		flight.stop()
	}
}

// StopFetches stops every fetch the store is running, refuses any new one,
// and waits until each has ended and removed what it no pull still reads, or
// ctx ends. A draining agent calls it once the requests it accepted are
// served: a shared fetch outlives its requests (fetchFlight), and one cut by
// the process's exit, rather than stopped with SIGTERM, leaves its scratch,
// and may leave packed-refs.lock, behind.
func (s *Store) StopFetches(ctx context.Context) error {
	s.mu.Lock()
	s.stopped = true
	running := slices.Collect(maps.Keys(s.fetches))
	s.mu.Unlock()
	for _, flight := range running {
		flight.stop()
	}
	for _, flight := range running {
		select {
		case <-flight.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// fetchRemote fetches u's branches, tags and HEAD into a scratch prefix of
// the cache at path, or, for an anonymous pull with share set, joins the fetch
// another anonymous pull of the cache is running now. joined reports which.
// The caller holds the cache (Use) and calls leave once it has read the
// prefix.
//
// A pull whose ctx ends while it waits gets ctx's error and the flight it
// left, which may still be fetching: the caller keeps the cache held until
// that flight's done is closed, so the sweep never prunes under it.
func (s *Store) fetchRemote(ctx context.Context, path string, u *url.URL, credential *sourcecache.Credential, share bool, trace *pullTrace, report func(gitprogress.Progress)) (flight *fetchFlight, joined bool, err error) {
	locks := s.lock(path)
	anonymous := credential == nil
	var fetchCtx context.Context
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil, false, ErrStopped
	}
	if current := locks.flight; anonymous && share && current != nil {
		flight, joined = current, true
		flight.users++
	} else {
		// Only the fetch other pulls can find is shared, and outlives its
		// pull: one that cannot be joined (a credentialed pull's, or an
		// anonymous pull's own while another is registered) serves only its
		// pull, and ends with it.
		// A sweep queued for the cache waits on this fetch's pull: the fetch
		// is then that request's alone (lockForSweep).
		shared := anonymous && locks.flight == nil && !locks.sweepQueued
		flight = &fetchFlight{store: s, path: path, done: make(chan struct{}), users: 1, shared: shared}
		if shared {
			fetchCtx, flight.stop = context.WithTimeout(context.WithoutCancel(ctx), sharedFetchTimeout)
			locks.flight = flight
		} else {
			fetchCtx, flight.stop = context.WithCancel(ctx)
		}
		if s.fetches == nil {
			s.fetches = map[*fetchFlight]struct{}{}
		}
		s.fetches[flight] = struct{}{}
	}
	s.mu.Unlock()
	stop := flight.watch(trace.progress(report))
	if !joined {
		go flight.run(fetchCtx, locks, path, u, credential)
	}
	select {
	case <-flight.done:
	case <-ctx.Done():
		select {
		case <-flight.done:
			// It ended as the pull gave up: the pull reads it as ended, and
			// logs it as its own.
		default:
			s.mu.Lock()
			ended := flight.ended
			if !joined && !ended {
				flight.starterLeft = true
			}
			s.mu.Unlock()
			if !ended {
				stop()
				flight.leave()
				return flight, false, ctx.Err()
			}
			// It ended since: run has read starterLeft unset, so this
			// pull reads it, and logs it, as one that waited.
			<-flight.done
		}
	}
	if joined {
		trace.step("fetchWait")
	} else {
		trace.merge(flight.trace)
	}
	if flight.err != nil {
		flight.leave()
		if joined && ctx.Err() == nil {
			// The fetch failed on its own account; this pull fetches for
			// itself rather than inherit that.
			return s.fetchRemote(ctx, path, u, credential, false, trace, report)
		}
		if ctx.Err() != nil {
			// The pull has gone: nothing is fetched again for it.
			return nil, false, ctx.Err()
		}
		return nil, false, flight.err
	}
	return flight, joined, nil
}

// run is the fetch: into a scratch prefix of its own, then the cache's record
// of the remote from what it brought. It runs under ctx, which is the fetch's
// own, while the pulls that wait on it hold the cache.
func (f *fetchFlight) run(ctx context.Context, locks *cacheLocks, path string, u *url.URL, credential *sourcecache.Credential) {
	s := f.store
	now := time.Now()
	t := &pullTrace{op: "fetch", attrs: []any{"cacheKey", sourcecache.RemoteKey(u.String()), "shared", f.shared}, started: now, mark: now}
	defer func() {
		f.stop()
		s.mu.Lock()
		if locks.flight == f {
			locks.flight = nil
		}
		delete(s.fetches, f)
		f.trace, f.ended = t, true
		orphaned := f.users == 0
		unread := f.starterLeft
		s.mu.Unlock()
		// Nobody is left to read the prefix, and nobody new can join: it
		// goes before done lets the cache go.
		if orphaned && f.cleanup != nil {
			f.cleanup()
		}
		if unread {
			// The pull that started it logs no step of it: the fetch logs
			// its own end, so a fetch every create gave up on is still read
			// from the journal.
			status := "fetched"
			switch {
			case errors.Is(f.err, context.Canceled) || errors.Is(f.err, context.DeadlineExceeded):
				status = "stopped"
			case f.err != nil:
				status = "error"
			case f.fetchErr != nil:
				status = "failed"
			}
			t.finish(context.WithoutCancel(ctx), status, f.err)
		}
		close(f.done)
	}()
	tmp, prefix, done, err := s.pullScratch(ctx, path, nil)
	if err != nil {
		f.err = err
		return
	}
	f.prefix, f.cleanup = prefix, done
	env, args, err := pullArgs(tmp, u, credential)
	if err != nil {
		f.err = err
		return
	}
	t.step("scratch")
	// Negotiate from the remote's own refs alone: every namespace holds a
	// copy of them, and offering each copy again says nothing new.
	args = append(args, "--negotiation-tip="+RemoteRefPrefix+"*", "+refs/heads/*:"+prefix+"heads/*", "+refs/tags/*:"+prefix+"tags/*", "+HEAD*:"+prefix+"head*")
	challenged, fetchErr := fetch(ctx, path, env, t.progress(f.progress), args...)
	t.step("fetch")
	if fetchErr != nil {
		if ctx.Err() != nil {
			f.err = ctx.Err()
			return
		}
		t.fetchFailed(fetchErr)
		f.challenged, f.fetchErr = challenged, fetchErr
		return
	}
	// The control plane accepts lent credentials only from project members.
	// The fetched HEAD is valid for either kind of pull.
	if err := s.recordFetched(ctx, path, prefix, true, t); err != nil {
		f.err = err
		if ctx.Err() != nil {
			// Stopped mid-write: git's own error does not say so.
			f.err = ctx.Err()
		}
		return
	}
	t.step("recordRemote")
}

// watch has report told the fetch's progress until stop.
func (f *fetchFlight) watch(report func(gitprogress.Progress)) (stop func()) {
	watcher := &report
	f.mu.Lock()
	f.watchers = append(f.watchers, watcher)
	f.mu.Unlock()
	return func() {
		f.mu.Lock()
		f.watchers = slices.DeleteFunc(f.watchers, func(w *func(gitprogress.Progress)) bool { return w == watcher })
		f.mu.Unlock()
	}
}

// progress tells every pull watching the fetch what git reported. A watcher
// stopped is never called again once stop returns.
func (f *fetchFlight) progress(progress gitprogress.Progress) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, watcher := range f.watchers {
		(*watcher)(progress)
	}
}

// leave is a pull done reading the flight's prefix, or giving up waiting for
// it. The last one to leave an ended fetch removes the prefix; the last to
// leave a credentialed fetch still running, or any once the agent drains
// (DrainFetches), stops it.
func (f *fetchFlight) leave() {
	f.store.mu.Lock()
	f.users--
	last := f.users == 0
	ended := f.ended
	draining := f.store.draining
	f.store.mu.Unlock()
	switch {
	case last && ended && f.cleanup != nil:
		f.cleanup()
	case last && !ended && (!f.shared || draining):
		f.stop()
	}
}
