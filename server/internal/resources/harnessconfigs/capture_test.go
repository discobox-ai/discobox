package harnessconfigs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/harnesscapture"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

func captureFixture(t *testing.T) (*Service, *model.HarnessConfig, harnesscapture.Candidate) {
	t.Helper()
	return captureFixtureStore(t, newTestStore(t))
}
func captureFixtureStore(t *testing.T, st *store.Store) (*Service, *model.HarnessConfig, harnesscapture.Candidate) {
	t.Helper()
	ctx := context.Background()
	cfg := &model.HarnessConfig{ID: "hc-capture", ProjectID: "project-1", Name: "Capture", ManifestDigest: "sha256:fixture", SaveBack: &harnesscapture.Definition{Version: 1, Watch: []string{"~/.fixture"}, ExportCommand: []string{"/bin/export"}, HandoffCommand: []string{"/bin/handoff"}, Providers: []harnesscapture.Provider{{ID: "fixture", EnvName: "API_TOKEN", Types: []string{"token"}, Host: "api.example.com", Routes: []harnesscapture.Route{{Hosts: []string{"api.example.com"}}}}}, Settings: []harnesscapture.Setting{{Path: "~/.fixture", Format: "json", Exclude: []string{"apiKey", "api_key", "env"}}}}}
	if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-capture", ProjectID: "project-1", Type: "docker", Name: "capture"}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreatePool(ctx, &model.Pool{ID: "pool-capture", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "capture", ProviderInstanceID: "prov-capture"}}); err != nil {
		t.Fatal(err)
	}
	box := &model.Sandbox{PoolID: "pool-capture", ID: "sbx-capture", ProjectID: "project-1", Name: "Capture", SandboxManifest: model.SandboxManifest{HarnessConfigID: &cfg.ID}}
	if err := st.CreateSandbox(ctx, box); err != nil {
		t.Fatal(err)
	}
	baseline, err := st.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	c := harnesscapture.Candidate{ID: "candidate-1", Baseline: baseline, WriteRevision: cfg.Revision, SecretRevisions: baseline.SecretRevisions, Files: []harnesscapture.FileChange{{Path: "~/.fixture", File: &harnesscapture.File{Path: "~/.fixture", Content: `{"model":"local"}`}}}, Credentials: []harnesscapture.Credential{{Provider: "fixture", EnvName: "API_TOKEN", Type: "token", LocalID: "fixture", Generation: "generation", Value: json.RawMessage(`{"token":"new-secret"}`)}}}
	return &Service{store: st, dirtier: stubDirtier{}}, cfg, c
}

func TestCaptureCommitsPatchSecretsAndReceiptIdempotently(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	receipt, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Baseline.ConfigRevision != cfg.Revision+1 {
		t.Fatal("revision did not advance")
	}
	stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored.ConfiguredFiles) != 1 || len(stored.ConfiguredSecretIDs) != 1 {
		t.Fatalf("missing committed assets: %+v", stored)
	}
	secret, err := s.store.GetSecret(ctx, cfg.ProjectID, stored.ConfiguredSecretIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	if len(secret.Routes) != 1 {
		t.Fatal("provider authority missing")
	}
	encoded, marshalErr := json.Marshal(receipt)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if bytes.Contains(encoded, []byte("new-secret")) {
		t.Fatal("receipt contains credential")
	}
	replay, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Baseline.ConfigRevision != receipt.Baseline.ConfigRevision {
		t.Fatal("replay mutated config")
	}
}

func TestCaptureOverwritesAfterSecretRefreshAndPreservesUserBinding(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	sec := &model.Secret{ProjectID: cfg.ProjectID, Name: "User token", Type: "token", EncryptedValue: []byte(`{"token":"original"}`)}
	if err := s.store.CreateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	if err := putHarnessBinding(ctx, s.store, harnessBinding{ProjectID: cfg.ProjectID, HarnessConfigID: cfg.ID, EnvName: "API_TOKEN", SecretID: sec.ID}); err != nil {
		t.Fatal(err)
	}
	baseline, err := s.store.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	c.Baseline = baseline
	c.SecretRevisions = baseline.SecretRevisions
	sec.EncryptedValue = []byte(`{"token":"refreshed"}`)
	if err := s.store.UpdateSecret(ctx, sec); err != nil {
		t.Fatal(err)
	}
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
		t.Fatal(err)
	}
	bindings, err := s.store.ListTargetUseBindings(ctx, cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bindings[0].SecretID == sec.ID {
		t.Fatal("hand-bound secret overwritten")
	}
	existing, err := s.store.GetSecret(ctx, cfg.ProjectID, sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if string(existing.EncryptedValue) != `{"token":"refreshed"}` {
		t.Fatal("hand-bound value changed")
	}
}
func TestHarnessConfigUpdateRejectsStaleSnapshot(t *testing.T) {
	s, cfg, _ := captureFixture(t)
	stale := *cfg
	if err := s.store.UpdateHarnessConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := s.store.UpdateHarnessConfig(context.Background(), &stale); !errors.Is(err, store.ErrGenerationConflict) {
		t.Fatalf("want CAS conflict: %v", err)
	}
}

func TestCaptureRollsBackAssetsWhenDeliveryPreparationFails(t *testing.T) {
	s, cfg, c := captureFixture(t)
	s.sandboxes = &failingCaptureRuntime{}
	if _, err := s.commitCapture(context.Background(), cfg.ProjectID, "sbx-capture", cfg.ID, c); err == nil {
		t.Fatal("wanted delivery failure")
	}
	stored, err := s.store.GetHarnessConfig(context.Background(), cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Revision != cfg.Revision || len(stored.ConfiguredFiles) != 0 || len(stored.ConfiguredSecretIDs) != 0 {
		t.Fatal("partial config commit")
	}
	bindings, err := s.store.ListTargetUseBindings(context.Background(), cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 0 {
		t.Fatal("partial credential binding")
	}
}

type failingCaptureRuntime struct{ stubSandboxRuntime }

func (*failingCaptureRuntime) MarkBindingHoldersDirtyTx(context.Context, *store.Store, *gorm.DB, string, []model.SecretBinding) error {
	return errors.New("injected transaction failure")
}

func TestCaptureRejectsCredentialHiddenInTemplate(t *testing.T) {
	s, cfg, c := captureFixture(t)
	cfg.SaveBack.CredentialFiles = []string{"~/.auth.json"}
	cfg.SaveBack.CredentialSettings = []harnesscapture.Setting{{Path: "~/.auth.json", Format: "json", Fields: map[string]string{"token": "secret"}}}
	if err := s.store.UpdateHarnessConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	c.WriteRevision = cfg.Revision
	c.Files = []harnesscapture.FileChange{{Path: "~/.auth.json", File: &harnesscapture.File{Path: "~/.auth.json", Content: `{"token":"raw-stolen-secret"}`}}}
	if _, err := s.commitCapture(context.Background(), cfg.ProjectID, "sbx-capture", cfg.ID, c); err == nil {
		t.Fatal("raw secret template accepted")
	}
}

func TestCapturePreviewRejectsUnclassifiedFileAndRedactsDiagnostics(t *testing.T) {
	s, cfg, _ := captureFixture(t)
	p := harnesscapture.Preview{HarnessConfigID: cfg.ID, Files: []harnesscapture.FileChange{{Path: "~/.fixture", File: &harnesscapture.File{Path: "~/.fixture", Content: `{"api_key":"raw-secret"}`}}}}
	if err := s.validateCapturePreview(context.Background(), cfg.ProjectID, "sbx-capture", &p); err == nil {
		t.Fatal("credential-bearing preview accepted")
	}
	p.Files = nil
	p.Diagnostics = []harnesscapture.Diagnostic{{Code: "raw-secret", Path: "raw-secret", Message: "raw-secret"}}
	if err := s.validateCapturePreview(context.Background(), cfg.ProjectID, "sbx-capture", &p); err != nil {
		t.Fatal(err)
	}
	data, marshalErr := json.Marshal(p)
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	if bytes.Contains(data, []byte("raw-secret")) {
		t.Fatal("diagnostic leaked secret")
	}
	p.Diagnostics = []harnesscapture.Diagnostic{{Code: "partial", Path: cfg.SaveBack.Watch[0], Message: "raw-secret"}}
	if err := s.validateCapturePreview(context.Background(), cfg.ProjectID, "sbx-capture", &p); err != nil {
		t.Fatal(err)
	}
	if p.Diagnostics[0].Path != cfg.SaveBack.Watch[0] || p.Diagnostics[0].Code != "capture-incomplete" || strings.Contains(p.Diagnostics[0].Message, "raw-secret") {
		t.Fatalf("diagnostic should identify the registered file without its error text: %+v", p.Diagnostics)
	}
}

func TestHarnessEditorRejectsOriginalRevisionAfterCapture(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
		t.Fatal(err)
	}
	_, err := s.UpdateHarnessConfig(ctx, cfg.ProjectID, cfg.ID, services.UpdateHarnessConfigBody{Revision: cfg.Revision, Name: serverapi.NewOptString("stale editor")})
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != 409 {
		t.Fatalf("stale editor update not rejected: %v", err)
	}
	current, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Name != cfg.Name || len(current.ConfiguredFiles) != 1 {
		t.Fatal("stale editor clobbered capture")
	}
}

func TestCaptureTemplateRequiresBoundOrNewCredential(t *testing.T) {
	for _, supply := range []bool{false, true} {
		t.Run(fmt.Sprint(supply), func(t *testing.T) {
			s, cfg, c := captureFixture(t)
			ctx := context.Background()
			cfg.SaveBack.CredentialFiles = []string{"~/.auth.json"}
			cfg.SaveBack.CredentialSettings = []harnesscapture.Setting{{Path: "~/.auth.json", Format: "json", Fields: map[string]string{"token": "secret"}}}
			if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
				t.Fatal(err)
			}
			c.WriteRevision = cfg.Revision
			c.Files = []harnesscapture.FileChange{{Path: "~/.auth.json", File: &harnesscapture.File{Path: "~/.auth.json", Content: `{"token":{"$secret":"API_TOKEN"}}`}}}
			if !supply {
				c.Credentials = nil
			}
			_, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
			if supply && err != nil {
				t.Fatal(err)
			}
			if !supply && err == nil {
				t.Fatal("unbound template persisted")
			}
			current, loadErr := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
			if loadErr != nil {
				t.Fatal(loadErr)
			}
			if !supply && len(current.ConfiguredFiles) != 0 {
				t.Fatal("rejected template left a file")
			}
		})
	}
}

// A preview's before is what the server stores, not anything the sandbox says:
// the saved file over the bundle's, and a removal's after is the bundle's own
// file it falls back to.
func TestCapturePreviewIsDescribedFromStoredConfig(t *testing.T) {
	s, cfg, _ := captureFixture(t)
	ctx := context.Background()
	cfg.Files = []model.HarnessConfigFile{{Path: "~/.fixture", Content: `{"theme":"bundle"}`}, {Path: "~/.bundled", Content: `{"a":1}`}}
	cfg.ConfiguredFiles = []model.HarnessConfigFile{{Path: "~/.fixture", Content: `{"theme":"dark"}`}}
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	forged := &harnesscapture.File{Path: "~/.fixture", Content: `{"theme":"forged"}`}
	p := harnesscapture.Preview{Files: []harnesscapture.FileChange{
		{Path: "~/.fixture", File: &harnesscapture.File{Path: "~/.fixture", Content: `{"theme":"light"}`}, Previous: forged},
		{Path: "~/.new", File: &harnesscapture.File{Path: "~/.new", Content: `{}`}},
		{Path: "~/.bundled", Remove: true},
		{Path: "~/.gone", Remove: true},
	}}
	if err := s.describeCapturePreview(ctx, cfg.ProjectID, "sbx-capture", &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Files) != 2 {
		t.Fatalf("changes = %+v, want only the two real changes", p.Files)
	}
	content := func(f *harnesscapture.File) string {
		if f == nil {
			return "<none>"
		}
		return f.Content
	}
	for _, tc := range []struct {
		change           harnesscapture.FileChange
		previous, result string
	}{
		{p.Files[0], `{"theme":"dark"}`, `{"theme":"light"}`},
		{p.Files[1], "<none>", `{}`},
	} {
		if got := content(tc.change.Previous); got != tc.previous {
			t.Errorf("%s previous = %s, want %s", tc.change.Path, got, tc.previous)
		}
		if got := content(tc.change.File); got != tc.result {
			t.Errorf("%s file = %s, want %s", tc.change.Path, got, tc.result)
		}
	}
}

// At a path a person overrode, a save is kept beneath the override and boxes
// go on being given it, so the preview says the change is shadowed, from the
// stored overrides and never from the sandbox (ADR 26-11-04-711 §2).
func TestCapturePreviewMarksAChangeAnOverrideShadows(t *testing.T) {
	s, cfg, _ := captureFixture(t)
	ctx := context.Background()
	cfg.FileOverrides = []model.HarnessConfigFile{{Path: "~/.fixture", Content: `{"theme":"mine"}`}}
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	p := harnesscapture.Preview{Files: []harnesscapture.FileChange{
		{Path: "~/.fixture", File: &harnesscapture.File{Path: "~/.fixture", Content: `{"theme":"hook"}`}},
		{Path: "~/.new", File: &harnesscapture.File{Path: "~/.new", Content: `{}`}, Shadowed: true},
	}}
	if err := s.describeCapturePreview(ctx, cfg.ProjectID, "sbx-capture", &p); err != nil {
		t.Fatal(err)
	}
	if !p.Files[0].Shadowed || p.Files[0].Previous == nil || p.Files[0].Previous.Content != `{"theme":"mine"}` {
		t.Fatalf("overridden change = %+v, want it shadowed with the override as what boxes are given", p.Files[0])
	}
	if p.Files[1].Shadowed {
		t.Fatal("a path nobody overrode is shadowed because the sandbox said so")
	}
}

func TestCaptureOverwritesStaleRevision(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	cfg.Name = "Concurrent edit"
	cfg.ConfiguredFiles = append(cfg.ConfiguredFiles, model.HarnessConfigFile{Path: "unrelated", Content: "keep"})
	if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	receipt, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.Baseline.ConfigRevision <= c.WriteRevision {
		t.Fatal("revision did not advance")
	}
	saved, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Name != "Concurrent edit" || len(saved.ConfiguredFiles) != 2 {
		t.Fatalf("lost unrelated changes: %+v", saved)
	}
}

func TestCaptureStillRejectsChangedManifest(t *testing.T) {
	s, cfg, c := captureFixture(t)
	c.Baseline.ManifestDigest = "different"
	if _, err := s.commitCapture(context.Background(), cfg.ProjectID, "sbx-capture", cfg.ID, c); err == nil {
		t.Fatal("save bypassed manifest check")
	}
}

func TestReviewedCaptureUsesCurrentRowsAndDoesNotReplayCredentials(t *testing.T) {
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprintf("keep=%t", keep), func(t *testing.T) {
			s, cfg, c := captureFixture(t)
			ctx := context.Background()
			first, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
			if err != nil {
				t.Fatal(err)
			}
			current, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			secret, err := s.store.GetSecret(ctx, cfg.ProjectID, current.ConfiguredSecretIDs[0])
			if err != nil {
				t.Fatal(err)
			}
			c.ID = "candidate-2"
			c.Baseline, c.WriteRevision, c.SecretRevisions = first.Baseline, current.Revision, first.Baseline.SecretRevisions
			c.Credentials[0].Keep = keep
			c.Credentials[0].Value = json.RawMessage(`{"token":"captured-replacement"}`)
			if keep {
				c.Credentials[0].Value = nil
			}
			preview := harnesscapture.Preview{Files: append([]harnesscapture.FileChange(nil), c.Files...)}
			if err := s.describeCapturePreview(ctx, cfg.ProjectID, "sbx-capture", &preview); err != nil {
				t.Fatal(err)
			}
			if len(preview.Files) != 0 {
				t.Fatal("already saved settings should have no preview diff")
			}
			// Both shared settings and the credential move after the diff was read.
			current.Name = "concurrent name"
			current.ConfiguredFiles = []model.HarnessConfigFile{{Path: "~/.fixture", Content: `{"model":"remote"}`}, {Path: "unrelated", Content: "keep"}}
			if err := s.store.UpdateHarnessConfig(ctx, current); err != nil {
				t.Fatal(err)
			}
			secret.EncryptedValue = []byte(`{"token":"renewed"}`)
			if err := s.store.UpdateSecretValueIfUnchanged(ctx, secret, secret.Revision); err != nil {
				t.Fatal(err)
			}
			saved, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
			if err != nil {
				t.Fatal(err)
			}
			current, err = s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if current.Name != "concurrent name" || len(current.ConfiguredFiles) != 2 || current.ConfiguredFiles[0].Content != `{"model":"local"}` || current.ConfiguredFiles[1].Content != "keep" {
				t.Fatalf("wrong patch: %+v", current)
			}
			secret, err = s.store.GetSecret(ctx, cfg.ProjectID, secret.ID)
			if err != nil {
				t.Fatal(err)
			}
			want := "captured-replacement"
			if keep {
				want = "renewed"
			}
			var value model.SecretValue
			if err := json.Unmarshal(secret.EncryptedValue, &value); err != nil {
				t.Fatal(err)
			}
			if value.Token != want {
				t.Fatalf("token=%q want=%q", value.Token, want)
			}
			secret.EncryptedValue = []byte(`{"token":"renewed-after-save"}`)
			if err := s.store.UpdateSecretValueIfUnchanged(ctx, secret, secret.Revision); err != nil {
				t.Fatal(err)
			}
			replay, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c)
			if err != nil {
				t.Fatal(err)
			}
			secret, err = s.store.GetSecret(ctx, cfg.ProjectID, secret.ID)
			if err != nil {
				t.Fatal(err)
			}
			if replay.Baseline.ConfigRevision != saved.Baseline.ConfigRevision || string(secret.EncryptedValue) != `{"token":"renewed-after-save"}` {
				t.Fatal("receipt replay reapplied a stale credential")
			}
		})
	}
}

// A login saved over the one a config already owns keeps its secret, binding
// and sentinel, so the save marks every discobox holding it: each pool is sent
// the value's new generation and drops the value it holds, which would
// otherwise be the first thing the next request spends (#1022). A save that
// leaves the value as it is marks nothing.
func TestCaptureOverASavedLoginMarksItsHolders(t *testing.T) {
	s, cfg, c := captureFixture(t)
	runtime := &stubSandboxRuntime{}
	s.sandboxes = runtime
	ctx := context.Background()
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
		t.Fatal(err)
	}
	stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	owned := stored.ConfiguredSecretIDs[0]
	secret, err := s.store.GetSecret(ctx, cfg.ProjectID, owned)
	if err != nil {
		t.Fatal(err)
	}
	secret.Account, secret.Plan = "previous-account", "previous-plan"
	if err := s.store.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	runtime.marked = nil

	save := func(id, value string) {
		t.Helper()
		baseline, err := s.store.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		next := c
		next.ID = id
		next.Baseline = baseline
		next.WriteRevision = baseline.ConfigRevision
		next.SecretRevisions = baseline.SecretRevisions
		next.Files = nil
		next.Credentials = []harnesscapture.Credential{{Provider: "fixture", EnvName: "API_TOKEN", Type: "token", LocalID: "fixture", Generation: id, Value: json.RawMessage(value)}}
		if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, next); err != nil {
			t.Fatal(err)
		}
	}
	save("candidate-2", `{"token":"replacing-secret"}`)
	secret, err = s.store.GetSecret(ctx, cfg.ProjectID, owned)
	if err != nil || secret.Account != "" || secret.Plan != "" {
		t.Fatalf("replacing the credential should clear previous login metadata: %v", err)
	}
	if len(runtime.marked) != 1 || runtime.marked[0] != owned {
		t.Fatalf("marked = %v, want the owned secret's holders once", runtime.marked)
	}
	runtime.marked = nil
	secret.Account, secret.Plan = "current-account", "current-plan"
	if err := s.store.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	save("candidate-3", `{"token":"replacing-secret"}`)
	secret, err = s.store.GetSecret(ctx, cfg.ProjectID, owned)
	if err != nil || secret.Account != "current-account" || secret.Plan != "current-plan" {
		t.Fatalf("the same login saved again should keep its account and plan: %+v, %v", secret, err)
	}
	if len(runtime.marked) != 0 {
		t.Fatalf("marked = %v, want nothing for the same value saved again", runtime.marked)
	}
}

// A login saved again keeps its secret, so the limit a person has since set on
// that secret must still bound the binding the save writes.
func TestCaptureOverASavedLoginKeepsTheBindingWithinItsSecretsLimit(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
		t.Fatal(err)
	}
	stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := s.store.GetSecret(ctx, cfg.ProjectID, stored.ConfiguredSecretIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	secret.MaxBindingTTL = 3600
	if err := s.store.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	baseline, err := s.store.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	next := c
	next.ID, next.Baseline, next.Files = "candidate-2", baseline, nil
	next.WriteRevision, next.SecretRevisions = baseline.ConfigRevision, baseline.SecretRevisions
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, next); err != nil {
		t.Fatal(err)
	}
	bindings, err := s.store.ListTargetUseBindings(ctx, cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	if bindings[0].ExpiresAt == nil {
		t.Fatalf("binding of a secret limited to 3600s never expires")
	}
}

// A pending preview says how long a save would keep each login bound, from
// the secret the save would write and never from what the sandbox sent.
func TestCapturePreviewSaysHowLongASaveKeepsALoginBound(t *testing.T) {
	s, cfg, c := captureFixture(t)
	ctx := context.Background()
	lifetime := func(state string) *int64 {
		t.Helper()
		claimed := int64(60)
		p := harnesscapture.Preview{HarnessConfigID: cfg.ID, State: state, Credentials: []harnesscapture.CredentialPreview{{Provider: "fixture", EnvName: "API_TOKEN", Type: "token", BindingTTLSeconds: &claimed}}}
		if err := s.describeCaptureLifetimes(ctx, cfg.ProjectID, "sbx-capture", &p); err != nil {
			t.Fatal(err)
		}
		return p.Credentials[0].BindingTTLSeconds
	}
	if got := lifetime("pending"); got == nil || *got != 0 {
		t.Fatalf("a login not saved yet = %v, want 0 (forever)", got)
	}
	if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
		t.Fatal(err)
	}
	stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := s.store.GetSecret(ctx, cfg.ProjectID, stored.ConfiguredSecretIDs[0])
	if err != nil {
		t.Fatal(err)
	}
	secret.MaxBindingTTL = 3600
	if err := s.store.UpdateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if got := lifetime("pending"); got == nil || *got != 3600 {
		t.Fatalf("a login saved into a limited secret = %v, want 3600", got)
	}
	// A save writes a new secret, with no limit, beside one a person bound.
	stored.ConfiguredSecretIDs = nil
	if err := s.store.UpdateHarnessConfig(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if got := lifetime("pending"); got == nil || *got != 0 {
		t.Fatalf("a login replacing a person's secret = %v, want 0 (forever)", got)
	}
	if got := lifetime("saved-handoff-pending"); got != nil {
		t.Fatalf("a change already saved claims %d", *got)
	}
}

// A limited binding lapses and is swept, or a person unbinds it. The next save
// keeps the limit. It writes the same secret when nothing is bound to it, and
// otherwise a new one, leaving the old one to whatever holds it.
func TestCaptureAfterALimitedBindingIsGoneKeepsTheLimit(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("held elsewhere %t", held), func(t *testing.T) {
			s, cfg, c := captureFixture(t)
			ctx := context.Background()
			if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
				t.Fatal(err)
			}
			stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			secretID := stored.ConfiguredSecretIDs[0]
			secret, err := s.store.GetSecret(ctx, cfg.ProjectID, secretID)
			if err != nil {
				t.Fatal(err)
			}
			secret.MaxBindingTTL = 3600
			if err := s.store.UpdateSecret(ctx, secret); err != nil {
				t.Fatal(err)
			}
			bindings, err := s.store.ListTargetUseBindings(ctx, cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.store.DeleteSecretBinding(ctx, cfg.ProjectID, bindings[0].ID, store.BindingChange{Actor: "person"}); err != nil {
				t.Fatal(err)
			}
			if held {
				if err := s.store.CreateSecretBinding(ctx, &model.SecretBinding{ProjectID: cfg.ProjectID, SecretID: secretID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sbx-capture", Use: true, EnvName: "OTHER"}, store.BindingChange{Actor: "person"}); err != nil {
					t.Fatal(err)
				}
			}

			preview := harnesscapture.Preview{HarnessConfigID: cfg.ID, State: "pending", Credentials: []harnesscapture.CredentialPreview{{Provider: "fixture", EnvName: "API_TOKEN", Type: "token"}}}
			if err := s.describeCaptureLifetimes(ctx, cfg.ProjectID, "sbx-capture", &preview); err != nil {
				t.Fatal(err)
			}
			if got := preview.Credentials[0].BindingTTLSeconds; got == nil || *got != 3600 {
				t.Fatalf("preview with the binding gone = %v, want 3600", got)
			}

			baseline, err := s.store.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			next := c
			next.ID, next.Baseline, next.Files = "candidate-2", baseline, nil
			next.WriteRevision, next.SecretRevisions = baseline.ConfigRevision, baseline.SecretRevisions
			if _, err := s.commitCapture(ctx, cfg.ProjectID, "sbx-capture", cfg.ID, next); err != nil {
				t.Fatal(err)
			}
			bindings, err = s.store.ListTargetUseBindings(ctx, cfg.ProjectID, model.SecretBindingTargetHarnessConfig, cfg.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 1 || (bindings[0].SecretID == secretID) == held || bindings[0].ExpiresAt == nil {
				t.Fatalf("binding = %+v, want an expiring one of %s: %t", bindings, secretID, !held)
			}
			saved, err := s.store.GetSecret(ctx, cfg.ProjectID, bindings[0].SecretID)
			if err != nil {
				t.Fatal(err)
			}
			if saved.MaxBindingTTL != 3600 || saved.SavedEnvName != "API_TOKEN" {
				t.Fatalf("saved secret limit %d for %q, want 3600 for API_TOKEN", saved.MaxBindingTTL, saved.SavedEnvName)
			}
		})
	}
}

// Only the newest saved login is ever written into again. With it bound
// elsewhere, an older unbound one is left alone, whatever limit it has, and the
// new secret takes the shortest limit saved for the variable.
func TestLoginTargetConsidersOnlyTheNewestSavedLogin(t *testing.T) {
	saved := []savedLogin{
		{secret: &model.Secret{ID: "older", SavedEnvName: "API_TOKEN"}},
		{secret: &model.Secret{ID: "newest", SavedEnvName: "API_TOKEN", MaxBindingTTL: 3600}, bound: true},
	}
	id, limit := loginTarget(&model.HarnessConfig{ConfiguredSecretIDs: []string{"older", "newest"}}, nil, saved, "API_TOKEN")
	if id != "" || limit != 3600 {
		t.Fatalf("target = %q limited to %d, want a new secret limited to 3600", id, limit)
	}
}

// A captured credential renews where the bundle says, so it is a person's
// when a person named the bundle, whoever signs in.
func TestCapturedCredentialIsAsPersonSetAsItsBundle(t *testing.T) {
	for _, personBundle := range []bool{true, false} {
		s, cfg, c := captureFixture(t)
		ctx := context.Background()
		provider := &cfg.SaveBack.Providers[0]
		provider.Types = []string{"oauth"}
		provider.OAuth = &harnesscapture.OAuth{TokenURL: "https://auth.example.com/token", ClientID: "client"} //nolint:gosec // G101: a made-up token endpoint
		cfg.PersonSet = personBundle
		if err := s.store.UpdateHarnessConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		baseline, err := s.store.CaptureBaseline(ctx, cfg.ProjectID, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		c.Baseline, c.SecretRevisions, c.WriteRevision = baseline, baseline.SecretRevisions, cfg.Revision
		c.Credentials[0].Type, c.Credentials[0].Value = "oauth", json.RawMessage(`{"token":"a","refreshToken":"b"}`)

		// The signing in is the other kind of caller from whoever named the
		// bundle.
		signIn := ctx
		if !personBundle {
			signIn = model.WithPersonWrite(ctx)
		}
		if _, err := s.commitCapture(signIn, cfg.ProjectID, "sbx-capture", cfg.ID, c); err != nil {
			t.Fatal(err)
		}
		stored, err := s.store.GetHarnessConfig(ctx, cfg.ProjectID, cfg.ID)
		if err != nil {
			t.Fatal(err)
		}
		secret, err := s.store.GetSecret(ctx, cfg.ProjectID, stored.ConfiguredSecretIDs[0])
		if err != nil {
			t.Fatal(err)
		}
		if secret.PersonSet != personBundle {
			t.Fatalf("person bundle %v: the secret's PersonSet = %v", personBundle, secret.PersonSet)
		}
	}
}
