package store_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/internal/originkey"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestGetSandboxWithGeneration(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	sandbox := &model.Sandbox{
		ID:              "sandbox-1",
		ProjectID:       "project-1",
		PoolID:          "pool-1",
		CreatedByUserID: "user-1",
		Name:            "alpha",
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	got, err := s.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID, store.WithGeneration(sandbox.Generation))
	if err != nil {
		t.Fatalf("get matching generation: %v", err)
	}
	if got.ID != sandbox.ID {
		t.Fatalf("sandbox id = %q, want %q", got.ID, sandbox.ID)
	}

	if _, err := s.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID, store.WithGeneration(sandbox.Generation+1)); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("get stale generation error = %v, want ErrGenerationConflict", err)
	}

	sandbox.Name = "renamed"
	if err := s.UpdateSandbox(ctx, sandbox, store.WithGeneration(sandbox.Generation)); err != nil {
		t.Fatalf("update matching generation: %v", err)
	}

	sandbox.Name = "stale"
	if err := s.UpdateSandbox(ctx, sandbox, store.WithGeneration(sandbox.Generation+1)); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("update stale generation error = %v, want ErrGenerationConflict", err)
	}

	if err := s.DeleteSandbox(ctx, sandbox.ProjectID, sandbox.ID, store.WithGeneration(sandbox.Generation+1)); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("delete stale generation error = %v, want ErrGenerationConflict", err)
	}
	if _, err := s.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID); err != nil {
		t.Fatalf("get sandbox after stale delete: %v", err)
	}
}

func TestListSandboxesFiltersBySourceRoot(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	newSandbox := func(id, sourceRoot string) *model.Sandbox {
		sandbox := &model.Sandbox{
			ID:              id,
			ProjectID:       "project-1",
			PoolID:          "pool-1",
			CreatedByUserID: "user-1",
			Name:            id,
		}
		if sourceRoot != "" {
			sandbox.Source = &model.GitSource{Kind: "git", LocalDirectory: &sourceRoot}
			sandbox.SourceRoot = &sourceRoot
		}
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", id, err)
		}
		return sandbox
	}
	newSandbox("sandbox-1", "/src/alpha")
	newSandbox("sandbox-2", "/src/beta")
	newSandbox("sandbox-3", "")

	matching, err := s.ListSandboxes(ctx, "project-1", "/src/alpha", nil, "")
	if err != nil {
		t.Fatalf("list sandboxes by source root: %v", err)
	}
	if len(matching) != 1 || matching[0].ID != "sandbox-1" {
		t.Fatalf("sandboxes for /src/alpha = %v, want only sandbox-1", sandboxIDs(matching))
	}

	all, err := s.ListSandboxes(ctx, "project-1", "", nil, "")
	if err != nil {
		t.Fatalf("list all sandboxes: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("unfiltered sandboxes = %v, want all three", sandboxIDs(all))
	}
}

// Sandboxes created at the same moment list in ID order, on every database, so
// the API answers one order however the rows were written.
func TestListSandboxesBreaksCreationTiesByID(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	createdAt := time.Date(2026, 12, 9, 23, 55, 25, 0, time.UTC)
	for _, id := range []string{"sandbox-c", "sandbox-a", "sandbox-b"} {
		sandbox := &model.Sandbox{
			ID:              id,
			ProjectID:       "project-1",
			PoolID:          "pool-1",
			CreatedByUserID: "user-1",
			Name:            id,
			CreatedAt:       createdAt,
		}
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", id, err)
		}
	}

	listed, err := s.ListSandboxes(ctx, "project-1", "", nil, "")
	if err != nil {
		t.Fatalf("list sandboxes: %v", err)
	}
	if got, want := sandboxIDs(listed), []string{"sandbox-a", "sandbox-b", "sandbox-c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("sandboxes = %v, want %v", got, want)
	}
}

// The origin key files a sandbox under its host and where its source came from
// (ADR 0111): the same directory on two machines is two places, and a listing
// may ask for several at once — which is how `discobox ls` takes this
// machine's sandboxes with no source alongside the directory's own.
func TestListSandboxesFiltersByOriginKeys(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	const hostA, hostB = "host_aaaaaaaaaaaaaaaa", "host_bbbbbbbbbbbbbbbb"

	newSandbox := func(id, hostID, root string) {
		sandbox := &model.Sandbox{
			ID:              id,
			ProjectID:       "project-1",
			PoolID:          "pool-1",
			CreatedByUserID: "user-1",
			Name:            id,
		}
		if root != "" {
			sandbox.Source = &model.GitSource{Kind: "git", LocalDirectory: &root}
		}
		if hostID != "" {
			sandbox.Origin = &model.Origin{HostID: hostID}
			key := model.SandboxOriginKey(sandbox.Origin, sandbox.Source)
			sandbox.OriginKey = &key
		}
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox %s: %v", id, err)
		}
	}
	newSandbox("sandbox-1", hostA, "/src/alpha")
	newSandbox("sandbox-2", hostA, "/src/beta")
	// Same directory as sandbox-1, different machine.
	newSandbox("sandbox-3", hostB, "/src/alpha")
	// No source: filed under its host alone.
	newSandbox("sandbox-4", hostA, "")
	// No origin: filed under nothing.
	newSandbox("sandbox-5", "", "/src/alpha")

	listed := func(keys ...string) map[string]bool {
		t.Helper()
		sandboxes, err := s.ListSandboxes(ctx, "project-1", "", keys, "")
		if err != nil {
			t.Fatalf("list sandboxes by origin keys %v: %v", keys, err)
		}
		ids := map[string]bool{}
		for _, id := range sandboxIDs(sandboxes) {
			ids[id] = true
		}
		return ids
	}

	if got := listed(originkey.Of(hostA, "/src/alpha")); len(got) != 1 || !got["sandbox-1"] {
		t.Fatalf("sandboxes for host_a /src/alpha = %v, want only sandbox-1", got)
	}
	if got := listed(originkey.Of(hostA, "/src/alpha"), originkey.Host(hostA)); len(got) != 2 || !got["sandbox-1"] || !got["sandbox-4"] {
		t.Fatalf("sandboxes for host_a /src/alpha and host_a's own = %v, want sandbox-1 and sandbox-4", got)
	}
	if got := listed(); len(got) != 5 {
		t.Fatalf("unfiltered sandboxes = %v, want all five", got)
	}
}

// Origin survives the JSON round trip through the serializer column, so a
// listing can show where a sandbox came from.
func TestCreateSandboxPersistsOrigin(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")

	want := &model.Origin{
		HostID:   "host_aaaaaaaaaaaaaaaa",
		Hostname: "laptop",
		User:     "darren",
	}
	key := model.SandboxOriginKey(want, nil)
	if err := s.CreateSandbox(ctx, &model.Sandbox{
		ID:              "sandbox-1",
		ProjectID:       "project-1",
		PoolID:          "pool-1",
		CreatedByUserID: "user-1",
		Name:            "sandbox-1",
		Origin:          want,
		OriginKey:       &key,
	}); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	got, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if got.Origin == nil || *got.Origin != *want {
		t.Fatalf("origin = %+v, want %+v", got.Origin, want)
	}
}

func sandboxIDs(sandboxes []model.Sandbox) []string {
	ids := make([]string, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		ids = append(ids, sandbox.ID)
	}
	return ids
}

func TestGetResourcesByShortIDPrefix(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	project := &model.Project{ID: "proj_abc12345000000p1", OwnerUserID: "user-1", Name: "Project"}
	if err := s.UpsertProject(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if _, err := s.CreateProjectMemberIfNotExists(ctx, &model.ProjectMember{ProjectID: project.ID, UserID: "user-1", Role: "owner"}); err != nil {
		t.Fatalf("create project member: %v", err)
	}
	provider := &model.SandboxProviderInstance{ID: "prov_abc12345000000p2", ProjectID: project.ID, Type: "docker", Name: "provider"}
	if err := s.CreateSandboxProviderInstance(ctx, provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
	sandbox := &model.Sandbox{ID: "sbx_abc12345000000p3", ProjectID: project.ID, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sandbox"}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	gotProject, err := s.GetProject(ctx, "proj_abc12345")
	if err != nil || gotProject.ID != project.ID {
		t.Fatalf("short project = %#v err=%v", gotProject, err)
	}
	gotProvider, err := s.GetSandboxProviderInstance(ctx, project.ID, "prov_abc12345")
	if err != nil || gotProvider.ID != provider.ID {
		t.Fatalf("short provider = %#v err=%v", gotProvider, err)
	}
	gotSandbox, err := s.GetSandbox(ctx, project.ID, "sbx_abc12345")
	if err != nil || gotSandbox.ID != sandbox.ID {
		t.Fatalf("short sandbox = %#v err=%v", gotSandbox, err)
	}
	gotPool, err := s.GetPoolByID(ctx, "pool-1")
	if err != nil || gotPool.ID != "pool-1" {
		t.Fatalf("pool by id = %#v err=%v", gotPool, err)
	}
	ambiguous := &model.Sandbox{ID: "sbx_abc12345000000p5", ProjectID: project.ID, PoolID: "pool-1", CreatedByUserID: "user-1", Name: "ambiguous"}
	if err := s.CreateSandbox(ctx, ambiguous); err != nil {
		t.Fatalf("create ambiguous sandbox: %v", err)
	}
	if _, err := s.GetSandbox(ctx, project.ID, "sbx_abc12345"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ambiguous short sandbox error = %v, want not found", err)
	}
}

func TestSandboxSecretStateEncryptedAtRest(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, true)
	createTestPool(t, s, "project-1", "pool-1")
	plaintext := []byte("provider secret state")
	sandbox := &model.Sandbox{
		ID:              "sandbox-secret",
		ProjectID:       "project-1",
		PoolID:          "pool-1",
		CreatedByUserID: "user-1",
		Name:            "secret",
		SecretState:     plaintext,
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	var row struct {
		SecretState []byte
	}
	if err := db.Write.WithContext(ctx).
		Model(&model.Sandbox{}).
		Select("secret_state").
		Where("id = ?", sandbox.ID).
		Scan(&row).Error; err != nil {
		t.Fatalf("read raw secret state: %v", err)
	}
	if bytes.Equal(row.SecretState, plaintext) {
		t.Fatalf("raw secret state equals plaintext")
	}

	got, err := s.GetSandbox(ctx, sandbox.ProjectID, sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if bytes.Equal(got.SecretState, plaintext) {
		t.Fatalf("loaded secret state equals plaintext")
	}
	if !encryption.Sealed(got.SecretState) {
		t.Fatalf("loaded secret state is not sealed")
	}
	opened, err := s.OpenSandboxSecretState(ctx, got)
	if err != nil {
		t.Fatalf("open sandbox secret state: %v", err)
	}
	if !bytes.Equal(opened, plaintext) {
		t.Fatalf("opened secret state = %q, want %q", string(opened), string(plaintext))
	}

	sealed := append([]byte(nil), got.SecretState...)
	got.Name = "renamed secret"
	if err := s.UpdateSandbox(ctx, got); err != nil {
		t.Fatalf("update sandbox with sealed secret state: %v", err)
	}
	var updatedRow struct {
		SecretState []byte
	}
	if err := db.Write.WithContext(ctx).
		Model(&model.Sandbox{}).
		Select("secret_state").
		Where("id = ?", sandbox.ID).
		Scan(&updatedRow).Error; err != nil {
		t.Fatalf("read updated raw secret state: %v", err)
	}
	if !bytes.Equal(updatedRow.SecretState, sealed) {
		t.Fatalf("sealed secret state changed on metadata-only update")
	}
}

func TestUpdateSandboxAgentStatusRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{
		ID: "sandbox-status", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "status",
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	observedAt := time.Now().UTC().Truncate(time.Second)
	payload := model.RawJSON(`{"sessions":[{"state":"running"}]}`)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: payload, ObservedAt: observedAt}); err != nil {
		t.Fatalf("update agent status: %v", err)
	}

	got, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	report := reportsOf(t, s, sandbox.ID).Agent
	if string(report.Status) != string(payload) {
		t.Fatalf("agentStatus = %s, want %s", report.Status, payload)
	}
	if report.ObservedAt == nil || !report.ObservedAt.Equal(observedAt) {
		t.Fatalf("agentStatusObservedAt = %v, want %v", report.ObservedAt, observedAt)
	}
	// The generation-guarded desired-state contract is untouched by this write.
	if got.Generation != sandbox.Generation {
		t.Fatalf("generation = %d, want unchanged %d", got.Generation, sandbox.Generation)
	}
}

func TestUpdateSandboxAgentStatusUnknownSandboxReturnsNotFound(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: "does-not-exist", Status: model.RawJSON(`{}`), ObservedAt: time.Now().UTC()}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("update agent status for unknown sandbox = %v, want ErrNotFound", err)
	}
}

// TestUpdateSandboxAgentStatusComposesWithConcurrentFieldUpdates confirms the
// narrow status write and a plain UpdateSandbox call (each starting from its
// own fresh read, as any correct concurrent caller must) do not clobber each
// other's columns — the risk a whole-row Save from a *stale* read would
// otherwise create.
func TestUpdateSandboxAgentStatusComposesWithConcurrentFieldUpdates(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{
		ID: "sandbox-status", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "status",
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	observedAt := time.Now().UTC().Truncate(time.Second)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{"sessions":[]}`), ObservedAt: observedAt}); err != nil {
		t.Fatalf("update agent status: %v", err)
	}

	// A fresh read (as a correct reconciler would take) picks up the agent
	// status just written, so saving it back after an unrelated field change
	// must not lose it.
	fresh, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	fresh.Name = "renamed"
	if err := s.UpdateSandbox(ctx, fresh); err != nil {
		t.Fatalf("update sandbox name: %v", err)
	}

	got, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if got.Name != "renamed" {
		t.Fatalf("name = %q, want renamed", got.Name)
	}
	if report := reportsOf(t, s, sandbox.ID).Agent; report.ObservedAt == nil || !report.ObservedAt.Equal(observedAt) {
		t.Fatalf("agentStatusObservedAt = %v, want %v (must survive a concurrent field update from a fresh read)", report.ObservedAt, observedAt)
	}
}

// reportsOf is what the store holds of the last reports about a sandbox.
func reportsOf(t *testing.T, s *store.Store, sandboxID string) model.SandboxReports {
	t.Helper()
	reports, err := s.SandboxReports(t.Context(), sandboxID)
	if err != nil {
		t.Fatalf("read reports: %v", err)
	}
	return reports[sandboxID]
}

func newTestStore(t *testing.T) *store.Store {
	s, _ := newTestStoreWithDB(t, false)
	return s
}

// newTestStoreWithDB is a store over a fresh database, sealing with a local
// key when sealed is set.
func newTestStoreWithDB(t *testing.T, sealed bool) (*store.Store, *database.DB) {
	t.Helper()

	ctx := context.Background()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
	})
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}

	project := &model.Project{
		ID:          "project-1",
		OwnerUserID: "user-1",
		Name:        "Project",
	}
	if err := db.Write.WithContext(ctx).Create(project).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}

	if !sealed {
		return store.New(db.Write, db.Read), db
	}
	return store.New(db.Write, db.Read, store.WithKeyring(newTestKeyring(t, db))), db
}

func newTestKeyring(t *testing.T, db *database.DB) *encryption.Keyring {
	t.Helper()
	key, err := encryption.GenerateLocalKey()
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := encryption.New(context.Background(), config.EncryptionSettings{
		Provider: config.EncryptionLocal,
		Local:    config.LocalEncryptionSettings{Key: key},
	}, store.NewEncryptionKeys(db.Write, db.CurrentRead()))
	if err != nil {
		t.Fatal(err)
	}
	return keyring
}

// The reported access time only ever moves LastActiveAt forward: a late or
// re-delivered report cannot walk real activity back, and a report carrying
// no access leaves it alone.
func TestUpdateSandboxAgentStatusLastActiveOnlyMovesForward(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sandbox := &model.Sandbox{
		ID:              "sandbox-1",
		ProjectID:       "project-1",
		PoolID:          "pool-1",
		CreatedByUserID: "user-1",
		Name:            "sandbox-1",
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}

	first := time.Date(2026, 8, 13, 10, 0, 0, 0, time.UTC)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{}`), ObservedAt: first, LastActiveAt: &first}); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := reportsOf(t, s, sandbox.ID).Agent; got.LastActiveAt == nil || !got.LastActiveAt.Equal(first) {
		t.Fatalf("lastActiveAt = %v, want %v", got.LastActiveAt, first)
	}

	earlier := first.Add(-time.Hour)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{}`), ObservedAt: earlier, LastActiveAt: &earlier}); err != nil {
		t.Fatalf("update older: %v", err)
	}
	if got := reportsOf(t, s, sandbox.ID).Agent; !got.LastActiveAt.Equal(first) {
		t.Fatalf("lastActiveAt = %v, want unchanged %v", got.LastActiveAt, first)
	}

	later := first.Add(time.Hour)
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{}`), ObservedAt: later, LastActiveAt: &later}); err != nil {
		t.Fatalf("update newer: %v", err)
	}
	if got := reportsOf(t, s, sandbox.ID).Agent; !got.LastActiveAt.Equal(later) {
		t.Fatalf("lastActiveAt = %v, want %v", got.LastActiveAt, later)
	}

	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sandbox.ID, Status: model.RawJSON(`{}`), ObservedAt: later}); err != nil {
		t.Fatalf("update without access: %v", err)
	}
	if got := reportsOf(t, s, sandbox.ID).Agent; !got.LastActiveAt.Equal(later) {
		t.Fatalf("lastActiveAt = %v, want untouched %v", got.LastActiveAt, later)
	}
}

// A sandbox's power status is read by its project and its whole ID, and
// carries what the power-down rule reads.
func TestSandboxPowerStatusIsReadInItsProject(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	if err := s.CreateSandbox(ctx, &model.Sandbox{ID: "sandbox-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
		ProjectID: "project-1", SandboxID: "sandbox-1", Status: model.RawJSON(`{"autostop":{"idle":true}}`), ObservedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.Sandbox{}).Where("id = ?", "sandbox-1").Updates(map[string]any{
			"runtime_state": model.SandboxRuntimeStateRunning, "agent_status_earlier_run": true,
		}).Error
	}); err != nil {
		t.Fatal(err)
	}

	got, err := s.SandboxPowerStatus(ctx, "project-1", "sandbox-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.RuntimeState != model.SandboxRuntimeStateRunning || got.AgentFacts == nil || got.AgentFacts.PowerDown != model.SandboxPowerDownIdle || !got.AgentStatusEarlierRun {
		t.Errorf("power status = %q, %+v, earlier run %t", got.RuntimeState, got.AgentFacts, got.AgentStatusEarlierRun)
	}
	for _, key := range [][2]string{{"project-2", "sandbox-1"}, {"project-1", "sandbox"}} {
		if _, err := s.SandboxPowerStatus(ctx, key[0], key[1]); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%v: %v, want not found", key, err)
		}
	}
}

// Meta is recorded from two paths — the status report and a meta write the
// sandbox answered — so only a newer observation replaces an older one: a poll
// that read the file before a write must not undo the write by landing after
// it (ADR 0136). Like every observed column it survives a whole-row save from a
// read taken before it was written, and until the sandbox reports, the
// description is the one it was created with.
func TestUpdateSandboxMetaKeepsTheNewestObservation(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	seed := "created to fix the reaper"
	sandbox := &model.Sandbox{
		ID: "sandbox-meta", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "meta",
		Description: &seed,
	}
	if err := s.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	stale, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if stale.Description == nil || *stale.Description != seed || stale.MetaObservedAt != nil {
		t.Fatalf("before any report: description = %v, observed = %v; want the seed, unobserved", stale.Description, stale.MetaObservedAt)
	}

	written := time.Now().UTC().Truncate(time.Millisecond)
	reported := sandboxmeta.Meta{Name: "the reaper", Description: "fixing the reaper", Tags: map[string]string{"wip": "", "ticket": "ENG-12"}}
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, reported, written); err != nil {
		t.Fatalf("update meta: %v", err)
	}
	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{}, written.Add(-time.Second)); err != nil {
		t.Fatalf("update meta with an older observation: %v", err)
	}
	stale.Name = "renamed"
	if err := s.UpdateSandbox(ctx, stale); err != nil {
		t.Fatalf("update sandbox from a stale read: %v", err)
	}

	got, err := s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if got.Description == nil || *got.Description != reported.Description {
		t.Fatalf("description = %v, want %q", got.Description, reported.Description)
	}
	if !reflect.DeepEqual(got.Tags, reported.Tags) {
		t.Fatalf("tags = %v, want %v", got.Tags, reported.Tags)
	}
	// The name is the meta's, in a column of its own: the stale save above
	// moved the configured name and did not touch it.
	if got.MetaName == nil || *got.MetaName != reported.Name || got.Name != "renamed" {
		t.Fatalf("meta name = %v, configured name = %q; want %q and the configured one saved", got.MetaName, got.Name, reported.Name)
	}
	if got.MetaObservedAt == nil || !got.MetaObservedAt.Equal(written) {
		t.Fatalf("metaObservedAt = %v, want %v", got.MetaObservedAt, written)
	}

	if err := s.UpdateSandboxMeta(ctx, "project-1", sandbox.ID, sandboxmeta.Meta{}, written.Add(time.Second)); err != nil {
		t.Fatalf("update meta with a newer observation: %v", err)
	}
	got, err = s.GetSandbox(ctx, "project-1", sandbox.ID)
	if err != nil {
		t.Fatalf("get sandbox: %v", err)
	}
	if got.Description != nil || got.MetaName != nil || len(got.Tags) != 0 || got.MetaObservedAt == nil {
		t.Fatalf("meta = %v %v at %v, want none recorded as observed", got.Description, got.Tags, got.MetaObservedAt)
	}
}

func TestAgentReachabilityPreservesSampleAndRejectsLateFailures(t *testing.T) {
	ctx := t.Context()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	sb := &model.Sandbox{
		ID: "sandbox-status", ProjectID: "project-1", PoolID: "pool-1",
		CreatedByUserID: "user-1", Name: "status",
	}
	sb.SetState(model.SandboxStateReady)
	if err := s.CreateSandbox(ctx, sb); err != nil {
		t.Fatal(err)
	}
	// The pool's clock is behind the server. Its own power transition and
	// probe timestamps still order correctly.
	boot := time.Now().Add(-time.Hour).UTC()
	if _, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
		PoolID: "pool-1", BootID: "boot", Sequence: 1, ReportedAt: boot,
		Reports: []store.SandboxStateReport{{SandboxID: sb.ID, State: model.SandboxRuntimeStateRunning}},
	}); err != nil {
		t.Fatal(err)
	}
	sample := model.RawJSON(`{"sessions":[]}`)
	report := func(at time.Time, status model.RawJSON, unreachable string) error {
		return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: sb.ID, Status: status, ObservedAt: at, PoolID: "pool-1", ProbeAt: at, Unreachable: unreachable})
	}
	if err := report(boot.Add(time.Second), sample, ""); err != nil {
		t.Fatal(err)
	}
	failAt := boot.Add(30 * time.Second)
	if err := report(failAt, nil, "agent connection refused"); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSandbox(ctx, "project-1", sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DisplayState() != "degraded" || got.RuntimeMessage() == nil || *got.RuntimeMessage() != "agent connection refused" || !bytes.Equal(reportsOf(t, s, sb.ID).Agent.Status, sample) {
		t.Fatalf("outage projection: state=%s message=%v status=%s", got.DisplayState(), got.RuntimeMessage(), reportsOf(t, s, sb.ID).Agent.Status)
	}
	if err := report(failAt.Add(time.Second), sample, ""); err != nil {
		t.Fatal(err)
	}
	if err := report(failAt, nil, "late failure"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("late failure: %v", err)
	}
	got, err = s.GetSandbox(ctx, "project-1", sb.ID)
	if err != nil || got.DisplayState() != "running" || got.RuntimeMessage() != nil {
		t.Fatalf("recovery projection: %+v, %v", got, err)
	}
}
