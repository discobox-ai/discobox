package sandboxes

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

func wantProtectionStatus(t *testing.T, what string, err error, status int) apperrors.StatusError {
	t.Helper()
	var got apperrors.StatusError
	if !errors.As(err, &got) || got.Status != status {
		t.Fatalf("%s: %v, want a %d", what, err, status)
	}
	return got
}

// A protected sandbox is neither archived nor purged, whoever asks, and the
// refusal names how a person clears it (ADR 26-12-21-993 §4). Once a person
// has cleared it, the archive goes through.
func TestProtectedSandboxRefusesArchiveAndPurge(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	person := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	sandbox.DesiredState = model.DesiredStatePresent
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if err := svc.ProtectSandbox(person, "project-1", "sb-1"); err != nil {
		t.Fatalf("protect: %v", err)
	}
	before, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	_, err = svc.DeleteSandbox(person, "project-1", "sb-1")
	refusal := wantProtectionStatus(t, "archive", err, http.StatusConflict)
	if !strings.Contains(refusal.Message, "discobox unprotect sb-1") {
		t.Fatalf("refusal %q does not name how to clear the protection", refusal.Message)
	}
	wantProtectionStatus(t, "purge", svc.PurgeSandbox(person, "project-1", "sb-1"), http.StatusConflict)
	after, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if after.DesiredState != model.DesiredStatePresent || after.Generation != before.Generation {
		t.Fatalf("refused intents moved the sandbox: desired %s, generation %d -> %d", after.DesiredState, before.Generation, after.Generation)
	}

	if err := svc.UnprotectSandbox(person, "project-1", "sb-1"); err != nil {
		t.Fatalf("unprotect: %v", err)
	}
	if _, err := svc.DeleteSandbox(person, "project-1", "sb-1"); err != nil {
		t.Fatalf("archive once unprotected: %v", err)
	}
}

// Only a person clears protection: a discobox is refused, whatever it leads,
// and so is a workload (ADR 26-12-21-993 §3). The role tables keep both off
// the route; the service holds anyone who reaches it.
func TestOnlyAPersonClearsProtection(t *testing.T) {
	ctx, svc, st, _ := createIntentFixture(t)
	sandbox := &model.Sandbox{ID: "sb-1", ProjectID: "project-1", CreatedByUserID: "user-1", Name: "sb-1", PoolID: "pool-1"}
	sandbox.DesiredState = model.DesiredStatePresent
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create sandbox: %v", err)
	}
	if err := svc.ProtectSandbox(ctx, "project-1", "sb-1"); err != nil {
		t.Fatalf("protect: %v", err)
	}
	wantProtectionStatus(t, "unprotect by no one", svc.UnprotectSandbox(ctx, "project-1", "sb-1"), http.StatusForbidden)
	for name, principal := range map[string]auth.Principal{
		"a discobox":     {Type: auth.PrincipalTypeSandbox, SandboxID: "sb-lead", ProjectID: "project-1", UserID: "user-1"},
		"a workload":     {Type: auth.PrincipalTypeWorkload, UserID: "user-1", ProjectID: "project-1"},
		"a nameless one": {Type: auth.PrincipalTypeUser},
	} {
		wantProtectionStatus(t, "unprotect by "+name, svc.UnprotectSandbox(auth.WithPrincipal(ctx, principal), "project-1", "sb-1"), http.StatusForbidden)
	}
	got, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !got.Protected {
		t.Fatal("a refused unprotect cleared the protection")
	}
	for _, principal := range []auth.Principal{
		{Type: auth.PrincipalTypeUser, UserID: "user-1"},
		{Type: auth.PrincipalTypePerson, UserID: "oidc:issuer:alice", ProjectID: "project-1"},
	} {
		if err := svc.UnprotectSandbox(auth.WithPrincipal(ctx, principal), "project-1", "sb-1"); err != nil {
			t.Fatalf("unprotect by %s: %v", principal.Type, err)
		}
	}
}

// A create may ask for the sandbox protected, and its created event says so
// (ADR 26-12-21-993 §§2, 5). It is refused an archive from the start.
func TestCreateSandboxProtected(t *testing.T) {
	ctx, svc, st, _ := transferFixture(t)
	configuredHarness(t, st, "codex", "Codex")
	svc.SetReleaseBundles(release(platformOld))
	created, err := svc.CreateSandbox(ctx, "project-1", services.CreateSandboxBody{
		HarnessName: serverapi.NewOptString("codex"),
		Protected:   serverapi.NewOptBool(true),
	})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !created.Protected {
		t.Fatal("created sandbox is not protected")
	}
	events, err := st.ListSandboxEventsAfter(ctx, "project-1", 0, 10)
	if err != nil || len(events) == 0 || events[0].Type != model.SandboxEventCreated {
		t.Fatalf("events = %v, %v; want the created event first", events, err)
	}
	var data model.SandboxEventData
	if err := json.Unmarshal(events[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if !data.Protected {
		t.Fatalf("created event = %+v, want it protected", data)
	}
	_, err = svc.DeleteSandbox(ctx, "project-1", created.ID)
	wantProtectionStatus(t, "archive", err, http.StatusConflict)
}
