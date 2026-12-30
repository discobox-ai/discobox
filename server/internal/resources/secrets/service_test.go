package secrets_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/cluster"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func newTestService(t *testing.T) *resourcesecrets.Service {
	t.Helper()
	svc, _ := newTestServiceWithStore(t)
	return svc
}

// newTestServiceWithStore is newTestService with the store it reads, for a
// test that writes what the service only reads (a pool's plan report).
func newTestServiceWithStore(t *testing.T) (*resourcesecrets.Service, *store.Store) {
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
	if err := db.Write.WithContext(ctx).Create(&model.Project{
		ID:          "project-1",
		OwnerUserID: "user-1",
		Name:        "Project",
	}).Error; err != nil {
		t.Fatalf("create project: %v", err)
	}

	st := store.New(db.Write, db.Read)
	return resourcesecrets.NewService(st, testMember(t, db.Write), sandbox.EndpointPolicy{}), st
}

func testPrincipalContext() context.Context {
	return auth.WithPrincipal(context.Background(), auth.Principal{
		Type:   auth.PrincipalTypeUser,
		UserID: "user-1",
	})
}

// A project holds as many secrets as it has names for. The uniqueness domain
// includes the name because nothing infers a host any more: without it, one
// unbound token was all a project could have, and a GitHub token and an OpenAI
// key could not coexist.
func TestSecretsWithDifferentNamesCoexistUnbound(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)

	for _, name := range []string{"gh", "openai", "npm"} {
		if _, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
			Name:  name,
			Type:  serverapi.CreateSecretBodyTypeToken,
			Value: serverapi.SecretValue{Token: serverapi.NewOptString("value-" + name)},
		}); err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
	}

	// The same name twice is the collision that remains, and it comes back as
	// something the caller can act on rather than a constraint violation.
	_, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:  "gh",
		Type:  serverapi.CreateSecretBodyTypeToken,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("another")},
	})
	if err == nil {
		t.Fatal("two secrets took the same name")
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusConflict {
		t.Fatalf("error = %v, want a 409 the caller can read", err)
	}
	for _, want := range []string{`"gh"`, "pick another name"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %v, want it to carry %q", err, want)
		}
	}
}

// Registering an OAuth credential by hand: everything the control plane needs
// to renew it goes in, and what comes back says what the credential is without
// being it.
func TestAnOAuthSecretIsRegisteredAndDescribed(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)

	created, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:   "claude",
		Type:   serverapi.CreateSecretBodyTypeOAuth,
		Routes: hostRoutes("api.anthropic.com"),
		Value: serverapi.SecretValue{
			Token:                serverapi.NewOptString("sk-ant-oat01-access"),
			RefreshToken:         serverapi.NewOptString("sk-ant-ort01-refresh"),
			TokenUrl:             serverapi.NewOptString("https://console.anthropic.com/v1/oauth/token"),
			ClientId:             serverapi.NewOptString("client-123"),
			Scopes:               serverapi.NewOptNilStringArray([]string{"user:profile", "user:inference"}),
			SubscriptionType:     serverapi.NewOptString("max"),
			AccessTokenExpiresAt: serverapi.NewOptInt64(1893456000000),
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	got, err := svc.GetSecret(ctx, "project-1", created.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.OAuth == nil {
		t.Fatal("the credential says nothing about itself")
	}
	if got.OAuth.TokenURL != "https://console.anthropic.com/v1/oauth/token" || got.OAuth.ClientID != "client-123" {
		t.Fatalf("oauth = %#v, want where it renews and whose it is", got.OAuth)
	}
	if len(got.OAuth.Scopes) != 2 || got.OAuth.SubscriptionType != "max" {
		t.Fatalf("oauth = %#v, want what the grant may do", got.OAuth)
	}
	if got.OAuth.AccessTokenExpiresAt != 1893456000000 || !got.OAuth.Refreshable {
		t.Fatalf("oauth = %#v, want the expiry and that it can renew", got.OAuth)
	}

	// What it must never say: the credential, or the thing that mints one.
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, secret := range []string{"sk-ant-oat01-access", "sk-ant-ort01-refresh"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("the secret leaks %q: %s", secret, encoded)
		}
	}

	// And a listing says the same, since that is where somebody looks first.
	listed, err := svc.ListSecrets(ctx, "project-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 1 || listed[0].OAuth == nil || !listed[0].OAuth.Refreshable {
		t.Fatalf("listed = %#v, want the same summary", listed)
	}
}

// Whoever ran the sign-in hands over a confidential client's secret with the
// tokens (ADR 26-10-07-005 §4). It is kept, sealed with the value, for
// refreshes, and nothing the API returns carries it.
func TestOAuthSecretKeepsTheClientSecretItIsGiven(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newResolveFixture(t)

	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:   "linear",
		Type:   serverapi.CreateSecretBodyTypeOAuth,
		Routes: hostRoutes("api.linear.app"),
		Value: serverapi.SecretValue{
			Token:        serverapi.NewOptString("lin_oauth_access"),
			RefreshToken: serverapi.NewOptString("lin_oauth_refresh"),
			TokenUrl:     serverapi.NewOptString("https://api.linear.app/oauth/token"),
			ClientId:     serverapi.NewOptString("client-x"),
			ClientSecret: serverapi.NewOptString("lin_client_secret"),
		},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	val, err := st.OpenSecretValue(ctx, secret)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if val.ClientSecret != "lin_client_secret" {
		t.Fatalf("stored client secret = %q", val.ClientSecret)
	}
	listed, err := svc.ListSecrets(ctx, "project-1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	body, err := json.Marshal(listed)
	if err != nil {
		t.Fatalf("marshal listing: %v", err)
	}
	if strings.Contains(string(body), "lin_client_secret") {
		t.Fatalf("the listing carries the client secret: %s", body)
	}
}

// A token secret is the value the proxy swaps in for its sentinel. With no
// value there is nothing to swap, so every use sends the sentinel itself:
// the create is refused, as an empty refresh output already is.
func TestTokenWithEmptyValueIsRefused(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)

	for _, token := range []string{"", "   "} {
		_, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
			Name:  "empty " + strings.Repeat("x", len(token)),
			Type:  serverapi.CreateSecretBodyTypeToken,
			Value: serverapi.SecretValue{Token: serverapi.NewOptString(token)},
		})
		if err == nil {
			t.Fatalf("accepted a token secret with value %q", token)
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Fatalf("error = %v, want a 400", err)
		}
	}
}

// Replacing a token secret's value with nothing is refused the same way, and
// leaves the value it had.
func TestTokenUpdateToEmptyValueIsRefused(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)

	sec, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:  "real",
		Type:  serverapi.CreateSecretBodyTypeToken,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("real-value")},
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	for _, token := range []string{"", "   "} {
		_, err := svc.UpdateSecret(ctx, "project-1", sec.ID, services.UpdateSecretBody{
			Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString(token)}),
		})
		if err == nil {
			t.Fatalf("accepted an update to value %q", token)
		}
		var status interface{ StatusCode() int }
		if !errors.As(err, &status) || status.StatusCode() != http.StatusBadRequest {
			t.Fatalf("error = %v, want a 400", err)
		}
	}
	after, err := svc.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.ValueGeneration() != sec.ValueGeneration() {
		t.Fatalf("value generation moved from %q to %q on a refused update", sec.ValueGeneration(), after.ValueGeneration())
	}
}

// An oauth secret is one that renews itself. Without the material for that,
// calling it oauth promises a refresh nothing can perform.
func TestOAuthWithoutRefreshMaterialIsRefused(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)

	_, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:  "half an oauth",
		Type:  serverapi.CreateSecretBodyTypeOAuth,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("sk-ant-oat01-access")},
	})
	if err == nil {
		t.Fatal("accepted an oauth secret that cannot renew itself")
	}
	if !strings.Contains(err.Error(), "refreshToken") || !strings.Contains(err.Error(), "store it as a token") {
		t.Fatalf("error = %v, want it to say what is missing and what to do", err)
	}
}

func TestSecretDisplayMetadata(t *testing.T) {
	ctx := testPrincipalContext()
	svc := newTestService(t)
	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:    "harness",
		Type:    serverapi.CreateSecretBodyTypeToken,
		Value:   serverapi.SecretValue{Token: serverapi.NewOptString("fixture-token")},
		Account: serverapi.NewOptString("fixture-account"),
		Plan:    serverapi.NewOptString("fixture-plan"),
	})
	if err != nil || secret.Account != "fixture-account" || secret.Plan != "fixture-plan" {
		t.Fatalf("create did not return display metadata: %v", err)
	}

	person := auth.WithPrincipal(t.Context(), auth.Principal{
		Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://issuer.example", "user-1"), ProjectRole: model.ProjectRoleAdmin,
	})
	hidden, err := svc.GetSecret(person, "project-1", secret.ID)
	if err != nil || hidden.Account != "" || hidden.Plan != "" {
		t.Fatalf("a person should receive a redacted secret: %v", err)
	}
	sandbox := auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sb-1"})
	for name, caller := range map[string]context.Context{"a person": person, "sandbox": sandbox} {
		_, err := svc.UpdateSecret(caller, "project-1", secret.ID, services.UpdateSecretBody{Account: serverapi.NewOptNilString("someone-else")})
		if !isStatus(err, http.StatusForbidden) {
			t.Fatalf("%s setting account: err = %v, want 403", name, err)
		}
	}

	renewed, err := svc.RefreshSecret(ctx, "project-1", secret.ID, services.RefreshSecretBody{
		Value: "renewed-token",
		Via:   serverapi.RefreshSecretBodyViaEntered,
	})
	if err != nil || renewed.Account != "fixture-account" || renewed.Plan != "fixture-plan" {
		t.Fatalf("renewing the credential should keep its display metadata: %+v, %v", renewed, err)
	}

	var clearPlan serverapi.OptNilString
	clearPlan.SetToNull()
	updated, err := svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{Plan: clearPlan})
	if err != nil || updated.Account != "fixture-account" || updated.Plan != "" {
		t.Fatalf("metadata edit should preserve omitted account and clear null plan: %v", err)
	}

	updated, err = svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString("renewed-token")}),
	})
	if err != nil || updated.Account != "fixture-account" {
		t.Fatalf("handing back the stored value should keep its metadata: %+v, %v", updated, err)
	}

	updated, err = svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString("replacement-token")}),
	})
	if err != nil || updated.Account != "" || updated.Plan != "" {
		t.Fatalf("credential replacement should clear omitted metadata: %v", err)
	}
}

// Account and plan can be an email or a login: everyone who lists the secret
// but a person this server signed in gets them blank, and nobody else names
// them in a create (ADR 26-11-19-219 §3).
func TestAccountMetadataIsWithheldFromEveryoneButADirectUser(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)
	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:    "harness-login",
		Type:    serverapi.CreateSecretBodyTypeToken,
		Value:   serverapi.SecretValue{Token: serverapi.NewOptString("fixture-token")},
		Account: serverapi.NewOptString("fixture-account"),
		Plan:    serverapi.NewOptString("fixture-plan"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Delegated on the project, so the lead lists it too.
	mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Delegate: true})

	listed := func(caller context.Context) *model.Secret {
		t.Helper()
		secrets, err := svc.ListSecrets(caller, "project-1")
		if err != nil {
			t.Fatal(err)
		}
		for i := range secrets {
			if secrets[i].ID == secret.ID {
				return &secrets[i]
			}
		}
		t.Fatalf("secrets = %+v; want %s listed", secrets, secret.ID)
		return nil
	}
	if mine := listed(ctx); mine.Account != "fixture-account" || mine.Plan != "fixture-plan" {
		t.Fatalf("the person's listing = %q, %q; want the account and plan", mine.Account, mine.Plan)
	}
	person := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePerson, UserID: auth.PersonUserID("https://issuer.example", "user-1"), ProjectRole: model.ProjectRoleAdmin})
	pool := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: testPoolID})
	for name, caller := range map[string]context.Context{"a discobox": asLead(), "a pool": pool, "a person": person} {
		if got := listed(caller); got.Account != "" || got.Plan != "" {
			t.Fatalf("%s listed account %q, plan %q; want both withheld", name, got.Account, got.Plan)
		}
	}

	for name, caller := range map[string]context.Context{"a discobox": asLead(), "a person": person} {
		_, err := svc.CreateSecret(caller, "project-1", services.CreateSecretBody{
			Name:    "named-by-" + strings.ReplaceAll(name, " ", "-"),
			Type:    serverapi.CreateSecretBodyTypeToken,
			Value:   serverapi.SecretValue{Token: serverapi.NewOptString("fixture-token")},
			Account: serverapi.NewOptString("someone-else"),
		})
		if !isStatus(err, http.StatusForbidden) {
			t.Fatalf("%s creating a secret naming an account: err = %v, want 403", name, err)
		}
	}
}

// testMember is the service's server among those sharing db: alone, as one
// test's server always is.
func testMember(t *testing.T, db *gorm.DB) *cluster.Member {
	t.Helper()
	member, err := cluster.Join(context.Background(), db, cluster.Options{SingleNode: true})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	t.Cleanup(member.Leave)
	return member
}

func TestPlanUsageIsOnlyTheCurrentValues(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newTestServiceWithStore(t)
	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:  "harness",
		Type:  serverapi.CreateSecretBodyTypeToken,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("first-login")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateSandboxSecret(ctx, &model.SandboxSecret{ID: "assignment-1", ProjectID: "project-1", SandboxID: "sandbox-1",
		SecretID: secret.ID, EnvName: "CLAUDE_CODE_OAUTH_TOKEN", Sentinel: "sentinel-1"}); err != nil {
		t.Fatal(err)
	}
	observe := func(at time.Time, utilization float64) {
		t.Helper()
		plan := modelusage.Plan{SecretID: secret.ID, ObservedAt: at, Windows: []modelusage.PlanWindow{{Name: "5h", Utilization: utilization}}}
		if err := st.RecordSecretPlan(ctx, "project-1", "sandbox-1", plan); err != nil {
			t.Fatal(err)
		}
	}
	served := func() (*model.SecretPlan, *model.SecretPlan) {
		t.Helper()
		got, err := svc.GetSecret(ctx, "project-1", secret.ID)
		if err != nil {
			t.Fatal(err)
		}
		listed, err := svc.ListSecrets(ctx, "project-1")
		if err != nil || len(listed) != 1 {
			t.Fatalf("list = %+v, %v", listed, err)
		}
		return got.PlanUsage, listed[0].PlanUsage
	}

	// Dated when the first login was written, and the update below waits for
	// the clock to pass that: Windows' clock is coarse enough that the
	// replacement could otherwise be stamped the same instant as this
	// observation, which then still counts as the current value's.
	first, err := svc.GetSecret(ctx, "project-1", secret.ID)
	if err != nil {
		t.Fatal(err)
	}
	firstWritten := first.ValueWrittenAt()
	observe(firstWritten, 0.9)
	if got, listed := served(); got == nil || listed == nil || got.Windows[0].Utilization != 0.9 {
		t.Fatalf("plan usage = %+v / %+v, want the first login's windows", got, listed)
	}

	// Another login's value: the windows the first one reported describe an
	// account this secret no longer holds, even as a pool sends them again.
	for !time.Now().After(firstWritten) {
		time.Sleep(time.Millisecond)
	}
	if _, err := svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString("second-login")}),
	}); err != nil {
		t.Fatal(err)
	}
	if got, listed := served(); got != nil || listed != nil {
		t.Fatalf("plan usage = %+v / %+v, want none once the value is replaced", got, listed)
	}

	observe(time.Now().Add(time.Second), 0.1)
	if got, listed := served(); got == nil || listed == nil || listed.Windows[0].Utilization != 0.1 {
		t.Fatalf("plan usage = %+v / %+v, want the second login's windows", got, listed)
	}
}
