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
// before the build releases it. The returned function removes the pin and
// releases the cache. The origin must already be revoked when it is called.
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
	pinned := false
	release = sync.OnceValue(func() error {
		defer unlock()
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if !pinned {
			return nil
		}
		return s.writeShared(path, nil, func() error { return removeNamespace(cleanup, path, namespace) })
	})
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
		return "", nil, errors.Join(err, release())
	}
	s.warmMu.Lock()
	if s.warm == nil {
		s.warm = make(map[string]warmPin)
	}
	s.warm[buildID] = warmPin{path, release}
	s.warmMu.Unlock()
	return path, func() error { return s.RevokeWarmOrigin(buildID) }, nil
}

// WarmOrigin holds the pin against removal while Git serves a request.
func (s *Store) WarmOrigin(buildID string) (string, func(), bool) {
	s.warmMu.RLock()
	pin, ok := s.warm[buildID]
	if !ok {
		s.warmMu.RUnlock()
		return "", nil, false
	}
	return pin.path, s.warmMu.RUnlock, true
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
	path    string
	release func() error
}
