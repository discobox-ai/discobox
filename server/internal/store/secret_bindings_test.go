package store_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// bindingFixture is a project with a harness config, two sandboxes on it and
// a secret, for the binding tests.
func bindingFixture(t *testing.T) (*store.Store, *model.Sandbox, *model.Sandbox, *model.Secret) {
	t.Helper()
	ctx := context.Background()
	s, _ := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	config := &model.HarnessConfig{ID: "hc-1", ProjectID: "project-1", Slug: "codex", Name: "Codex", RunCommand: []string{"codex"}}
	if err := s.CreateHarnessConfig(ctx, config); err != nil {
		t.Fatalf("create harness config: %v", err)
	}
	var sandboxes []*model.Sandbox
	for _, id := range []string{"sb-1", "sb-2"} {
		sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id,
			SandboxManifest: model.SandboxManifest{HarnessConfigID: &config.ID}}
		if err := s.CreateSandbox(ctx, sandbox); err != nil {
			t.Fatalf("create sandbox: %v", err)
		}
		sandboxes = append(sandboxes, sandbox)
	}
	secret := &model.Secret{ID: "sec-1", ProjectID: "project-1", Name: "github", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"github.com"}}}, EncryptedValue: []byte(`{"token":"t"}`)}
	if err := s.CreateSecret(ctx, secret); err != nil {
		t.Fatalf("create secret: %v", err)
	}
	return s, sandboxes[0], sandboxes[1], secret
}

func createBinding(t *testing.T, s *store.Store, binding *model.SecretBinding) *model.SecretBinding {
	t.Helper()
	binding.ProjectID = "project-1"
	if err := s.CreateSecretBinding(context.Background(), binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	return binding
}

// revision is a binding's revision as stored, which is what a grant is
// marked with.
func revision(t *testing.T, s *store.Store, binding *model.SecretBinding) string {
	t.Helper()
	stored, err := s.SecretBindingByExactID(context.Background(), binding.ProjectID, binding.ID)
	if err != nil {
		t.Fatal(err)
	}
	return stored.RevisionMark()
}

// Per variable the narrowest level that binds it wins, with no stacking; a
// delegation at any level applies; a lapsed binding, and one handed on under
// a lapsed parent, is not there (ADR 26-10-27-880 §2, §3).
func TestResolveBindingsNarrowestWins(t *testing.T) {
	ctx := context.Background()
	s, sb1, sb2, secret := bindingFixture(t)
	now := time.Now().UTC()
	lapsed := now.Add(-time.Minute)
	project := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "GH_TOKEN"})
	harness := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: "hc-1", Use: true, EnvName: "GH_TOKEN"})
	createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "OTHER", ExpiresAt: &lapsed})
	delegate := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Delegate: true, ExpiresAt: &lapsed})
	own := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb2.ID, Use: true, EnvName: "GH_TOKEN"})
	createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb2.ID, Use: true, EnvName: "CHILD", ParentID: delegate.ID})

	one, err := s.ResolveSandboxBindings(ctx, sb1, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(one.Use) != 1 || one.Use[0].Binding.ID != harness.ID || len(one.Delegate) != 0 {
		t.Fatalf("sb-1 = %+v, want the harness config's GH_TOKEN alone", one)
	}
	two, err := s.ResolveSandboxBindings(ctx, sb2, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(two.Use) != 1 || two.Use[0].Binding.ID != own.ID {
		t.Fatalf("sb-2 = %+v, want its own GH_TOKEN and nothing under a lapsed parent", two)
	}
	atProject, err := s.ResolveBindings(ctx, "project-1", store.BindingTargetsAt("project-1", model.SecretBindingTargetProject, "project-1"), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(atProject.Use) != 1 || atProject.Use[0].Binding.ID != project.ID {
		t.Fatalf("project = %+v, want its own GH_TOKEN", atProject)
	}
}

// Resolving every harness config at once answers what resolving each alone
// does: its own bindings, the project's, and its own sign-in and no other's.
func TestResolveHarnessConfigBindingsMatchesResolvingEach(t *testing.T) {
	ctx := context.Background()
	s, _, _, secret := bindingFixture(t)
	now := time.Now().UTC()
	lapsed := now.Add(-time.Minute)
	for _, id := range []string{"hc-2", "hc-3"} {
		if err := s.CreateHarnessConfig(ctx, &model.HarnessConfig{ID: id, ProjectID: "project-1", Slug: id, Name: id, RunCommand: []string{id}}); err != nil {
			t.Fatal(err)
		}
	}
	signIn := &model.Secret{ID: "sec-signin", ProjectID: "project-1", Name: "sign-in", Type: model.SecretTypeToken, SignInHarnessConfigID: "hc-2",
		Routes: []model.SecretRoute{{Hosts: []string{"github.com"}}}, EncryptedValue: []byte(`{"token":"t"}`)}
	if err := s.CreateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	on := func(kind, target string, binding model.SecretBinding) *model.SecretBinding {
		binding.TargetKind, binding.TargetID = kind, target
		if binding.SecretID == "" {
			binding.SecretID = secret.ID
		}
		return createBinding(t, s, &binding)
	}
	project, config := model.SecretBindingTargetProject, model.SecretBindingTargetHarnessConfig
	on(project, "project-1", model.SecretBinding{Use: true, EnvName: "GH_TOKEN"})
	on(project, "project-1", model.SecretBinding{Use: true, EnvName: "LAPSED", ExpiresAt: &lapsed})
	parent := on(project, "project-1", model.SecretBinding{Delegate: true})
	lapsedParent := on(config, "hc-3", model.SecretBinding{Delegate: true, ExpiresAt: &lapsed})
	on(config, "hc-1", model.SecretBinding{Use: true, EnvName: "GH_TOKEN"})
	on(config, "hc-1", model.SecretBinding{Use: true, EnvName: "HANDED_ON", ParentID: parent.ID})
	on(config, "hc-1", model.SecretBinding{Use: true, EnvName: "HANDED_ON_BY_A_LAPSED", ParentID: lapsedParent.ID})
	on(config, "hc-2", model.SecretBinding{Use: true, EnvName: "GH_TOKEN", SecretID: signIn.ID})

	configs, err := s.ListHarnessConfigs(ctx, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	together, err := s.ResolveHarnessConfigBindings(ctx, "project-1", configs, now)
	if err != nil || len(together) != 3 {
		t.Fatalf("together = %+v, %v; want one for each of three configs", together, err)
	}
	for i, cfg := range configs {
		alone, err := s.ResolveBindings(ctx, "project-1", store.BindingTargetsAt("project-1", config, cfg.ID), now)
		if err != nil {
			t.Fatal(err)
		}
		// Only a listing counts a config's bound secrets.
		for j := range together[i].SignIns {
			together[i].SignIns[j].Config.BoundSecrets = 0
		}
		if !reflect.DeepEqual(together[i], alone) {
			t.Errorf("%s resolved together = %+v\nalone = %+v", cfg.ID, together[i], alone)
		}
		if signedIn := len(alone.SignIns) == 1; signedIn != (cfg.ID == "hc-2") {
			t.Errorf("%s sign-ins = %+v, want one on hc-2 alone", cfg.ID, alone.SignIns)
		}
	}
}

// Removing a binding removes what was handed on under it, each recorded.
func TestDeleteSecretBindingCascades(t *testing.T) {
	ctx := context.Background()
	s, sb1, sb2, secret := bindingFixture(t)
	parent := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Delegate: true})
	child := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb2.ID, Use: true, EnvName: "GH_TOKEN", ParentID: parent.ID})

	deleted, err := s.DeleteSecretBinding(ctx, "project-1", parent.ID, store.BindingChange{Actor: "user-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 2 || deleted[0].ID != parent.ID || deleted[1].ID != child.ID {
		t.Fatalf("deleted = %+v, want the parent then its child", deleted)
	}
	events, err := s.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: child.ID})
	if err != nil || len(events) != 2 || events[0].Event != model.SecretBindingEventDeleted ||
		events[0].Actor != model.SecretBindingActorSystem || events[0].Cause != parent.ID {
		t.Fatalf("child events = %+v, %v; want its removal caused by its parent", events, err)
	}
}

// Every sentinel has a grant, since a pool sends one with none nowhere: the
// secret's route lists, the binding's when it has any, its parent's when it
// has any, and the earlier expiry; one whose binding is gone gets a single
// grant of one empty list (ADR 26-10-27-880 §4, ADR 26-11-03-329 §3).
func TestSentinelGrantsCoverEverySentinel(t *testing.T) {
	ctx := context.Background()
	s, sb1, sb2, secret := bindingFixture(t)
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	parent := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Delegate: true,
		Routes: []model.SecretRoute{{Hosts: []string{"api.github.com"}}}, ExpiresAt: &expires})
	child := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb2.ID, Use: true, EnvName: "GH_TOKEN", ParentID: parent.ID})
	rows := []model.SandboxSecret{
		{SecretID: secret.ID, BindingID: child.ID, EnvName: "GH_TOKEN", Sentinel: "S-CHILD"},
		{SecretID: secret.ID, BindingID: "bind_gone", EnvName: "GONE", Sentinel: "S-GONE"},
		{SecretID: secret.ID, EnvName: "NONE", Sentinel: "S-NONE"},
	}
	got, err := s.SentinelGrants(ctx, sb2, rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]secretroute.Grant{
		"S-CHILD": {{Lists: [][]secretroute.Route{{{Hosts: []string{"github.com"}}}, {{Hosts: []string{"api.github.com"}}}}, ExpiresAt: &expires, Binding: child.ID, Revision: revision(t, s, child)}},
		"S-GONE":  {{Lists: [][]secretroute.Route{{}}}},
		"S-NONE":  {{Lists: [][]secretroute.Route{{}}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("grants = %+v, want %+v", got, want)
	}
}

// An addition stacks on the plain binding of its variable as a grant of its
// own, with its own routes and expiry, without shadowing the binding a
// harness config gives; one of another secret, or lapsed, is no grant; and
// with no plain binding the addition that lapses last delivers the variable
// (ADR 26-11-03-329 §§1–3).
func TestAdditionsStackOnTheBindingOfTheirVariable(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	other := &model.Secret{ID: "sec-2", ProjectID: "project-1", Name: "npm", Type: model.SecretTypeToken,
		Routes: []model.SecretRoute{{Hosts: []string{"registry.npmjs.org"}}}, EncryptedValue: []byte(`{"token":"t"}`)}
	if err := s.CreateSecret(ctx, other); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	hour, twoHours, gone := now.Add(time.Hour), now.Add(2*time.Hour), now.Add(-time.Minute)
	base := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: "hc-1",
		Use: true, EnvName: "GH_TOKEN", Routes: []model.SecretRoute{{Hosts: []string{"github.com"}, Methods: []string{"GET"}}}})
	added := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "GH_TOKEN", Routes: []model.SecretRoute{{Hosts: []string{"github.com"}, Methods: []string{"POST"}}}, ExpiresAt: &hour})
	createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "GH_TOKEN", ExpiresAt: &gone})
	unapplied := createBinding(t, s, &model.SecretBinding{SecretID: other.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "GH_TOKEN", ExpiresAt: &hour})
	alone := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "GITHUB_TOKEN", ExpiresAt: &hour})
	last := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "GITHUB_TOKEN", ExpiresAt: &twoHours})

	effective, err := s.ResolveSandboxBindings(ctx, sb1, now)
	if err != nil {
		t.Fatal(err)
	}
	gh, ok := effective.UseFor(model.UseSlot{EnvName: "GH_TOKEN"})
	if !ok || gh.Binding.ID != base.ID || len(gh.Additions) != 1 || gh.Additions[0].Binding.ID != added.ID {
		t.Fatalf("GH_TOKEN = %+v, want the harness config's binding with the live addition of its secret on it", gh)
	}
	if len(effective.Unapplied) != 1 || effective.Unapplied[0].Binding.ID != unapplied.ID {
		t.Fatalf("unapplied = %+v, want the addition of another secret", effective.Unapplied)
	}
	github, ok := effective.UseFor(model.UseSlot{EnvName: "GITHUB_TOKEN"})
	if !ok || github.Binding.ID != last.ID || len(github.Additions) != 1 || github.Additions[0].Binding.ID != alone.ID {
		t.Fatalf("GITHUB_TOKEN = %+v, want the addition that lapses last delivering it, the other stacked on it", github)
	}

	grants, err := s.SentinelGrants(ctx, sb1, []model.SandboxSecret{{SecretID: secret.ID, BindingID: base.ID, EnvName: "GH_TOKEN", Sentinel: "S"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []secretroute.Grant{
		{Lists: [][]secretroute.Route{{{Hosts: []string{"github.com"}}}, {{Hosts: []string{"github.com"}, Methods: []string{"GET"}}}}, Binding: base.ID, Revision: revision(t, s, base)},
		{Lists: [][]secretroute.Route{{{Hosts: []string{"github.com"}}}, {{Hosts: []string{"github.com"}, Methods: []string{"POST"}}}}, ExpiresAt: &hour, Adds: true, Binding: added.ID, Revision: revision(t, s, added)},
	}
	if !reflect.DeepEqual(grants["S"], want) {
		t.Fatalf("grants = %+v, want the base's and the addition's, each whole", grants["S"])
	}
	// A row materialized for another binding than the one the variable now
	// stands on is given no additions: they stack on what delivers it.
	stale, err := s.SentinelGrants(ctx, sb1, []model.SandboxSecret{{SecretID: secret.ID, BindingID: added.ID, EnvName: "GH_TOKEN", Sentinel: "S"}}, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale["S"]) != 1 {
		t.Fatalf("grants = %+v, want the row's own binding's alone", stale["S"])
	}
}

// A use binding in a variable the discobox runs on, stored before one was
// refused (#1545), stands and is listed with why, but delivers nothing: no
// sentinel replaces the discobox's PATH. What it delegates still applies.
func TestABindingInAVariableTheDiscoboxRunsOnIsNotApplied(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	now := time.Now().UTC()
	hour := now.Add(time.Hour)
	path := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: "hc-1", Use: true, EnvName: "PATH"})
	added := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID,
		Use: true, Adds: true, EnvName: "PATH", ExpiresAt: &hour})
	both := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, Delegate: true, EnvName: "LD_PRELOAD"})
	token := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH_TOKEN"})

	effective, err := s.ResolveSandboxBindings(ctx, sb1, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(effective.Use) != 1 || effective.Use[0].Binding.ID != token.ID {
		t.Fatalf("use = %+v, want GH_TOKEN alone", effective.Use)
	}
	if len(effective.Delegate) != 1 || effective.Delegate[0].Binding.ID != both.ID {
		t.Fatalf("delegate = %+v, want the LD_PRELOAD binding's delegation", effective.Delegate)
	}
	got := map[string]string{}
	for _, unapplied := range effective.Unapplied {
		got[unapplied.Binding.ID] = unapplied.NotApplied
	}
	for _, binding := range []*model.SecretBinding{path, added, both} {
		if !strings.Contains(got[binding.ID], "runs on") {
			t.Errorf("binding in %s: not applied = %q, want why", binding.EnvName, got[binding.ID])
		}
	}
	if len(got) != 3 {
		t.Errorf("unapplied = %+v, want the three in variables the discobox runs on", effective.Unapplied)
	}
}

// One plain use binding per target and variable, and any number of
// additions beside it (idx_secret_binding_variable).
func TestATargetHoldsOnePlainUseBindingPerVariable(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	expires := time.Now().UTC().Add(time.Hour)
	createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH_TOKEN"})
	for range 2 {
		createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, Adds: true, EnvName: "GH_TOKEN", ExpiresAt: &expires})
	}
	second := &model.SecretBinding{ProjectID: "project-1", SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH_TOKEN"}
	if err := s.CreateSecretBinding(ctx, second, store.BindingChange{Actor: "user-1"}); err == nil {
		t.Fatal("a second plain use binding in one variable was stored")
	}
}

// Every binding written with an expiry arms the expiry sweep at that instant,
// in the transaction that writes it, whoever writes it.
func TestABindingWithAnExpiryArmsTheSweep(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	expires := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	binding := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH", ExpiresAt: &expires})
	read := func() []time.Time {
		t.Helper()
		var at []time.Time
		if err := s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
			return tx.Table("reconcile_dirty").Where("resource_type = ? AND resource_id = ?", store.BindingExpiryResourceType, store.BindingExpiryID).Pluck("not_before", &at).Error
		}); err != nil {
			t.Fatal(err)
		}
		return at
	}
	if at := read(); len(at) != 1 || !at[0].Equal(expires) {
		t.Fatalf("sweep armed at %v, want %v", at, expires)
	}
	sooner := expires.Add(-30 * time.Minute)
	binding.ExpiresAt = &sooner
	if err := s.UpdateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if at := read(); len(at) != 1 || !at[0].Equal(sooner) {
		t.Fatalf("sweep armed at %v after shortening, want %v", at, sooner)
	}
}

// Every update advances a binding's revision, one write after another within
// a clock tick included, and from the row as stored, not the copy written: a
// grant marked with it is the binding's grant as of that write (ADR
// 26-12-04-514 §2).
func TestEveryUpdateAdvancesABindingsRevision(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	binding := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH"})
	first := revision(t, s, binding)
	stale := *binding
	for range 2 {
		if err := s.UpdateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := revision(t, s, binding); got == first || got != binding.RevisionMark() || binding.Revision != 3 {
		t.Fatalf("revision = %s after two updates from %s (copy %d), want 3", got, first, binding.Revision)
	}
	if err := s.UpdateSecretBinding(ctx, &stale, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if stale.Revision != 4 {
		t.Fatalf("an update from a copy read before two others left revision %d, want 4", stale.Revision)
	}
}

// An attachment ends with its harness config: deleting the config hands its
// deleted bindings to the caller to mark, and no sandbox names it after.
func TestDeletingAHarnessConfigEndsItsAttachments(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	other := &model.HarnessConfig{ID: "hc-other", ProjectID: "project-1", Slug: "other", Name: "Other", RunCommand: []string{"other"}}
	if err := s.CreateHarnessConfig(ctx, other); err != nil {
		t.Fatal(err)
	}
	binding := createBinding(t, s, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: other.ID, Use: true, EnvName: "GH"})
	if attached, err := s.AttachSandboxHarnessConfig(ctx, "project-1", sb1.ID, other.ID); err != nil || !attached {
		t.Fatalf("attach = %v, %v", attached, err)
	}
	var handed []string
	if err := s.DeleteHarnessConfig(ctx, "project-1", other.ID, func(txStore *store.Store, _ *gorm.DB, deleted []model.SecretBinding) error {
		covered, err := txStore.ListSandboxIDsCoveredBy(ctx, "project-1", model.SecretBindingTargetHarnessConfig, other.ID)
		if err != nil || len(covered) != 1 || covered[0] != sb1.ID {
			t.Errorf("covered while deleting = %v, %v; want the attached sandbox, to mark it", covered, err)
		}
		for _, d := range deleted {
			handed = append(handed, d.ID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(handed) != 1 || handed[0] != binding.ID {
		t.Fatalf("handed = %v, want the config's binding", handed)
	}
	after, err := s.GetSandbox(ctx, "project-1", sb1.ID)
	if err != nil || len(after.AttachedHarnessConfigIDs) != 0 {
		t.Fatalf("attached = %v, %v; want none", after.AttachedHarnessConfigIDs, err)
	}
}

// Every event's snapshot names the secret, whichever writer made the change.
func TestBindingEventsNameTheSecret(t *testing.T) {
	ctx := context.Background()
	s, sb1, _, secret := bindingFixture(t)
	binding := &model.SecretBinding{ProjectID: "project-1", SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: sb1.ID, Use: true, EnvName: "GH"}
	if err := s.CreateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	binding.Routes = []model.SecretRoute{{Hosts: []string{"api.github.com"}}}
	if err := s.UpdateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteSecretBinding(ctx, "project-1", binding.ID, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	events, err := s.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: binding.ID})
	if err != nil || len(events) != 3 {
		t.Fatalf("events = %+v, %v; want three", events, err)
	}
	for _, event := range events {
		if event.Binding.SecretName != "github" {
			t.Fatalf("%s snapshot names %q, want github", event.Event, event.Binding.SecretName)
		}
	}
}

// A binding's events read newest first even when the clock does not move
// between them, as Windows' coarse clock often does not.
func TestBindingEventsKeepTheirOrderWithinOneClockTick(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createSecret(t, s, "sec-tick", "tick")
	binding := &model.SecretBinding{ProjectID: "project-1", SecretID: "sec-tick", TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "TICK"}
	if err := s.CreateSecretBinding(ctx, binding, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteSecretBinding(ctx, "project-1", binding.ID, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	// Both in one tick, as the clock would have it, and the delete's ID
	// sorting below the create's, so neither the time nor the ID orders them.
	tick := time.Now().UTC()
	if err := db.Write.WithContext(ctx).Model(&model.SecretBindingEvent{}).Where("binding_id = ?", binding.ID).
		Update("at", tick).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Write.WithContext(ctx).Model(&model.SecretBindingEvent{}).Where("binding_id = ? AND event = ?", binding.ID, model.SecretBindingEventDeleted).
		Update("id", "bev_0").Error; err != nil {
		t.Fatal(err)
	}
	events, err := s.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: binding.ID})
	if err != nil || len(events) != 2 || events[0].Event != model.SecretBindingEventDeleted || !events[0].At.Equal(tick) {
		t.Fatalf("events = %+v, %v; want the delete first, at the clock's own time", events, err)
	}
}

// A rebound is in the replaced binding's history as well as its own, and
// keeps its place there within one clock tick: after the replaced binding's
// creation and split, before a later change to it, whatever order the two
// bindings' own sequences and the events' IDs would give.
func TestARebindKeepsItsPlaceInTheReplacedBindingsHistory(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createSecret(t, s, "sec-old", "old")
	createSecret(t, s, "sec-new", "new")
	// Each event gets an ID sorting below the one before, so the IDs order
	// them backwards.
	label := 9
	relabel := func() {
		t.Helper()
		if err := db.Write.WithContext(ctx).Model(&model.SecretBindingEvent{}).Where("id NOT LIKE 'bev_tick_%'").
			Update("id", fmt.Sprintf("bev_tick_%d", label)).Error; err != nil {
			t.Fatal(err)
		}
		label--
	}
	old := &model.SecretBinding{ProjectID: "project-1", SecretID: "sec-old", TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, Delegate: true, EnvName: "TICK"}
	if err := s.CreateSecretBinding(ctx, old, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	relabel()
	replaced := *old
	// The rebind splits it: it loses its use and keeps its delegation.
	old.Use, old.EnvName = false, ""
	if err := s.UpdateSecretBinding(ctx, old, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	relabel()
	made := &model.SecretBinding{ProjectID: "project-1", SecretID: "sec-new", TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "TICK"}
	if err := s.CreateSecretBinding(ctx, made, store.BindingChange{Actor: "user-1", Replaced: &replaced}); err != nil {
		t.Fatal(err)
	}
	relabel()
	old.Use, old.EnvName = true, "TOCK"
	if err := s.UpdateSecretBinding(ctx, old, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatal(err)
	}
	relabel()
	// All in one tick, as a coarse clock would have it.
	if err := db.Write.WithContext(ctx).Model(&model.SecretBindingEvent{}).Where("project_id = ?", "project-1").
		Update("at", time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	events, err := s.ListSecretBindingEvents(ctx, "project-1", store.SecretBindingEventFilter{BindingID: old.ID})
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, event.Event)
	}
	want := []string{model.SecretBindingEventUpdated, model.SecretBindingEventRebound, model.SecretBindingEventUpdated, model.SecretBindingEventCreated}
	if fmt.Sprint(kinds) != fmt.Sprint(want) {
		t.Fatalf("replaced binding's history = %v, want %v, newest first", kinds, want)
	}
}
