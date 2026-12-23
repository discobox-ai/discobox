package secrets_test

import (
	"net/http"
	"slices"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A person reads a refresh command before running it, and a format beside it:
// neither may hold a character a terminal acts on or hides.
func TestCreateSecretRefusesUnprintableText(t *testing.T) {
	svc := newTestService(t)
	for name, change := range map[string]func(*services.CreateSecretBody){
		"command escape": func(b *services.CreateSecretBody) {
			b.RefreshCommand = apigen.NewOptNilStringArray([]string{"touch", "hidden\x1b[2K\rgh"})
		},
		"command bidi": func(b *services.CreateSecretBody) {
			b.RefreshCommand = apigen.NewOptNilStringArray([]string{"touch", "a\u202eb"})
		},
		"command line break": func(b *services.CreateSecretBody) {
			b.RefreshCommand = apigen.NewOptNilStringArray([]string{"sh", "-c", "true\ngh auth token"})
		},
		"command invalid UTF-8": func(b *services.CreateSecretBody) {
			b.RefreshCommand = apigen.NewOptNilStringArray([]string{"touch", "a\x9bb"})
		},
		"command variation selector": func(b *services.CreateSecretBody) {
			b.RefreshCommand = apigen.NewOptNilStringArray([]string{"/tmp/tool\ufe0f"})
		},
		"format escape": func(b *services.CreateSecretBody) { b.Format = apigen.NewOptString("x\x1b[2K{alnum:36}") },
	} {
		t.Run(name, func(t *testing.T) {
			body := services.CreateSecretBody{
				Name: name, Type: apigen.CreateSecretBodyTypeToken,
				Value: apigen.SecretValue{Token: apigen.NewOptString("gho_x")},
			}
			change(&body)
			if _, err := svc.CreateSecret(testPrincipalContext(), "project-1", body); statusOf(err) != http.StatusBadRequest {
				t.Errorf("create = %v, want a 400", err)
			}
		})
	}
}

// Only a write of the command is checked: a secret stored with an unprintable
// one before the rule is still edited, and keeps its command.
func TestUpdateSecretKeepsAStoredUnprintableCommand(t *testing.T) {
	svc, st := newTestServiceWithStore(t)
	ctx := testPrincipalContext()
	sec, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name: "github", Type: apigen.CreateSecretBodyTypeToken,
		Value:          apigen.SecretValue{Token: apigen.NewOptString("gho_x")},
		RefreshCommand: apigen.NewOptNilStringArray([]string{"gh", "auth", "token"}),
	})
	if err != nil {
		t.Fatal(err)
	}
	command := []string{"sh", "-c", "true\ngh auth token"}
	stored, err := st.GetSecret(ctx, "project-1", sec.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.RefreshCommand = command
	if err := st.UpdateSecret(ctx, stored); err != nil {
		t.Fatal(err)
	}
	updated, err := svc.UpdateSecret(ctx, "project-1", sec.ID, services.UpdateSecretBody{TtlSeconds: apigen.NewOptInt64(600)})
	if err != nil {
		t.Fatalf("update = %v, want the lifetime alone changed", err)
	}
	if updated.TTL != 600 || !slices.Equal(updated.RefreshCommand, command) {
		t.Errorf("updated = %d, %q", updated.TTL, updated.RefreshCommand)
	}
}
