package harnessconfigs

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func oneSignInState(t *testing.T, s *Service, query services.HarnessSignInStatesQuery) services.HarnessSignIn {
	t.Helper()
	states, _, err := s.ListHarnessSignInStates(asOperator(), "project-1", query)
	if err != nil {
		t.Fatal(err)
	}
	if len(states) != 1 {
		t.Fatalf("states = %+v, want one", states)
	}
	return states[0]
}

// A sign-in meets the harness's need, and a sign-out leaves it unmet again.
func TestSignInStateFollowsTheSignIn(t *testing.T) {
	s, _, cfg := signInFixture(t)
	want := [][]string{{"ACME_OAUTH_TOKEN", "ACME_API_KEY"}}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.Needed || !got.ClientSignIn || !reflect.DeepEqual(got.Unmet, want) {
		t.Fatalf("before a sign-in = %+v, want %v unmet", got, want)
	}
	if _, err := s.SignInHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, keySignIn(cfg.Revision, "acme-key", "k")); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.Needed || got.SignedOut() {
		t.Fatalf("after a sign-in = %+v, want signed in", got)
	}
	if _, err := s.SignOutHarnessConfig(asOperator(), cfg.ProjectID, cfg.ID, "acme-key"); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); !got.SignedOut() {
		t.Fatalf("after a sign-out = %+v, want signed out", got)
	}
}

// A secret bound to the project reaches every discobox on the harness.
func TestSignInStateCountsAProjectBinding(t *testing.T) {
	s, _, cfg := signInFixture(t)
	secret := &model.Secret{
		ProjectID: cfg.ProjectID, Name: "key", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}, EncryptedValue: []byte(`{"token":"k"}`),
	}
	if err := s.store.CreateSecret(context.Background(), secret); err != nil {
		t.Fatal(err)
	}
	if err := s.store.CreateSecretBinding(context.Background(), &model.SecretBinding{
		ProjectID: cfg.ProjectID, SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: cfg.ProjectID,
		Use: true, EnvName: "ACME_API_KEY",
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{}); got.SignedOut() {
		t.Fatalf("state = %+v, want signed in by the project's binding", got)
	}
}

// The variables a launch sets itself count, and a harness is named as a create
// names it.
func TestSignInStatesQuery(t *testing.T) {
	s, _, cfg := signInFixture(t)
	other := &model.HarnessConfig{ProjectID: cfg.ProjectID, Slug: "plain", Name: "Plain", Bundle: "registry.example.com/plain:v1", BundleDigest: "sha256:two"}
	if err := s.store.CreateHarnessConfig(context.Background(), other); err != nil {
		t.Fatal(err)
	}
	states, _, err := s.ListHarnessSignInStates(asOperator(), cfg.ProjectID, services.HarnessSignInStatesQuery{})
	if err != nil || len(states) != 2 {
		t.Fatalf("states = %+v, %v; want both harnesses", states, err)
	}
	for _, selector := range []string{cfg.Slug, cfg.Name, cfg.ID} {
		got := oneSignInState(t, s, services.HarnessSignInStatesQuery{Harness: selector, Variables: []string{"ACME_API_KEY"}})
		if got.Config.ID != cfg.ID || got.SignedOut() {
			t.Errorf("%s with its key set = %+v, want acme signed in", selector, got)
		}
	}
	if got := oneSignInState(t, s, services.HarnessSignInStatesQuery{Harness: "acme", Variables: []string{"GH_TOKEN"}}); !got.SignedOut() {
		t.Errorf("acme with another variable set = %+v, want signed out", got)
	}
	_, _, err = s.ListHarnessSignInStates(asOperator(), cfg.ProjectID, services.HarnessSignInStatesQuery{Harness: "nope"})
	wantStatus(t, err, http.StatusNotFound, "an unknown harness")
}

// Who may sign in is what the sign-in route itself lets through.
func TestSignInStatesSayWhoMaySignIn(t *testing.T) {
	s, _, cfg := signInFixture(t)
	person := func(role string) auth.Principal {
		return auth.Principal{Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://idp.example.com", "a"), ProjectRole: role}
	}
	for name, tt := range map[string]struct {
		principal auth.Principal
		want      bool
	}{
		"the operator":       {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1", Scopes: []string{auth.ScopeAll}}, true},
		"a project admin":    {person(model.ProjectRoleAdmin), true},
		"a project member":   {person(model.ProjectRoleMember), false},
		"a workload":         {auth.Principal{Type: auth.PrincipalTypeWorkload, UserID: "oidc:x:y"}, false},
		"an asserted person": {auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-2", Issuer: "discobot"}, false},
	} {
		_, may, err := s.ListHarnessSignInStates(auth.WithPrincipal(context.Background(), tt.principal), cfg.ProjectID, services.HarnessSignInStatesQuery{})
		if err != nil || may != tt.want {
			t.Errorf("%s: may sign in = %v, %v; want %v", name, may, err, tt.want)
		}
	}
}

// The console polls the listing, so it reads as much for many harnesses as for
// one, and no bindings at all when every harness is settled without them.
func TestSignInStatesReadBindingsOnceForEveryHarness(t *testing.T) {
	ctx := context.Background()
	st, db := newTestStoreWithDB(t)
	s := &Service{store: st, sandboxes: &stubSandboxRuntime{}, harnesses: testReferences, servers: olderServers{}}
	secret := &model.Secret{
		ProjectID: "project-1", Name: "key", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}, EncryptedValue: []byte(`{"token":"k"}`),
	}
	if err := st.CreateSecret(ctx, secret); err != nil {
		t.Fatal(err)
	}
	add := func(slug string, needs, bound bool) {
		cfg := &model.HarnessConfig{ProjectID: "project-1", Slug: slug, Name: slug, Bundle: signInBundle, BundleDigest: "sha256:one"}
		if needs {
			cfg.Secrets, cfg.Providers = signInSecrets(), signInProviders(declaredRenewalURL, "api.example.com")
		}
		if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if !bound {
			return
		}
		if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
			ProjectID: "project-1", SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: cfg.ID,
			Use: true, EnvName: "ACME_API_KEY",
		}, store.BindingChange{Actor: "user-1"}); err != nil {
			t.Fatal(err)
		}
	}
	reads := map[string]int{}
	if err := db.Write.Callback().Query().After("gorm:query").Register("test:count_reads", func(tx *gorm.DB) {
		reads[tx.Statement.Table]++
	}); err != nil {
		t.Fatal(err)
	}
	list := func(query services.HarnessSignInStatesQuery) (map[string]bool, map[string]int) {
		t.Helper()
		reads = map[string]int{}
		states, _, err := s.ListHarnessSignInStates(asOperator(), "project-1", query)
		if err != nil {
			t.Fatal(err)
		}
		signedOut := map[string]bool{}
		for _, state := range states {
			signedOut[state.Config.Slug] = state.SignedOut()
		}
		// The fixtures added after this read too, and are not counted in it.
		listed := reads
		reads = map[string]int{}
		return signedOut, listed
	}

	add("plain", false, false)
	if _, got := list(services.HarnessSignInStatesQuery{}); got["secret_bindings"] != 0 || got["secrets"] != 0 {
		t.Errorf("reads with no harness that needs a login = %v, want no bindings or secrets", got)
	}
	add("out-1", true, false)
	_, one := list(services.HarnessSignInStatesQuery{})
	if one["secret_bindings"] == 0 {
		t.Fatalf("reads with one signed-out harness = %v, want its bindings among them", one)
	}
	add("in-1", true, true)
	add("plain-2", false, false)
	add("out-2", true, false)
	add("in-2", true, true)
	states, many := list(services.HarnessSignInStatesQuery{})
	if want := map[string]bool{"plain": false, "out-1": true, "in-1": false, "plain-2": false, "out-2": true, "in-2": false}; !reflect.DeepEqual(states, want) {
		t.Errorf("signed out = %v, want %v", states, want)
	}
	if !reflect.DeepEqual(many, one) {
		t.Errorf("reads with six harnesses = %v, want the %v one takes", many, one)
	}
	if _, got := list(services.HarnessSignInStatesQuery{Variables: []string{"ACME_API_KEY"}}); got["secret_bindings"] != 0 {
		t.Errorf("reads with the key in the launch's own variables = %v, want no bindings", got)
	}
}

// The console polls the listing and reads it again right after a sign-in, so it
// neither waits for SQLite's write connection nor reads a replica that lags.
func TestSignInStatesReadCurrentRowsDuringAWriteTransaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(asOperator(), 10*time.Second)
	defer cancel()
	db, err := database.New(database.Config{DSN: "sqlite3://" + filepath.Join(t.TempDir(), "discobox.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := db.Write.WithContext(ctx).Create(&model.Project{ID: "project-1", OwnerUserID: "user-1", Name: "Project"}).Error; err != nil {
		t.Fatal(err)
	}
	// The replica has the project and none of its harness configs yet.
	_, replica := newTestStoreWithDB(t)
	st := store.New(db.Write, replica.Read, store.WithCurrentRead(db.CurrentRead()))
	cfg := &model.HarnessConfig{
		ProjectID: "project-1", Slug: "acme", Name: "acme", Bundle: signInBundle, BundleDigest: "sha256:one",
		Secrets: signInSecrets(), Providers: signInProviders(declaredRenewalURL, "api.example.com"),
	}
	if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	tx := db.Write.WithContext(ctx).Begin()
	if tx.Error != nil {
		t.Fatal(tx.Error)
	}
	defer tx.Rollback()

	s := &Service{store: st, sandboxes: &stubSandboxRuntime{}, harnesses: testReferences, servers: olderServers{}}
	states, _, err := s.ListHarnessSignInStates(ctx, "project-1", services.HarnessSignInStatesQuery{})
	if err != nil {
		t.Fatalf("listing during a write transaction: %v", err)
	}
	if len(states) != 1 || !states[0].SignedOut() {
		t.Errorf("states = %+v, want acme signed out", states)
	}
}
