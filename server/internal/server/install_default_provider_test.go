package server

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/service"
)

// A fresh server with installDefaultProvider off starts with no provider and
// no pool, and needs no container runtime to do so; the next start with it on
// installs them, which it would not if the first had written the installed
// marker. The service package's own tests check the marker itself.
func TestInstallDefaultProviderOffInstallsNothingUntilTurnedOn(t *testing.T) {
	ctx := context.Background()
	db := newAppTestDB(ctx, t)

	installed := startAppOnce(ctx, t, db, false)
	if installed.providers != 0 || installed.pools != 0 || installed.defaultPoolID != "" {
		t.Fatalf("with installDefaultProvider off: %d providers, %d pools, default pool %q; want none", installed.providers, installed.pools, installed.defaultPoolID)
	}

	skipWithoutDocker(t)
	installed = startAppOnce(ctx, t, db, true)
	if installed.providers != 1 || installed.pools != 1 || installed.defaultPoolID == "" {
		t.Fatalf("with installDefaultProvider on: %d providers, %d pools, default pool %q; want one each, and the pool the project's default", installed.providers, installed.pools, installed.defaultPoolID)
	}
}

type defaultProviderState struct {
	providers     int
	pools         int
	defaultPoolID string
}

// startAppOnce starts a real app on db with installDefaultProvider set as
// given, reads what it installed, and stops it.
func startAppOnce(ctx context.Context, t *testing.T, db *database.DB, install bool) defaultProviderState {
	t.Helper()
	opts := DefaultAppOptions()
	opts.InstallDefaultProvider = install
	opts.AssetDir = t.TempDir()
	opts.DataDir = t.TempDir()
	_, _, appStore, stop, err := NewApp(ctx, db.Write, db.Read, db.CurrentRead(), opts)
	if err != nil {
		t.Fatalf("new app with installDefaultProvider %v: %v", install, err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := stop(stopCtx); err != nil {
			t.Errorf("stop services: %v", err)
		}
	}()

	var state defaultProviderState
	project, err := appStore.GetDefaultProjectForUser(ctx, service.DefaultUserID)
	if err != nil {
		t.Fatalf("default project: %v", err)
	}
	state.defaultPoolID = project.DefaultPoolID
	providers, err := appStore.ListSandboxProviderInstances(ctx, project.ID)
	if err != nil {
		t.Fatalf("list providers: %v", err)
	}
	pools, err := appStore.ListPools(ctx, project.ID)
	if err != nil {
		t.Fatalf("list pools: %v", err)
	}
	state.providers, state.pools = len(providers), len(pools)
	return state
}
