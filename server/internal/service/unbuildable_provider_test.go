package service_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// A pool whose provider type this server cannot build, such as one whose
// provider was removed from the server, takes no new sandboxes: one placed
// there would never be built (ADR 26-12-03-800 §3).
func TestCreateSandboxOnAPoolWhoseProviderCannotBeBuiltIsRefused(t *testing.T) {
	ctx := context.Background()
	svc, _, appStore, projectID := newSandboxTestService(t, nil)
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-gone", ProjectID: projectID, Type: "digitalocean", Name: "Gone"}); err != nil {
		t.Fatal(err)
	}
	pool := &model.Pool{ID: "pool-gone", ProjectID: projectID, PoolManifest: model.PoolManifest{Name: "gone", ProviderInstanceID: "prov-gone"}}
	if err := appStore.CreatePool(ctx, pool); err != nil {
		t.Fatal(err)
	}

	_, err := svc.CreateSandbox(ctx, projectID, services.CreateSandboxBody{
		PoolId:      serverapi.NewOptString(pool.ID),
		HarnessName: serverapi.NewOptString("shell"),
		Config:      serverapi.NewOptSandboxCreateConfig(serverapi.SandboxCreateConfig{Name: serverapi.NewOptString("late")}),
	})
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusConflict || !strings.Contains(err.Error(), "Gone") {
		t.Fatalf("create on a pool whose provider cannot be built = %v, want a 409 naming the provider", err)
	}
	assigned, err := appStore.CountSandboxesForPool(ctx, projectID, pool.ID)
	if err != nil {
		t.Fatal(err)
	}
	if assigned != 0 {
		t.Fatalf("stored %d sandboxes on the pool, want none", assigned)
	}
}
