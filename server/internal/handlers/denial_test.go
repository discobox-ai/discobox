package handlers

import (
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// A deny route's body is optional: none, or one with no message, denies with
// no message (ADR 26-12-04-993 §1).
func TestDenyMessageReadsTheOptionalBody(t *testing.T) {
	if got := denyMessage(serverapi.OptDenyRequestBody{}); got != "" {
		t.Fatalf("no body = %q", got)
	}
	if got := denyMessage(serverapi.NewOptDenyRequestBody(serverapi.DenyRequestBody{})); got != "" {
		t.Fatalf("empty body = %q", got)
	}
	body := serverapi.DenyRequestBody{Message: serverapi.NewOptString("ask for read-only")}
	if got := denyMessage(serverapi.NewOptDenyRequestBody(body)); got != "ask for read-only" {
		t.Fatalf("body with a message = %q", got)
	}
}

// The box that asked reads the message with the denial, and only with it
// (ADR 26-12-04-993 §4).
func TestTheBoxReadsADenialsMessage(t *testing.T) {
	denied := &model.SecretRequest{ID: "sreq-1", Status: model.SecretRequestStatusDenied, Message: "ask for read-only",
		Use: model.SecretRequestPart{Asked: true, Outcome: model.SecretRequestPartDenied}}
	status := agentCredentialRequestStatus(denied, services.RequestBindings{}, nil)
	if status.Status != serverapi.SandboxCredentialRequestStatusStatusDenied || status.Message.Or("") != "ask for read-only" {
		t.Fatalf("denied credential status = %+v", status)
	}
	plain := *denied
	plain.Message = ""
	if status := agentCredentialRequestStatus(&plain, services.RequestBindings{}, nil); status.Message.IsSet() {
		t.Fatalf("denied without a message carries %q", status.Message.Value)
	}

	trust := &model.HostTrustRequest{ID: "trq-1", Host: "git.internal:443", Status: model.HostTrustRequestStatusDenied, Message: "use the proxy"}
	if got := sandboxTrustRequestStatus(trust, nil); got.Status != serverapi.SandboxTrustRequestStatusStatusDenied || got.Message.Or("") != "use the proxy" {
		t.Fatalf("denied trust status = %+v", got)
	}
	trust.Status = model.HostTrustRequestStatusPending
	if got := sandboxTrustRequestStatus(trust, nil); got.Message.IsSet() {
		t.Fatalf("pending trust status carries a message: %+v", got)
	}
}
