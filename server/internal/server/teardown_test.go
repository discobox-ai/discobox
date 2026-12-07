package server

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/internal/filelock"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func TestTeardownReadsInventoryUnderRunningServerAndRejectsChanges(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DISCOBOX_DATA_DIR", dir)
	t.Setenv("DISCOBOX_CONFIG_FILE", "")
	t.Setenv("DISCOBOX_ENV_FILE", "")
	t.Setenv("DATABASE_DSN", "sqlite3://"+filepath.Join(dir, "discobox.db"))
	t.Setenv("DATABASE_DRIVER", "sqlite")
	t.Setenv("DATABASE_READ_DSN", "")
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.Join(dir, "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Project{ID: "proj_test", Name: "Test"},
		&model.SandboxProviderInstance{
			ID: "prov_test", ProjectID: "proj_test", Type: "docker", Name: "Docker",
			Config: model.RawJSON(`{"host":"tcp://127.0.0.1:1"}`),
		},
		&model.Pool{ID: "pool_test", ProjectID: "proj_test", PoolManifest: model.PoolManifest{Name: "Default", ProviderInstanceID: "prov_test"}},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	lock, err := filelock.TryAcquire(filepath.Join(dir, singletonLockName))
	if err != nil {
		t.Fatal(err)
	}
	var plan bytes.Buffer
	err = Teardown(t.Context(), true, nil, &plan)
	if err != nil || !strings.Contains(plan.String(), "tcp://127.0.0.1:1") {
		_ = lock.Release()
		t.Fatalf("read plan while server holds its lock: %v\n%s", err, &plan)
	}
	err = Teardown(t.Context(), false, bytes.NewReader(plan.Bytes()), &bytes.Buffer{})
	_ = lock.Release()
	if err == nil || !strings.Contains(err.Error(), "lock the server data directory") {
		t.Fatalf("teardown while server holds its lock: %v", err)
	}
	if err := db.Write.Model(&model.Pool{}).Where("id = ?", "pool_test").Update("name", "Changed").Error; err != nil {
		t.Fatal(err)
	}
	err = Teardown(t.Context(), false, bytes.NewReader(plan.Bytes()), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "pool inventory changed after confirmation") {
		t.Fatalf("teardown with changed inventory: %v", err)
	}

	plan.Reset()
	if err := Teardown(t.Context(), true, nil, &plan); err != nil {
		t.Fatal(err)
	}
	var result bytes.Buffer
	err = Teardown(t.Context(), false, &plan, &result)
	if err != nil || !strings.Contains(result.String(), `"left":[{`) {
		t.Fatalf("unreachable daemon result: %v\n%s", err, &result)
	}
	var pool model.Pool
	if err := db.Read.First(&pool, "id = ?", "pool_test").Error; err != nil || pool.Name != "Changed" {
		t.Fatalf("pool row was changed by teardown: %v, %#v", err, pool)
	}
}
