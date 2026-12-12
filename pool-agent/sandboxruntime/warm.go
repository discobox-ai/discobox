package sandboxruntime

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/pool-agent/gitcache"
)

const (
	warmScript       = ".discobox/warm"
	warmRefreshAfter = time.Hour
	warmMaxAge       = 24 * time.Hour
	warmExpireAfter  = 7 * 24 * time.Hour
	warmSettingsSize = 1 << 20
)

// warmTip inspects only the cached default-branch commit. An empty commit
// means that there is no eligible tip. With a commit, optedIn distinguishes
// a repository that removed its warm script from one that still wants it.
// The caller holds the cache path against collection.
func (r *sandboxCore) warmTip(ctx context.Context, path string) (commit string, optedIn bool, err error) {
	commit, err = r.gitCache.DefaultTip(ctx, path)
	if err != nil || commit == "" {
		return "", false, err
	}
	settings, err := sandboxconfig.ReadSettings(func(name string) ([]byte, error) {
		file, err := r.gitCache.FileAt(ctx, path, commit, name)
		if err != nil {
			return nil, err
		}
		return file.Read(ctx, path, warmSettingsSize)
	}, sandboxconfig.LegacySourcesFile)
	if err != nil || slices.Contains(settings.Legacy, sandboxconfig.LegacySourcesFile) {
		return "", false, err
	}
	config, err := settings.Settings()
	if err != nil || len(config.Sources) > 0 {
		return "", false, err
	}
	file, err := r.gitCache.FileAt(ctx, path, commit, warmScript)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, gitcache.ErrNotRegular) {
		return commit, false, nil
	}
	return commit, file.Executable, err
}

// warmImageAge decides whether the current record is fresh enough to use
// and whether a replacement should be requested. Caller authorization is
// checked separately, since it does not change when a build is due.
func warmImageAge(now, built time.Time, tip, recordedCommit string) (use, rebuild bool) {
	if built.IsZero() || now.Sub(built) >= warmExpireAfter {
		return false, true
	}
	age := now.Sub(built)
	return true, age >= warmMaxAge || (tip != recordedCommit && age >= warmRefreshAfter)
}
