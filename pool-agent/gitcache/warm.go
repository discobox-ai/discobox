package gitcache

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/layout"
)

var ErrWarmTipMoved = errors.New("the cached default tip changed before the warm build could pin it")

// ErrWarmCommitMissing tells the caller to abandon this build for the commit.
// The build never fetches the upstream remote to recover it.
var ErrWarmCommitMissing = errors.New("the warm commit is missing from the pool cache")

// PinWarm pins only a cache's recorded default commit for a build. The
// namespace is indexed for the ordinary cache sweep if the pool exits
// before the build releases it. The returned function removes the pin; the
// origin must already be revoked when it is called.
//
// The cache is held (Use) only while the pin is written, each request the
// origin serves (WarmOrigin) and the pin's removal, never for the build:
// a sweep waiting for the cache would otherwise hold every delivery and
// fetch of the repository behind the whole build. Between them the
// namespace's marker keeps the pin from the sweep, which removes an unheld
// namespace only after NamespaceRetention, far past a build's timeout.
func (s *Store) PinWarm(ctx context.Context, key, buildID, commit string) (path string, release func() error, err error) {
	slug := agentlayer.WarmSourceSlug
	namespace := Namespace(buildID, slug)
	if !layout.IsSnapshotID(buildID) || !validNamespace(namespace) || !validObjectID(commit) {
		return "", nil, fmt.Errorf("%w: warm build pin", ErrInvalid)
	}
	path, unlock, err := s.Use(ctx, key)
	if err != nil {
		return "", nil, err
	}
	unpin := func(ctx context.Context) error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		return s.writeShared(path, nil, func() error { return removeNamespace(cleanup, path, namespace) })
	}
	pinned := false
	err = s.writeShared(path, nil, func() error {
		info, err := git(ctx, path, []byte(commit+"\n"), nil, "cat-file", "--batch-check=%(objecttype)")
		if err != nil {
			return err
		}
		if info == commit+" missing" {
			return fmt.Errorf("%w: %s", ErrWarmCommitMissing, commit)
		}
		if info != "commit" {
			return fmt.Errorf("%w: warm object %s is not a commit", ErrInvalid, commit)
		}
		tip, err := s.DefaultTip(ctx, path)
		if err != nil {
			return err
		}
		if tip != commit {
			return ErrWarmTipMoved
		}
		_, err = os.Stat(filepath.Join(path, namespacesDir, namespace))
		switch {
		case err == nil:
			return fmt.Errorf("%w: warm build namespace already exists", ErrInvalid)
		case !errors.Is(err, fs.ErrNotExist):
			return err
		}
		if err := s.markNamespace(path, namespace, buildID); err != nil {
			return err
		}
		pinned = true
		branch := namespaceRef(namespace, "refs/heads/warm")
		if _, err := git(ctx, path, []byte("create "+branch+" "+commit+"\n"), nil, "update-ref", "--stdin"); err != nil {
			return err
		}
		return s.EnsureHead(ctx, path, buildID, slug, "warm")
	})
	if err != nil {
		if pinned {
			err = errors.Join(err, unpin(ctx))
		}
		unlock()
		return "", nil, err
	}
	unlock()
	release = sync.OnceValue(func() error {
		_, unlock, err := s.Use(context.WithoutCancel(ctx), key)
		if err != nil {
			return err
		}
		defer unlock()
		return unpin(ctx)
	})
	s.warmMu.Lock()
	if s.warm == nil {
		s.warm = make(map[string]warmPin)
	}
	s.warm[buildID] = warmPin{key: key, path: path, release: release}
	s.warmMu.Unlock()
	return path, func() error { return s.RevokeWarmOrigin(buildID) }, nil
}

// WarmOrigin holds the pin against removal, and the cache (Use), while Git
// serves a request.
func (s *Store) WarmOrigin(ctx context.Context, buildID string) (string, func(), bool, error) {
	s.warmMu.RLock()
	pin, ok := s.warm[buildID]
	if !ok {
		s.warmMu.RUnlock()
		return "", nil, false, nil
	}
	_, unlock, err := s.Use(ctx, pin.key)
	if err != nil {
		s.warmMu.RUnlock()
		return "", nil, true, err
	}
	return pin.path, func() { unlock(); s.warmMu.RUnlock() }, true, nil
}

// RevokeWarmOrigin waits out fetches, then removes the pin. Subsequent
// requests cannot use the build's token, even before its hard expiry.
func (s *Store) RevokeWarmOrigin(buildID string) error {
	s.warmMu.Lock()
	pin, ok := s.warm[buildID]
	delete(s.warm, buildID)
	s.warmMu.Unlock()
	if ok {
		return pin.release()
	}
	return nil
}

type warmPin struct {
	key     string
	path    string
	release func() error
}
