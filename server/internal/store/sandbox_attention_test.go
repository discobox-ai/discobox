package store_test

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// attentionSandbox creates a ready sandbox, on harnessConfigID when one is
// given.
func attentionSandbox(t *testing.T, s *store.Store, id, harnessConfigID string, discoboxAPI bool) {
	t.Helper()
	sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id, DiscoboxAPI: discoboxAPI}
	sandbox.DesiredState = model.DesiredStatePresent
	sandbox.State = model.SandboxStateReady
	if harnessConfigID != "" {
		sandbox.HarnessConfigID = &harnessConfigID
	}
	if err := s.CreateSandbox(context.Background(), sandbox); err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
}

// latestEventData is each sandbox's latest event data, by sandbox.
func latestEventData(t *testing.T, s *store.Store) map[string]model.SandboxEventData {
	t.Helper()
	events, err := s.ListLatestSandboxEvents(context.Background(), "project-1", 1<<62)
	if err != nil {
		t.Fatalf("latest events: %v", err)
	}
	out := map[string]model.SandboxEventData{}
	for _, event := range events {
		out[event.SandboxID] = eventData(t, event)
	}
	return out
}

func head(t *testing.T, s *store.Store) int64 {
	t.Helper()
	position, err := s.GetSandboxEventPosition(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return position.Head
}

// eventedSandboxes is which sandboxes have an event after cursor.
func eventedSandboxes(t *testing.T, s *store.Store, cursor int64) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, event := range sandboxEvents(t, s, cursor) {
		out[event.SandboxID]++
	}
	return out
}

func approvalIDs(data model.SandboxEventData) []string {
	var out []string
	for _, approval := range data.Approvals {
		out = append(out, approval.Kind+":"+approval.ID)
	}
	return out
}

// Every kind of approval request a sandbox files is on its events from the
// write that files it to the write that closes it, and a heartbeat that
// carries a harness change keeps them (ADR 26-12-02-358 §§1–2).
func TestSandboxEventsCarryPendingApprovals(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	attentionSandbox(t, s, "sandbox-1", "", false)
	attentionSandbox(t, s, "sandbox-other", "", false)

	expect := func(step string, want ...string) {
		t.Helper()
		got := approvalIDs(latestEventData(t, s)["sandbox-1"])
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: approvals %v, want %v", step, got, want)
		}
	}
	cursor := head(t, s)
	credential := &model.SecretRequest{ID: "sr-1", ProjectID: "project-1", RequestedBy: "sandbox-1", SandboxID: "sandbox-1", Name: "gh", Status: model.SecretRequestStatusPending}
	if err := s.CreateSecretRequest(ctx, credential); err != nil {
		t.Fatalf("secret request: %v", err)
	}
	expect("credential", "credential:sr-1")
	if got := eventedSandboxes(t, s, cursor); !reflect.DeepEqual(got, map[string]int{"sandbox-1": 1}) {
		t.Fatalf("filing one request recorded %v, want one event of sandbox-1", got)
	}
	trust := &model.HostTrustRequest{ID: "ht-1", ProjectID: "project-1", SandboxID: "sandbox-1", RequestedBy: "sandbox-1", Host: "git.internal:443", Status: model.HostTrustRequestStatusPending}
	if err := s.CreateHostTrustRequest(ctx, trust); err != nil {
		t.Fatalf("trust request: %v", err)
	}
	expect("trust", "trust:ht-1", "credential:sr-1")
	if err := s.CreateSecretRefreshRequest(ctx, &model.SecretRefreshRequest{ID: "rf-1", ProjectID: "project-1", SecretID: "secret-1", SandboxID: "sandbox-1", Cause: "stale", Status: model.SecretRefreshStatusPending, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("refresh request: %v", err)
	}
	expect("refresh", "trust:ht-1", "refresh:rf-1", "credential:sr-1")
	if err := s.CreateAPIAccessRequest(ctx, &model.APIAccessRequest{ID: "aa-1", ProjectID: "project-1", RequesterSandboxID: "sandbox-1", Justification: "j", Status: model.SecretRequestStatusPending}); err != nil {
		t.Fatalf("api access request: %v", err)
	}
	expect("every kind", "apiAccess:aa-1", "trust:ht-1", "refresh:rf-1", "credential:sr-1")

	// The pool reports the box running, and an older agent still names a
	// harness change it captured: the heartbeat keeps the approvals it did not
	// read, and offers nothing, since nothing saves a harness change now.
	if err := db.Write.Model(&model.Sandbox{}).Where("id = ?", "sandbox-1").UpdateColumn("runtime_state", model.SandboxRuntimeStateRunning).Error; err != nil {
		t.Fatal(err)
	}
	status, err := json.Marshal(map[string]string{"harnessConfigCandidate": "cand-1", "harnessConfigState": "pending"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: "sandbox-1", Status: status, ObservedAt: time.Now()}); err != nil {
		t.Fatalf("agent status: %v", err)
	}
	expect("after a heartbeat", "apiAccess:aa-1", "trust:ht-1", "refresh:rf-1", "credential:sr-1")
	credential.Status = model.SecretRequestStatusDenied
	if err := s.UpdateSecretRequestIfPending(ctx, credential); err != nil {
		t.Fatalf("deny: %v", err)
	}
	expect("denied", "apiAccess:aa-1", "trust:ht-1", "refresh:rf-1")
	if err := s.DismissRefreshRequest(ctx, "project-1", "rf-1"); err != nil {
		t.Fatalf("dismiss: %v", err)
	}
	expect("dismissed", "apiAccess:aa-1", "trust:ht-1")

	// An archive closes the rest with it.
	if err := s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		return txStore.DenySandboxOpenRequestsTx(tx, "project-1", "sandbox-1")
	}); err != nil {
		t.Fatalf("deny open requests: %v", err)
	}
	expect("archived")
	if data := latestEventData(t, s)["sandbox-other"]; len(data.Approvals) != 0 {
		t.Fatalf("another sandbox shows %v", data.Approvals)
	}
}

// A refresh request follows the discobox that last needed it: it leaves the
// one and joins the other.
func TestSandboxEventsFollowARefreshRequestToItsSandbox(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	attentionSandbox(t, s, "sandbox-a", "", false)
	attentionSandbox(t, s, "sandbox-b", "", false)
	if err := s.CreateSecretRefreshRequest(ctx, &model.SecretRefreshRequest{ID: "rf-1", ProjectID: "project-1", SecretID: "secret-1", SandboxID: "sandbox-a", Cause: "stale", Status: model.SecretRefreshStatusPending, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatalf("refresh request: %v", err)
	}
	if err := s.SetRefreshRequestSandbox(ctx, "project-1", "rf-1", "sandbox-b"); err != nil {
		t.Fatalf("move: %v", err)
	}
	latest := latestEventData(t, s)
	if len(latest["sandbox-a"].Approvals) != 0 || !reflect.DeepEqual(approvalIDs(latest["sandbox-b"]), []string{"refresh:rf-1"}) {
		t.Fatalf("a = %v, b = %v, want the request on b alone", latest["sandbox-a"].Approvals, latest["sandbox-b"].Approvals)
	}
	if err := s.AnswerOpenRefreshRequests(ctx, "project-1", "secret-1", &model.SecretRefreshAnswer{AnsweredAt: time.Now().UTC(), Via: model.SecretRefreshViaUpdate}); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if data := latestEventData(t, s)["sandbox-b"]; len(data.Approvals) != 0 {
		t.Fatalf("answered request still on b: %v", data.Approvals)
	}
}

// An adoption request is its requester's: an archive of the child it names
// closes it, and the requester's event says so.
func TestSandboxEventsCloseAnAdoptionWithItsChild(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	createTestPool(t, s, "project-1", "pool-1")
	attentionSandbox(t, s, "sandbox-lead", "", true)
	attentionSandbox(t, s, "sandbox-child", "", false)
	if err := s.CreateAdoptionRequest(ctx, &model.AdoptionRequest{ID: "ad-1", ProjectID: "project-1", RequesterSandboxID: "sandbox-lead", ChildSandboxID: "sandbox-child", Justification: "j", Status: model.SecretRequestStatusPending}); err != nil {
		t.Fatalf("adoption request: %v", err)
	}
	if got := approvalIDs(latestEventData(t, s)["sandbox-lead"]); !reflect.DeepEqual(got, []string{"adoption:ad-1"}) {
		t.Fatalf("lead approvals %v", got)
	}
	if err := s.Transaction(ctx, func(txStore *store.Store, tx *gorm.DB) error {
		return txStore.DenySandboxOpenRequestsTx(tx, "project-1", "sandbox-child")
	}); err != nil {
		t.Fatalf("deny: %v", err)
	}
	if got := latestEventData(t, s)["sandbox-lead"].Approvals; len(got) != 0 {
		t.Fatalf("lead approvals %v after its child was archived", got)
	}
}

// A refusal shows on the sandbox that last hit it, or on every sandbox of
// each harness config that owns the credential; seen again where it was, it
// is no event (ADR 26-12-02-358 §§1–2). A config owns a credential it binds at
// a variable it declares for one, so a key a harness and its variant share
// shows on the boxes of each (ADR 26-12-18-506 §4).
func TestSandboxEventsCarryRefusals(t *testing.T) {
	ctx := context.Background()
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	declared := []model.HarnessConfigSecret{{Name: "CLAUDE_CODE_OAUTH_TOKEN"}}
	harness := &model.HarnessConfig{ProjectID: "project-1", Slug: "claude", Name: "Claude", RunCommand: []string{"claude"}, Secrets: declared}
	variant := &model.HarnessConfig{ProjectID: "project-1", Slug: "claude-work", Name: "Claude (work)", RunCommand: []string{"claude"}, Secrets: declared}
	for _, cfg := range []*model.HarnessConfig{harness, variant} {
		if err := s.CreateHarnessConfig(ctx, cfg); err != nil {
			t.Fatalf("harness config: %v", err)
		}
		if err := db.Write.Create(&model.SecretBinding{ProjectID: "project-1", SecretID: "secret-login", TargetKind: model.SecretBindingTargetHarnessConfig,
			TargetID: cfg.ID, Use: true, EnvName: "CLAUDE_CODE_OAUTH_TOKEN"}).Error; err != nil {
			t.Fatalf("bind: %v", err)
		}
	}
	// Bound at a variable the harness declares nothing at, a credential is
	// not the harness's.
	if err := db.Write.Create(&model.SecretBinding{ProjectID: "project-1", SecretID: "secret-own", TargetKind: model.SecretBindingTargetHarnessConfig,
		TargetID: harness.ID, Use: true, EnvName: "NPM_TOKEN"}).Error; err != nil {
		t.Fatalf("bind: %v", err)
	}
	attentionSandbox(t, s, "sandbox-a", harness.ID, false)
	attentionSandbox(t, s, "sandbox-b", harness.ID, false)
	attentionSandbox(t, s, "sandbox-c", "", false)
	attentionSandbox(t, s, "sandbox-d", variant.ID, false)
	// An archived sandbox on the harness has no band to raise.
	archived := &model.Sandbox{ID: "sandbox-archived", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "sandbox-archived", SandboxManifest: model.SandboxManifest{HarnessConfigID: &harness.ID}}
	archived.DesiredState = model.DesiredStateArchived
	archived.State = model.SandboxStateArchived
	if err := s.CreateSandbox(ctx, archived); err != nil {
		t.Fatalf("create archived: %v", err)
	}

	refused := func(secretID, sandboxID string) {
		t.Helper()
		if err := s.RecordSecretRejection(ctx, &model.SecretRejection{ProjectID: "project-1", SecretID: secretID, Host: "api.example.com", Reason: model.SecretRejectionReasonUnrefreshable, SandboxID: sandboxID}); err != nil {
			t.Fatalf("record: %v", err)
		}
	}
	shown := func(sandboxID string) []string {
		var out []string
		for _, rejection := range latestEventData(t, s)[sandboxID].Rejections {
			out = append(out, rejection.SecretID+"@"+rejection.Host+"/"+rejection.HarnessConfigID)
		}
		return out
	}

	cursor := head(t, s)
	refused("secret-login", "sandbox-a")
	if got := eventedSandboxes(t, s, cursor); !reflect.DeepEqual(got, map[string]int{"sandbox-a": 1, "sandbox-b": 1, "sandbox-d": 1}) {
		t.Fatalf("a harness's refusal recorded %v, want an event of each sandbox on each config holding it", got)
	}
	want := []string{"secret-login@api.example.com/" + harness.ID}
	if !reflect.DeepEqual(shown("sandbox-a"), want) || !reflect.DeepEqual(shown("sandbox-b"), want) || shown("sandbox-c") != nil || shown("sandbox-archived") != nil {
		t.Fatalf("a %v, b %v, c %v, archived %v", shown("sandbox-a"), shown("sandbox-b"), shown("sandbox-c"), shown("sandbox-archived"))
	}
	if got := shown("sandbox-d"); !reflect.DeepEqual(got, []string{"secret-login@api.example.com/" + variant.ID}) {
		t.Fatalf("d shows %v, want the login under its own config", got)
	}

	refused("secret-own", "sandbox-c")
	if !reflect.DeepEqual(shown("sandbox-c"), []string{"secret-own@api.example.com/"}) {
		t.Fatalf("c shows %v", shown("sandbox-c"))
	}
	cursor = head(t, s)
	refused("secret-own", "sandbox-c")
	refused("secret-login", "sandbox-b")
	if got := sandboxEvents(t, s, cursor); len(got) != 0 {
		t.Fatalf("a refusal seen again recorded %+v", got)
	}
	// Seen from another sandbox, a credential no harness owns moves to it.
	refused("secret-own", "sandbox-b")
	if shown("sandbox-c") != nil || len(shown("sandbox-b")) != 2 {
		t.Fatalf("after it moved: b %v, c %v", shown("sandbox-b"), shown("sandbox-c"))
	}

	if err := s.ClearSecretRejections(ctx, "project-1", "secret-login"); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if shown("sandbox-a") != nil || shown("sandbox-d") != nil || !reflect.DeepEqual(shown("sandbox-b"), []string{"secret-own@api.example.com/"}) {
		t.Fatalf("after clearing the login: a %v, b %v, d %v", shown("sandbox-a"), shown("sandbox-b"), shown("sandbox-d"))
	}
	if err := s.ClearSecretRejection(ctx, "project-1", "secret-own", "api.example.com"); err != nil {
		t.Fatalf("clear one: %v", err)
	}
	if shown("sandbox-b") != nil {
		t.Fatalf("b still shows %v", shown("sandbox-b"))
	}

	// The expiry clears what nothing has seen since, and only that.
	refused("secret-own", "sandbox-c")
	cutoff := time.Now().UTC().Add(-time.Hour)
	// Set the old sighting explicitly so a coarse clock cannot put both
	// sightings on the same side of the cutoff.
	if err := db.Write.Model(&model.SecretRejection{}).
		Where("project_id = ? AND secret_id = ?", "project-1", "secret-own").
		Update("last_seen_at", cutoff.Add(-time.Hour)).Error; err != nil {
		t.Fatalf("age the old refusal: %v", err)
	}
	refused("secret-login", "sandbox-a")
	if err := s.ClearSecretRejectionsSeenBefore(ctx, cutoff); err != nil {
		t.Fatalf("expire: %v", err)
	}
	if shown("sandbox-c") != nil || len(shown("sandbox-a")) != 1 || len(shown("sandbox-d")) != 1 {
		t.Fatalf("after the expiry: a %v, c %v; want the login on a alone", shown("sandbox-a"), shown("sandbox-c"))
	}
	oldest, err := s.OldestSecretRejectionSighting(ctx)
	if err != nil || oldest == nil || oldest.Before(cutoff) {
		t.Fatalf("oldest sighting = %v, %v; want the login's, after the cutoff", oldest, err)
	}
}

// A request filed before this server projected requests reaches the stream
// on the next start (ADR 26-12-02-358 §4).
func TestBackfillSandboxEventsProjectsPendingApprovals(t *testing.T) {
	s, db := newTestStoreWithDB(t, false)
	createTestPool(t, s, "project-1", "pool-1")
	attentionSandbox(t, s, "sandbox-1", "", false)
	// Written as an older server wrote it, noting nothing.
	if err := db.Write.Create(&model.SecretRequest{ID: "sr-old", ProjectID: "project-1", RequestedBy: "sandbox-1", SandboxID: "sandbox-1", Status: model.SecretRequestStatusPending}).Error; err != nil {
		t.Fatal(err)
	}
	cursor := head(t, s)
	if err := store.BackfillSandboxEvents(db.Write); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	events := sandboxEvents(t, s, cursor)
	if len(events) != 1 || events[0].Type != model.SandboxEventUpdated || !reflect.DeepEqual(approvalIDs(eventData(t, events[0])), []string{"credential:sr-old"}) {
		t.Fatalf("backfilled %+v, want one update carrying the request", events)
	}
	if err := store.BackfillSandboxEvents(db.Write); err != nil {
		t.Fatalf("backfill again: %v", err)
	}
	if got := sandboxEvents(t, s, events[0].Seq); len(got) != 0 {
		t.Fatalf("a second start recorded %+v", got)
	}
}
