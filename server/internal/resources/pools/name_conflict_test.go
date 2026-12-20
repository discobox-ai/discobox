package pools

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// A pool name is unique in its project: a create or a rename to a name
// another pool holds is refused as a conflict naming it, never with the
// database's constraint text.
func TestPoolNameTakenIsAConflict(t *testing.T) {
	svc := newSizeFixture(t)
	ctx := context.Background()
	if _, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{Name: "work", ProviderInstanceId: "prov-unsized"}); err != nil {
		t.Fatal(err)
	}
	other, err := svc.CreatePool(ctx, "project-1", services.CreatePoolBody{Name: "play", ProviderInstanceId: "prov-unsized"})
	if err != nil {
		t.Fatal(err)
	}
	wantConflict := func(what string, err error) {
		t.Helper()
		var status apperrors.StatusError
		if !errors.As(err, &status) || status.Status != http.StatusConflict || !strings.Contains(err.Error(), `"work"`) || strings.Contains(err.Error(), "constraint") {
			t.Fatalf("%s = %v, want a 409 naming \"work\" without the constraint", what, err)
		}
	}
	_, err = svc.CreatePool(ctx, "project-1", services.CreatePoolBody{Name: "work", ProviderInstanceId: "prov-unsized"})
	wantConflict("create with a taken name", err)
	_, err = svc.UpdatePool(ctx, "project-1", other.ID, services.UpdatePoolBody{Name: apigen.NewOptString("work")})
	wantConflict("rename to a taken name", err)
}
