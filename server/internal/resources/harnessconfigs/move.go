package harnessconfigs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// moveInterval is how often the move repeats while an older server shares
// the database.
var moveInterval = time.Minute

// KeepMovingSavedHarnessData runs the move of what save-back saved (ADR
// 26-12-18-506 §3) now, then every moveInterval while a live server below
// model.ServerLevelNoSaveBack shares the database, since such a server still
// saves into the old columns, and once more after the last one leaves. It
// returns when that last pass is done or ctx ends. A failed pass is logged
// and the next one tries again.
func (s *Service) KeepMovingSavedHarnessData(ctx context.Context) {
	ticker := time.NewTicker(moveInterval)
	defer ticker.Stop()
	for last := false; ; {
		if err := s.MoveSavedHarnessData(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "move what harness save-back saved", "error", err)
		}
		if last {
			s.forgetSaveBackAcknowledgments(ctx)
			return
		}
		older, err := s.servers.MembersBelow(ctx, model.ServerLevelNoSaveBack)
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "list servers that still save harness changes", "error", err)
		}
		if err == nil && len(older) == 0 {
			// The pass that just ran may have started before the last older
			// server left, so one more pass, started after, takes what it
			// saved (ADR 26-12-18-506 §3).
			last = true
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// MoveSavedHarnessData is one pass of the move over every harness config.
// A config with nothing left to move costs its read. One whose revision moved
// under the pass, or whose pinned bundle can't be read to split it, is left
// for the next pass, and the rest go on.
func (s *Service) MoveSavedHarnessData(ctx context.Context) error {
	ctx = model.AsServerWork(ctx)
	configs, err := s.store.ListEveryHarnessConfig(ctx)
	if err != nil {
		return err
	}
	var failed []error
	for i := range configs {
		if err := s.moveSavedHarnessData(ctx, &configs[i]); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed = append(failed, fmt.Errorf("harness config %s in project %s: %w", configs[i].Slug, configs[i].ProjectID, err))
		}
	}
	return errors.Join(failed...)
}

func (s *Service) moveSavedHarnessData(ctx context.Context, config *model.HarnessConfig) error {
	if len(config.SavedFiles) == 0 && len(config.SavedSecretIDs) == 0 && (config.Credentials != nil || config.SavedSaveBack == nil) {
		return nil
	}
	if config.FileOverrides == nil && len(config.SavedFiles) > 0 {
		if err := s.splitForMove(ctx, config); err != nil {
			// Its saved files are still delivered beneath its Files until a
			// pass can split it; the rest waits with them, so the config
			// is moved in one write.
			return fmt.Errorf("split its files from its bundle's: %w", err)
		}
	}
	if !config.TakeSavedData() {
		return nil
	}
	err := s.store.UpdateHarnessConfigSavedData(ctx, config)
	if errors.Is(err, store.ErrGenerationConflict) {
		// Written since the pass read it: the next pass reads it again.
		return nil
	}
	if err != nil {
		return err
	}
	// No sandbox is marked: a box is sent the same files and credential
	// documents as before, from other columns.
	slog.InfoContext(ctx, "moved what harness save-back saved into the config's own files", "projectId", config.ProjectID, "harnessConfigId", config.ID, "slug", config.Slug)
	return nil
}

// splitForMove splits a config registered before a person's files were kept
// apart from its bundle's (ADR 26-11-04-028 §6) the way a re-snapshot does,
// against the files of the bundle it is pinned to. The bundle's labels are
// read only for their files' paths (harness.DeclaredFilePaths), so a bundle
// that still declares saveBack splits as well as any. A config registered
// before bundles has no bundle files: every file is a person's.
func (s *Service) splitForMove(ctx context.Context, config *model.HarnessConfig) error {
	bundle := strings.TrimSpace(config.Bundle)
	if bundle == "" {
		splitFileOverrides(config, nil)
		return nil
	}
	if s.inspector == nil {
		return errors.New("no bundle inspector")
	}
	if config.PersonSet {
		ctx = model.WithPersonWrite(ctx)
	}
	paths, err := s.pinnedBundleFilePaths(ctx, bundle, config.BundleDigest)
	if err != nil {
		return err
	}
	declared := make([]model.HarnessConfigFile, 0, len(paths))
	for _, path := range paths {
		declared = append(declared, model.HarnessConfigFile{Path: path})
	}
	splitFileOverrides(config, declared)
	return nil
}

// pinnedBundleFilePaths are the file paths of the bundle at digest: the
// reference as it is when it still resolves to that digest, such as a local
// bundle, else the reference pinned to it.
func (s *Service) pinnedBundleFilePaths(ctx context.Context, bundle, digest string) ([]string, error) {
	var paths []string
	read := func(labels map[string]string) error {
		var err error
		paths, err = harness.DeclaredFilePaths(labels)
		return err
	}
	inspected, err := s.inspector.InspectBundle(ctx, bundle, read)
	if err == nil && (digest == "" || inspected.Digest == digest) {
		return paths, nil
	}
	if digest == "" {
		return nil, err
	}
	repository, _, _ := strings.Cut(bundle, "@")
	if _, err := s.inspector.InspectBundle(ctx, repository+"@"+digest, read); err != nil {
		return nil, err
	}
	return paths, nil
}

// retiredHarnessConfigResourceType is the reconcile type an older server
// registered to deliver save-back's acknowledgments to a box.
const retiredHarnessConfigResourceType = "harnessConfig"

// forgetSaveBackAcknowledgments deletes the queued work of the reconcile
// type older servers delivered save-back's acknowledgments with. No server
// of this release claims it, so its rows would stay listed as pending jobs.
// It runs once no older server is live, since until then one may still
// claim them.
func (s *Service) forgetSaveBackAcknowledgments(ctx context.Context) {
	err := s.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return reconcile.ForgetTypeTx(ctx, tx, retiredHarnessConfigResourceType)
	})
	if err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "forget the queued save-back acknowledgments", "error", err)
	}
}
