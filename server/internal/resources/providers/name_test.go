package providers_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A provider's name is checked on a create and on an update: what one caller
// names a provider, another's terminal prints.
func TestProviderNameWithControlCharactersIsRefused(t *testing.T) {
	const bad = "Bad\x1b[31mName"
	ctx := context.Background()
	svc, appStore := newImmutableFixture(t)
	refused := func(what string, err error) {
		t.Helper()
		var status apperrors.StatusError
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Errorf("%s = %v, want a 400 refusing the name", what, err)
		}
	}
	_, err := svc.CreateSandboxProviderInstance(ctx, "project-1", services.CreateSandboxProviderInstanceBody{
		Type: "machines", Name: bad, Config: []byte(`{"driver":"boxd","size":"s"}`),
	})
	refused("create", err)
	_, err = svc.UpdateSandboxProviderInstance(ctx, "project-1", "provider-1", services.UpdateSandboxProviderInstanceBody{
		Name: serverapi.NewOptString(bad),
	})
	refused("update", err)
	stored, err := appStore.GetSandboxProviderInstance(ctx, "project-1", "provider-1")
	if err != nil || stored.Name != "machines" {
		t.Errorf("stored provider = %+v, %v; want its name unchanged", stored, err)
	}
}
