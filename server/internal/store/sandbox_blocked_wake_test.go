package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// A request the sandbox made counts as answered since a time once it was
// decided at or after it, of every kind: a credential, a trust, an adoption,
// API access (ADR 26-12-02-054 §4). A pending one, or another sandbox's, does
// not.
func TestSandboxRequestAnsweredSince(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s := open(t)
			withAskingSandbox(t, s)
			answered := func(since time.Time) bool {
				t.Helper()
				got, err := s.SandboxRequestAnsweredSince(ctx, "project-1", "sb-1", since)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			// Every kind is asked of; with none answered, nothing counts.
			if answered(time.Time{}) {
				t.Fatal("answered with no requests")
			}

			trust := &model.HostTrustRequest{ProjectID: "project-1", SandboxID: "sb-1", Host: "10.0.0.1", Status: model.HostTrustRequestStatusPending}
			if err := s.CreateHostTrustRequest(ctx, trust); err != nil {
				t.Fatal(err)
			}
			before := time.Now().Add(-time.Minute)
			if answered(before) {
				t.Fatal("a pending trust counted as answered")
			}
			// A trust request is dated by the write that settles it.
			trust.Status = model.HostTrustRequestStatusDenied
			if err := s.UpdateHostTrustRequestIfPending(ctx, trust); err != nil {
				t.Fatal(err)
			}
			if !answered(before) || answered(time.Now().Add(time.Hour)) {
				t.Fatal("a trust answered now is not answered since a minute ago alone")
			}

			decided := time.Date(2036, 12, 2, 12, 0, 0, 0, time.UTC)
			for _, req := range []*model.SecretRequest{
				{ProjectID: "project-1", RequestedBy: "sandbox:sb-1", SandboxID: "sb-1", Status: model.SecretRequestStatusDenied, DecidedAt: &decided,
					Use: model.SecretRequestPart{Asked: true, Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}}},
				{ProjectID: "project-1", RequestedBy: "sandbox:sb-1", SandboxID: "sb-1", Status: model.SecretRequestStatusPending,
					Use: model.SecretRequestPart{Asked: true, Routes: []model.SecretRoute{{Hosts: []string{"api.example.com"}}}}},
			} {
				if err := s.CreateSecretRequest(ctx, req); err != nil {
					t.Fatal(err)
				}
			}
			if !answered(decided) || answered(decided.Add(time.Second)) {
				t.Fatal("a credential is answered since the moment it was decided, and not after")
			}
		})
	}
}
