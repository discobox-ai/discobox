package database_test

import (
	"bytes"
	"context"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/x/gormdb"
)

// A harness registered before settings were literal with a template of its
// own, one the upgrade cannot convert, does not stop the server starting (ADR
// 26-12-08-708): that file keeps its text verbatim as literal settings, and
// the migration logs it once, with how to rewrite it, while every file beside
// it, and every other harness's, is upgraded in the same migration. A capture
// receipt's copy of it is kept the same way.
func TestMigrateStartsOnACustomHarnessFileTemplate(t *testing.T) {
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
	const (
		customText = `{"key":{{ .secrets.X | json }}}`
		custom     = `[{"path":".tool/auth.json","template":true,"content":"{\"key\":{{ .secrets.X | json }}}"},{"path":".tool/other.json","template":true,"content":"{\"key\":\"{{ .secrets.Y }}\"}"}]`
		saved      = `[{"path":".tool/saved.json","template":true,"content":"{\"key\":\"{{ if .secrets.X }}x{{ end }}\"}"}]`
		converted  = `[{"path":".tool/auth.json","template":true,"content":"{\"key\":\"{{ .secrets.X }}\"}"}]`
	)
	for _, stmt := range []string{
		`INSERT INTO projects (id, owner_user_id, name) VALUES ('project-1', 'user-1', 'Project')`,
		`INSERT INTO sandbox_provider_instances (id, project_id, type, name) VALUES ('provider-1', 'project-1', 'docker', 'docker')`,
		`INSERT INTO pools (id, project_id, name, provider_instance_id) VALUES ('pool-1', 'project-1', 'pool', 'provider-1')`,
		`INSERT INTO harness_configs (id, project_id, slug, name, files, configured_files) VALUES ('hc_custom', 'project-1', 'custom', 'Custom', '` + custom + `', '` + saved + `')`,
		`INSERT INTO harness_configs (id, project_id, slug, name, files) VALUES ('hc_plain', 'project-1', 'plain', 'Plain', '` + converted + `')`,
		`INSERT INTO sandboxes (id, project_id, pool_id, created_by_user_id, name, desired_state) VALUES ('sbx-1', 'project-1', 'pool-1', 'user-1', 'box', 'present')`,
		`INSERT INTO harness_capture_receipts (project_id, sandbox_id, harness_config_id, candidate_id, baseline, created_at) VALUES ('project-1', 'sbx-1', 'hc_custom', 'cand-1', '{"harnessConfigId":"hc_custom","files":` + custom + `}', CURRENT_TIMESTAMP)`,
	} {
		if err := write.Exec(stmt).Error; err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(previous) })

	for start := 1; start <= 2; start++ {
		logged.Reset()
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("start %d: migrate refused an old database: %v", start, err)
		}
		var custom model.HarnessConfig
		if err := write.First(&custom, "id = ?", "hc_custom").Error; err != nil {
			t.Fatal(err)
		}
		if len(custom.Files) != 2 || custom.Files[0].Content != customText || !strings.Contains(custom.Files[1].Content, `"$secret": "Y"`) {
			t.Fatalf("start %d: want the unconvertible file kept verbatim and the one beside it converted: %#v", start, custom.Files)
		}
		if len(custom.ConfiguredFiles) != 1 || custom.ConfiguredFiles[0].Content != `{"key":"{{ if .secrets.X }}x{{ end }}"}` {
			t.Fatalf("start %d: want the unconvertible saved file kept verbatim: %#v", start, custom.ConfiguredFiles)
		}
		var raw struct{ Files, ConfiguredFiles string }
		if err := write.Table("harness_configs").Select("files, configured_files").Where("id = ?", "hc_custom").Scan(&raw).Error; err != nil {
			t.Fatal(err)
		}
		if strings.Contains(raw.Files+raw.ConfiguredFiles, `"template"`) {
			t.Fatalf("start %d: a retired template flag is left in the row: %+v", start, raw)
		}
		var receipt model.HarnessCaptureReceipt
		if err := write.First(&receipt, "candidate_id = ?", "cand-1").Error; err != nil {
			t.Fatal(err)
		}
		if files := receipt.Baseline.Files; len(files) != 2 || files[0].Content != customText {
			t.Fatalf("start %d: want the receipt's unconvertible file kept verbatim: %#v", start, files)
		}
		var plain model.HarnessConfig
		if err := write.First(&plain, "id = ?", "hc_plain").Error; err != nil {
			t.Fatal(err)
		}
		if len(plain.Files) != 1 || !strings.Contains(plain.Files[0].Content, `"$secret": "X"`) {
			t.Fatalf("start %d: the convertible harness was not upgraded: %#v", start, plain.Files)
		}

		got := logged.String()
		if start == 2 {
			if got != "" {
				t.Fatalf("start 2: log = %q, want nothing: the upgrade is logged once", got)
			}
			continue
		}
		for _, want := range []string{
			`kept ".tool/auth.json" in the files of harness config hc_custom (custom) of project project-1 as literal text`,
			"rebuild its bundle with it so, then discobox admin harness refresh custom",
			`kept ".tool/saved.json" in the configured_files of harness config hc_custom (custom) of project project-1 as literal text`,
			`discobox admin harness edit custom '.tool/saved.json'`,
			`kept ".tool/auth.json" in the capture receipt baseline of sandbox sbx-1 on harness config hc_custom of project project-1 as literal text`,
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("start 1: log = %q, want it to contain %q", got, want)
			}
		}
		if strings.Contains(got, "hc_plain") || strings.Contains(got, ".tool/other.json") {
			t.Fatalf("start 1: log names a converted file: %q", got)
		}
	}
}
