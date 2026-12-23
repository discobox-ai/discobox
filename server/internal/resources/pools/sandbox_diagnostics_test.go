package pools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// wireDiagnostic is a pool agent's document as the server decodes it.
func wireDiagnostic(t *testing.T, document sandboxdiagnostic.Document) services.SandboxDiagnostic {
	t.Helper()
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	var out services.SandboxDiagnostic
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("the server refuses the pool agent's document: %v\n%s", err, encoded)
	}
	if err := out.Validate(); err != nil {
		t.Fatalf("the document is not valid: %v", err)
	}
	return out
}

func fullDiagnostic(sandboxID string, at time.Time) sandboxdiagnostic.Document {
	yes, code := true, int64(137)
	status := sandboxdiagnostic.Status{Error: "did not answer within 30s", Truncated: true}
	return sandboxdiagnostic.Document{
		ID: sandboxdiagnostic.NewID(at), SandboxID: sandboxID, At: at, First: true,
		Operation: sandboxdiagnostic.Operation{
			ID: "op-1", Kind: "start", Trigger: "use", Began: at, Ended: at, Outcome: sandboxdiagnostic.OutcomeStalled,
			Step: "boot", Message: "\x1b]0;owned\x07the agent never came up\u009b31m", ProblemType: "about:blank", Status: status,
		},
		Steps: &sandboxdiagnostic.Steps{Steps: []sandboxdiagnostic.Step{{
			Name: "boot", Began: at, Ended: &at, Window: sandboxdiagnostic.WindowSilence, WindowSeconds: 60, CeilingSeconds: 600,
			Signals: []sandboxdiagnostic.Signal{{Name: "output", Value: "12", MovedAt: &at}},
		}}, Status: status},
		Pool: &sandboxdiagnostic.Pool{
			PowerLock:      &sandboxdiagnostic.PowerLock{Held: true, Holder: "start", OperationID: "op-1", Began: &at, Waiting: 2},
			AbandonedCalls: []sandboxdiagnostic.AbandonedCall{{Operation: "stop", Began: &at}}, GuestRepairNeeded: &yes, Started: &yes, StartedReason: "r",
			Frozen: &yes, Layer: "layer", Pins: []string{"claude@sha256:1"}, PoolAgentVersion: "v1", SandboxAgentVersion: "v2", Status: status,
		},
		Provider: &sandboxdiagnostic.Provider{
			ID: "c", Name: "n", State: "exited", ExitReason: "oom", ExitCode: &code, OOMKilled: &yes, Failure: "f", FinishedAt: &at, LogTail: "a\tb\nc\x00", Status: status,
		},
		Guest: &sandboxdiagnostic.Guest{SystemState: "degraded", Jobs: "j", FailedUnits: "u", Journal: "TOKEN=hunter2\x1b[2J", Status: status},
	}
}

// A snapshot is stored whole, with no control character, the server's version
// on it, and logged once without what the guest wrote (ADR 26-12-12-243 §§3, 4).
func TestReportSandboxDiagnosticStoresItCleanAndLogsItOnce(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: "pool-a"})
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	sent := fullDiagnostic("sandbox-a", time.Now().UTC().Add(-time.Second))
	for range 2 {
		if err := svc.ReportSandboxDiagnostic(ctx, "pool-a", wireDiagnostic(t, sent)); err != nil {
			t.Fatal(err)
		}
	}
	held, err := svc.store.GetSandboxDiagnostic(ctx, "project-1", "sandbox-a", sent.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored sandboxdiagnostic.Document
	decoder := json.NewDecoder(bytes.NewReader(held.Document))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&stored); err != nil {
		t.Fatalf("stored document %s: %v", held.Document, err)
	}
	if stored.Operation.Message != "]0;ownedthe agent never came up31m" || stored.Provider.LogTail != "a\tb\nc" || stored.Guest.Journal != "TOKEN=hunter2[2J" {
		t.Errorf("control characters left: %q, %q, %q", stored.Operation.Message, stored.Provider.LogTail, stored.Guest.Journal)
	}
	if stored.ServerVersion == "" || *stored.Provider.ExitCode != 137 || !stored.Steps.Steps[0].Began.Equal(sent.At.Truncate(time.Second)) || !held.At.Equal(sent.At.Truncate(time.Microsecond)) {
		t.Errorf("stored = %+v", stored)
	}
	if held.Operation != "start" || held.Outcome != "stalled" || held.Step != "boot" || !held.First {
		t.Errorf("row = %+v", held)
	}
	if got := strings.Count(logged.String(), sent.ID); got != 1 {
		t.Errorf("logged %d times, want once:\n%s", got, logged.String())
	}
	if strings.Contains(logged.String(), "hunter2") || !strings.Contains(logged.String(), "the agent never came up") {
		t.Errorf("log = %s; want the error text and nothing the guest section holds", logged.String())
	}
}

// Each refusal the pool stops on has a type of its own, and only the pool that
// hosts the sandbox may report on it.
func TestReportSandboxDiagnosticRefusals(t *testing.T) {
	svc, _ := newAgentServiceTestFixture(t)
	pool := func(id string) context.Context {
		return auth.WithPrincipal(context.Background(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: id})
	}
	now := time.Now().UTC()
	with := func(change func(*sandboxdiagnostic.Document)) sandboxdiagnostic.Document {
		document := fullDiagnostic("sandbox-a", now)
		change(&document)
		return document
	}
	for name, test := range map[string]struct {
		ctx      context.Context
		document sandboxdiagnostic.Document
		want     string
		status   int
	}{
		"another pool's sandbox": {pool("pool-a"), fullDiagnostic("sandbox-b", now), sandboxdiagnostic.ErrorTypeNotHosted, 409},
		"no such sandbox":        {pool("pool-a"), fullDiagnostic("gone", now), sandboxdiagnostic.ErrorTypeNotHosted, 409},
		"an ID that is a path":   {pool("pool-a"), with(func(d *sandboxdiagnostic.Document) { d.ID = "../x" }), sandboxdiagnostic.ErrorTypeInvalid, 400},
		"no operation":           {pool("pool-a"), with(func(d *sandboxdiagnostic.Document) { d.Operation.Kind = "" }), sandboxdiagnostic.ErrorTypeInvalid, 400},
		"a kind for every event": {pool("pool-a"), with(func(d *sandboxdiagnostic.Document) { d.Operation.Kind = strings.Repeat("k", 65) }), sandboxdiagnostic.ErrorTypeInvalid, 400},
		"no time":                {pool("pool-a"), with(func(d *sandboxdiagnostic.Document) { d.At = time.Time{} }), sandboxdiagnostic.ErrorTypeInvalid, 400},
		"another pool's caller":  {pool("pool-b"), fullDiagnostic("sandbox-a", now), "", 403},
		"no principal":           {context.Background(), fullDiagnostic("sandbox-a", now), "", 403},
	} {
		t.Run(name, func(t *testing.T) {
			err := svc.ReportSandboxDiagnostic(test.ctx, "pool-a", wireDiagnostic(t, test.document))
			var refusal apperrors.StatusError
			if !errors.As(err, &refusal) || refusal.Type != test.want || refusal.Status != test.status {
				t.Fatalf("err = %#v, want status %d, type %q", err, test.status, test.want)
			}
		})
	}
}
