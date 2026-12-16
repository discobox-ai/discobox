package database_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/x/gormdb"
)

// A harness config stored before its presentation and providers were kept
// gains the columns on migration and reads with none, until a snapshot
// writes them. A sign-in its save-back still holds is not read.
func TestMigrateAddsHarnessPresentationToExistingConfigs(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{Driver: gormdb.DriverSQLite, DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("initial migrate: %v", err)
	}
	write := db.Write.WithContext(ctx)
	for _, column := range []string{"presentation_description", "presentation_vendor", "presentation_icon", "presentation_accent_color", "presentation_homepage", "providers"} {
		if err := write.Exec(`ALTER TABLE harness_configs DROP COLUMN ` + column).Error; err != nil {
			t.Fatalf("drop %s: %v", column, err)
		}
	}
	for _, stmt := range []string{
		`INSERT INTO projects (id, owner_user_id, name) VALUES ('project-1', 'user-1', 'Project')`,
		`INSERT INTO harness_configs (id, project_id, slug, name, save_back) VALUES ('hc-1', 'project-1', 'acme', 'Acme',
			'{"version":1,"providers":[{"id":"a","envName":"A","types":["oauth"],"oauth":{"tokenUrl":"https://t.example/token","clientId":"c"},
			"signIn":{"account":"A","clientId":"c","tokenUrl":"https://t.example/token","flow":{"kind":"device-code","deviceAuthorizationUrl":"https://t.example/device"}}}]}')`,
	} {
		if err := write.Exec(stmt).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	var cfg model.HarnessConfig
	if err := write.First(&cfg, "id = ?", "hc-1").Error; err != nil {
		t.Fatalf("read: %v", err)
	}
	if cfg.Presentation != (harness.Presentation{}) || cfg.SaveBack == nil || cfg.SaveBack.Providers[0].OAuth == nil || cfg.Providers != nil {
		t.Fatalf("config = %+v %+v %+v", cfg.Presentation, cfg.SaveBack, cfg.Providers)
	}
	saved, err := json.Marshal(cfg.SaveBack)
	if err != nil || strings.Contains(string(saved), "signIn") {
		t.Fatalf("save-back = %s, %v", saved, err)
	}
	cfg.Presentation = harness.Presentation{Description: "Acme's agent.", Vendor: "Acme"}
	cfg.Providers = []harness.Provider{{ID: "a", EnvName: "A", Types: []string{"oauth"}, ManualRoutes: "Acme's own."}}
	if err := write.Save(&cfg).Error; err != nil {
		t.Fatal(err)
	}
	var reread model.HarnessConfig
	if err := write.First(&reread, "id = ?", "hc-1").Error; err != nil || reread.Vendor != "Acme" || len(reread.Providers) != 1 || reread.Providers[0].ManualRoutes != "Acme's own." {
		t.Fatalf("reread = %+v %+v, %v", reread.Presentation, reread.Providers, err)
	}
}
