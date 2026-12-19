package sandboxes

import (
	"context"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/proxy/egress"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
	"gorm.io/gorm"
)

// A config the move has not reached yet still delivers what save-back saved,
// beneath its Files, with the credential documents save-back held, and a
// moved one delivers its own documents and nothing saved (ADR 26-12-18-506
// §3).
func TestCreateOptionsCarryTheConfigsCredentialDocuments(t *testing.T) {
	_, st := newUpgradeEngineFixture(t)
	ctx := context.Background()
	sb := egressFixture(t, st, egress.Policy{}, egress.Policy{}, egress.Policy{}, egress.Policy{})
	cfg, err := st.GetHarnessConfig(ctx, sb.ProjectID, *sb.HarnessConfigID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Files = []model.HarnessConfigFile{{Path: "~/.settings.json", Content: `{"model":"image"}`}}
	if err := st.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if err := st.Transaction(ctx, func(_ *store.Store, db *gorm.DB) error {
		return db.Exec("UPDATE harness_configs SET credentials = NULL, configured_files = ?, save_back = ? WHERE id = ?",
			`[{"path":"~/.auth.json","content":"{\"token\":{\"$secret\":\"API_TOKEN\"}}"}]`,
			`{"version":1,"credentialFiles":["~/.auth.json"],"providers":[{"id":"x","envName":"API_TOKEN"}]}`, cfg.ID).Error
	}); err != nil {
		t.Fatal(err)
	}
	opts, err := (&SandboxReconciler{store: st}).createOptionsFromSandbox(ctx, sb)
	if err != nil {
		t.Fatal(err)
	}
	got := opts.ResolvedHarnessConfig
	if !reflect.DeepEqual(got.Credentials, harnesscred.Declaration{CredentialFiles: []string{"~/.auth.json"}}) {
		t.Fatalf("credentials = %+v, want save-back's until the move", got.Credentials)
	}
	if len(got.ConfiguredFiles) != 1 || got.ConfiguredFiles[0].Path != "~/.auth.json" || got.Files[0].Content != `{"model":"image"}` {
		t.Fatalf("files %+v, saved %+v; want the saved file delivered beside the bundle's", got.Files, got.ConfiguredFiles)
	}

	cfg, err = st.GetHarnessConfig(ctx, sb.ProjectID, cfg.ID)
	if err != nil {
		t.Fatal(err)
	}
	own := harnesscred.Declaration{CredentialFiles: []string{"~/.other.json"}}
	cfg.Credentials = &own
	cfg.FileOverrides = []model.HarnessConfigFile{}
	cfg.TakeSavedData()
	if err := st.UpdateHarnessConfigSavedData(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	opts, err = (&SandboxReconciler{store: st}).createOptionsFromSandbox(ctx, sb)
	if err != nil {
		t.Fatal(err)
	}
	got = opts.ResolvedHarnessConfig
	if !reflect.DeepEqual(got.Credentials, own) || len(got.ConfiguredFiles) != 0 || len(got.FileOverrides) != 1 {
		t.Fatalf("credentials %+v, saved %+v, overrides %+v; want the config's own and the moved file", got.Credentials, got.ConfiguredFiles, got.FileOverrides)
	}
}

// A person's environment on the harness config reaches a new sandbox over
// the bundle's by name (ADR 26-12-15-359 §4), in the one field the pool
// already reads.
func TestCreateOptionsCarryAPersonsEnvironmentOverTheBundles(t *testing.T) {
	_, st := newUpgradeEngineFixture(t)
	ctx := context.Background()
	sb := egressFixture(t, st, egress.Policy{}, egress.Policy{}, egress.Policy{}, egress.Policy{})
	cfg, err := st.GetHarnessConfig(ctx, sb.ProjectID, *sb.HarnessConfigID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Env = map[string]string{"EDITOR": "vi", "PAGER": "less"}
	cfg.EnvOverrides = map[string]string{"EDITOR": "nano", "MY_FLAG": "1"}
	if err := st.UpdateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	opts, err := (&SandboxReconciler{store: st}).createOptionsFromSandbox(ctx, sb)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"EDITOR": "nano", "PAGER": "less", "MY_FLAG": "1"}; !reflect.DeepEqual(opts.ResolvedHarnessConfig.Env, want) {
		t.Fatalf("resolved env = %v, want %v", opts.ResolvedHarnessConfig.Env, want)
	}
}
