package secrets_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A denial's message is stored with the request, beside who denied it, so the
// box that asked reads it with the denial (ADR 26-12-04-993).
func TestDenyingACredentialRequestKeepsItsMessage(t *testing.T) {
	ctx := testPrincipalContext()
	svc, _ := newAgentCredentialService(t)
	req := createAgentRequest(ctx, t, svc)
	if err := svc.DenySecretRequest(ctx, "project-1", req.ID, "  too wide:\n\task for read-only on one repo  "); err != nil {
		t.Fatalf("deny: %v", err)
	}
	got, err := svc.GetSecretRequest(ctx, "project-1", req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.SecretRequestStatusDenied || got.Message != "too wide:\n\task for read-only on one repo" || got.DecidedBy == "" || got.DecidedAt == nil {
		t.Fatalf("denied request = status %q, message %q, by %q at %v", got.Status, got.Message, got.DecidedBy, got.DecidedAt)
	}

	plain := createAgentRequest(ctx, t, svc)
	if err := svc.DenySecretRequest(ctx, "project-1", plain.ID, ""); err != nil {
		t.Fatalf("deny without a message: %v", err)
	}
	if got, err := svc.GetSecretRequest(ctx, "project-1", plain.ID); err != nil || got.Status != model.SecretRequestStatusDenied || got.Message != "" {
		t.Fatalf("denied without a message = %+v, %v", got, err)
	}
}

// A message that is not plain text within the limit is refused, and the
// request stays waiting: it is not denied with something other than what the
// person typed.
func TestADenialsMessageIsRefusedUnlessPlainText(t *testing.T) {
	ctx := testPrincipalContext()
	svc, _ := newAgentCredentialService(t)
	req := createAgentRequest(ctx, t, svc)
	for _, message := range []string{"no \x1b[2J", strings.Repeat("x", model.MaxDenialMessageBytes+1)} {
		if err := svc.DenySecretRequest(ctx, "project-1", req.ID, message); !isStatus(err, http.StatusBadRequest) {
			t.Fatalf("deny with %q: %v, want 400", message[:min(len(message), 8)], err)
		}
	}
	if got, err := svc.GetSecretRequest(ctx, "project-1", req.ID); err != nil || got.Status != model.SecretRequestStatusPending {
		t.Fatalf("request after refused denials = %+v, %v; want still pending", got, err)
	}

	trust := createTrustRequest(ctx, t, svc, testLeaf)
	if err := svc.DenyTrustRequest(ctx, "project-1", trust.ID, "a\rb"); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("trust deny with a control character: %v, want 400", err)
	}
}

// A trust request records who answered it and when, as every other request
// does, and a denial's message with it.
func TestDenyingATrustRequestKeepsWhoAndItsMessage(t *testing.T) {
	ctx := testPrincipalContext()
	svc, _ := newAgentCredentialService(t)
	req := createTrustRequest(ctx, t, svc, testLeaf)
	if err := svc.DenyTrustRequest(ctx, "project-1", req.ID, "use the corporate proxy instead"); err != nil {
		t.Fatalf("deny: %v", err)
	}
	status, _, err := svc.GetSandboxTrustRequest(ctx, testPoolID, testSandboxID, req.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Status != model.HostTrustRequestStatusDenied || status.Message != "use the corporate proxy instead" || status.DecidedBy == "" || status.DecidedAt == nil {
		t.Fatalf("denied trust request = status %q, message %q, by %q at %v", status.Status, status.Message, status.DecidedBy, status.DecidedAt)
	}

	approved := createTrustRequest(ctx, t, svc, testLeaf)
	if _, err := svc.ApproveTrustRequest(ctx, "project-1", approved.ID, services.ApproveTrustRequestBody{}); err != nil {
		t.Fatalf("approve: %v", err)
	}
	got, _, err := svc.GetSandboxTrustRequest(ctx, testPoolID, testSandboxID, approved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.DecidedBy == "" || got.DecidedAt == nil || got.Message != "" {
		t.Fatalf("approved trust request = by %q at %v, message %q", got.DecidedBy, got.DecidedAt, got.Message)
	}
}
