package harnessconfigs

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// saveBackEra writes what a server of a release with save-back left on a
// config: the columns this release only reads, so only SQL writes them here.
func saveBackEra(t *testing.T, st *store.Store, configID, files, secretIDs, saveBack string) {
	t.Helper()
	if err := st.Transaction(context.Background(), func(_ *store.Store, db *gorm.DB) error {
		return db.Exec("UPDATE harness_configs SET configured_files = ?, configured_secret_ids = ?, save_back = ?, credentials = NULL WHERE id = ?",
			nullable(files), nullable(secretIDs), nullable(saveBack), configID).Error
	}); err != nil {
		t.Fatal(err)
	}
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// codexSaveBack is the save_back column a codex config held: its credential
// documents beside the rest of save-back, which nothing reads now.
const codexSaveBack = `{"version":1,"watch":["~/.codex"],"exportCommand":["/x"],"handoffCommand":["/y"],` +
	`"providers":[{"id":"openai","envName":"OPENAI_API_KEY","types":["token"]}],` +
	`"credentialFiles":["~/.codex/auth.json"],"credentialSettings":[{"path":"~/.codex/auth.json","format":"json","fields":{"OPENAI_API_KEY":"secret"}}]}`

var codexCredentials = harnesscred.Declaration{
	CredentialFiles:    []string{"~/.codex/auth.json"},
	CredentialSettings: []harnesscred.Setting{{Path: "~/.codex/auth.json", Format: "json", Fields: map[string]string{"OPENAI_API_KEY": "secret"}}},
}

// movedFixture is a split config with a person's file, saved files at the
// person's path and at a free one, a saved login bound at its variable, and
// its save-back's credential documents.
func movedFixture(t *testing.T) (*Service, *model.HarnessConfig, *model.Secret) {
	t.Helper()
	ctx := context.Background()
	st := newTestStore(t)
	cfg := &model.HarnessConfig{
		ProjectID: "project-1", Slug: "codex", Name: "Codex", Bundle: "example.com/codex:v1", BundleDigest: "sha256:one",
		Files:         []model.HarnessConfigFile{{Path: ".codex/config.toml", Content: "bundle"}},
		FileOverrides: []model.HarnessConfigFile{{Path: ".codex/config.toml", Content: "mine"}},
		Secrets:       []model.HarnessConfigSecret{{Name: "OPENAI_API_KEY"}},
	}
	if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	login := &model.Secret{ProjectID: "project-1", Name: "OPENAI_API_KEY", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"api.openai.com"}}}, EncryptedValue: []byte(`{"token":"saved"}`)}
	if err := st.CreateSecret(ctx, login); err != nil {
		t.Fatal(err)
	}
	if err := putHarnessBinding(ctx, st, harnessBinding{ProjectID: "project-1", HarnessConfigID: cfg.ID, EnvName: "OPENAI_API_KEY", SecretID: login.ID}); err != nil {
		t.Fatal(err)
	}
	saveBackEra(t, st, cfg.ID,
		`[{"path":".codex/config.toml","content":"saved"},{"path":".codex/auth.json","content":"{\"OPENAI_API_KEY\":{\"$secret\":\"OPENAI_API_KEY\"}}"}]`,
		`["`+login.ID+`"]`, codexSaveBack)
	cfg, err := st.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	return &Service{store: st, inspector: &stubInspector{}, servers: aloneServers{}}, cfg, login
}

type aloneServers struct{}

func (aloneServers) MembersBelow(context.Context, int) ([]string, error) { return nil, nil }

// Until it is moved, a config delivers what save-back saved as it did, and
// then the move takes it: a saved file at a free path joins the person's
// files, one at a path the person overrode is dropped, the saved login stays
// bound as it was, and the credential documents become the config's own. The
// move is one write, under the revision it read, and a second pass finds
// nothing to write (ADR 26-12-18-506 §3).
func TestTheMoveTakesWhatSaveBackSaved(t *testing.T) {
	ctx := context.Background()
	s, before, login := movedFixture(t)
	if !reflect.DeepEqual(before.CredentialDeclaration(), codexCredentials) || len(before.SavedFiles) != 2 {
		t.Fatalf("before the move: credentials %+v, saved files %+v; want save-back's delivered", before.CredentialDeclaration(), before.SavedFiles)
	}

	if err := s.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.store.GetHarnessConfig(ctx, "project-1", before.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "overrides", got.FileOverrides, []model.HarnessConfigFile{
		{Path: ".codex/config.toml", Content: "mine"},
		{Path: ".codex/auth.json", Content: `{"OPENAI_API_KEY":{"$secret":"OPENAI_API_KEY"}}`},
	})
	if got.SavedFiles != nil || got.SavedSecretIDs != nil {
		t.Fatalf("saved files %+v, secrets %+v; want both emptied", got.SavedFiles, got.SavedSecretIDs)
	}
	if got.Credentials == nil || !reflect.DeepEqual(*got.Credentials, codexCredentials) {
		t.Fatalf("credentials = %+v, want save-back's", got.Credentials)
	}
	if got.SavedSaveBack == nil {
		t.Fatal("save_back was cleared, want it left for an older server")
	}
	if got.Revision != before.Revision+1 {
		t.Fatalf("revision = %d, want one write past %d", got.Revision, before.Revision)
	}
	if bound := configBinding(t, s.store, got, "OPENAI_API_KEY"); bound != login.ID {
		t.Fatalf("binding = %q, want the saved login kept", bound)
	}

	if err := s.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	again, err := s.store.GetHarnessConfig(ctx, "project-1", before.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.Revision != got.Revision {
		t.Fatal("a pass with nothing to move wrote the config")
	}

	// A write from a read before the move, on this server or an older one,
	// is refused, so it can neither drop the moved files nor put the saved
	// ones back.
	if err := s.store.UpdateHarnessConfig(ctx, before); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("stale write = %v, want a conflict", err)
	}

	// A plain reset keeps all of it.
	reset, err := s.ResetHarnessConfig(ctx, "project-1", before.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(reset.FileOverrides) != 2 {
		t.Fatalf("files after reset = %+v, want the moved ones kept", reset.FileOverrides)
	}
	if _, err := s.store.GetSecret(ctx, "project-1", login.ID); err != nil {
		t.Fatalf("saved login after reset: %v", err)
	}
}

// A config a server of this release has snapshotted keeps its own credential
// documents, even an empty set, over what save-back held.
func TestTheMoveKeepsACredentialDeclarationOfTheConfigsOwn(t *testing.T) {
	ctx := context.Background()
	s, cfg, _ := movedFixture(t)
	cfg.Credentials = &harnesscred.Declaration{}
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Credentials == nil || !got.Credentials.Empty() {
		t.Fatalf("credentials = %+v, want the config's own empty set", got.Credentials)
	}
}

// An older server in a rolling upgrade keeps saving into the old columns
// after this one started; the move repeats while it is live, and once more
// after it leaves, and takes what it saved.
func TestTheMoveRepeatsWhileAnOlderServerSaves(t *testing.T) {
	ctx := context.Background()
	s, cfg, _ := movedFixture(t)
	interval := moveInterval
	moveInterval = 10 * time.Millisecond
	t.Cleanup(func() { moveInterval = interval })
	servers := &leavingServers{passes: 3}
	s.servers = servers
	servers.onAsk = func(asked int) {
		if asked == 2 {
			// The older server's save, after this one's first passes.
			saveBackEra(t, s.store, cfg.ID, `[{"path":".codex/later.json","content":"later"}]`, "", codexSaveBack)
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.KeepMovingSavedHarnessData(ctx)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the move did not stop once the older server left")
	}
	got, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(got.FileOverrides, ".codex/later.json") || got.SavedFiles != nil {
		t.Fatalf("overrides %+v, saved %+v; want the older server's save moved", got.FileOverrides, got.SavedFiles)
	}
}

// The pass before the older server is seen gone may have read a config
// before that server's last save, so one more pass follows.
func TestTheMovePassesOnceMoreAfterTheOlderServerLeaves(t *testing.T) {
	ctx := context.Background()
	s, cfg, _ := movedFixture(t)
	interval := moveInterval
	moveInterval = 10 * time.Millisecond
	t.Cleanup(func() { moveInterval = interval })
	// An older server's queued acknowledgment, which no server claims once
	// it has left.
	if err := s.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return reconcile.MarkTx(ctx, tx, "harnessConfig", "project-1/"+cfg.ID)
	}); err != nil {
		t.Fatal(err)
	}
	servers := &leavingServers{passes: 1}
	s.servers = servers
	servers.onAsk = func(asked int) {
		if asked == 2 {
			// Saved after the pass that ran, by a server now gone.
			saveBackEra(t, s.store, cfg.ID, `[{"path":".codex/last.json","content":"last"}]`, "", codexSaveBack)
		}
	}
	s.KeepMovingSavedHarnessData(ctx)
	got, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !containsPath(got.FileOverrides, ".codex/last.json") || got.SavedFiles != nil {
		t.Fatalf("overrides %+v, saved %+v; want the last save moved", got.FileOverrides, got.SavedFiles)
	}
	if servers.asked != 2 {
		t.Fatalf("asked about older servers %d times, want 2", servers.asked)
	}
	var queued int64
	if err := s.store.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Table("reconcile_dirty").Where("resource_type = ?", "harnessConfig").Count(&queued).Error
	}); err != nil {
		t.Fatal(err)
	}
	if queued != 0 {
		t.Fatalf("%d save-back acknowledgments still queued, want none once no older server is live", queued)
	}
}

// leavingServers names an older member for the first passes asks, then none.
type leavingServers struct {
	mu     sync.Mutex
	asked  int
	passes int
	onAsk  func(asked int)
}

func (l *leavingServers) MembersBelow(_ context.Context, level int) ([]string, error) {
	if level != model.ServerLevelNoSaveBack {
		return nil, errors.New("asked about another level")
	}
	l.mu.Lock()
	l.asked++
	asked := l.asked
	l.mu.Unlock()
	if l.onAsk != nil {
		l.onAsk(asked)
	}
	if asked <= l.passes {
		return []string{"older"}, nil
	}
	return nil, nil
}

func containsPath(files []model.HarnessConfigFile, path string) bool {
	for _, file := range files {
		if file.Path == path {
			return true
		}
	}
	return false
}

// labelsInspector answers a bundle with raw labels, as a registry would,
// whatever keys they hold.
type labelsInspector struct {
	digest string
	labels map[string]string
}

func (l labelsInspector) InspectBundle(_ context.Context, _ string, admit func(map[string]string) error) (bundleInspection, error) {
	if err := admit(l.labels); err != nil {
		return bundleInspection{}, err
	}
	return bundleInspection{Digest: l.digest, Labels: l.labels}, nil
}

// A config never split keeps a person's files in Files beside the bundle's.
// The move splits it first, against the files of the bundle it is pinned to,
// read leniently enough that a bundle still declaring saveBack answers, then
// moves the saved files in.
func TestTheMoveSplitsAConfigNeverSplit(t *testing.T) {
	ctx := context.Background()
	s, cfg, _ := movedFixture(t)
	unsplit(t, s, cfg.ID)
	cfg, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Files = []model.HarnessConfigFile{{Path: ".codex/config.toml", Content: "bundle"}, {Path: ".config/mine", Content: "mine"}}
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	s.inspector = labelsInspector{digest: "sha256:one", labels: map[string]string{
		harness.ImageLabel: `{"apiVersion":"discobox.io/v1","harness":{"id":"codex","files":[{"path":".codex/config.toml","content":"bundle"}],"saveBack":{"version":1}}}`,
	}}
	if err := s.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "files", got.Files, []model.HarnessConfigFile{{Path: ".codex/config.toml", Content: "bundle"}})
	wantFiles(t, "overrides", got.FileOverrides, []model.HarnessConfigFile{
		{Path: ".config/mine", Content: "mine"},
		{Path: ".codex/config.toml", Content: "saved"},
		{Path: ".codex/auth.json", Content: `{"OPENAI_API_KEY":{"$secret":"OPENAI_API_KEY"}}`},
	})
}

// A config never split whose pinned bundle can't be read waits, as it was:
// its saved files are still delivered over its Files until a pass can
// split it. One registered before bundles has no bundle files, so every file
// is a person's.
func TestTheMoveWaitsOnABundleItCannotRead(t *testing.T) {
	ctx := context.Background()
	s, cfg, _ := movedFixture(t)
	unsplit(t, s, cfg.ID)
	s.inspector = unavailableInspector{err: errors.New("registry down")}
	if err := s.MoveSavedHarnessData(ctx); err == nil {
		t.Fatal("the pass hid a config it could not move")
	}
	got, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.FileOverrides != nil || len(got.SavedFiles) != 2 || got.Revision != cfg.Revision {
		t.Fatalf("overrides %+v, saved %+v, revision %d; want the config as it was", got.FileOverrides, got.SavedFiles, got.Revision)
	}

	got.Bundle, got.BundleDigest = "", ""
	if err := s.store.UpdateHarnessConfig(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := s.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	moved, err := s.store.GetHarnessConfig(ctx, "project-1", cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The saved config.toml overlaid the person's at delivery, so it is the
	// one the person keeps.
	wantFiles(t, "files", moved.Files, nil)
	wantFiles(t, "overrides", moved.FileOverrides, []model.HarnessConfigFile{
		{Path: ".codex/config.toml", Content: "saved"},
		{Path: ".codex/auth.json", Content: `{"OPENAI_API_KEY":{"$secret":"OPENAI_API_KEY"}}`},
	})
	if moved.SavedFiles != nil {
		t.Fatalf("saved %+v; want none left", moved.SavedFiles)
	}
}

// The reseed of a built-in also splits a config never split, before the move
// reaches it. A saved file overlaid the person's file at the same path, so the
// split leaves that path to it, and the move keeps the saved content.
func TestASplitBeforeTheMoveKeepsASavedFileOverThePersonsBeneathIt(t *testing.T) {
	ctx := context.Background()
	svc, inspector, config := seededClaude(t)
	svc.servers = aloneServers{}
	unsplit(t, svc, config.ID)
	config, err := svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	config.Files = append(config.Files,
		model.HarnessConfigFile{Path: ".config/x.txt", Content: "mine"},
		model.HarnessConfigFile{Path: ".config/y.txt", Content: "mine too"})
	if err := svc.store.UpdateHarnessConfig(ctx, config); err != nil {
		t.Fatal(err)
	}
	saveBackEra(t, svc.store, config.ID, `[{"path":".config/x.txt","content":"saved"}]`, "", "")

	inspector.byImage[overridesBundle] = claudeBundle("sha256:two", `{"v":2}`)
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("reseed: %v", err)
	}
	split, err := svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "overrides after the split", split.FileOverrides, []model.HarnessConfigFile{{Path: ".config/y.txt", Content: "mine too"}})

	if err := svc.MoveSavedHarnessData(ctx); err != nil {
		t.Fatal(err)
	}
	moved, err := svc.store.GetHarnessConfig(ctx, "project-1", config.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantFiles(t, "overrides after the move", moved.FileOverrides, []model.HarnessConfigFile{
		{Path: ".config/y.txt", Content: "mine too"},
		{Path: ".config/x.txt", Content: "saved"},
	})
}
