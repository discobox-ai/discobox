package gitcache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/discobox-ai/discobox/pkg/gitprogress"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// ErrNotDelivered is a refresh of a source whose namespace holds no delivery.
var ErrNotDelivered = errors.New("the source has not been delivered into this pool's cache, so there is nothing to refresh")

// Refresh brings a delivered source's namespace's record of its remote to
// what the remote has now (ADR 26-11-24-142 §1): its refs/remotes/origin/*
// and refs/tags/*, and the cache's shared record of the remote with them, as
// a pull does.
//
// It is a pull's refresh form: the same HTTPS fetch into temporary refs,
// under the same rules for a lent credential, and every ref it writes comes
// from what this fetch brought. It never writes the namespace's
// refs/heads/*, which are the box's own branches, and never a delivery
// marker: a refresh is transport, and the source stays as delivered.
//
// Without a branch it is every branch and tag of the remote, and the
// namespace's branches the remote no longer has are dropped, as
// `git fetch --prune` drops them. With one, it is that branch and the tags.
//
// Every refresh is logged as a pull is (pullTrace).
func (s *Store) Refresh(ctx context.Context, request sourcecache.RefreshRequest, report func(gitprogress.Progress)) (result sourcecache.Refresh, err error) {
	trace := startPullTrace(ctx, "refresh", request.Key, request.SandboxID, request.Slug)
	defer func() { trace.finish(ctx, result.Status, err) }()
	u, delivery, ok := remoteURL(request.Key, request.Remote)
	result = sourcecache.Refresh{Delivery: delivery}
	if !ok {
		return result, nil
	}
	branch := request.Branch
	if branch != "" && (!ValidRef("refs/heads/"+branch) || strings.ContainsAny(branch, "*")) {
		return result, fmt.Errorf("%w: refresh branch", ErrInvalid)
	}
	namespace := Namespace(request.SandboxID, request.Slug)
	if !validNamespace(namespace) {
		return result, fmt.Errorf("%w: namespace", ErrInvalid)
	}
	path, release, err := s.Use(ctx, request.Key)
	if err != nil {
		return result, err
	}
	defer release()
	trace.step("cacheWait")
	// Only a namespace something was delivered into is refreshed: one with
	// no branch is a source still owed, which a pull delivers.
	if held, err := firstBranch(ctx, path, namespace); err != nil {
		return result, err
	} else if held == "" {
		return result, fmt.Errorf("%w: source %q", ErrNotDelivered, request.Slug)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// A refresh that moved the namespace packs the cache's refs once its
	// scratch is gone, so the pack does not write that into packed-refs.
	defer func() {
		if result.Status == sourcecache.Refreshed {
			s.packRefs(ctx, path)
			trace.step("packRefs")
		}
	}()
	tmp, prefix, done, err := s.pullScratch(ctx, path, trace)
	if err != nil {
		return result, err
	}
	defer done()
	env, args, err := pullArgs(tmp, u, request.Credential)
	if err != nil {
		return result, err
	}
	heads := "+refs/heads/*:" + prefix + "heads/*"
	// Negotiated from the remote's own refs alone, as a pull is (fetchRemote).
	args = append(args, "--negotiation-tip="+RemoteRefPrefix+"*")
	if branch != "" {
		heads = "+refs/heads/" + branch + ":" + prefix + "heads/" + branch
	}
	args = append(args, heads, "+refs/tags/*:"+prefix+"tags/*")
	recordHead := branch == ""
	if recordHead {
		args = append(args, "+HEAD*:"+prefix+"head*")
	}
	trace.step("scratch")
	challenged, err := fetch(ctx, path, env, trace.progress(report), args...)
	trace.step("fetch")
	if err != nil {
		trace.fetchFailed(err)
		switch {
		case needsCredential(challenged, err):
			result.Status = sourcecache.NeedsCredential
		case branch != "" && strings.Contains(err.Error(), "couldn't find remote ref"):
			result.Status = sourcecache.MissingBranch
		}
		return result, nil
	}
	if err := s.recordFetched(ctx, path, prefix, recordHead, trace); err != nil {
		return result, err
	}
	trace.step("recordRemote")
	if err := s.markNamespace(path, namespace, request.SandboxID); err != nil {
		return result, err
	}
	updates, err := s.refreshNamespace(ctx, path, namespace, prefix, branch, trace)
	trace.step("writeNamespace")
	if err != nil {
		return result, err
	}
	trace.count("movedRefs", len(updates))
	result.Status, result.Updates = sourcecache.Refreshed, updates
	return result, nil
}

// refreshNamespace writes the fetch under prefix into namespace's
// remote-tracking refs and tags, and returns what moved.
func (s *Store) refreshNamespace(ctx context.Context, path, namespace, prefix, branch string, trace *pullTrace) ([]sourcecache.RefUpdate, error) {
	fetched, err := refsWithin(ctx, path, prefix)
	if err != nil {
		return nil, err
	}
	want := map[string]string{}
	for ref, object := range fetched {
		switch {
		case strings.HasPrefix(ref, "heads/"):
			want["refs/remotes/origin/"+strings.TrimPrefix(ref, "heads/")] = object
		case strings.HasPrefix(ref, "tags/"):
			want["refs/"+ref] = object
		}
	}
	nsPrefix := "refs/namespaces/" + namespace + "/"
	var moved []sourcecache.RefUpdate
	// Read and written under the cache's shared-write lock, each write
	// naming the value it read: a concurrent refresh, delivery or Sweep
	// either runs wholly before or after this one, or this one fails rather
	// than overwrite what it did not see.
	err = s.writeShared(path, trace, func() error {
		held, err := refsWithin(ctx, path, nsPrefix+"refs/remotes/origin/", nsPrefix+"refs/tags/")
		if err != nil {
			return err
		}
		current := map[string]string{}
		for ref, object := range held {
			current[strings.TrimPrefix(ref, nsPrefix)] = object
		}
		var deletes, writes bytes.Buffer
		if branch == "" {
			// Pruned like a fetch with --prune: branches only, never tags,
			// which a remote that drops one has not taken back from anyone.
			for ref, object := range current {
				if _, ok := want[ref]; ok || !strings.HasPrefix(ref, "refs/remotes/origin/") {
					continue
				}
				fmt.Fprintf(&deletes, "delete %s %s\n", nsPrefix+ref, object)
				moved = append(moved, sourcecache.RefUpdate{Ref: ref, Old: object})
			}
		}
		for ref, object := range want {
			old := current[ref]
			switch old {
			case object:
				continue
			case "":
				fmt.Fprintf(&writes, "create %s %s\n", nsPrefix+ref, object)
			default:
				fmt.Fprintf(&writes, "update %s %s %s\n", nsPrefix+ref, object, old)
			}
			moved = append(moved, sourcecache.RefUpdate{Ref: ref, Old: old, New: object})
		}
		// Deletes in a transaction of their own, first: a branch cannot be
		// created beneath the name of one that still exists.
		if deletes.Len() > 0 {
			if _, err := git(ctx, path, deletes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
				return fmt.Errorf("drop branches the remote no longer has: %w", err)
			}
		}
		if writes.Len() > 0 {
			if _, err := git(ctx, path, writes.Bytes(), nil, "update-ref", "--stdin"); err != nil {
				return fmt.Errorf("write the remote's refs into the namespace: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(moved, func(i, j int) bool { return moved[i].Ref < moved[j].Ref })
	return moved, nil
}

// refsWithin is every ref under the prefixes and the object it names: by its
// name past the prefix when one is given, by its full name otherwise.
func refsWithin(ctx context.Context, path string, prefixes ...string) (map[string]string, error) {
	args := append([]string{"for-each-ref", "--format=%(objectname) %(refname)"}, prefixes...)
	out, err := git(ctx, path, nil, nil, args...)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		object, ref, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		if len(prefixes) == 1 {
			ref = strings.TrimPrefix(ref, prefixes[0])
		}
		refs[ref] = object
	}
	return refs, nil
}
