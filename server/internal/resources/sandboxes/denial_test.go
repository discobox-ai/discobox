package sandboxes

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A person's denial of an adoption keeps their message, checked as plain text
// first: one that is not is refused and the request stays waiting
// (ADR 26-12-04-993 §§1–3).
func TestDenyingAnAdoptionChecksAndKeepsItsMessage(t *testing.T) {
	s := metaFixture(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ctx := context.Background()
	if err := s.store.CreateSandbox(ctx, &model.Sandbox{ID: "lead", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", DiscoboxAPI: true, Name: "lead"}); err != nil {
		t.Fatal(err)
	}
	req := &model.AdoptionRequest{ProjectID: "project-1", RequesterSandboxID: "lead", ChildSandboxID: "sb-1", Justification: "manage"}
	if err := s.store.CreateAdoptionRequest(ctx, req); err != nil {
		t.Fatal(err)
	}
	person := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypeUser, ProjectID: "project-1", UserID: "user-1"})

	var status apperrors.StatusError
	if _, err := s.DenyAdoptionRequest(person, "project-1", req.ID, "no \x1b[2J"); !errors.As(err, &status) || status.Status != http.StatusBadRequest {
		t.Fatalf("deny with a control character: %v, want 400", err)
	}
	if got, err := s.store.GetAdoptionRequest(ctx, "project-1", req.ID); err != nil || got.Status != model.SecretRequestStatusPending {
		t.Fatalf("after a refused denial = %+v, %v; want still pending", got, err)
	}
	denied, err := s.DenyAdoptionRequest(person, "project-1", req.ID, "  sb-1 has a lead; ask it  ")
	if err != nil || denied.Status != model.SecretRequestStatusDenied || denied.Message != "sb-1 has a lead; ask it" || denied.DecidedBy != "user-1" {
		t.Fatalf("denied = %+v, %v", denied, err)
	}
}
