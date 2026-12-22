package secrets_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// An API key has nothing to renew, so the upstream's refusal is the whole
// story: what was stored is what was refused, and only a person can replace it.
func TestRecordRejectionOfATokenNeedsAPerson(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "dead-token")
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedOutcome, "")
	if err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	got := mustRejection(t, st, sec.ID, "api.github.com")
	if got.Reason != model.SecretRejectionReasonUnrefreshable {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonUnrefreshable)
	}
	if got.SandboxID != "sb-1" {
		t.Fatalf("sandbox = %q, want the one that saw it", got.SandboxID)
	}
	if got.Count != 1 {
		t.Fatalf("count = %d, want 1", got.Count)
	}
}

// The recoverable case, and the reason the control plane refreshes before it
// judges: an access token can die before its stated expiry — a sign-out
// elsewhere, a plan change — while the refresh token behind it is perfectly
// good. Asking a person to sign in again for that is asking them to redo work
// the credential can do itself.
func TestRecordRejectionRenewsAnOAuthCredentialBeforeJudgingIt(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenServer := newOAuthTokenServer(t, "rotated-access", "rotated-refresh", 3600)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             tokenServer.server.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, "")
	if err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	if n := tokenServer.calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want one forced refresh", n)
	}
	if rejections := mustRejections(t, st); len(rejections) != 0 {
		t.Fatalf("rejections = %v, want none: the credential renewed", rejections)
	}
	// And the renewed credential is what the next request carries.
	fresh, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatalf("get secret: %v", err)
	}
	value, err := st.OpenSecretValue(ctx, fresh)
	if err != nil {
		t.Fatalf("open value: %v", err)
	}
	if value.Token != "rotated-access" {
		t.Fatalf("token = %q, want the rotated one", value.Token)
	}
}

// A refresh token the endpoint refuses is the end of the line: it is spent,
// revoked, or belongs to a session somebody ended somewhere else.
func TestRecordRejectionRecordsAFailedRenewal(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(refusing.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "spent-refresh",
		TokenURL:             refusing.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedAfterRetryOutcome, "")
	if err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRefreshFailed {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonRefreshFailed)
	}
}

// A credential that renewed and was refused again is the one that costs the
// most certainty, and it is recorded as its own reason for that.
func TestRecordRejectionAfterASuccessfulRenewalSaysSo(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	// The endpoint hands back the same access token: a renewal that renewed
	// nothing, whatever it answered.
	tokenServer := newOAuthTokenServer(t, "refused-access", "rotated-refresh", 3600)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             tokenServer.server.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, "")
	if err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRejectedAfterRefresh {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonRejectedAfterRefresh)
	}
}

// A harness credential fails in every sandbox on that harness at once, and each
// of those is a report. Without the cooldown a project with twenty boxes on a
// dead subscription would spend twenty refresh tokens a minute against an
// endpoint that has already said no.
func TestRecordRejectionRenewsOncePerCooldown(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenServer := newOAuthTokenServer(t, "refused-access", "rotated-refresh", 3600)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             tokenServer.server.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	for _, sandbox := range []string{"sb-1", "sb-2", "sb-3"} {
		createSandbox(t, st, sandbox, "pool-1")
		mustAssign(t, st, sandbox, sec.ID, "SENTINEL-"+sandbox)
	}

	for _, sandbox := range []string{"sb-1", "sb-2", "sb-3"} {
		err := svc.RecordSandboxSecretRejection(ctx, "pool-1", sandbox, "SENTINEL-"+sandbox, "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, "")
		if err != nil {
			t.Fatalf("record rejection from %s: %v", sandbox, err)
		}
	}

	if n := tokenServer.calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want one for three sandboxes on one credential", n)
	}
	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Count != 3 {
		t.Fatalf("count = %d, want all three sightings", got.Count)
	}
	if got.SandboxID != "sb-3" {
		t.Fatalf("sandbox = %q, want the most recent one", got.SandboxID)
	}
}

// A lapsed subscription can hold a perfectly good refresh token, and that is
// the quiet failure: every rejection renews happily, reads as recovered,
// records nothing, and is refused again a minute later — forever, spending a
// rotating refresh token each time, with nothing on screen to show for it. A
// credential refused again right after a renewal is one the renewal did not
// save.
func TestARenewalThatFixesNothingIsNotRecoveryTwice(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	// The endpoint rotates happily every time it is asked.
	var minted atomic.Int32
	rotating := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		n := minted.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("rotated-%d", n),
			"refresh_token": fmt.Sprintf("refresh-%d", n),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	t.Cleanup(rotating.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             rotating.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	// The first rejection renews, and nothing is recorded: the new credential
	// deserves its chance.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record first rejection: %v", err)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none after a renewal", got)
	}

	// The renewed credential is refused too. That is the end of the renewing.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record second rejection: %v", err)
	}
	if n := minted.Load(); n != 1 {
		t.Fatalf("renewals = %d, want one: a second would have spent another refresh token for the same answer", n)
	}
	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRejectedAfterRefresh {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonRejectedAfterRefresh)
	}
}

// The renewal memory is per value. A person saving a new login over a
// credential the control plane just renewed has replaced the value the renewal
// was spent on: the new login has never been renewed, and its first refusal is
// judged afresh — renewed, not condemned. A second refusal of that same value
// inside the cooldown is the renewal that fixed nothing, as before.
func TestAReplacedValueIsNotJudgedUnderTheRenewalOfTheOneItReplaced(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	var minted atomic.Int32
	rotating := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		n := minted.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("rotated-%d", n),
			"refresh_token": fmt.Sprintf("refresh-%d", n),
			"expires_in":    3600,
			"token_type":    "Bearer",
		})
	}))
	t.Cleanup(rotating.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "old-access",
		RefreshToken:         "old-refresh",
		TokenURL:             rotating.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")
	generation := func() string {
		t.Helper()
		stored, err := st.GetSecret(ctx, "project-1", sec.ID)
		if err != nil {
			t.Fatal(err)
		}
		return stored.ValueGeneration()
	}

	// The old login is refused and renewed. A control-plane renewal keeps the
	// generation.
	old := generation()
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, old); err != nil {
		t.Fatalf("record rejection of the old login: %v", err)
	}
	if n := minted.Load(); n != 1 {
		t.Fatalf("renewals = %d, want the old login renewed once", n)
	}
	if got := generation(); got != old {
		t.Fatalf("generation after a renewal = %q, want it kept at %q", got, old)
	}

	// A person signs in again and saves the new login over the secret.
	value := apimodel.SecretValue{
		Token:                serverapi.NewOptString("new-access"),
		RefreshToken:         serverapi.NewOptString("new-refresh"),
		TokenUrl:             serverapi.NewOptString(rotating.URL),
		ClientId:             serverapi.NewOptString("client-1"),
		AccessTokenExpiresAt: serverapi.NewOptInt64(time.Now().Add(time.Hour).UnixMilli()),
	}
	if _, err := svc.UpdateSecret(ctx, "project-1", sec.ID, apimodel.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(value),
	}); err != nil {
		t.Fatalf("replace secret value: %v", err)
	}
	replaced := generation()
	if replaced == old {
		t.Fatalf("generation = %q after a replacement, want it moved", replaced)
	}

	// The new login's first refusal is a first refusal: it is renewed, and
	// nothing is recorded.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, replaced); err != nil {
		t.Fatalf("record first rejection of the new login: %v", err)
	}
	if n := minted.Load(); n != 2 {
		t.Fatalf("renewals = %d, want the new login renewed: no renewal was ever spent on it", n)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none: the new login was judged under the old one's renewal", got)
	}

	// Refused again inside the cooldown, the same value is the renewal that
	// fixed nothing.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, replaced); err != nil {
		t.Fatalf("record second rejection of the new login: %v", err)
	}
	if n := minted.Load(); n != 2 {
		t.Fatalf("renewals = %d, want no further renewal of the same value inside the cooldown", n)
	}
	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRejectedAfterRefresh {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonRejectedAfterRefresh)
	}
}

// A credential is refused per destination. One that answers for one host and is
// refused at another is two different facts, and condemning the credential
// outright would be the wrong one.
func TestRecordRejectionIsPerHost(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "a-token")
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	for _, host := range []string{"api.github.com", "uploads.github.com"} {
		if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", host, resourcesecrets.SecretRejectedOutcome, ""); err != nil {
			t.Fatalf("record rejection at %s: %v", host, err)
		}
	}
	if got := mustRejections(t, st); len(got) != 2 {
		t.Fatalf("rejections = %d, want one per host", len(got))
	}

	// And a clearance is per host too.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretAcceptedOutcome, ""); err != nil {
		t.Fatalf("record acceptance: %v", err)
	}
	remaining := mustRejections(t, st)
	if len(remaining) != 1 || remaining[0].Host != "uploads.github.com" {
		t.Fatalf("rejections = %v, want only the host that is still refusing", remaining)
	}
}

// However the credential came to be fixed, the window must stop asking for a
// sign-in that has already happened.
func TestAcceptedOutcomeClearsARejection(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "dead-token")
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretAcceptedOutcome, ""); err != nil {
		t.Fatalf("record acceptance: %v", err)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none after the credential worked", got)
	}
}

// Replacing the value is the remedy, so it is also the retraction: nothing
// recorded about the credential that was refused is still true.
func TestReplacingASecretValueClearsItsRejections(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "dead-token")
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	// A rename is not a replacement, and leaves the record standing.
	renamed := "github"
	if _, err := svc.UpdateSecret(ctx, "project-1", sec.ID, apimodel.UpdateSecretBody{
		Name: serverapi.NewOptString(renamed),
	}); err != nil {
		t.Fatalf("rename secret: %v", err)
	}
	if got := mustRejections(t, st); len(got) != 1 {
		t.Fatalf("rejections = %v, want the record to survive a rename", got)
	}

	value := apimodel.SecretValue{Token: serverapi.NewOptString("a-new-token")}
	if _, err := svc.UpdateSecret(ctx, "project-1", sec.ID, apimodel.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(value),
	}); err != nil {
		t.Fatalf("replace secret value: %v", err)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none after the value was replaced", got)
	}
}

// The listing has to say which credential was refused and what to do about it,
// which for a harness's own credential is signing that harness in again. A
// credential is the harness's when the config binds it at a variable it
// declares for one (ADR 26-12-18-506 §4).
func TestListSecretRejectionsNamesTheHarnessThatOwnsTheCredential(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	cfg := &model.HarnessConfig{
		ID: "harness-1", ProjectID: "project-1", Name: "Claude Code", Slug: "claude-code",
		Secrets: []model.HarnessConfigSecret{{Name: "ANTHROPIC_API_KEY"}},
	}
	if err := st.CreateHarnessConfig(ctx, cfg); err != nil {
		t.Fatalf("create harness config: %v", err)
	}
	sec := mustSecret(t, st, "claude-code oauth", "dead-token")
	if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
		ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: cfg.ID, Use: true, EnvName: "ANTHROPIC_API_KEY",
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatalf("create binding: %v", err)
	}
	// A variant binding the same key at its declared variable owns it too.
	variant := &model.HarnessConfig{
		ID: "harness-2", ProjectID: "project-1", Name: "Claude Code variant", Slug: "claude-variant",
		Secrets: []model.HarnessConfigSecret{{Name: "ANTHROPIC_API_KEY"}},
	}
	if err := st.CreateHarnessConfig(ctx, variant); err != nil {
		t.Fatalf("create variant: %v", err)
	}
	if err := st.CreateSecretBinding(ctx, &model.SecretBinding{
		ProjectID: "project-1", SecretID: sec.ID, TargetKind: model.SecretBindingTargetHarnessConfig, TargetID: variant.ID, Use: true, EnvName: "ANTHROPIC_API_KEY",
	}, store.BindingChange{Actor: "user-1"}); err != nil {
		t.Fatalf("create variant binding: %v", err)
	}
	createSandboxWithHarness(t, st, "sb-1", "pool-1", cfg.ID)
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	listed, err := svc.ListSecretRejections(ctx, "project-1")
	if err != nil {
		t.Fatalf("list rejections: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("rejections = %d, want 1", len(listed))
	}
	got := listed[0]
	if got.HarnessConfigID != cfg.ID || got.HarnessConfigName != "Claude Code" {
		t.Fatalf("harness = %q/%q, want the config that binds the credential", got.HarnessConfigID, got.HarnessConfigName)
	}
	if got.EnvName != "ANTHROPIC_API_KEY" {
		t.Fatalf("envName = %q, want the variable it is delivered in", got.EnvName)
	}
	if !slices.Equal(got.HarnessConfigIDs, []string{cfg.ID, variant.ID}) {
		t.Fatalf("harness configs = %v, want every config that owns the credential", got.HarnessConfigIDs)
	}
	if got.SecretName != "claude-code oauth" || got.SecretType != model.SecretTypeToken {
		t.Fatalf("secret = %q/%q, want the refused credential named", got.SecretName, got.SecretType)
	}

	// With one owner left the list is left out: a client from before it
	// refuses a response that carries it.
	if err := st.DeleteHarnessConfig(ctx, "project-1", variant.ID, nil); err != nil {
		t.Fatalf("delete variant: %v", err)
	}
	listed, err = svc.ListSecretRejections(ctx, "project-1")
	if err != nil || len(listed) != 1 {
		t.Fatalf("rejections = %v, %v; want one", listed, err)
	}
	if listed[0].HarnessConfigID != cfg.ID || listed[0].HarnessConfigIDs != nil {
		t.Fatalf("harness = %q, configs = %v; want the one owner and no list", listed[0].HarnessConfigID, listed[0].HarnessConfigIDs)
	}
}

// A report about a sandbox in another pool is not this pool's to make, the same
// rule resolving one follows.
func TestRecordRejectionRefusesAnotherPoolsSandbox(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "a-token")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	err := svc.RecordSandboxSecretRejection(ctx, "pool-2", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedOutcome, "")
	if err == nil {
		t.Fatal("record rejection from the wrong pool succeeded, want a refusal")
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none", got)
	}
}

func TestRecordRejectionRefusesAnUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "a-token")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", "shrugged", ""); err == nil {
		t.Fatal("unknown outcome was accepted, want a refusal")
	}
}

func mustRejection(t *testing.T, st *store.Store, secretID, host string) model.SecretRejection {
	t.Helper()
	got, err := st.GetSecretRejection(context.Background(), "project-1", secretID, host)
	if err != nil {
		t.Fatalf("get rejection: %v", err)
	}
	if got == nil {
		t.Fatalf("no rejection recorded for %s at %s", secretID, host)
	}
	return *got
}

func mustRejections(t *testing.T, st *store.Store) []model.SecretRejection {
	t.Helper()
	got, err := st.ListSecretRejections(context.Background(), "project-1")
	if err != nil {
		t.Fatalf("list rejections: %v", err)
	}
	return got
}

// A token endpoint having a bad day says nothing about anybody's credential. If
// a 5xx or an unreachable host were recorded as "renewal refused", the band
// would ask a person to redo a sign-in they do not need — and the standing row
// would then suppress the renewal that was about to work.
func TestATokenEndpointOutageIsNotAVerdict(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	var calls atomic.Int32
	erroring := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "discobox-sandbox-agent (port probe)" {
			return
		}
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(erroring.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             erroring.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none: the endpoint was down, the credential was not judged", got)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want the renewal to have been attempted", n)
	}

	// The next report, inside the backoff the outage started, does not call the
	// endpoint again and still records nothing: the endpoint is left alone
	// until the backoff passes (ADR 26-12-01-840 §2), and nothing about the
	// credential is sticky. That it renews once the backoff has passed is
	// TestARenewalIsTriedAgainOnceItsBackoffPasses's.
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record second rejection: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want the endpoint left alone during the backoff", n)
	}
	if got := mustRejections(t, st); len(got) != 0 {
		t.Fatalf("rejections = %v, want none: a renewal skipped for a backoff is not a verdict", got)
	}
}

// The endpoint's own refusal is the one refresh failure that is about the
// credential, and it is what a person has to act on.
func TestARefusedRenewalIsAVerdict(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(refusing.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "spent-refresh",
		TokenURL:             refusing.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRefreshFailed {
		t.Fatalf("reason = %q, want %q", got.Reason, model.SecretRejectionReasonRefreshFailed)
	}
}

// A clearance from the proxy only arrives while the process that reported the
// rejection is still running and still remembers it. Restart the pool agent, or
// delete the discobox that hit the failure, and a credential fixed upstream
// would keep a band nobody can dismiss — so a rejection nothing has observed
// lately is dropped on the way out.
func TestARejectionNothingHasSeenLatelyIsDropped(t *testing.T) {
	ctx := context.Background()
	svc, st, write := newResolveFixtureDB(t)

	fresh := mustSecret(t, st, "gh", "dead-token")
	stale := mustSecret(t, st, "npm", "old-token")
	for _, sec := range []*model.Secret{fresh, stale} {
		if err := st.RecordSecretRejection(ctx, &model.SecretRejection{
			ProjectID: "project-1", SecretID: sec.ID, Host: "api.example.com",
			Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: "sb-1",
		}); err != nil {
			t.Fatalf("record rejection: %v", err)
		}
	}
	// One of them was last seen long enough ago that nothing is failing on it.
	if err := write.WithContext(ctx).Model(&model.SecretRejection{}).
		Where("secret_id = ?", stale.ID).
		Update("last_seen_at", time.Now().Add(-2*time.Hour)).Error; err != nil {
		t.Fatalf("age the rejection: %v", err)
	}

	listed, err := svc.ListSecretRejections(ctx, "project-1")
	if err != nil {
		t.Fatalf("list rejections: %v", err)
	}
	if len(listed) != 1 || listed[0].SecretID != fresh.ID {
		t.Fatalf("rejections = %v, want only the one still being refused", listed)
	}
	// And it is gone, not merely hidden: the next read costs nothing, and the
	// next failure raises it again.
	if got := mustRejections(t, st); len(got) != 1 {
		t.Fatalf("stored rejections = %v, want the stale one deleted", got)
	}
}

// A standing rejection is kept alive by being seen, not by being re-judged.
// When the renewal cannot be judged at all — a token-endpoint outage outlasting
// the judge cooldown — the reports still arriving are the evidence the
// credential is still being refused, and without recording them the row ages
// out mid-incident and the band disappears while the failure continues.
func TestAStandingRejectionSurvivesAnUnjudgeableRenewal(t *testing.T) {
	ctx := context.Background()
	svc, st, write := newResolveFixtureDB(t)

	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)

	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "refused-access",
		RefreshToken:         "good-refresh",
		TokenURL:             down.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	// A rejection already stands, judged while the endpoint still answered.
	if err := st.RecordSecretRejection(ctx, &model.SecretRejection{
		ProjectID: "project-1", SecretID: sec.ID, Host: "api.anthropic.com",
		Reason: model.SecretRejectionReasonRefreshFailed, SandboxID: "sb-1",
	}); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	// Past the judge cooldown, so the next report re-judges rather than taking
	// the standing-row branch.
	if err := write.WithContext(ctx).Model(&model.SecretRejection{}).
		Where("secret_id = ?", sec.ID).
		Update("last_seen_at", time.Now().Add(-20*time.Minute)).Error; err != nil {
		t.Fatalf("age the rejection: %v", err)
	}

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}

	got := mustRejection(t, st, sec.ID, "api.anthropic.com")
	if got.Reason != model.SecretRejectionReasonRefreshFailed {
		t.Fatalf("reason = %q, want the standing reason kept rather than re-invented", got.Reason)
	}
	if time.Since(got.LastSeenAt) > time.Minute {
		t.Fatalf("lastSeenAt = %v, want the sighting recorded so the row does not age out mid-incident", got.LastSeenAt)
	}
	// And it is still listed, which is the half the user sees.
	listed, err := svc.ListSecretRejections(ctx, "project-1")
	if err != nil {
		t.Fatalf("list rejections: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("rejections = %v, want the credential still reported as refused", listed)
	}
}

// A report names the generation of the value the upstream refused. One about
// a value since replaced — a dead login reported after a new one was saved
// over it — says nothing about the value stored now: it renews nothing, which
// would spend the new login's refresh token, and records nothing (#1022).
// The same report about the value stored now is judged as ever.
func TestARejectionOfAReplacedValueIsNotJudged(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenServer := newOAuthTokenServer(t, "rotated-access", "rotated-refresh", 3600)
	sec := mustOAuthSecret(t, st, "claude", model.SecretValue{
		Token:                "saved-access",
		RefreshToken:         "saved-refresh",
		TokenURL:             tokenServer.server.URL,
		ClientID:             "client-1",
		AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
	})
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")

	resolved, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.example.com", 0)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	if resolved.ValueGeneration == "" || resolved.ValueGeneration != stored.ValueGeneration() {
		t.Fatalf("resolved generation = %q, want the stored value's %q", resolved.ValueGeneration, stored.ValueGeneration())
	}

	for _, outcome := range []string{resourcesecrets.SecretRejectedOutcome, resourcesecrets.SecretRejectedAfterRetryOutcome} {
		if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", outcome, "replaced-generation"); err != nil {
			t.Fatalf("record %s: %v", outcome, err)
		}
	}
	if n := tokenServer.calls.Load(); n != 0 {
		t.Fatalf("token endpoint calls = %d, want none for a value no longer stored", n)
	}
	if rejections := mustRejections(t, st); len(rejections) != 0 {
		t.Fatalf("rejections = %v, want none for a value no longer stored", rejections)
	}

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, resolved.ValueGeneration); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	if n := tokenServer.calls.Load(); n != 1 {
		t.Fatalf("token endpoint calls = %d, want the stored value renewed once", n)
	}
}

// An acceptance of a value since replaced does not retract what was recorded
// about the value stored now.
func TestAnAcceptanceOfAReplacedValueClearsNothing(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	sec := mustSecret(t, st, "gh", "dead-token")
	mustBind(t, st, sec.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", sec.ID, "SENTINEL-A")
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedOutcome, ""); err != nil {
		t.Fatal(err)
	}
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretAcceptedOutcome, "replaced-generation"); err != nil {
		t.Fatal(err)
	}
	if rejections := mustRejections(t, st); len(rejections) != 1 {
		t.Fatalf("rejections = %v, want the standing one kept", rejections)
	}
}

// A value replaced by an update marks every discobox holding the secret, so
// its pool is sent the value's new generation and drops the value it holds
// (#1022). A write that leaves the value as it is, a rename, marks nothing.
func TestReplacingAValueMarksItsHolders(t *testing.T) {
	ctx := testPrincipalContext()
	svc, _ := newAgentCredentialService(t)
	marks := &sentinelMarks{}
	svc.SetSecretHolders(marks)
	secret := createBearerSecret(ctx, t, svc)

	if _, err := svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{Name: serverapi.NewOptString("github-renamed")}); err != nil {
		t.Fatal(err)
	}
	if len(marks.secrets) != 0 {
		t.Fatalf("marked %v after a rename, want nothing", marks.secrets)
	}
	if _, err := svc.UpdateSecret(ctx, "project-1", secret.ID, services.UpdateSecretBody{
		Value: serverapi.NewOptSecretValue(serverapi.SecretValue{Token: serverapi.NewOptString("ghp_newnewnewnewnewnewnewnewnewnewne12")}),
	}); err != nil {
		t.Fatal(err)
	}
	if len(marks.secrets) != 1 || marks.secrets[0] != secret.ID {
		t.Fatalf("marked %v after a replaced value, want the secret's holders once", marks.secrets)
	}
}

// A report about the old secret's value that arrives after its variable was
// rebound to another secret is about a value the sentinel no longer stands
// for: the generation names its secret, so it is dropped even when both
// values were written at the same instant, and spends nothing of the new
// secret's (ADR 26-11-19-927 §5).
func TestARejectionOfTheSecretAVariableWasReboundFromIsNotJudged(t *testing.T) {
	ctx := context.Background()
	svc, st := newResolveFixture(t)

	tokenServer := newOAuthTokenServer(t, "rotated-access", "rotated-refresh", 3600)
	value := func(access string) model.SecretValue {
		return model.SecretValue{Token: access, RefreshToken: access + "-refresh", TokenURL: tokenServer.server.URL, ClientID: "client-1",
			AccessTokenExpiresAt: time.Now().Add(time.Hour).UnixMilli()}
	}
	personal := mustOAuthSecret(t, st, "personal", value("personal-access"))
	team := mustOAuthSecret(t, st, "team", value("team-access"))
	written := personal.ValueWrittenAt()
	if err := st.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error {
		return tx.Model(&model.Secret{}).Where("id = ?", team.ID).Update("value_updated_at", written).Error
	}); err != nil {
		t.Fatal(err)
	}
	mustBind(t, st, personal.ID, model.SecretBindingTargetProject, "project-1")
	createSandbox(t, st, "sb-1", "pool-1")
	mustAssign(t, st, "sb-1", personal.ID, "SENTINEL-A")
	resolved, err := svc.ResolveSandboxSecret(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.example.com", 0)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}

	// The variable is rebound: the row keeps its sentinel and stands for the
	// team secret now.
	rows, err := st.ListSandboxSecrets(ctx, "project-1", "sb-1")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	rows[0].SecretID = team.ID
	if err := st.UpdateSandboxSecret(ctx, &rows[0]); err != nil {
		t.Fatal(err)
	}
	stored, err := st.GetSecret(ctx, "project-1", team.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ValueGeneration() == resolved.ValueGeneration {
		t.Fatalf("team generation %q is the personal value's", stored.ValueGeneration())
	}
	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.anthropic.com", resourcesecrets.SecretRejectedOutcome, resolved.ValueGeneration); err != nil {
		t.Fatalf("record: %v", err)
	}
	if n := tokenServer.calls.Load(); n != 0 {
		t.Fatalf("token endpoint calls = %d, want none for the old secret's value", n)
	}
	if rejections := mustRejections(t, st); len(rejections) != 0 {
		t.Fatalf("rejections = %v, want none for the old secret's value", rejections)
	}
}

// A sandbox listing what it holds is told which of its credentials an upstream
// refuses (#1745): holding a credential is not the same as it working, and the
// agent holding it is the one that otherwise spends its time finding out. A
// rejection nothing has seen lately is no longer claimed there either, nor one
// at a host the sandbox's own grants do not reach.
func TestASandboxsListSaysWhichCredentialsAreRefused(t *testing.T) {
	ctx := context.Background()
	svc, st, write := newResolveFixtureDB(t)
	createSandbox(t, st, "sb-1", "pool-1")

	dead := mustSecret(t, st, "gh", "dead-token")
	mustBindAs(t, st, &model.SecretBinding{SecretID: dead.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "GH_TOKEN"})
	mustAssign(t, st, "sb-1", dead.ID, "SENTINEL-A")
	fixed := mustSecret(t, st, "npm", "old-token")
	mustBindAs(t, st, &model.SecretBinding{SecretID: fixed.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "NPM_TOKEN"})
	healthy := mustSecret(t, st, "pypi", "good-token")
	mustBindAs(t, st, &model.SecretBinding{SecretID: healthy.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, EnvName: "PYPI_TOKEN"})
	// A secret this sandbox may send to one host only: a refusal elsewhere,
	// where another sandbox sends it, is not this sandbox's to be told.
	narrowed := mustSecret(t, st, "registry", "some-token")
	mustBindAs(t, st, &model.SecretBinding{SecretID: narrowed.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: "sb-1", Use: true, EnvName: "REGISTRY_TOKEN",
		Routes: []model.SecretRoute{{Hosts: []string{"registry.example.com"}}}})
	for _, host := range []string{"registry.example.com", "elsewhere.example.com"} {
		if err := st.RecordSecretRejection(ctx, &model.SecretRejection{
			ProjectID: "project-1", SecretID: narrowed.ID, Host: host,
			Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: "sb-other",
		}); err != nil {
			t.Fatalf("record rejection: %v", err)
		}
	}

	if err := svc.RecordSandboxSecretRejection(ctx, "pool-1", "sb-1", "SENTINEL-A", "api.github.com", resourcesecrets.SecretRejectedAfterRetryOutcome, ""); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	if err := st.RecordSecretRejection(ctx, &model.SecretRejection{
		ProjectID: "project-1", SecretID: fixed.ID, Host: "registry.npmjs.org",
		Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: "sb-other",
	}); err != nil {
		t.Fatalf("record rejection: %v", err)
	}
	if err := write.WithContext(ctx).Model(&model.SecretRejection{}).
		Where("secret_id = ?", fixed.ID).
		Update("last_seen_at", time.Now().Add(-2*time.Hour)).Error; err != nil {
		t.Fatalf("age the rejection: %v", err)
	}

	credentials, err := svc.ListSandboxCredentials(ctx, "pool-1", "sb-1", false)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	byName := map[string]services.SandboxCredential{}
	for _, credential := range credentials {
		byName[credential.Name] = credential
	}
	if len(byName) != 4 {
		t.Fatalf("credentials = %+v, want gh, npm, pypi and registry", credentials)
	}
	if got := byName["registry"].Rejections; len(got) != 1 || got[0].Host != "registry.example.com" {
		t.Fatalf("registry rejections = %+v, want only the one at the host its binding reaches", got)
	}
	refused := byName["gh"].Rejections
	if len(refused) != 1 || refused[0].Host != "api.github.com" || refused[0].Reason != model.SecretRejectionReasonUnrefreshable ||
		time.Since(refused[0].LastSeenAt) > time.Minute || refused[0].FirstSeenAt.IsZero() {
		t.Fatalf("gh rejections = %+v, want api.github.com refused just now, unrefreshable", refused)
	}
	if got := byName["npm"].Rejections; len(got) != 0 {
		t.Fatalf("npm rejections = %+v, want none: nothing has seen it refused for two hours", got)
	}
	if got := byName["pypi"].Rejections; len(got) != 0 {
		t.Fatalf("pypi rejections = %+v, want none", got)
	}
}
