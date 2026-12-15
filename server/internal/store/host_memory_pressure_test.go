package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// The warning reaches only the pools whose provider runs its VM on the
// server's machine, reads back as written, changes nothing it was not asked
// to, and clears from every pool.
func TestRecordHostMemoryPressureMarksOnlyLocalPools(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "remote")
	if err := s.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-local", ProjectID: "project-1", Type: "libkrun", Name: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePool(ctx, &model.Pool{ID: "local", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "local", ProviderInstanceID: "prov-local"}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetPool(ctx, "project-1", "local")
	if err != nil {
		t.Fatal(err)
	}
	read := func(id string) *model.Pool {
		t.Helper()
		pool, err := s.GetPool(ctx, "project-1", id)
		if err != nil {
			t.Fatal(err)
		}
		return pool
	}
	local := []string{"libkrun", "vz", "wslc"}
	since := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	pressure := &model.PoolHostMemoryPressure{Reason: "1.0 GiB of 32.0 GiB available", Since: since}
	for range 2 { // the second write finds nothing to change
		if err := s.RecordHostMemoryPressure(ctx, local, pressure); err != nil {
			t.Fatal(err)
		}
	}
	got := read("local")
	if got.HostMemoryPressure == nil || got.HostMemoryPressure.Reason != pressure.Reason || !got.HostMemoryPressure.Since.Equal(since) {
		t.Fatalf("local pool carries %+v, want %+v", got.HostMemoryPressure, pressure)
	}
	if !got.UpdatedAt.Equal(before.UpdatedAt) {
		t.Errorf("the warning moved updated_at from %v to %v", before.UpdatedAt, got.UpdatedAt)
	}
	if remote := read("remote"); remote.HostMemoryPressure != nil {
		t.Fatalf("a docker pool carries %+v", remote.HostMemoryPressure)
	}
	pressure.Reason = "0.8 GiB of 32.0 GiB available"
	if err := s.RecordHostMemoryPressure(ctx, local, pressure); err != nil {
		t.Fatal(err)
	}
	if got := read("local").HostMemoryPressure; got == nil || got.Reason != pressure.Reason {
		t.Fatalf("refreshed figures read back as %+v", got)
	}
	// A provider type that no longer runs its VM here loses its warning.
	if err := s.RecordHostMemoryPressure(ctx, []string{"vz"}, pressure); err != nil {
		t.Fatal(err)
	}
	if got := read("local").HostMemoryPressure; got != nil {
		t.Fatalf("a pool of a type no longer local carries %+v", got)
	}
	if err := s.RecordHostMemoryPressure(ctx, local, pressure); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordHostMemoryPressure(ctx, local, nil); err != nil {
		t.Fatal(err)
	}
	if got := read("local").HostMemoryPressure; got != nil {
		t.Fatalf("a cleared warning reads back as %+v", got)
	}
}
