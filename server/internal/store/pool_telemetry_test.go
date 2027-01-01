package store_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/telemetry"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestPoolTelemetryIsSealedAndBoundToItsPool(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	s := store.New(db.Write, db.Read, store.WithKeyring(localKeyring(t, db, newLocalKey(t))))
	if err := s.UpsertProject(ctx, &model.Project{ID: "project-one", OwnerUserID: "user-one", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-one", ProjectID: "project-one", Type: "docker", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	settings := &telemetry.Settings{Endpoint: "https://collector.example", Headers: map[string]string{"Authorization": "private"}, Traces: true, SamplingRatio: 1}
	pool := &model.Pool{ID: "pool-one", ProjectID: "project-one", PoolManifest: model.PoolManifest{Name: "one", ProviderInstanceID: "provider-one"}}
	if err := s.SetPoolTelemetry(ctx, pool, settings); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(pool.TelemetrySettings, []byte("private")) || !encryption.Sealed(pool.TelemetrySettings) {
		t.Fatal("telemetry headers are unsealed")
	}
	if err := s.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	// Another edit, by a request that read the pool before the settings were
	// stored, leaves them alone.
	stale := *pool
	stale.TelemetrySettings, stale.Name = nil, "renamed"
	if err := s.UpdatePool(ctx, &stale); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetPool(ctx, "project-one", "pool-one")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.OpenPoolTelemetry(ctx, stored); err != nil || stored.Name != "renamed" || !reflect.DeepEqual(got, settings) {
		t.Fatalf("after a rename the settings are %+v (%v)", got, err)
	}

	moved := *stored
	moved.ID = "pool-other"
	if _, err := s.OpenPoolTelemetry(ctx, &moved); err == nil {
		t.Fatal("sealed settings opened as another pool")
	}

	if err := s.SetPoolTelemetry(ctx, stored, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePoolTelemetry(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if stored, err = s.GetPool(ctx, "project-one", "pool-one"); err != nil || len(stored.TelemetrySettings) != 0 {
		t.Fatalf("removed settings are still stored (%v)", err)
	}

	unsealed := store.New(db.Write, db.Read)
	if err := unsealed.SetPoolTelemetry(ctx, pool, settings); !errors.Is(err, store.ErrTelemetryHeadersUnsealed) {
		t.Fatalf("headers without an encryption provider = %v, want them refused", err)
	}
}
