package database_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestAuthorityNotificationsCrossDatabaseConnections(t *testing.T) {
	ctx := context.Background()
	dsn := "sqlite3://" + filepath.Join(t.TempDir(), "authority.db")
	writer, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := writer.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	reader, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	for _, row := range []any{&model.Project{ID: "project", OwnerUserID: "user", Name: "project"}, &model.SandboxProviderInstance{ID: "provider", ProjectID: "project", Name: "provider", Type: "docker"}, &model.Pool{ID: "pool", ProjectID: "project", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: "provider"}}, &model.Sandbox{ID: "lead", ProjectID: "project", PoolID: "pool", Name: "lead", DiscoboxAPI: true}, &model.Sandbox{ID: "child", ProjectID: "project", PoolID: "pool", Name: "child"}} {
		if err := writer.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	observed := store.New(reader.Write, reader.Read)
	version := func(write bool) string {
		t.Helper()
		v, err := observed.ChildAuthorityVersion(ctx, "project", "lead", "child", write)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	initialRead, initialWrite := version(false), version(true)
	if err := writer.Write.Model(&model.Project{}).Where("id = ?", "project").Update("egress", `{"denyByDefault":true}`).Error; err != nil {
		t.Fatal(err)
	}
	if version(false) != initialRead {
		t.Fatal("egress mutation invalidated read authority")
	}
	if version(true) == initialWrite {
		t.Fatal("separate connection missed egress mutation")
	}
	// Two changes between reads must not disappear when the final state equals
	// the original one: a released capability cannot be resurrected this way.
	for _, allowed := range []bool{false, true} {
		if err := writer.Write.Model(&model.Sandbox{}).Where("id = ?", "lead").Update("discobox_api", allowed).Error; err != nil {
			t.Fatal(err)
		}
	}
	if version(false) == initialRead {
		t.Fatal("notification lost disable/re-enable between observations")
	}
}

// One read answers for many authorities what a read of each would, and a
// change moves only the authorities that depend on it.
func TestChildAuthorityVersionsAnswersEachAuthority(t *testing.T) {
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.Join(t.TempDir(), "authority.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, row := range []any{
		&model.Project{ID: "project", OwnerUserID: "user", Name: "project"},
		&model.SandboxProviderInstance{ID: "provider", ProjectID: "project", Name: "provider", Type: "docker"},
		&model.Pool{ID: "pool", ProjectID: "project", PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: "provider"}},
		&model.Sandbox{ID: "lead", ProjectID: "project", PoolID: "pool", Name: "lead"},
		&model.Sandbox{ID: "one", ProjectID: "project", PoolID: "pool", Name: "one"},
		&model.Sandbox{ID: "two", ProjectID: "project", PoolID: "pool", Name: "two"},
	} {
		if err := db.Write.Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	st := store.New(db.Write, db.Read, store.WithCurrentRead(db.CurrentRead()))
	one := store.ChildAuthority{ProjectID: "project", CallerID: "lead", TargetID: "one"}
	two := store.ChildAuthority{ProjectID: "project", CallerID: "lead", TargetID: "two"}
	twoWrite := store.ChildAuthority{ProjectID: "project", CallerID: "lead", TargetID: "two", Write: true}
	// The target is not in this project, so its pool is not a dependency.
	elsewhere := store.ChildAuthority{ProjectID: "elsewhere", CallerID: "lead", TargetID: "one"}
	authorities := []store.ChildAuthority{one, two, twoWrite, elsewhere}
	read := func() map[store.ChildAuthority]string {
		t.Helper()
		versions, err := st.ChildAuthorityVersions(ctx, authorities)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range authorities {
			alone, err := st.ChildAuthorityVersion(ctx, a.ProjectID, a.CallerID, a.TargetID, a.Write)
			if err != nil {
				t.Fatal(err)
			}
			if alone == "" || versions[a] != alone {
				t.Errorf("%+v = %q among others, %q alone", a, versions[a], alone)
			}
		}
		return versions
	}
	before := read()
	if strings.Contains(before[elsewhere], "pools/") {
		t.Errorf("another project's authority depends on the pool: %q", before[elsewhere])
	}
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "two").Update("discobox_api", true).Error; err != nil {
		t.Fatal(err)
	}
	after := read()
	if after[one] != before[one] {
		t.Error("a change to another child moved this one's authority")
	}
	if after[two] == before[two] || after[twoWrite] == before[twoWrite] {
		t.Error("a change to the child did not move its authority")
	}
}
