package providers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/config"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/reconcile"
	"github.com/discobox-ai/discobox/server/internal/resources/pools"
	resourceproviders "github.com/discobox-ai/discobox/server/internal/resources/providers"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// configuredFixture is a database with two projects of user-1, project-1 its
// default, and a provider type "remote" with an immutable region, a stateDir,
// a privileged endpoint and a secret apiKey, whose validator reads only those.
type configuredFixture struct {
	db      *database.DB
	st      *store.Store
	manager *sandbox.ProviderManager
	engine  *reconcile.Engine
}

type remoteConfig struct {
	Region   string `json:"region"`
	StateDir string `json:"stateDir"`
	Endpoint string `json:"endpoint"`
	APIKey   string `json:"apiKey"`
}

func newConfiguredFixture(t *testing.T) *configuredFixture {
	t.Helper()
	return newConfiguredFixtureOn(t, ":memory:")
}

// newConfiguredFixtureOn is the fixture on the database dsn names.
func newConfiguredFixtureOn(t *testing.T, dsn string) *configuredFixture {
	t.Helper()
	ctx := context.Background()
	db, err := database.New(database.Config{DSN: dsn})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	st := store.New(db.Write, db.Read)
	for _, project := range []model.Project{
		{ID: "project-1", OwnerUserID: "user-1", Name: "one", Default: true},
		{ID: "project-2", OwnerUserID: "user-1", Name: "two"},
	} {
		if err := st.UpsertProject(ctx, &project); err != nil {
			t.Fatalf("create project: %v", err)
		}
		if err := db.Write.Create(&model.ProjectMember{ProjectID: project.ID, UserID: "user-1", Role: model.ProjectRoleAdmin}).Error; err != nil {
			t.Fatalf("add member: %v", err)
		}
	}
	engine, err := reconcile.New(db.Write, reconcile.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("create reconcile engine: %v", err)
	}
	manager := sandbox.NewProviderManager(st)
	manager.SetEndpointPolicy(sandbox.EndpointPolicy{Allowed: []string{"10.0.0.1"}})
	for _, providerType := range []string{"remote", "other"} {
		manager.RegisterFactory(providerType, func(context.Context, *model.SandboxProviderInstance) (sandbox.Provider, error) {
			return nil, errors.New("not resolved in this test")
		})
		manager.RegisterProviderDefinition(providerType, sandbox.ProviderDefinition{ConfigFields: []sandbox.ProviderConfigField{
			{Key: "region", Label: "Region", Type: "string", Immutable: true},
			{Key: "stateDir", Label: "State directory", Type: "string"},
			{Key: "endpoint", Label: "Endpoint", Type: "string", Privileged: true},
			{Key: "apiKey", Label: "API key", Type: sandbox.ProviderConfigFieldSecret},
		}})
		manager.RegisterProviderConfigValidator(providerType, func(data json.RawMessage, strict bool) error {
			var cfg remoteConfig
			decoder := json.NewDecoder(bytes.NewReader(data))
			if strict {
				decoder.DisallowUnknownFields()
			}
			if len(bytes.TrimSpace(data)) == 0 {
				return nil
			}
			return decoder.Decode(&cfg)
		})
	}
	return &configuredFixture{db: db, st: st, manager: manager, engine: engine}
}

// service is the providers service of a server started with configured.
func (f *configuredFixture) service(configured resourceproviders.Configured) *resourceproviders.Service {
	return resourceproviders.NewService(f.st, catalog{manager: f.manager}, pools.NewControlPlane(f.st, f.manager, f.engine), configured, "user-1")
}

// start checks and applies configured as a server's start does, and returns
// the service and the conflicts it warned of.
func (f *configuredFixture) start(t *testing.T, configured resourceproviders.Configured) (*resourceproviders.Service, []string) {
	t.Helper()
	svc := f.service(configured)
	if err := svc.PrepareConfiguredProviders(context.Background()); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	warnings, err := svc.ApplyConfiguredProviders(context.Background())
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	return svc, warnings
}

func (f *configuredFixture) rows(t *testing.T, projectID string) []model.SandboxProviderInstance {
	t.Helper()
	rows, err := f.st.ListSandboxProviderInstances(context.Background(), projectID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (f *configuredFixture) only(t *testing.T, projectID string) model.SandboxProviderInstance {
	t.Helper()
	rows := f.rows(t, projectID)
	if len(rows) != 1 {
		t.Fatalf("%s has %d providers, want 1: %+v", projectID, len(rows), rows)
	}
	return rows[0]
}

func (f *configuredFixture) secrets(t *testing.T, row model.SandboxProviderInstance) map[string]string {
	t.Helper()
	sealed, err := f.st.OpenSandboxProviderSecrets(context.Background(), &row)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for key, raw := range sealed {
		var value string
		_ = json.Unmarshal(raw, &value)
		out[key] = value
	}
	return out
}

func (f *configuredFixture) apiProvider(t *testing.T, projectID, id, name, cfg string, secrets map[string]json.RawMessage) {
	t.Helper()
	provider := &model.SandboxProviderInstance{ID: id, ProjectID: projectID, Type: "remote", Name: name, Config: model.RawJSON(cfg)}
	if err := store.SetSandboxProviderSecrets(provider, secrets); err != nil {
		t.Fatal(err)
	}
	if err := f.st.CreateSandboxProviderInstance(context.Background(), provider); err != nil {
		t.Fatalf("create provider: %v", err)
	}
}

func (f *configuredFixture) pool(t *testing.T, projectID, poolID, providerID string) {
	t.Helper()
	if err := f.st.CreatePool(context.Background(), &model.Pool{ID: poolID, ProjectID: projectID, PoolManifest: model.PoolManifest{Name: poolID, ProviderInstanceID: providerID}}); err != nil {
		t.Fatalf("create pool: %v", err)
	}
}

func boxd(cfg, key string) config.ConfiguredProvider {
	entry := config.ConfiguredProvider{Name: "boxd", Type: "remote"}
	if cfg != "" {
		entry.Config = json.RawMessage(cfg)
	}
	if key != "" {
		entry.Secrets = map[string]json.RawMessage{"apiKey": json.RawMessage(`"` + key + `"`)}
	}
	return entry
}

func onDefault(entries ...config.ConfiguredProvider) resourceproviders.Configured {
	return resourceproviders.Configured{Default: entries}
}

// The first start creates the file's provider with its key sealed, and a
// start with the same file writes nothing: no other server rebuilds it (ADR
// 26-12-21-261 §3).
func TestConfiguredProviderIsCreatedOnceAndLeftAlone(t *testing.T) {
	f := newConfiguredFixture(t)
	configured := onDefault(boxd(`{"region":"fra"}`, "key-1"))
	f.start(t, configured)
	first := f.only(t, "project-1")
	if first.ManagedBy != model.ProviderManagedByConfig || first.Name != "boxd" || string(first.Config) != `{"region":"fra"}` {
		t.Fatalf("created %+v, want boxd managed by config with its config", first)
	}
	if got := f.secrets(t, first); got["apiKey"] != "key-1" || len(got) != 1 {
		t.Fatalf("sealed = %v, want apiKey key-1", got)
	}

	svc, warnings := f.start(t, configured)
	again := f.only(t, "project-1")
	if len(warnings) != 0 || again.ID != first.ID || again.Revision != first.Revision || !bytes.Equal(again.EncryptedConfig, first.EncryptedConfig) {
		t.Fatalf("second start: warnings %v, row %s rev %d (sealed equal %v), want %s rev %d untouched", warnings, again.ID, again.Revision, bytes.Equal(again.EncryptedConfig, first.EncryptedConfig), first.ID, first.Revision)
	}

	got, err := svc.GetSandboxProviderInstance(context.Background(), "project-1", first.ID)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "key-1") || !strings.Contains(string(body), `"managedBy":"config"`) || strings.Join(got.SecretFields, ",") != "apiKey" {
		t.Fatalf("read = %s, want managedBy config, secretFields [apiKey] and no value", body)
	}
}

// A changed secret in the file is sealed over the old one, and its pools are
// marked to reconcile now, as an API rotation's are.
func TestConfiguredProviderRotatesItsKey(t *testing.T) {
	f := newConfiguredFixture(t)
	f.start(t, onDefault(boxd(`{"region":"fra"}`, "key-1")))
	row := f.only(t, "project-1")
	f.pool(t, "project-1", "pool-1", row.ID)

	f.start(t, onDefault(boxd(`{"region":"fra"}`, "key-2")))
	rotated := f.only(t, "project-1")
	if rotated.ID != row.ID || f.secrets(t, rotated)["apiKey"] != "key-2" || rotated.Revision <= row.Revision {
		t.Fatalf("after rotation: %s rev %d key %q, want %s with key-2 at a later revision", rotated.ID, rotated.Revision, f.secrets(t, rotated)["apiKey"], row.ID)
	}
	dirty, err := f.engine.ListDirty(context.Background(), pools.PoolResourceType)
	if err != nil {
		t.Fatal(err)
	}
	if len(dirty) != 1 || dirty[0].ResourceID != pools.PoolDirtyID("project-1", "pool-1") {
		t.Fatalf("dirty = %+v, want pool-1 marked", dirty)
	}
}

// The API reads a provider the file keeps and changes nothing of it, and a
// create or rename to its name in its project is refused (§6). Another
// project may use the name.
func TestTheAPIDoesNotChangeAConfiguredProvider(t *testing.T) {
	ctx := context.Background()
	f := newConfiguredFixture(t)
	svc, _ := f.start(t, onDefault(boxd(`{"region":"fra"}`, "key-1")))
	row := f.only(t, "project-1")

	_, err := svc.UpdateSandboxProviderInstance(ctx, "project-1", row.ID, services.UpdateSandboxProviderInstanceBody{Disabled: services.OptBool{Value: true, Set: true}})
	if statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "server.yaml") {
		t.Errorf("update = %v, want a 409 naming server.yaml", err)
	}
	if err := svc.DeleteSandboxProviderInstance(ctx, "project-1", row.ID); statusOf(err) != http.StatusConflict {
		t.Errorf("delete = %v, want a 409", err)
	}
	_, err = svc.CreateSandboxProviderInstance(ctx, "project-1", services.CreateSandboxProviderInstanceBody{Type: "remote", Name: "boxd"})
	if statusOf(err) != http.StatusConflict {
		t.Errorf("create of its name = %v, want a 409", err)
	}
	f.apiProvider(t, "project-1", "provider-other", "other", `{"region":"nyc"}`, nil)
	_, err = svc.UpdateSandboxProviderInstance(ctx, "project-1", "provider-other", services.UpdateSandboxProviderInstanceBody{Name: services.OptString{Value: "boxd", Set: true}})
	if statusOf(err) != http.StatusConflict {
		t.Errorf("rename to its name = %v, want a 409", err)
	}
	f.apiProvider(t, "project-2", "provider-2", "boxd", `{"region":"nyc"}`, nil)

	if after := f.rows(t, "project-1"); len(after) != 2 || after[0].ID != row.ID || after[0].Revision != row.Revision || after[0].Disabled {
		t.Fatalf("project-1 after the API's attempts = %+v, want the file's provider unchanged", after)
	}

	// The refusal is the API's: the store writes what the server itself
	// asks for, as the default provider's install does, so a name the file
	// holds never stops a start.
	f.apiProvider(t, "project-1", "provider-installed", "boxd", `{"region":"nyc"}`, nil)
}

// A provider the API made is taken over by an entry of its name, keeping its
// ID; with no pools, the entry is applied whole.
func TestConfiguredProviderTakesOverOneTheAPIMade(t *testing.T) {
	f := newConfiguredFixture(t)
	f.apiProvider(t, "project-1", "provider-1", "boxd", `{"region":"nyc","stateDir":"/var/x"}`, map[string]json.RawMessage{"apiKey": json.RawMessage(`"old"`)})

	f.start(t, onDefault(boxd(`{"region":"fra"}`, "new")))
	row := f.only(t, "project-1")
	if row.ID != "provider-1" || row.ManagedBy != model.ProviderManagedByConfig || string(row.Config) != `{"region":"fra"}` || f.secrets(t, row)["apiKey"] != "new" {
		t.Fatalf("taken over = %+v (key %q), want provider-1 as the file says", row, f.secrets(t, row)["apiKey"])
	}
}

// A takeover whose config is the same value, spelled otherwise, keeps the
// stored bytes: the provider's build key hashes them, and new bytes would
// rebuild it on every server (§3).
func TestTakingOverAnEqualConfigKeepsItsBytes(t *testing.T) {
	f := newConfiguredFixture(t)
	f.apiProvider(t, "project-1", "provider-1", "boxd", `{ "stateDir": "/var/x",  "region": "fra" }`, map[string]json.RawMessage{"apiKey": json.RawMessage(`"k"`)})
	f.pool(t, "project-1", "pool-1", "provider-1")
	before := f.only(t, "project-1")

	_, warnings := f.start(t, onDefault(boxd(`{"region":"fra","stateDir":"/var/x"}`, "k")))
	row := f.only(t, "project-1")
	if len(warnings) != 0 || row.ManagedBy != model.ProviderManagedByConfig || !bytes.Equal(row.Config, before.Config) || !bytes.Equal(row.EncryptedConfig, before.EncryptedConfig) {
		t.Fatalf("taken over: warnings %v, %+v; want it managed by config with config %s and its sealed key unchanged", warnings, row, before.Config)
	}
}

// Taking over a provider that has pools never changes its config: an entry
// that would is not applied, names the fields, and the provider stays the
// API's until the entry states them (§3).
func TestTakingOverAProviderWithPoolsKeepsItsConfig(t *testing.T) {
	f := newConfiguredFixture(t)
	f.apiProvider(t, "project-1", "provider-1", "boxd", `{"region":"nyc","stateDir":"/var/x"}`, map[string]json.RawMessage{"apiKey": json.RawMessage(`"old"`)})
	f.pool(t, "project-1", "pool-1", "provider-1")
	before := f.only(t, "project-1")

	svc, warnings := f.start(t, onDefault(boxd(`{"region":"nyc"}`, "")))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "config.stateDir") || !strings.Contains(warnings[0], "secrets.apiKey") || !strings.Contains(warnings[0], "projects.default.providers.boxd") {
		t.Fatalf("warnings = %v, want one naming the entry, config.stateDir and secrets.apiKey", warnings)
	}
	row := f.only(t, "project-1")
	if row.ManagedBy != model.ProviderManagedByAPI || row.Revision != before.Revision || string(row.Config) != string(before.Config) || f.secrets(t, row)["apiKey"] != "old" {
		t.Fatalf("after the conflict = %+v, want the API's provider as it was", row)
	}
	got, err := svc.GetSandboxProviderInstance(context.Background(), "project-1", "provider-1")
	if err != nil || !strings.Contains(got.ConfigConflict, "config.stateDir") {
		t.Fatalf("read = %+v, %v; want the conflict on it", got, err)
	}

	// Stated as the provider has them, a new key included, it is taken over.
	f.start(t, onDefault(boxd(`{"region":"nyc","stateDir":"/var/x"}`, "new")))
	row = f.only(t, "project-1")
	if row.ManagedBy != model.ProviderManagedByConfig || row.ConfigConflict != "" || f.secrets(t, row)["apiKey"] != "new" {
		t.Fatalf("after stating it = %+v (key %q), want it the file's, with the new key and no conflict", row, f.secrets(t, row)["apiKey"])
	}
}

// Two providers the API made with the entry's name are both left alone (§3).
func TestConfiguredProviderLeavesDuplicateNamesAlone(t *testing.T) {
	f := newConfiguredFixture(t)
	f.apiProvider(t, "project-1", "provider-1", "boxd", `{"region":"nyc"}`, nil)
	f.apiProvider(t, "project-1", "provider-2", "boxd", `{"region":"nyc"}`, nil)

	_, warnings := f.start(t, onDefault(boxd(`{"region":"fra"}`, "k")))
	if len(warnings) != 1 || !strings.Contains(warnings[0], "2 providers the API made are named boxd") {
		t.Fatalf("warnings = %v, want the duplicate names", warnings)
	}
	for _, row := range f.rows(t, "project-1") {
		if row.ManagedBy != model.ProviderManagedByAPI || string(row.Config) != `{"region":"nyc"}` {
			t.Fatalf("row %+v changed, want both left alone", row)
		}
	}
}

// An entry that conflicts with what is stored is not applied at all, the
// server starts, and the provider carries the conflict until a start applies
// the entry (§5).
func TestAConflictingEntryLeavesTheProviderAsItWas(t *testing.T) {
	f := newConfiguredFixture(t)
	f.start(t, onDefault(boxd(`{"region":"fra"}`, "key-1")))
	row := f.only(t, "project-1")
	f.pool(t, "project-1", "pool-1", row.ID)

	for name, entry := range map[string]config.ConfiguredProvider{
		"immutable field":  boxd(`{"region":"nyc"}`, "key-2"),
		"type":             {Name: "boxd", Type: "other", Config: json.RawMessage(`{"region":"fra"}`)},
		"refused endpoint": boxd(`{"region":"fra","endpoint":"https://10.0.0.2"}`, "key-2"),
	} {
		_, warnings := f.start(t, onDefault(entry))
		after := f.only(t, "project-1")
		if len(warnings) != 1 || after.Revision != row.Revision || after.Type != "remote" || string(after.Config) != `{"region":"fra"}` || f.secrets(t, after)["apiKey"] != "key-1" {
			t.Fatalf("%s: warnings %v, row %+v; want one warning and the provider as it was, key included", name, warnings, after)
		}
		if after.ConfigConflict == "" || !strings.HasSuffix(warnings[0], after.ConfigConflict+"; the provider is left as it was") {
			t.Fatalf("%s: conflict %q, warning %q; want the row to carry the warning's conflict", name, after.ConfigConflict, warnings[0])
		}
	}

	f.start(t, onDefault(boxd(`{"region":"fra","endpoint":"https://10.0.0.1"}`, "key-1")))
	if after := f.only(t, "project-1"); after.ConfigConflict != "" || string(after.Config) != `{"region":"fra","endpoint":"https://10.0.0.1"}` {
		t.Fatalf("after an entry that applies = %+v, want it applied and the conflict cleared", after)
	}
}

// With no pools, a changed immutable field is applied, and a changed type
// replaces the provider (§5).
func TestAProviderWithoutPoolsTakesAnyChange(t *testing.T) {
	f := newConfiguredFixture(t)
	f.start(t, onDefault(boxd(`{"region":"fra"}`, "")))
	first := f.only(t, "project-1")

	f.start(t, onDefault(boxd(`{"region":"nyc"}`, "")))
	if row := f.only(t, "project-1"); row.ID != first.ID || string(row.Config) != `{"region":"nyc"}` {
		t.Fatalf("after a region change = %+v, want %s in nyc", row, first.ID)
	}
	f.start(t, onDefault(config.ConfiguredProvider{Name: "boxd", Type: "other", Config: json.RawMessage(`{"region":"nyc"}`)}))
	if row := f.only(t, "project-1"); row.ID == first.ID || row.Type != "other" || row.ManagedBy != model.ProviderManagedByConfig {
		t.Fatalf("after a type change = %+v, want a new provider of type other", row)
	}
}

// A provider the file stops naming is deleted when it has no pools, and
// otherwise returned to the API with its key, no longer a default for new
// projects (§4).
func TestARemovedEntryReleasesItsProvider(t *testing.T) {
	f := newConfiguredFixture(t)
	withPools := boxd(`{"region":"fra"}`, "key-1")
	withPools.DefaultForNewProjects = true
	bare := config.ConfiguredProvider{Name: "bare", Type: "remote"}
	f.start(t, onDefault(withPools, bare))
	var kept model.SandboxProviderInstance
	for _, row := range f.rows(t, "project-1") {
		if row.Name == "boxd" {
			kept = row
		}
	}
	f.pool(t, "project-1", "pool-1", kept.ID)

	f.start(t, resourceproviders.Configured{})
	row := f.only(t, "project-1")
	if row.ID != kept.ID || row.ManagedBy != model.ProviderManagedByAPI || row.DefaultForNewProjects || f.secrets(t, row)["apiKey"] != "key-1" {
		t.Fatalf("after removal = %+v, want boxd kept, the API's, with its key and not a default", row)
	}
}

// An entry that sets an endpoint the policy refuses creates nothing (§5).
func TestAConfiguredEndpointIsHeldToThePolicy(t *testing.T) {
	f := newConfiguredFixture(t)
	_, warnings := f.start(t, onDefault(boxd(`{"region":"fra","endpoint":"https://10.0.0.2"}`, "k")))
	// The warning is logged, so it names the field and never its value.
	if len(warnings) != 1 || !strings.Contains(warnings[0], "config.endpoint") || strings.Contains(warnings[0], "10.0.0.2") || len(f.rows(t, "project-1")) != 0 {
		t.Fatalf("warnings %v, rows %v; want config.endpoint refused without its value, and nothing created", warnings, f.rows(t, "project-1"))
	}
	f.start(t, onDefault(boxd(`{"region":"fra","endpoint":"https://10.0.0.1"}`, "k")))
	if row := f.only(t, "project-1"); row.ManagedBy != model.ProviderManagedByConfig {
		t.Fatalf("allowed endpoint: %+v, want it created", row)
	}
}

// An entry that is wrong whatever is stored stops the server, naming it,
// never a secret's value (§1).
func TestPrepareRefusesAWrongEntry(t *testing.T) {
	f := newConfiguredFixture(t)
	for name, tc := range map[string]struct {
		entry config.ConfiguredProvider
		want  string
	}{
		"unknown type":     {config.ConfiguredProvider{Name: "boxd", Type: "nope"}, `no "nope" provider`},
		"secret in config": {boxd(`{"region":"fra","apiKey":"s3cret"}`, ""), "config.apiKey is a secret field"},
		"not a secret": {config.ConfiguredProvider{Name: "boxd", Type: "remote", Secrets: map[string]json.RawMessage{"region": json.RawMessage(`"s3cret"`)}},
			"secrets.region is not a secret field"},
		"unknown field":     {boxd(`{"regoin":"fra"}`, ""), "regoin"},
		"endpoint not text": {boxd(`{"endpoint":7}`, ""), "endpoint"},
	} {
		err := f.service(onDefault(tc.entry)).PrepareConfiguredProviders(context.Background())
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "projects.default.providers.boxd") || strings.Contains(err.Error(), "s3cret") {
			t.Errorf("%s: prepare = %v, want an error naming the entry and %q, without the value", name, err, tc.want)
		}
	}
}

// Moving the default project to one where an entry under default conflicts
// is refused, and nothing changes (§7).
func TestADefaultEntryConflictRefusesTheDefaultProjectMove(t *testing.T) {
	ctx := context.Background()
	f := newConfiguredFixture(t)
	svc, _ := f.start(t, onDefault(boxd(`{"region":"fra"}`, "k")))
	f.apiProvider(t, "project-2", "provider-2", "boxd", `{"region":"nyc","stateDir":"/var/x"}`, nil)
	f.pool(t, "project-2", "pool-2", "provider-2")

	err := f.st.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if _, err := txStore.SetDefaultProjectForUser(ctx, "user-1", "project-2", nil); err != nil {
			return err
		}
		return svc.ApplyConfiguredProvidersTx(ctx, txStore, txDB)
	})
	if statusOf(err) != http.StatusConflict || !strings.Contains(err.Error(), "projects.default.providers.boxd") {
		t.Fatalf("move = %v, want a 409 naming the entry", err)
	}
	project, err := f.st.GetDefaultProjectForUser(ctx, "user-1")
	if err != nil || project.ID != "project-1" {
		t.Fatalf("default project = %v, %v; want project-1 still", project, err)
	}
	if row := f.only(t, "project-1"); row.ManagedBy != model.ProviderManagedByConfig {
		t.Fatalf("project-1's provider = %+v, want it still the file's", row)
	}

	// Without the conflict the move takes the entry with it.
	if err := f.db.Write.Delete(&model.Pool{}, "id = ?", "pool-2").Error; err != nil {
		t.Fatal(err)
	}
	if err := f.st.Transaction(ctx, func(txStore *store.Store, txDB *gorm.DB) error {
		if _, err := txStore.SetDefaultProjectForUser(ctx, "user-1", "project-2", nil); err != nil {
			return err
		}
		return svc.ApplyConfiguredProvidersTx(ctx, txStore, txDB)
	}); err != nil {
		t.Fatalf("move = %v", err)
	}
	if rows := f.rows(t, "project-1"); len(rows) != 0 {
		t.Fatalf("old default's providers = %+v, want the file's deleted", rows)
	}
	if row := f.only(t, "project-2"); row.ID != "provider-2" || row.ManagedBy != model.ProviderManagedByConfig || string(row.Config) != `{"region":"fra"}` {
		t.Fatalf("new default's provider = %+v, want provider-2 taken over", row)
	}
}
