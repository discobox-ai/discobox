package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A box's handle (config.name, not its meta name) is checked when an update
// edits it the way it is on a create: a taken one is a 409 naming it, an empty
// one a 400, and keeping its own is no conflict.
func TestUpdateSandboxHandleIsCheckedAsCreateChecksIt(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	first := eligibleSandbox(t, st, "", codexBundle, codexBundleV1)
	second := eligibleSandbox(t, st, "", codexBundle, codexBundleV1)

	setHandle := func(name string) services.UpdateSandboxBody {
		return services.UpdateSandboxBody{Config: serverapi.NewOptSandboxUpdateConfig(serverapi.SandboxUpdateConfig{
			Name: serverapi.NewOptString(name),
		})}
	}
	status := func(err error) int {
		var statusErr interface{ StatusCode() int }
		if errors.As(err, &statusErr) {
			return statusErr.StatusCode()
		}
		return 0
	}

	_, err := svc.UpdateSandbox(ctx, "project-1", second.ID, setHandle(first.Name))
	if status(err) != http.StatusConflict || !strings.Contains(err.Error(), fmt.Sprintf("a sandbox named %q already exists in this project", first.Name)) {
		t.Fatalf("a taken handle: err = %v (status %d), want 409 naming %q", err, status(err), first.Name)
	}

	_, err = svc.UpdateSandbox(ctx, "project-1", second.ID, setHandle(""))
	if status(err) != http.StatusBadRequest {
		t.Fatalf("an empty handle: err = %v (status %d), want 400", err, status(err))
	}

	if _, err := svc.UpdateSandbox(ctx, "project-1", second.ID, setHandle(second.Name)); err != nil {
		t.Fatalf("keeping its own handle: err = %v, want none", err)
	}
}
