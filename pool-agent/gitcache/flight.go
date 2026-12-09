package gitcache

import (
	"context"
	"net/url"
	"slices"
	"sync"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// A fetchFlight is one fetch of a cache's remote branches and tags into a
// scratch prefix of the cache (#2275). Every anonymous pull of the cache that
// arrives while one runs waits for it and reads that prefix, rather than
// running a fetch of its own: concurrent creates from one remote then fetch it
// once, and pay one connectivity walk of the cache's refs, not one each.
//
// Only anonymous pulls share. What an anonymous fetch brought is what the
// remote serves anyone, so a pull that reads it pins only what its remote
// supplied to an anonymous request while that pull waited (ADR 26-10-23-948
// §6). A credentialed pull's fetch may reach what no anonymous one can, so it
// runs alone and nobody reads its prefix. A flight is the cache's, keyed by
// its path and not by the URL fetched: that is sound only because remoteURL
// refuses a URL that is not the cache key's own.
type fetchFlight struct {
	store *Store
	done  chan struct{}
	// prefix holds what the fetch brought, until the last pull reading it
	// leaves.
	prefix string
	// challenged and fetchErr are why the remote refused or failed the
	// fetch, which a pull answers with a status.
	challenged bool
	fetchErr   error
	// err is a failure of the pool's own, or the fetching pull's context
	// ending: a pull that waited on it fetches again for itself.
	err error
	// users is the pulls reading it, guarded by Store.mu; the last one to
	// leave removes the prefix.
	users   int
	cleanup func()
	// watchers are told git's progress, each pull reading the flight its
	// own: a box that joined sees the shared fetch move as its own would.
	mu       sync.Mutex
	watchers []*func(gitprogress.Progress)
}

// fetchRemote fetches u's branches and tags into a scratch prefix of the
// cache at path, or, for an anonymous pull with share set, joins the fetch
// another anonymous pull of the cache is running now. joined reports which.
// The caller holds the cache (Use) and calls leave once it has read the
// prefix, before it lets the cache go.
func (s *Store) fetchRemote(ctx context.Context, path string, u *url.URL, credential *sourcecache.Credential, share bool, trace *pullTrace, report func(gitprogress.Progress)) (flight *fetchFlight, joined bool, err error) {
	locks := s.lock(path)
	anonymous := credential == nil
	s.mu.Lock()
	if current := locks.flight; anonymous && share && current != nil {
		current.users++
		s.mu.Unlock()
		stop := current.watch(trace.progress(report))
		select {
		case <-current.done:
		case <-ctx.Done():
			stop()
			current.leave()
			return nil, false, ctx.Err()
		}
		trace.step("fetchWait")
		if current.err != nil {
			// The pull that fetched failed on its own account; this one
			// fetches for itself rather than inherit that.
			current.leave()
			return s.fetchRemote(ctx, path, u, credential, false, trace, report)
		}
		return current, true, nil
	}
	flight = &fetchFlight{store: s, done: make(chan struct{}), users: 1}
	if anonymous && locks.flight == nil {
		locks.flight = flight
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if locks.flight == flight {
			locks.flight = nil
		}
		s.mu.Unlock()
		close(flight.done)
	}()
	flight.watch(trace.progress(report))
	// The scratch is the flight's, not this pull's trace's: whichever pull
	// leaves last removes it.
	tmp, prefix, done, err := s.pullScratch(ctx, path, nil)
	if err != nil {
		flight.err = err
		return nil, false, err
	}
	flight.prefix, flight.cleanup = prefix, done
	env, args, err := pullArgs(tmp, u, credential)
	if err != nil {
		flight.err = err
		flight.leave()
		return nil, false, err
	}
	trace.step("scratch")
	// Negotiate from the remote's own refs alone: every namespace holds a
	// copy of them, and offering each copy again says nothing new.
	args = append(args, "--negotiation-tip="+RemoteRefPrefix+"*", "+refs/heads/*:"+prefix+"heads/*", "+refs/tags/*:"+prefix+"tags/*")
	challenged, fetchErr := fetch(ctx, path, env, flight.progress, args...)
	trace.step("fetch")
	if fetchErr != nil {
		if ctx.Err() != nil {
			flight.err = ctx.Err()
			flight.leave()
			return nil, false, ctx.Err()
		}
		flight.challenged, flight.fetchErr = challenged, fetchErr
		return flight, false, nil
	}
	if err := s.recordFetched(ctx, path, prefix, trace); err != nil {
		flight.err = err
		flight.leave()
		return nil, false, err
	}
	trace.step("recordRemote")
	return flight, false, nil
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

// leave is a pull done reading the flight's prefix; the last one removes it.
func (f *fetchFlight) leave() {
	f.store.mu.Lock()
	f.users--
	last := f.users == 0
	f.store.mu.Unlock()
	if last && f.cleanup != nil {
		f.cleanup()
	}
}
