package pools

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// capturingReporter records what the ingest handed on, which is the blob a
// client will later read off the sandbox.
type capturingReporter struct {
	progress []store.SandboxProgressReport
	states   []store.SandboxStateReport
	unread   []string
	// operations is each power operation record handed on.
	operations []store.SandboxPowerOperationReport
	// unreachable is each sandbox row an unreachable report handed on.
	unreachable []*model.Sandbox
}

func (c *capturingReporter) SandboxAgentStatusReported(context.Context, string, string, json.RawMessage) error {
	return nil
}

func (c *capturingReporter) SandboxAgentUnreachableReported(_ context.Context, sb *model.Sandbox) error {
	c.unreachable = append(c.unreachable, sb)
	return nil
}

func (c *capturingReporter) ReportSandboxStates(_ context.Context, batch store.SandboxStateReportBatch) error {
	c.states = append(c.states, batch.Reports...)
	c.unread = append(c.unread, batch.Unread...)
	c.operations = append(c.operations, batch.PowerOperations...)
	return nil
}

func (c *capturingReporter) ReportSandboxProgress(_ context.Context, _ string, _ time.Time, reports []store.SandboxProgressReport) error {
	c.progress = append(c.progress, reports...)
	return nil
}

// poolPrincipalContext authorizes the report as the pool that is making it.
func poolPrincipalContext(t *testing.T, poolID string) context.Context {
	t.Helper()
	return auth.WithPrincipal(t.Context(), auth.Principal{Type: auth.PrincipalTypePool, PoolID: poolID})
}

// A phase with nothing to measure must survive the ingest.
//
// It did not: the stored blob was built with encoding/json, and an unset ogen
// optional marshals to zero bytes, which encoding/json rejects out of a
// json.Marshaler ("unexpected end of JSON input"). Every progress report
// carried an image pull until phases were added, so the bug arrived with the
// first report that had no pull — every phase but one — and surfaced as a 500
// the pool agent logged and dropped, leaving the record permanently empty.
func TestProgressIngestAcceptsAPhaseWithNoPull(t *testing.T) {
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}

	err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", services.ReportPoolSandboxStatesBody{
		ReportedAt: time.Now().UTC(),
		Progress: []serverapi.PoolSandboxProgress{{
			SandboxId: "sbx_1",
			Phase:     serverapi.PoolSandboxProvisionPhaseCreatingContainer,
		}},
	})
	if err != nil {
		t.Fatalf("report progress: %v", err)
	}
	if len(reporter.progress) != 1 {
		t.Fatalf("recorded %d progress reports, want 1", len(reporter.progress))
	}

	// The blob is what a client decodes, so it has to be the client-facing
	// shape: the phase, no pull, and none of the agent-facing sandboxId that
	// SandboxProvisionProgress forbids.
	var stored map[string]any
	if err := json.Unmarshal(reporter.progress[0].Progress, &stored); err != nil {
		t.Fatalf("stored progress is not valid JSON (%s): %v", reporter.progress[0].Progress, err)
	}
	if stored["phase"] != string(serverapi.SandboxProvisionPhaseCreatingContainer) {
		t.Fatalf("stored phase = %v, want the reported one", stored["phase"])
	}
	if _, ok := stored["pull"]; ok {
		t.Fatalf("stored progress carries a pull it was never told about: %s", reporter.progress[0].Progress)
	}
	if _, ok := stored["sandboxId"]; ok {
		t.Fatalf("stored progress leaked the agent-facing sandboxId: %s", reporter.progress[0].Progress)
	}
}

// The pull still crosses intact, with its phase alongside it.
func TestProgressIngestCarriesThePullAndItsPhase(t *testing.T) {
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}

	err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", services.ReportPoolSandboxStatesBody{
		ReportedAt: time.Now().UTC(),
		Progress: []serverapi.PoolSandboxProgress{{
			SandboxId: "sbx_1",
			Phase:     serverapi.PoolSandboxProvisionPhasePullingImage,
			Pull: serverapi.NewOptPoolSandboxPullProgress(serverapi.PoolSandboxPullProgress{
				Image:  "ghcr.io/example/sandbox:latest",
				Layers: serverapi.NewOptInt(4),
			}),
		}},
	})
	if err != nil {
		t.Fatalf("report progress: %v", err)
	}
	if len(reporter.progress) != 1 {
		t.Fatalf("recorded %d progress reports, want 1", len(reporter.progress))
	}

	var stored serverapi.SandboxProvisionProgress
	if err := stored.UnmarshalJSON(reporter.progress[0].Progress); err != nil {
		t.Fatalf("stored progress does not decode as the client-facing shape (%s): %v", reporter.progress[0].Progress, err)
	}
	if stored.Phase != serverapi.SandboxProvisionPhasePullingImage {
		t.Fatalf("stored phase = %q, want pulling_image", stored.Phase)
	}
	pull, ok := stored.Pull.Get()
	if !ok || pull.Image != "ghcr.io/example/sandbox:latest" || pull.Layers.Or(0) != 4 {
		t.Fatalf("stored pull = %+v, want the reported one", stored.Pull)
	}
}

// The clone a sandbox is materializing crosses with its phase, the source it
// names and git's counts, in the client-facing shape.
func TestProgressIngestCarriesTheCloneAndItsPhase(t *testing.T) {
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}

	err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", services.ReportPoolSandboxStatesBody{
		ReportedAt: time.Now().UTC(),
		Progress: []serverapi.PoolSandboxProgress{{
			SandboxId: "sbx_1",
			Phase:     serverapi.PoolSandboxProvisionPhaseMaterializingSource,
			Clone: serverapi.NewOptPoolSandboxCloneProgress(serverapi.PoolSandboxCloneProgress{
				Source:       "github.com/discobox-ai/discobox",
				Stage:        serverapi.NewOptCloneProgressStage(serverapi.CloneProgressStageReceiving),
				Objects:      serverapi.NewOptInt64(17739),
				ObjectsTotal: serverapi.NewOptInt64(35477),
				Bytes:        serverapi.NewOptInt64(15623782),
			}),
		}},
	})
	if err != nil {
		t.Fatalf("report progress: %v", err)
	}
	if len(reporter.progress) != 1 {
		t.Fatalf("recorded %d progress reports, want 1", len(reporter.progress))
	}
	var stored serverapi.SandboxProvisionProgress
	if err := stored.UnmarshalJSON(reporter.progress[0].Progress); err != nil {
		t.Fatalf("stored progress does not decode as the client-facing shape (%s): %v", reporter.progress[0].Progress, err)
	}
	clone, ok := stored.Clone.Get()
	if stored.Phase != serverapi.SandboxProvisionPhaseMaterializingSource || !ok ||
		clone.Source != "github.com/discobox-ai/discobox" || clone.Stage.Or("") != serverapi.CloneProgressStageReceiving ||
		clone.Objects.Or(0) != 17739 || clone.ObjectsTotal.Or(0) != 35477 || clone.Bytes.Or(0) != 15623782 {
		t.Fatalf("stored = %s, want the reported clone under materializing_source", reporter.progress[0].Progress)
	}
}

func (c *capturingReporter) CompleteSandboxSuspend(context.Context, string, string, string, int64) error {
	return nil
}

// What a pool made a box from is stored in the client-facing shape, and an
// observation that says nothing of it hands on nothing, so the recorded
// value stands (#339).
func TestStateIngestCarriesWhatABoxStartedFrom(t *testing.T) {
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}
	err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", services.ReportPoolSandboxStatesBody{
		ReportedAt: time.Now().UTC(),
		States: []serverapi.PoolSandboxState{
			{SandboxId: "sbx_1", State: serverapi.PoolSandboxStateStateRunning, StartedFrom: serverapi.NewOptPoolSandboxStartedFrom(serverapi.PoolSandboxStartedFrom{From: serverapi.PoolSandboxStartedFromFromSnapshot, Snapshot: serverapi.NewOptString("k1")})},
			{SandboxId: "sbx_2", State: serverapi.PoolSandboxStateStateRunning, StartedFrom: serverapi.NewOptPoolSandboxStartedFrom(serverapi.PoolSandboxStartedFrom{From: serverapi.PoolSandboxStartedFromFromBase})},
			{SandboxId: "sbx_3", State: serverapi.PoolSandboxStateStateStopped},
			{SandboxId: "sbx_4", State: serverapi.PoolSandboxStateStateRunning, StartedFrom: serverapi.NewOptPoolSandboxStartedFrom(serverapi.PoolSandboxStartedFrom{From: serverapi.PoolSandboxStartedFromFromWarm, Warm: serverapi.NewOptString("w1"), Commit: serverapi.NewOptString("c1")})},
		},
	})
	if err != nil {
		t.Fatalf("report states: %v", err)
	}
	if len(reporter.states) != 4 {
		t.Fatalf("handed on %d states, want 4", len(reporter.states))
	}
	var fromSnapshot, fromBase serverapi.SandboxStartedFrom
	if err := fromSnapshot.UnmarshalJSON(reporter.states[0].StartedFrom); err != nil || fromSnapshot.From != serverapi.SandboxStartedFromFromSnapshot || fromSnapshot.Snapshot.Or("") != "k1" {
		t.Errorf("sbx_1 stored %s (%v), want the snapshot k1", reporter.states[0].StartedFrom, err)
	}
	if err := fromBase.UnmarshalJSON(reporter.states[1].StartedFrom); err != nil || fromBase.From != serverapi.SandboxStartedFromFromBase || fromBase.Snapshot.Set {
		t.Errorf("sbx_2 stored %s (%v), want the base", reporter.states[1].StartedFrom, err)
	}
	if reporter.states[2].StartedFrom != nil {
		t.Errorf("sbx_3, which said nothing, stored %s", reporter.states[2].StartedFrom)
	}
	// Every field crosses: a field added to the agent's shape and not copied
	// would be dropped here.
	var fromWarm serverapi.SandboxStartedFrom
	if err := fromWarm.UnmarshalJSON(reporter.states[3].StartedFrom); err != nil || fromWarm.From != serverapi.SandboxStartedFromFromWarm || fromWarm.Warm.Or("") != "w1" || fromWarm.Commit.Or("") != "c1" {
		t.Errorf("sbx_4 stored %s (%v), want the warm image w1 at c1", reporter.states[3].StartedFrom, err)
	}
}

// A complete sync's unread sandboxes, as the pool agent spells them on the
// wire, reach the store, which leaves their rows as they are
// (ADR 26-12-05-569 §1).
func TestStateIngestCarriesTheUnreadSandboxes(t *testing.T) {
	var body services.ReportPoolSandboxStatesBody
	if err := body.UnmarshalJSON([]byte(`{"bootId":"boot-1","sequence":1,"reportedAt":"2026-12-05T00:00:00Z","complete":true,"states":[],"unread":["sbx_1"," ",""]}`)); err != nil {
		t.Fatalf("decode the agent's body: %v", err)
	}
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}
	if err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", body); err != nil {
		t.Fatalf("report states: %v", err)
	}
	if !slices.Equal(reporter.unread, []string{"sbx_1"}) {
		t.Fatalf("handed on unread %v, want [sbx_1]", reporter.unread)
	}
}

// A power operation record crosses as the pool sent it, a record the pool
// dropped as an entry with no operation, and a blank sandbox ID is left out
// (ADR 26-12-12-853 §5).
func TestPowerOperationIngestCarriesEachRecord(t *testing.T) {
	reporter := &capturingReporter{}
	service := &Service{sandboxReporter: reporter}
	began := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	err := service.ReportPoolSandboxStates(poolPrincipalContext(t, "pool-1"), "pool-1", services.ReportPoolSandboxStatesBody{
		ReportedAt: time.Now().UTC(),
		PowerOperations: []serverapi.PoolSandboxPowerOperation{
			{SandboxId: "sbx_1", Operation: serverapi.NewOptPoolPowerOperation(serverapi.PoolPowerOperation{
				Kind: "start", Step: serverapi.NewOptString("apply"), BeganAt: began, LastMovedAt: began.Add(time.Minute),
				Outcome: serverapi.PoolPowerOperationOutcomeStalled, Message: serverapi.NewOptString("apply wrote nothing for 5m0s"),
			})},
			{SandboxId: "sbx_2"},
			{SandboxId: "  "},
		},
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	want := []store.SandboxPowerOperationReport{
		{SandboxID: "sbx_1", Operation: &model.SandboxPowerOperation{Kind: "start", Step: "apply", BeganAt: began, LastMovedAt: began.Add(time.Minute), Outcome: model.PowerOperationStalled, Message: "apply wrote nothing for 5m0s"}},
		{SandboxID: "sbx_2"},
	}
	if len(reporter.operations) != len(want) {
		t.Fatalf("records = %+v, want %+v", reporter.operations, want)
	}
	for i := range want {
		got := reporter.operations[i]
		if got.SandboxID != want[i].SandboxID || (got.Operation == nil) != (want[i].Operation == nil) || (got.Operation != nil && *got.Operation != *want[i].Operation) {
			t.Fatalf("record %d = %+v (%+v), want %+v (%+v)", i, got, got.Operation, want[i], want[i].Operation)
		}
	}
}
