package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/pkg/teardown"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/store"
	"github.com/discobox-ai/discobox/server/providers/docker"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

type dockerPool struct {
	row    model.Pool
	config docker.Config
}

// Teardown reads an offline uninstall plan, or applies a previously confirmed
// plan under the same singleton lock as Run. It starts no services.
func Teardown(ctx context.Context, dryRun bool, in io.Reader, out io.Writer) error {
	var confirmed teardown.Plan
	if !dryRun {
		if err := json.NewDecoder(in).Decode(&confirmed); err != nil {
			return fmt.Errorf("read the confirmed teardown plan: %w", err)
		}
	}

	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return err
	}
	path, err := database.SQLiteFile(cfg.DatabaseDriver, cfg.DatabaseDSN)
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("the local server database was not found")
	}
	if err != nil {
		return err
	}
	if !dryRun {
		if confirmed.Database != path || confirmed.DataDir != dataDir {
			return errors.New("the server's data directory or database changed after confirmation")
		}
		// Unlike the serving process, teardown must never evict an incumbent.
		lock, err := filelock.TryAcquire(filepath.Join(dataDir, singletonLockName))
		if err != nil {
			return fmt.Errorf("lock the server data directory for teardown: %w", err)
		}
		defer func() { _ = lock.Release() }()
	}

	plan := teardown.Plan{DataDir: dataDir, Database: path}
	pools, err := readTeardownPools(ctx, &plan)
	if err != nil {
		return err
	}
	if dryRun {
		return json.NewEncoder(out).Encode(plan)
	}
	if !slices.Equal(confirmed.Pools, plan.Pools) {
		return errors.New("the pool inventory changed after confirmation; run uninstall again to review it")
	}

	defaults := dockerworker.ServerDefaults{SandboxBaseImage: cfg.DockerSandboxBaseImage, Release: cfg.Release}
	var result teardown.Result
	for _, pool := range plan.Pools {
		if pool.Daemon == "" {
			continue
		}
		item := pools[pool.ID]
		err := docker.TeardownPool(ctx, item.config, defaults, &item.row)
		switch {
		case err == nil:
			result.Removed = append(result.Removed, pool)
		case errors.Is(err, sandbox.ErrProviderNotReachable) && ctx.Err() == nil:
			result.Left = append(result.Left, pool)
		default:
			return fmt.Errorf("remove Docker pool %s: %w", pool.ID, err)
		}
	}
	return json.NewEncoder(out).Encode(result)
}

func readTeardownPools(ctx context.Context, plan *teardown.Plan) (map[string]dockerPool, error) {
	db, err := database.OpenSQLiteReadOnly(plan.Database)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	defer sqlDB.Close()

	dockerPools := map[string]dockerPool{}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		s := store.New(tx, tx)
		projects, err := s.ListProjects(ctx)
		if err != nil {
			return err
		}
		for _, project := range projects {
			providers, err := s.ListSandboxProviderInstances(ctx, project.ID)
			if err != nil {
				return err
			}
			byID := make(map[string]model.SandboxProviderInstance, len(providers))
			for _, provider := range providers {
				byID[provider.ID] = provider
			}
			pools, err := s.ListPools(ctx, project.ID)
			if err != nil {
				return err
			}
			for _, row := range pools {
				provider := byID[row.ProviderInstanceID]
				pool := teardown.Pool{ID: row.ID, ProjectID: row.ProjectID, Name: row.Name, ProviderID: row.ProviderInstanceID, Provider: provider.Type}
				switch provider.Type {
				case docker.ProviderType:
					cfg, err := docker.Decode(provider.Config)
					if err != nil {
						return fmt.Errorf("read provider for pool %s: %w", row.ID, err)
					}
					pool.Daemon, err = docker.DaemonHost(cfg.Host)
					if err != nil {
						return fmt.Errorf("resolve Docker endpoint for pool %s: %w", row.ID, err)
					}
					pool.Boxes, err = s.CountSandboxesForPool(ctx, project.ID, row.ID)
					if err != nil {
						return err
					}
					dockerPools[row.ID] = dockerPool{row: row, config: cfg}
				case "libkrun", "vz", "wslc":
					pool.LocalVM = true
				case "":
					pool.Provider = "unknown provider"
				}
				plan.Pools = append(plan.Pools, pool)
			}
		}
		return nil
	})
	slices.SortFunc(plan.Pools, func(a, b teardown.Pool) int { return strings.Compare(a.ID, b.ID) })
	return dockerPools, err
}
