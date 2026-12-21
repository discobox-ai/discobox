package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A discobox's snapshots are listed newest first and read whole one at a time,
// and only through the discobox and the project they are of.
func TestSandboxDiagnosticsAreReadThroughTheirSandbox(t *testing.T) {
	s := metaFixture(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ctx := context.Background()
	if listed, err := s.ListSandboxDiagnostics(ctx, "project-1", "sb-1"); err != nil || listed == nil || len(listed) != 0 {
		t.Fatalf("with none = %#v, %v; want an empty list", listed, err)
	}
	if err := s.store.CreateSandbox(ctx, &model.Sandbox{ID: "sb-2", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "other"}); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var ids []string
	for n, step := range []string{"", "starting-container"} {
		taken := at.Add(time.Duration(n) * time.Minute)
		document := sandboxdiagnostic.Document{
			ID: sandboxdiagnostic.NewID(taken), SandboxID: "sb-1", At: taken, First: n == 0,
			Operation: sandboxdiagnostic.Operation{ID: "op", Kind: "start", Began: taken, Ended: taken, Outcome: sandboxdiagnostic.OutcomeStalled, Step: step},
			Guest:     &sandboxdiagnostic.Guest{Journal: "last words"},
		}
		encoded, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.store.RecordSandboxDiagnostic(ctx, &model.SandboxDiagnostic{
			ID: document.ID, ProjectID: "project-1", SandboxID: "sb-1", PoolID: "pool-1", OperationID: "op", Operation: "start",
			Outcome: sandboxdiagnostic.OutcomeStalled, Step: step, At: taken, ReceivedAt: taken, First: document.First, Document: encoded,
		}); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, document.ID)
	}
	listed, err := s.ListSandboxDiagnostics(ctx, "project-1", "sb-1")
	if err != nil || len(listed) != 2 || listed[0].ID != ids[1] || listed[1].ID != ids[0] {
		t.Fatalf("listed = %+v, %v; want newest first", listed, err)
	}
	if listed[0].Step.Or("") != "starting-container" || listed[1].Step.Set || !listed[1].First || listed[0].Outcome != "stalled" || listed[0].Operation != "start" || listed[0].OperationId != "op" {
		t.Fatalf("listed = %+v", listed)
	}
	document, err := s.GetSandboxDiagnostic(ctx, "project-1", "sb-1", ids[1])
	if err != nil || document.ID != ids[1] || document.Guest.Value.Journal.Or("") != "last words" {
		t.Fatalf("read = %+v, %v", document, err)
	}

	for name, read := range map[string]func() error{
		"a sandbox that is not there": func() error { _, err := s.ListSandboxDiagnostics(ctx, "project-1", "none"); return err },
		"another project's listing":   func() error { _, err := s.ListSandboxDiagnostics(ctx, "project-2", "sb-1"); return err },
		"another project's snapshot": func() error {
			_, err := s.GetSandboxDiagnostic(ctx, "project-2", "sb-1", ids[0])
			return err
		},
		"through another sandbox": func() error {
			_, err := s.GetSandboxDiagnostic(ctx, "project-1", "sb-2", ids[0])
			return err
		},
		"no such snapshot": func() error { _, err := s.GetSandboxDiagnostic(ctx, "project-1", "sb-1", "none"); return err },
	} {
		var status apperrors.StatusError
		if err := read(); !errors.As(err, &status) || status.Status != http.StatusNotFound {
			t.Errorf("%s: %v, want 404", name, err)
		}
	}
}
