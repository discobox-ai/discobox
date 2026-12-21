package sandboxes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func createEventSandbox(t *testing.T, st *store.Store, id string) *model.Sandbox {
	t.Helper()
	ctx := context.Background()
	if err := st.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "prov-1", ProjectID: "project-1", Type: "docker", Name: "prov-1"}); err != nil && !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("create provider: %v", err)
	}
	if _, err := st.GetPool(ctx, "project-1", "pool-1"); err != nil {
		if err := st.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "prov-1"}}); err != nil {
			t.Fatalf("create pool: %v", err)
		}
	}
	sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStatePending
	if err := st.CreateSandbox(ctx, sandbox); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	return sandbox
}

// describe renders what a stream sent as "id type sandbox", with "-" for an
// event with no ID, and "id stands" for one that only moves the cursor.
func describe(t *testing.T, events []services.SandboxStreamEvent) []string {
	t.Helper()
	out := make([]string, 0, len(events))
	for _, event := range events {
		id := "-"
		if event.ID != nil {
			id = fmt.Sprint(*event.ID)
		}
		if event.Type == "" {
			// Only the cursor moves: where the stream stands.
			out = append(out, id+" stands")
			continue
		}
		var data model.SandboxEventData
		if err := json.Unmarshal(event.Data, &data); err != nil {
			t.Fatalf("decode %s: %v", event.Type, err)
		}
		out = append(out, strings.TrimSpace(id+" "+event.Type+" "+data.SandboxID))
	}
	return out
}

func next(t *testing.T, stream services.SandboxEventStream) []string {
	t.Helper()
	events, err := stream.Next(context.Background())
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	return describe(t, events)
}

func wantEvents(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "; ") != strings.Join(want, "; ") {
		t.Fatalf("events = %q, want %q", got, want)
	}
}

// With no cursor a stream begins with the project's current state, and goes
// on with each change after it.
func TestSandboxEventStreamBeginsWithTheCurrentState(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	createEventSandbox(t, st, "sandbox-b")
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}

	stream, err := svc.OpenSandboxEvents(ctx, "project-1", nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream), "2 sandbox.created sandbox-b", "3 sandbox.updated sandbox-a", "3 stands")
	wantEvents(t, next(t, stream))

	if err := st.DeleteSandbox(ctx, "project-1", "sandbox-b"); err != nil {
		t.Fatal(err)
	}
	wantEvents(t, next(t, stream), "4 sandbox.deleted sandbox-b")
}

// A cursor resumes after itself, missing nothing and repeating nothing.
func TestSandboxEventStreamResumesFromItsCursor(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	createEventSandbox(t, st, "sandbox-b")

	cursor := int64(1)
	stream, err := svc.OpenSandboxEvents(ctx, "project-1", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream), "2 sandbox.updated sandbox-a", "3 sandbox.created sandbox-b")
}

// A cursor from before what retention removed is reset, and given the
// current state; the reset carries no ID, so a client cut off before the
// state arrives is reset again.
func TestSandboxEventStreamResetsAnExpiredCursor(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	createEventSandbox(t, st, "sandbox-b")
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteSandbox(ctx, "project-1", "sandbox-b"); err != nil {
		t.Fatal(err)
	}
	// Everything a sandbox's latest event is not goes: a's created, b's
	// created and b's deletion.
	if removed, err := st.PruneSandboxEvents(ctx, time.Now().Add(time.Hour)); err != nil || removed != 3 {
		t.Fatalf("prune removed %d, %v", removed, err)
	}

	cursor := int64(1)
	stream, err := svc.OpenSandboxEvents(ctx, "project-1", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream), "- reset", "3 sandbox.updated sandbox-a", "4 stands")
	// The replayed event is older than the watermark; the stream stands at
	// the head, which is what it gives the client to resume from.
	if stream.Cursor() != 4 {
		t.Fatalf("cursor after the replay = %d, want the head, 4", stream.Cursor())
	}
	wantEvents(t, next(t, stream))

	// Resumed from what the stream gave, nothing was lost and nothing resets.
	cursor = stream.Cursor()
	stream, err = svc.OpenSandboxEvents(ctx, "project-1", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream))
}

// A quiet project's stream moves with the head while other projects change,
// so retention of their events never leaves its client's cursor behind.
func TestSandboxEventStreamCursorFollowsTheHeadWhileQuiet(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	createEventSandbox(t, st, "sandbox-a")
	if err := st.UpsertProject(ctx, &model.Project{ID: "project-2", OwnerUserID: "user-1", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	stream, err := svc.OpenSandboxEvents(ctx, "project-2", nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream), "1 stands")
	a, err := st.GetSandbox(ctx, "project-1", "sandbox-a")
	if err != nil {
		t.Fatal(err)
	}
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	// The first read sees the head move; the next stands on it.
	wantEvents(t, next(t, stream))
	wantEvents(t, next(t, stream))
	if stream.Cursor() != 2 {
		t.Fatalf("cursor = %d, want the head, 2", stream.Cursor())
	}
	if _, err := st.PruneSandboxEvents(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	cursor := stream.Cursor()
	stream, err = svc.OpenSandboxEvents(ctx, "project-2", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream))
}

// A cursor past every event there is — a database restored from before it —
// cannot be gone on from: new events would reuse its IDs unseen.
func TestSandboxEventStreamResetsACursorPastTheHead(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	createEventSandbox(t, st, "sandbox-a")
	cursor := int64(40)
	stream, err := svc.OpenSandboxEvents(ctx, "project-1", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	wantEvents(t, next(t, stream), "- reset", "1 sandbox.created sandbox-a", "1 stands")
}

// A stream reads the watermark after the events, so a prune that commits
// while it tails is seen.
func TestSandboxEventStreamResetsWhenPrunedUnderIt(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	cursor := int64(0)
	stream, err := svc.OpenSandboxEvents(ctx, "project-1", &cursor)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PruneSandboxEvents(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	wantEvents(t, next(t, stream), "- reset", "2 sandbox.updated sandbox-a", "2 stands")
}

func TestOpenSandboxEventsRefusesAnUnknownProject(t *testing.T) {
	svc, _ := newBindingFixture(t)
	if _, err := svc.OpenSandboxEvents(context.Background(), "project-nope", nil); err == nil {
		t.Fatal("opened a stream on a project that does not exist")
	}
}

// The sweep removes what is due and arms itself for the next event to come
// due.
func TestSandboxEventPruneReconciler(t *testing.T) {
	ctx := context.Background()
	_, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	reconciler := &sandboxEventPruneReconciler{store: st, now: func() time.Time { return now }}
	if ids, err := reconciler.ScanDirty(ctx); err != nil || len(ids) != 0 {
		t.Fatalf("scan before anything is due = %v, %v", ids, err)
	}
	result, err := reconciler.Reconcile(ctx, SandboxEventPruneID)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if result.RequeueAt.IsZero() || result.RequeueAt.Before(now.Add(23*time.Hour)) {
		t.Fatalf("requeue at %v, want when a's created comes due", result.RequeueAt)
	}

	now = now.Add(25 * time.Hour)
	if ids, err := reconciler.ScanDirty(ctx); err != nil || len(ids) != 1 {
		t.Fatalf("scan once due = %v, %v", ids, err)
	}
	result, err = reconciler.Reconcile(ctx, SandboxEventPruneID)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if !result.RequeueAt.IsZero() {
		t.Fatalf("requeue at %v with nothing left to come due", result.RequeueAt)
	}
	position, err := st.GetSandboxEventPosition(ctx)
	if err != nil || position.PrunedThrough != 1 {
		t.Fatalf("pruned through %d, %v; want a's created", position.PrunedThrough, err)
	}
}

// Free pages go back after a prune that removed events, and only then, and a
// failure to give them back does not fail the prune (ADR 26-12-21-349 §§4, 5).
func TestSandboxEventPruneReclaimsFreePages(t *testing.T) {
	ctx := context.Background()
	_, st := newBindingFixture(t)
	a := createEventSandbox(t, st, "sandbox-a")
	a.SetState(model.SandboxStateReady)
	if err := st.UpdateSandbox(ctx, a); err != nil {
		t.Fatal(err)
	}
	reclaimed := 0
	store.WithReclaim(func(context.Context) error {
		reclaimed++
		return errors.New("the disk is full")
	})(st)
	now := time.Now()
	reconciler := &sandboxEventPruneReconciler{store: st, now: func() time.Time { return now }}
	for _, step := range []struct {
		name  string
		after time.Duration
		want  int
	}{{"nothing due", 0, 0}, {"an event due", 25 * time.Hour, 1}, {"nothing left", 0, 1}} {
		now = now.Add(step.after)
		if _, err := reconciler.Reconcile(ctx, SandboxEventPruneID); err != nil {
			t.Fatalf("%s: reconcile: %v", step.name, err)
		}
		if reclaimed != step.want {
			t.Fatalf("%s: reclaimed %d times, want %d", step.name, reclaimed, step.want)
		}
	}
}

// A sandbox's stream carries its peers' approvals and leaves out the refused
// credentials, which name a secret and a host; a person's carries both (ADR
// 26-12-02-358 §3). Whatever else the event carries is sent as stored.
func TestSandboxEventStreamWithholdsRefusalsFromASandbox(t *testing.T) {
	ctx := context.Background()
	svc, st := newBindingFixture(t)
	createEventSandbox(t, st, "sandbox-a")
	if err := st.CreateSecretRequest(ctx, &model.SecretRequest{ID: "sr-1", ProjectID: "project-1", RequestedBy: "sandbox-a", SandboxID: "sandbox-a", Status: model.SecretRequestStatusPending}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordSecretRejection(ctx, &model.SecretRejection{ProjectID: "project-1", SecretID: "secret-1", Host: "api.example.com", Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: "sandbox-a"}); err != nil {
		t.Fatal(err)
	}
	read := func(principal auth.Principal) map[string]json.RawMessage {
		t.Helper()
		stream, err := svc.OpenSandboxEvents(auth.WithPrincipal(ctx, principal), "project-1", nil)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		events, err := stream.Next(ctx)
		if err != nil || len(events) != 2 {
			t.Fatalf("replay = %v, %v; want the sandbox and where the stream stands", events, err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(events[0].Data, &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	person := read(auth.Principal{Type: auth.PrincipalTypeUser, UserID: "user-1"})
	if person["rejections"] == nil || person["approvals"] == nil {
		t.Fatalf("a person's event = %v, want approvals and rejections", person)
	}
	box := read(auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sandbox-other", ProjectID: "project-1"})
	if box["rejections"] != nil {
		t.Fatalf("a sandbox's event carries %s", box["rejections"])
	}
	for field, value := range person {
		if field != "rejections" && string(box[field]) != string(value) {
			t.Fatalf("a sandbox's %s = %s, want %s as stored", field, box[field], value)
		}
	}
}

// A project_view person's stream carries a failure's place and not its text,
// which can be a guest's stderr; project_member and above read it as stored.
func TestSandboxEventStreamWithholdsFailureTextFromAViewer(t *testing.T) {
	ctx := context.Background()
	svc, _ := newBindingFixture(t)
	const stored = `{"sandboxId":"sandbox-a","state":"error","errorMessage":"apply: token=hunter2","powerOperation":{"kind":"start","outcome":"stalled","message":"stderr: hunter2"}}`
	read := func(role string) (message, operation string) {
		t.Helper()
		person := auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: role}
		stream, err := svc.OpenSandboxEvents(auth.WithPrincipal(ctx, person), "project-1", nil)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		var data struct {
			SandboxID      string `json:"sandboxId"`
			ErrorMessage   string `json:"errorMessage"`
			PowerOperation struct {
				Kind    string `json:"kind"`
				Message string `json:"message"`
			} `json:"powerOperation"`
		}
		if err := json.Unmarshal(stream.(*sandboxEventStream).eventData(model.RawJSON(stored)), &data); err != nil {
			t.Fatal(err)
		}
		if data.SandboxID != "sandbox-a" || data.PowerOperation.Kind != "start" {
			t.Fatalf("%s: event = %+v, want the rest as stored", role, data)
		}
		return data.ErrorMessage, data.PowerOperation.Message
	}
	message, operation := read(model.ProjectRoleView)
	if message != services.FailureTextWithheld || operation != services.FailureTextWithheld {
		t.Errorf("a viewer read %q and %q, want %q", message, operation, services.FailureTextWithheld)
	}
	// A sandbox a viewer created reads no more than they do.
	box := auth.Principal{Type: auth.PrincipalTypeSandbox, SandboxID: "sandbox-x", ProjectID: "project-1", UserID: model.PersonUserPrefix + "a:b", ProjectRole: model.ProjectRoleView}
	boxStream, err := svc.OpenSandboxEvents(auth.WithPrincipal(ctx, box), "project-1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !boxStream.(*sandboxEventStream).withholdFailures {
		t.Error("a sandbox a viewer created reads failure text")
	}
	for _, role := range []string{model.ProjectRoleMember, model.ProjectRoleAdmin} {
		if message, operation := read(role); message != "apply: token=hunter2" || operation != "stderr: hunter2" {
			t.Errorf("%s read %q and %q, want the text as stored", role, message, operation)
		}
	}
}
