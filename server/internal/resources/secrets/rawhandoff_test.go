package secrets_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/secretroute"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// rawGrant is one lead's raw handoff through a door, as
// TestHandoffAuthorityMatrix makes a sentinel one.
type rawGrant struct {
	door   string
	secret string
	route  string
	ttl    int64
}

// handOnRaw makes g as the lead and returns the receipt of what it granted.
// A refused approval leaves the request pending; a refused create, no
// discobox.
func handOnRaw(t *testing.T, svc *resourcesecrets.Service, st *store.Store, g rawGrant) (*model.SecretGrantReceipt, error) {
	t.Helper()
	ctx := testPrincipalContext()
	r, err := secretroute.Parse(g.route)
	if err != nil {
		t.Fatal(err)
	}
	routes, err := services.Convert[[]apimodel.SecretRouteInput]([]model.SecretRoute{r})
	if err != nil {
		t.Fatal(err)
	}
	switch g.door {
	case "direct":
		return svc.CreateSandboxSecretBinding(asLead(), "project-1", testSandboxID, services.CreateSandboxSecretBindingBody{
			Secret: g.secret, EnvVar: apigen.NewOptString("GH"), Routes: routes, TtlSeconds: apigen.NewOptInt64(g.ttl),
			Raw: apigen.NewOptCreateSandboxSecretBindingBodyRaw(apigen.CreateSandboxSecretBindingBodyRawFile),
		})
	case "create":
		target := &model.Sandbox{ID: "sbx-new", ProjectID: "project-1", Name: "new", PoolID: testPoolID, CreatedBySandboxID: ptrString(leadID), ParentSandboxID: ptrString(leadID)}
		prepared, err := svc.PrepareSandboxBindings(asLead(), "project-1", target, []apimodel.SandboxBindingInput{{
			Secret: g.secret, EnvVar: apigen.NewOptString("GH"), Routes: routes, TtlSeconds: apigen.NewOptInt64(g.ttl),
			Raw: apigen.NewOptSandboxBindingInputRaw(apigen.SandboxBindingInputRawFile),
		}})
		if err == nil {
			err = st.Transaction(ctx, func(txStore *store.Store, _ *gorm.DB) error {
				if err := txStore.CreateSandbox(ctx, target); err != nil {
					return err
				}
				return resourcesecrets.StoreSandboxBindingsTx(ctx, txStore, prepared)
			})
		}
		if err != nil {
			if _, e := st.GetSandbox(ctx, "project-1", target.ID); e == nil {
				t.Fatal("a refused create left a discobox")
			}
			return nil, err
		}
		return prepared.Bindings[0].Receipt, nil
	default:
		req := createAgentRequest(ctx, t, svc)
		decision := apigen.SecretRequestPartDecision{
			Decision: apigen.SecretRequestPartDecisionDecisionApprove, Routes: routes, TtlSeconds: apigen.NewOptInt64(g.ttl),
			Raw: apigen.NewOptSecretRequestPartDecisionRaw(apigen.SecretRequestPartDecisionRawFile),
		}
		answer, err := svc.ApproveSecretRequest(asLead(), "project-1", req.ID, services.ApproveSecretRequestBody{
			SecretId: apigen.NewOptString(g.secret), Use: apigen.NewOptSecretRequestPartDecision(decision),
		})
		if err != nil {
			if stored, e := st.GetSecretRequest(ctx, "project-1", req.ID); e != nil || stored.Status != model.SecretRequestStatusPending {
				t.Fatalf("a refused approval changed the request: %+v, %v", stored, e)
			}
			return nil, err
		}
		if answer.DecidedBy != leadID || answer.Use.Grant == nil || answer.Use.Grant.Delivery != "file" || answer.Use.Grant.ParentBindingID != answer.Use.Receipt.ParentID {
			t.Fatalf("the request records %q deciding, grant %+v, want the lead, the value itself, and the parent", answer.DecidedBy, answer.Use.Grant)
		}
		return answer.Use.Receipt, nil
	}
}

// A lead hands a worker the value itself only from its own raw holding: a
// delegation that is also its raw use of the secret, delivered in it, of a
// secret that allows raw, and held there as any handoff is to the
// delegation's routes and lifetime (ADR 26-12-09-907 §§1-2), on every door.
func TestALeadHandsAValueOnRawOnlyFromItsOwnRawHolding(t *testing.T) {
	const limit = "GET api.github.com/repos/acme/**"
	for _, door := range []string{"approve", "direct", "create"} {
		for _, tc := range []struct {
			name string
			// hold binds what the lead holds of secret, and returns the
			// delegation a grant is made under.
			hold     func(t *testing.T, st *store.Store, secret *model.Secret, exp *time.Time) *model.SecretBinding
			allowRaw bool
			route    string
			ttl      int64
			want     string // "" grants; else the 403's words
		}{
			{name: "raw holding", allowRaw: true, route: "GET api.github.com/repos/acme/web/**", ttl: 60, hold: rawHolding},
			{name: "sentinel holding", allowRaw: true, route: "GET api.github.com/repos/acme/web/**", ttl: 60, want: "does not hold the value raw",
				hold: func(t *testing.T, st *store.Store, secret *model.Secret, exp *time.Time) *model.SecretBinding {
					return mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: leadID, Use: true, Delegate: true, EnvName: "GH_LEAD", Routes: mustRoutes(t, limit), ExpiresAt: exp})
				}},
			{name: "raw use beside a sentinel delegation", allowRaw: true, route: "GET api.github.com/repos/acme/web/**", ttl: 60, want: "does not hold the value raw",
				hold: func(t *testing.T, st *store.Store, secret *model.Secret, exp *time.Time) *model.SecretBinding {
					mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: leadID, Use: true, EnvName: "GH_LEAD", Raw: "env", ExpiresAt: exp})
					return mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: leadID, Delegate: true, Routes: mustRoutes(t, limit), ExpiresAt: exp})
				}},
			{name: "shadowed raw holding", allowRaw: true, route: "GET api.github.com/repos/acme/web/**", ttl: 60, want: "does not hold the value raw",
				hold: func(t *testing.T, st *store.Store, secret *model.Secret, exp *time.Time) *model.SecretBinding {
					parent := mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetProject, TargetID: "project-1", Use: true, Delegate: true, EnvName: "GH_LEAD", Raw: "env", Routes: mustRoutes(t, limit), ExpiresAt: exp})
					mustDeliverAs(t, st, leadID, secret.ID, "GH_LEAD")
					return parent
				}},
			{name: "secret allows no raw", route: "GET api.github.com/repos/acme/web/**", ttl: 60, want: "does not allow its value to be handed over raw", hold: rawHolding},
			{name: "wider routes", allowRaw: true, route: "DELETE api.github.com/repos/acme/**", ttl: 60, want: "routes", hold: rawHolding},
			{name: "longer lifetime", allowRaw: true, route: "GET api.github.com/repos/acme/web/**", ttl: 7200, want: "lifetime", hold: rawHolding},
		} {
			t.Run(door+"/"+tc.name, func(t *testing.T) {
				ctx := testPrincipalContext()
				svc, st := newAgentCredentialService(t)
				secret := createBearerSecret(ctx, t, svc)
				if tc.allowRaw {
					allowRaw(ctx, t, svc, secret)
				}
				exp := time.Now().UTC().Add(time.Hour)
				parent := tc.hold(t, st, secret, &exp)
				receipt, err := handOnRaw(t, svc, st, rawGrant{door: door, secret: secret.ID, route: tc.route, ttl: tc.ttl})
				if tc.want != "" {
					if !isStatus(err, http.StatusForbidden) || !strings.Contains(err.Error(), tc.want) {
						t.Fatalf("got %v, want a 403 saying %q", err, tc.want)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if receipt == nil || receipt.ParentID != parent.ID || receipt.Raw != "file" || receipt.Actor != leadID {
					t.Fatalf("receipt = %+v, want the value itself under %s, by the lead", receipt, parent.ID)
				}
				child, err := st.SecretBindingByExactID(ctx, "project-1", receipt.BindingID)
				if err != nil || child.Raw != "file" || child.ParentID != parent.ID || child.Delegate || child.ExpiresAt == nil || child.ExpiresAt.After(exp) {
					t.Fatalf("child = %+v, %v, want a raw use under the delegation, lapsing with it", child, err)
				}
			})
		}
	}
}

// rawHolding binds the lead one binding of secret that uses it raw and
// delegates it: what passes the value on raw.
func rawHolding(t *testing.T, st *store.Store, secret *model.Secret, exp *time.Time) *model.SecretBinding {
	t.Helper()
	return mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: leadID, Use: true, Delegate: true, EnvName: "GH_LEAD", Raw: "env", Routes: mustRoutes(t, "GET api.github.com/repos/acme/**"), ExpiresAt: exp})
}

func mustRoutes(t *testing.T, routes ...string) []model.SecretRoute {
	t.Helper()
	var out []model.SecretRoute
	for _, route := range routes {
		r, err := secretroute.Parse(route)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

// A raw child's value is resolved while its parent passes the value on raw,
// and the child goes when the parent stops passing it on raw, whichever way
// a person does that (a sentinel again, use turned off, or the lead's
// variable rebound to another secret, which splits the parent), while a
// sentinel child of the same parent stays (ADR 26-12-09-907 §3).
func TestARawChildStandsOnlyWhileItsParentHoldsRaw(t *testing.T) {
	ways := map[string]func(ctx context.Context, t *testing.T, svc *resourcesecrets.Service, parent *model.SecretBinding){
		"made a sentinel": func(ctx context.Context, t *testing.T, svc *resourcesecrets.Service, parent *model.SecretBinding) {
			if _, err := svc.UpdateSecretBinding(ctx, "project-1", parent.ID, services.UpdateSecretBindingBody{Raw: apigen.NewOptUpdateSecretBindingBodyRaw(apigen.UpdateSecretBindingBodyRawNone)}); err != nil {
				t.Fatal(err)
			}
		},
		"use turned off": func(ctx context.Context, t *testing.T, svc *resourcesecrets.Service, parent *model.SecretBinding) {
			if _, err := svc.UpdateSecretBinding(ctx, "project-1", parent.ID, services.UpdateSecretBindingBody{Use: apigen.NewOptBool(false)}); err != nil {
				t.Fatal(err)
			}
		},
		"variable rebound": func(ctx context.Context, t *testing.T, svc *resourcesecrets.Service, parent *model.SecretBinding) {
			createRoutedSecret(ctx, t, svc, "github-team", "github.com", 0)
			if _, err := svc.CreateSecretBinding(ctx, "project-1", services.CreateSecretBindingBody{
				Secret: "github-team", TargetKind: apigen.CreateSecretBindingBodyTargetKindSandbox, Target: apigen.NewOptString(leadID),
				EnvVar: apigen.NewOptString(parent.EnvName), Replaces: apigen.NewOptString(parent.ID),
			}); err != nil {
				t.Fatalf("rebind: %v", err)
			}
		},
	}
	for name, stop := range ways {
		t.Run(name, func(t *testing.T) {
			ctx := testPrincipalContext()
			svc, st := newAgentCredentialService(t)
			marks := &sentinelMarks{}
			svc.SetSecretHolders(marks)
			secret := createBearerSecret(ctx, t, svc)
			allowRaw(ctx, t, svc, secret)
			exp := time.Now().UTC().Add(time.Hour)
			parent := rawHolding(t, st, secret, &exp)
			receipt, err := handOnRaw(t, svc, st, rawGrant{door: "direct", secret: secret.ID, route: "GET api.github.com/repos/acme/web/**", ttl: 60})
			if err != nil {
				t.Fatal(err)
			}
			sentinel := mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: testSandboxID, Use: true, EnvName: "GH_OTHER", ParentID: parent.ID, ExpiresAt: &exp})
			if err := st.CreateSandboxSecret(ctx, &model.SandboxSecret{
				ProjectID: "project-1", SandboxID: testSandboxID, SecretID: secret.ID, EnvName: "GH", Sentinel: "child-handle", BindingID: receipt.BindingID, Raw: "file",
			}); err != nil {
				t.Fatal(err)
			}
			got, err := svc.ResolveSandboxRawSecret(ctx, testPoolID, testSandboxID, "child-handle")
			if err != nil || got.Status != model.SecretRequestStatusApproved || got.Value == nil || got.Value.Token == "" || got.BindingID != receipt.BindingID {
				t.Fatalf("raw resolve of the child = %+v, %v, want the value", got, err)
			}
			// A person editing the child may keep it raw only under a parent
			// that passes the value on raw.
			if _, err := svc.UpdateSecretBinding(ctx, "project-1", sentinel.ID, services.UpdateSecretBindingBody{Raw: apigen.NewOptUpdateSecretBindingBodyRaw(apigen.UpdateSecretBindingBodyRawEnv)}); err != nil {
				t.Fatalf("a person making a child raw under a raw holding = %v", err)
			}
			if _, err := svc.UpdateSecretBinding(ctx, "project-1", sentinel.ID, services.UpdateSecretBindingBody{Raw: apigen.NewOptUpdateSecretBindingBodyRaw(apigen.UpdateSecretBindingBodyRawNone)}); err != nil {
				t.Fatal(err)
			}
			marks.bindings = nil
			stop(ctx, t, svc, parent)
			if after, err := st.SecretBindingByExactID(ctx, "project-1", parent.ID); err != nil || after.PassesOnRaw() || !after.Delegate {
				t.Fatalf("parent after = %+v, %v; want a delegation no longer passing the value on raw", after, err)
			}
			if _, err := st.SecretBindingByExactID(ctx, "project-1", receipt.BindingID); err == nil {
				t.Fatal("the raw child outlived its parent holding the value raw")
			}
			if _, err := st.SecretBindingByExactID(ctx, "project-1", sentinel.ID); err != nil {
				t.Fatalf("the sentinel child went with the parent's raw: %v", err)
			}
			marked := false
			for _, binding := range marks.bindings {
				marked = marked || binding.ID == receipt.BindingID
			}
			if !marked {
				t.Fatal("dropping the raw child marked nobody to stop delivering it")
			}
			if got, err := svc.ResolveSandboxRawSecret(ctx, testPoolID, testSandboxID, "child-handle"); err != nil || got.Status != model.SecretRequestStatusDenied {
				t.Fatalf("raw resolve after the parent stopped passing raw = %+v, %v, want denied", got, err)
			}
			if _, err := svc.UpdateSecretBinding(ctx, "project-1", sentinel.ID, services.UpdateSecretBindingBody{Raw: apigen.NewOptUpdateSecretBindingBodyRaw(apigen.UpdateSecretBindingBodyRawEnv)}); !isStatus(err, http.StatusForbidden) {
				t.Fatalf("a person making a child raw under a parent not passing raw = %v, want 403", err)
			}
		})
	}
}

// A raw child whose parent no longer passes the value on raw, however it got
// so, delivers nothing: resolution drops it and its row's value is denied
// (ADR 26-12-09-907 §3).
func TestARawChildUnderASentinelParentDeliversNothing(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)
	secret := createBearerSecret(ctx, t, svc)
	allowRaw(ctx, t, svc, secret)
	parent := mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: leadID, Use: true, Delegate: true, EnvName: "GH_LEAD"})
	child := mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: testSandboxID, Use: true, EnvName: "GH", Raw: "env", ParentID: parent.ID})
	if err := st.CreateSandboxSecret(ctx, &model.SandboxSecret{
		ProjectID: "project-1", SandboxID: testSandboxID, SecretID: secret.ID, EnvName: "GH", Sentinel: "child-handle", BindingID: child.ID, Raw: "env",
	}); err != nil {
		t.Fatal(err)
	}
	sandbox, err := st.GetSandbox(ctx, "project-1", testSandboxID)
	if err != nil {
		t.Fatal(err)
	}
	effective, err := st.ResolveSandboxBindings(ctx, sandbox, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := effective.UseFor("GH"); ok {
		t.Fatal("a raw child under a sentinel parent applies")
	}
	if got, err := svc.ResolveSandboxRawSecret(ctx, testPoolID, testSandboxID, "child-handle"); err != nil || got.Status != model.SecretRequestStatusDenied {
		t.Fatalf("raw resolve = %+v, %v, want denied", got, err)
	}
}
