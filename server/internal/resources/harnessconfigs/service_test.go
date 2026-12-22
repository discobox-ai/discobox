package harnessconfigs_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/harnessdefs"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/harnessconfigs"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

func newBindingService(t *testing.T) (*harnessconfigs.Service, *store.Store, string) {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	if err := db.Write.WithContext(ctx).Create(&model.Project{
		ID: "project-1", OwnerUserID: "user-1", Name: "Project",
	}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}
	st := store.New(db.Write, db.Read)
	config := &model.HarnessConfig{ProjectID: "project-1", Slug: "codex", Name: "Codex", RunCommand: []string{"codex"}}
	if err := st.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatalf("create harness config: %v", err)
	}
	return harnessconfigs.NewService(st, harnessdefs.References{}, false, aloneServers{}), st, config.ID
}

// aloneServers is a server with no other sharing its database.
type aloneServers struct{}

func (aloneServers) MembersBelow(context.Context, int) ([]string, error) { return nil, nil }

func conflict(t *testing.T, err error) {
	t.Helper()
	var statusErr interface{ StatusCode() int }
	if !errors.As(err, &statusErr) || statusErr.StatusCode() != http.StatusConflict {
		t.Fatalf("err = %v, want 409", err)
	}
}

// Every harness can run, so the project default can be reset in place: it
// stays the default, back at its bundle's defaults (ADR 26-11-02-152 §3).
func TestResetDefaultHarnessConfigKeepsItTheDefault(t *testing.T) {
	ctx := context.Background()
	svc, st, configID := newBindingService(t)

	if _, err := svc.SetDefaultHarnessConfig(ctx, "project-1", configID); err != nil {
		t.Fatalf("set default: %v", err)
	}
	if _, err := svc.ResetHarnessConfig(ctx, "project-1", configID, false); err != nil {
		t.Fatalf("reset the default: %v", err)
	}
	project, err := st.GetProject(ctx, "project-1")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	if project.DefaultHarnessConfigID != configID {
		t.Fatalf("default = %q, want %q kept", project.DefaultHarnessConfigID, configID)
	}
}

// Unsetting a config that is not the project default is refused so the intent is
// unambiguous.
func TestUnsetDefaultHarnessConfigRequiresDefault(t *testing.T) {
	ctx := context.Background()
	svc, _, configID := newBindingService(t)

	_, err := svc.UnsetDefaultHarnessConfig(ctx, "project-1", configID)
	conflict(t, err)
}

func TestDeleteDefaultHarnessConfigClearsProjectDefault(t *testing.T) {
	ctx := context.Background()
	svc, st, configID := newBindingService(t)

	project, err := st.GetProject(ctx, "project-1")
	if err != nil {
		t.Fatalf("get project: %v", err)
	}
	project.DefaultHarnessConfigID = configID
	if err := st.UpsertProject(ctx, project); err != nil {
		t.Fatalf("set default harness config: %v", err)
	}

	if err := svc.DeleteHarnessConfig(ctx, project.ID, configID); err != nil {
		t.Fatalf("delete default harness config: %v", err)
	}

	project, err = st.GetProject(ctx, project.ID)
	if err != nil {
		t.Fatalf("get project after delete: %v", err)
	}
	if project.DefaultHarnessConfigID != "" {
		t.Fatalf("default harness config ID = %q, want empty", project.DefaultHarnessConfigID)
	}
	if _, err := st.GetHarnessConfig(ctx, project.ID, configID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("get deleted harness config = %v, want not found", err)
	}
}

// What save-back saved is in columns only the move writes (ADR 26-12-18-506
// §3): a person's write of the config leaves them as they were, so a stale
// read can neither drop what the move has yet to take nor put it back.
func TestAPersonsWriteLeavesTheSavedColumns(t *testing.T) {
	ctx := context.Background()
	svc, st, configID := newBindingService(t)
	const saved = `[{"path":".claude.json","content":"saved"}]`
	if err := st.Transaction(ctx, func(_ *store.Store, db *gorm.DB) error {
		return db.Exec("UPDATE harness_configs SET file_overrides = '[]', configured_files = ?, configured_secret_ids = ? WHERE id = ?", saved, `["sec-1"]`, configID).Error
	}); err != nil {
		t.Fatal(err)
	}
	config, err := st.GetHarnessConfig(ctx, "project-1", configID)
	if err != nil {
		t.Fatal(err)
	}
	body := services.UpdateHarnessConfigBody{Revision: config.Revision}
	body.SetFileOverrides(apigen.NewOptNilHarnessConfigFileArray([]apimodel.HarnessConfigFile{{Path: ".claude.json", Content: "mine"}}))
	if _, err := svc.UpdateHarnessConfig(ctx, "project-1", configID, body); err != nil {
		t.Fatalf("update harness config: %v", err)
	}
	updated, err := st.GetHarnessConfig(ctx, "project-1", configID)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated.SavedFiles) != 1 || updated.SavedFiles[0].Content != "saved" || len(updated.SavedSecretIDs) != 1 {
		t.Fatalf("saved files %+v, secrets %v, want both as they were", updated.SavedFiles, updated.SavedSecretIDs)
	}
	if len(updated.FileOverrides) != 1 || updated.FileOverrides[0].Content != "mine" {
		t.Fatalf("overrides = %+v, want the person's file", updated.FileOverrides)
	}
}

// A rename to a name another config in the project holds is refused as a
// conflict naming the name, never as the unique index's raw refusal.
func TestRenameHarnessConfigToTakenNameConflicts(t *testing.T) {
	ctx := context.Background()
	svc, st, configID := newBindingService(t)
	other := &model.HarnessConfig{ProjectID: "project-1", Slug: "claude", Name: "Claude", RunCommand: []string{"claude"}}
	if err := st.CreateHarnessConfig(ctx, other); err != nil {
		t.Fatalf("create second harness config: %v", err)
	}
	config, err := st.GetHarnessConfig(ctx, "project-1", configID)
	if err != nil {
		t.Fatalf("get harness config: %v", err)
	}

	body := services.UpdateHarnessConfigBody{Revision: config.Revision}
	body.SetName(apigen.NewOptString("Claude"))
	_, err = svc.UpdateHarnessConfig(ctx, "project-1", configID, body)
	conflict(t, err)
	if want := `harness config name "Claude" already in use`; err.Error() != want {
		t.Fatalf("err = %q, want %q", err, want)
	}
}
