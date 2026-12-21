package sandboxes

import (
	"bytes"
	"errors"
	"net/http"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/sandboxexport"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A box's handle is held to services.CheckName on a create and on an update
// that edits it.
func TestSandboxHandleWithControlCharactersIsRefused(t *testing.T) {
	const bad = "Bad\x1b[31mName"
	ctx, svc, st, _ := transferFixture(t)
	configuredHarness(t, st, "codex", "Codex")
	svc.SetReleaseBundles(release(platformOld))
	create := func(name string) (string, error) {
		created, err := svc.CreateSandbox(ctx, "project-1", services.CreateSandboxBody{
			HarnessName: serverapi.NewOptString("codex"),
			Config:      serverapi.NewOptSandboxCreateConfig(serverapi.SandboxCreateConfig{Name: serverapi.NewOptString(name)}),
		})
		if err != nil {
			return "", err
		}
		return created.ID, nil
	}
	refused := func(what string, err error) {
		t.Helper()
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Errorf("%s = %v, want a 400 refusing the name", what, err)
		}
	}
	id, err := create("plain")
	if err != nil {
		t.Fatal(err)
	}
	_, err = create(bad)
	refused("create", err)
	_, err = svc.UpdateSandbox(ctx, "project-1", id, services.UpdateSandboxBody{
		Config: serverapi.NewOptSandboxUpdateConfig(serverapi.SandboxUpdateConfig{Name: serverapi.NewOptString(bad)}),
	})
	refused("update", err)
}

// An import's name, given or the archive's own, is held to the same check, and
// an archive of a box named before it imports under a new name.
func TestImportRefusesNameWithControlCharacters(t *testing.T) {
	const bad = "Bad\x1b[31mName"
	ctx, svc, st, _ := transferFixture(t)
	configuredHarness(t, st, "codex", "Codex")
	archive := exportArchive(t, func(m *sandboxexport.Manifest) { m.Sandbox.Name = bad }, map[string]string{"workspace/a": "a"})
	if _, err := svc.ImportSandbox(ctx, "project-1", bytes.NewReader(archive), services.SandboxImportOptions{Name: "renamed"}); err != nil {
		t.Fatalf("import under a new name: %v", err)
	}
	_, err := svc.ImportSandbox(ctx, "project-1", bytes.NewReader(archive), services.SandboxImportOptions{})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
		t.Fatalf("import = %v, want a 400 refusing the name", err)
	}
}
