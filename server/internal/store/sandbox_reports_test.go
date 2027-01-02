package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// inTx runs fn on the store's write handle.
func inTx(t *testing.T, s *store.Store, fn func(tx *gorm.DB) error) {
	t.Helper()
	if err := s.Transaction(context.Background(), func(_ *store.Store, tx *gorm.DB) error { return fn(tx) }); err != nil {
		t.Fatal(err)
	}
}

// createReported creates running sandboxes on pool-1.
func createReported(t *testing.T, s *store.Store, ids ...string) {
	t.Helper()
	createTestPool(t, s, "project-1", "pool-1")
	for _, id := range ids {
		sandbox := &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id, RuntimeState: model.SandboxRuntimeStateRunning}
		sandbox.DesiredState = model.DesiredStatePresent
		sandbox.SetState(model.SandboxStateReady)
		if err := s.CreateSandbox(context.Background(), sandbox); err != nil {
			t.Fatal(err)
		}
	}
}

// oldColumns reads a sandbox's reports from the columns of its own row.
func oldColumns(t *testing.T, s *store.Store, id string) model.SandboxReportColumns {
	t.Helper()
	var columns model.SandboxReportColumns
	inTx(t, s, func(tx *gorm.DB) error { return tx.Where("id = ?", id).Take(&columns).Error })
	return columns
}

// reportRows counts a sandbox's rows in the three report tables.
func reportRows(t *testing.T, s *store.Store, id string) int64 {
	t.Helper()
	var total int64
	inTx(t, s, func(tx *gorm.DB) error {
		for _, table := range []any{&model.SandboxAgentReport{}, &model.SandboxResourceReport{}, &model.SandboxStateWatermark{}} {
			var n int64
			if err := tx.Model(table).Where("sandbox_id = ?", id).Count(&n).Error; err != nil {
				return err
			}
			total += n
		}
		return nil
	})
	return total
}

// unmove puts a sandbox back to how a release before the report tables left
// it: its reports in its own row, no facts, and no report rows.
func unmove(t *testing.T, s *store.Store, id string, columns map[string]any) {
	t.Helper()
	inTx(t, s, func(tx *gorm.DB) error {
		for _, table := range []any{&model.SandboxAgentReport{}, &model.SandboxResourceReport{}, &model.SandboxStateWatermark{}} {
			if err := tx.Where("sandbox_id = ?", id).Delete(table).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&model.Sandbox{}).Where("id = ?", id).UpdateColumn("agent_facts", nil).Error; err != nil {
			return err
		}
		return tx.Model(&model.SandboxReportColumns{}).Where("id = ?", id).UpdateColumns(columns).Error
	})
}

// olderServer records the lease of a live server of the release before the
// report tables, and returns what ends it.
func olderServer(t *testing.T, s *store.Store) (leave func()) {
	t.Helper()
	expire := func(at time.Time) {
		inTx(t, s, func(tx *gorm.DB) error {
			return tx.Exec(`INSERT INTO server_leases (name, member, holder, level, expires_at, updated_at) VALUES ('member/older', 'older', 'older', ?, ?, ?)
				ON CONFLICT (name) DO UPDATE SET expires_at = excluded.expires_at`, model.ServerLevelSandboxReports-1, at, time.Now().UTC()).Error
		})
	}
	expire(time.Now().UTC().Add(time.Hour))
	return func() { expire(time.Now().UTC().Add(-time.Hour)) }
}

const idleStatus = `{"autostop":{"idle":true,"wakeAt":"2027-01-02T00:00:00Z"},"sessions":[{"primary":true,"title":"Fix the parser","programStatus":{"app":"claude-code","state":"working","msg":"Reading"}}]}`

// A sandbox made by this release has its report rows from the start, and its
// delete takes them with it.
func TestASandboxAndItsReportRowsComeAndGoTogether(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			s := open(t)
			createReported(t, s, "sandbox-1")
			if n := reportRows(t, s, "sandbox-1"); n != 3 {
				t.Fatalf("report rows = %d, want one in each table", n)
			}
			if err := s.DeleteSandbox(t.Context(), "project-1", "sandbox-1"); err != nil {
				t.Fatal(err)
			}
			if n := reportRows(t, s, "sandbox-1"); n != 0 {
				t.Fatalf("report rows left after the delete = %d", n)
			}
			err := s.UpdateSandboxAgentStatus(t.Context(), store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: "sandbox-1", Status: model.RawJSON(`{}`), ObservedAt: time.Now()})
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("a report after the delete = %v, want ErrNotFound", err)
			}
			if n := reportRows(t, s, "sandbox-1"); n != 0 {
				t.Fatalf("a report after the delete made %d rows", n)
			}
		})
	}
}

// Every kind of report that says nothing new leaves the sandboxes row alone: it
// neither writes it nor waits for a lock on it. Postgres only: xmin names the
// transaction that last wrote a row, and SQLite has no row locks.
func TestAnUnchangedReportLeavesTheSandboxRowAlone(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	meta := sandboxmeta.Meta{Name: "Daily check", Tags: map[string]string{"wip": ""}}
	sequence := int64(0)
	states := func(ctx context.Context, s *store.Store, at time.Time) error {
		sequence++
		_, err := s.ApplySandboxStateReports(ctx, store.SandboxStateReportBatch{
			PoolID: "pool-1", BootID: "boot-1", Sequence: sequence, ReportedAt: at, Complete: true,
			Reports:         []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning, StartedFrom: model.RawJSON(`{"kind":"base"}`)}},
			PowerOperations: []store.SandboxPowerOperationReport{{SandboxID: "sandbox-1", Operation: &model.SandboxPowerOperation{Kind: "start", Outcome: "stalled", Message: "slow"}}},
		})
		return err
	}
	for name, report := range map[string]func(ctx context.Context, s *store.Store, at time.Time) error{
		"status": func(ctx context.Context, s *store.Store, at time.Time) error {
			// Everything that moves with each report, and a msg, which is not a fact.
			status := strings.Replace(idleStatus, `"msg":"Reading"`, `"msg":"`+at.String()+`"`, 1)
			return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
				ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", Status: model.RawJSON(status),
				ObservedAt: at, LastActiveAt: &at, ProbeAt: at, Meta: &meta,
			})
		},
		"unreachable": func(ctx context.Context, s *store.Store, at time.Time) error {
			return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
				ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", ProbeAt: at, Unreachable: "connection refused",
			})
		},
		"resources": func(ctx context.Context, s *store.Store, at time.Time) error {
			return s.UpdateSandboxResources(ctx, "project-1", "sandbox-1", model.RawJSON(`{"at":"`+at.String()+`"}`), at)
		},
		"state": states,
	} {
		t.Run(name, func(t *testing.T) {
			s := wakeStores()["postgres"](t)
			ctx := context.Background()
			createReported(t, s, "sandbox-1")
			writtenBy := func() (xmin string) {
				t.Helper()
				inTx(t, s, func(tx *gorm.DB) error {
					return tx.Raw("SELECT xmin::text FROM sandboxes WHERE id = ?", "sandbox-1").Scan(&xmin).Error
				})
				return xmin
			}
			if err := report(ctx, s, at); err != nil {
				t.Fatal(err)
			}
			before := writtenBy()
			if err := report(ctx, s, at.Add(15*time.Second)); err != nil {
				t.Fatal(err)
			}
			if after := writtenBy(); after != before {
				t.Errorf("the report wrote the sandboxes row: xmin %s, was %s", after, before)
			}
			inTx(t, s, func(tx *gorm.DB) error {
				var sandbox model.Sandbox
				if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", "sandbox-1").Take(&sandbox).Error; err != nil {
					return err
				}
				waiting, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				if err := report(waiting, s, at.Add(time.Minute)); err != nil {
					t.Errorf("a report while the sandboxes row is locked = %v, want it stored without waiting", err)
				}
				return nil
			})
		})
	}
}

// A status poll from before the sandbox's last power transition, or before the
// last poll recorded, changes neither the sandbox nor its report.
func TestAnAgentStatusFromBeforeATransitionIsRefused(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			s := open(t)
			createReported(t, s, "sandbox-1")
			at := time.Now().UTC().Truncate(time.Second)
			report := func(probe time.Time, status string) error {
				return s.UpdateSandboxAgentStatus(t.Context(), store.SandboxAgentStatusReport{
					ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", Status: model.RawJSON(status), ObservedAt: probe, ProbeAt: probe,
				})
			}
			if err := report(at, `{"n":1}`); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ApplySandboxStateReports(t.Context(), store.SandboxStateReportBatch{
				PoolID: "pool-1", BootID: "boot-1", Sequence: 1, ReportedAt: at.Add(10 * time.Second),
				Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateStopped}},
			}); err != nil {
				t.Fatal(err)
			}
			for _, probe := range []time.Time{at.Add(-time.Second), at.Add(5 * time.Second)} {
				if err := report(probe, idleStatus); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("a poll at %v = %v, want it refused", probe, err)
				}
			}
			got, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1")
			if err != nil {
				t.Fatal(err)
			}
			if held := reportsOf(t, s, "sandbox-1").Agent; string(held.Status) != `{"n":1}` || !held.ProbeAt.Equal(at) || got.AgentFacts.PowerDown != "" || !got.AgentStatusEarlierRun {
				t.Fatalf("after refused polls: report %s at %v, facts %+v, earlier run %t", held.Status, held.ProbeAt, got.AgentFacts, got.AgentStatusEarlierRun)
			}
			if err := report(at.Add(time.Minute), idleStatus); err != nil {
				t.Fatal(err)
			}
			if got, err = s.GetSandbox(t.Context(), "project-1", "sandbox-1"); err != nil || got.AgentFacts.PowerDown != model.SandboxPowerDownIdle || got.AgentStatusEarlierRun {
				t.Fatalf("after a later poll: facts %+v, %v", got.AgentFacts, err)
			}
		})
	}
}

// The name, description and tags come from the status report and from the
// answer to an edit. A report that repeats them is remembered as their latest
// observation, an older poll undoes nothing, and an edit that removes the name
// brings the terminal's title back.
func TestMetaIsOrderedAcrossReportsAndEdits(t *testing.T) {
	s := newTestStore(t)
	createReported(t, s, "sandbox-1")
	at := time.Now().UTC().Truncate(time.Second)
	poll := func(at time.Time, name string) {
		t.Helper()
		if err := s.UpdateSandboxAgentStatus(t.Context(), store.SandboxAgentStatusReport{
			ProjectID: "project-1", SandboxID: "sandbox-1", Status: model.RawJSON(idleStatus), ObservedAt: at, Meta: &sandboxmeta.Meta{Name: name},
		}); err != nil {
			t.Fatal(err)
		}
	}
	edit := func(at time.Time, name string) {
		t.Helper()
		if err := s.UpdateSandboxMeta(t.Context(), "project-1", "sandbox-1", sandboxmeta.Meta{Name: name}, at); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step, name string) {
		t.Helper()
		got, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1")
		if err != nil || got.ListedName() != name {
			t.Fatalf("%s: name = %q, %v, want %q", step, got.ListedName(), err, name)
		}
	}
	poll(at, "first")
	want("a report", "first")
	poll(at.Add(time.Minute), "first")
	if held := reportsOf(t, s, "sandbox-1").Agent; !held.MetaObservedAt.Equal(at.Add(time.Minute)) {
		t.Fatalf("a repeated meta was observed at %v, want the later report", held.MetaObservedAt)
	}
	edit(at.Add(30*time.Second), "stale")
	want("an edit older than the last repeated report", "first")
	edit(at.Add(2*time.Minute), "")
	want("an edit that removes the name", "Fix the parser")
	poll(at.Add(90*time.Second), "first")
	want("a poll older than the edit", "Fix the parser")
	edit(at.Add(3*time.Minute), "second")
	want("an edit that names it", "second")
	if got, _ := s.GetSandbox(t.Context(), "project-1", "sandbox-1"); got.AgentFacts.Title != "" {
		t.Fatalf("title %q kept while the sandbox has a name", got.AgentFacts.Title)
	}
}

// A name spelled as a discobox ID, recorded before such names were refused, is
// never shown, so it does not count as a name: the sandbox keeps its terminal's
// title and is listed by it, whether the name came in a report or an edit, and
// an edit to a name that is shown drops the title again.
func TestAnIDSpelledNameLeavesTheSandboxListedByItsTitle(t *testing.T) {
	const idName = "sbx_2fkah1mmn1wmb8pe"
	s := newTestStore(t)
	createReported(t, s, "sandbox-1")
	at := time.Now().UTC().Truncate(time.Second)
	want := func(step, name, title string) {
		t.Helper()
		got, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1")
		if err != nil {
			t.Fatal(err)
		}
		if got.GivenName() != name || got.ListedName() != title {
			t.Fatalf("%s: meta name %q, listed as %q, want %q listed as %q", step, got.GivenName(), got.ListedName(), name, title)
		}
	}
	edit := func(at time.Time, name string) {
		t.Helper()
		if err := s.UpdateSandboxMeta(t.Context(), "project-1", "sandbox-1", sandboxmeta.Meta{Name: name}, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.UpdateSandboxAgentStatus(t.Context(), store.SandboxAgentStatusReport{
		ProjectID: "project-1", SandboxID: "sandbox-1", Status: model.RawJSON(idleStatus), ObservedAt: at, Meta: &sandboxmeta.Meta{Name: idName},
	}); err != nil {
		t.Fatal(err)
	}
	want("a report of an ID-spelled name", idName, "Fix the parser")
	edit(at.Add(time.Minute), "named")
	want("an edit to a name that is shown", "named", "named")
	if got, _ := s.GetSandbox(t.Context(), "project-1", "sandbox-1"); got.AgentFacts.Title != "" {
		t.Fatalf("title %q kept while the sandbox has a name that is shown", got.AgentFacts.Title)
	}
	edit(at.Add(2*time.Minute), idName)
	want("an edit back to the ID-spelled name", idName, "Fix the parser")
}

// A server from before Sandbox.Named stored the facts of a sandbox with an
// ID-spelled name without its window title, and a stopped sandbox sends no
// report to put it back. A start computes them again from its agent report,
// and leaves a sandbox whose name is shown as it was.
func TestAStartGivesBackTheTitleOfAnIDSpelledName(t *testing.T) {
	s := newTestStore(t)
	createReported(t, s, "sandbox-1", "sandbox-2")
	at := time.Now().UTC().Truncate(time.Second)
	for id, name := range map[string]string{"sandbox-1": "sbx_2fkah1mmn1wmb8pe", "sandbox-2": "named"} {
		if err := s.UpdateSandboxAgentStatus(t.Context(), store.SandboxAgentStatusReport{
			ProjectID: "project-1", SandboxID: id, Status: model.RawJSON(idleStatus), ObservedAt: at, Meta: &sandboxmeta.Meta{Name: name},
		}); err != nil {
			t.Fatal(err)
		}
	}
	untitled, err := json.Marshal(model.SandboxAgentFactsOf([]byte(idleStatus), true))
	if err != nil {
		t.Fatal(err)
	}
	inTx(t, s, func(tx *gorm.DB) error {
		return tx.Table("sandboxes").Where("id = ?", "sandbox-1").Update("agent_facts", string(untitled)).Error
	})
	if got, _ := s.GetSandbox(t.Context(), "project-1", "sandbox-1"); got.ListedName() != "sandbox-1" {
		t.Fatalf("before the start: listed as %q, want its handle, as an older server left it", got.ListedName())
	}
	named, _ := s.GetSandbox(t.Context(), "project-1", "sandbox-2")
	inTx(t, s, store.RefreshHiddenNameFacts)
	if got, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1"); err != nil || got.ListedName() != "Fix the parser" {
		t.Fatalf("after the start: listed as %q, %v, want its window title", got.ListedName(), err)
	}
	if got, err := s.GetSandbox(t.Context(), "project-1", "sandbox-2"); err != nil || !got.AgentFacts.Equal(named.AgentFacts) || got.ListedName() != "named" {
		t.Fatalf("a sandbox whose name is shown: facts %+v, listed as %q, %v, want them as they were", got.AgentFacts, got.ListedName(), err)
	}
}

// unmovedColumns is a row as the release before the report tables left it.
func unmovedColumns(at time.Time) map[string]any {
	return map[string]any{
		"agent_status": strings.Replace(idleStatus, `{"autostop"`, `{"resources":{"processes":[1,2,3]},"autostop"`, 1), "agent_status_observed_at": at,
		"resources": `{"cpu":1}`, "resources_observed_at": at,
		"state_reported_at": at, "state_report_boot": "boot-1", "state_report_seq": 7,
		"power_operation_reported_at": at, "power_operation_report_boot": "boot-1", "power_operation_report_seq": 6,
	}
}

// Once no older server is live, a sandbox's reports move out of its row by the
// next report of any kind, or by the pass. Nothing read of the sandbox changes
// but the raw counters, which are dropped.
func TestReportsMoveOutOfTheSandboxRow(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	for name, trigger := range map[string]func(context.Context, *store.Store) error{
		"the pass": func(ctx context.Context, s *store.Store) error { return s.SettleSandboxReports(ctx) },
		"a status report": func(ctx context.Context, s *store.Store) error {
			return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: "sandbox-1", Unreachable: "gone", ProbeAt: at})
		},
		"a resource report": func(ctx context.Context, s *store.Store) error {
			return s.UpdateSandboxResources(ctx, "project-1", "sandbox-1", model.RawJSON(`{"cpu":1}`), at)
		},
		"a state report": func(ctx context.Context, s *store.Store) error {
			return s.MoveReportedSandboxes(ctx, store.SandboxStateReportBatch{PoolID: "pool-1", Complete: true})
		},
		"a state delta": func(ctx context.Context, s *store.Store) error {
			return s.MoveReportedSandboxes(ctx, store.SandboxStateReportBatch{PoolID: "pool-1", Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1"}}})
		},
	} {
		for engine, open := range wakeStores() {
			t.Run(name+" on "+engine, func(t *testing.T) {
				s := open(t)
				createReported(t, s, "sandbox-1")
				unmove(t, s, "sandbox-1", unmovedColumns(at))
				before, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1")
				if err != nil {
					t.Fatal(err)
				}
				if before.AgentFacts == nil || before.AgentFacts.Title != "Fix the parser" || before.AgentFacts.PowerDown != model.SandboxPowerDownIdle {
					t.Fatalf("facts of an unmoved sandbox = %+v, want them read out of its status", before.AgentFacts)
				}
				if err := trigger(t.Context(), s); err != nil {
					t.Fatal(err)
				}
				if n := reportRows(t, s, "sandbox-1"); n != 3 {
					t.Fatalf("report rows = %d, want 3", n)
				}
				old := oldColumns(t, s, "sandbox-1")
				if old.AgentStatus != nil || old.AgentStatusObservedAt != nil || old.Resources != nil || old.ResourcesObservedAt != nil {
					t.Fatalf("the old documents were left behind: %+v", old)
				}
				if old.StateReportSeq != 7 {
					t.Fatalf("the old state watermark = %d, want it left for an older server that returns", old.StateReportSeq)
				}
				held := reportsOf(t, s, "sandbox-1")
				if string(held.Resources.Resources) != `{"cpu":1}` || held.State.ReportBoot != "boot-1" || held.State.ReportSeq != 7 || held.State.PowerOperationReportSeq != 6 {
					t.Fatalf("moved reports = %+v", held)
				}
				if !held.Agent.ObservedAt.Equal(at) || strings.Contains(string(held.Agent.Status), "processes") || held.Agent.Activity() != "Reading" {
					t.Fatalf("moved status = %s at %v", held.Agent.Status, held.Agent.ObservedAt)
				}
				after, err := s.GetSandbox(t.Context(), "project-1", "sandbox-1")
				if err != nil || !after.AgentFacts.Equal(before.AgentFacts) {
					t.Fatalf("facts = %+v, %v, want %+v as before the move", after.AgentFacts, err, before.AgentFacts)
				}
			})
		}
	}
}

// A time in a stored status that decodes and does not encode is left out of the
// facts, and the sandbox still moves.
func TestReportsMoveWithATimeThatDoesNotEncode(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			s := open(t)
			createReported(t, s, "sandbox-1", "sandbox-2")
			columns := unmovedColumns(time.Now().UTC())
			unmove(t, s, "sandbox-2", columns)
			columns["agent_status"] = `{"autostop":{"idle":true,"wakeAt":"9999-12-31T23:59:59-01:00"},"oomKills":{"count":1,"last":{"at":"0000-01-01T00:00:00+01:00"}}}`
			unmove(t, s, "sandbox-1", columns)
			if err := s.MoveReportedSandboxes(t.Context(), store.SandboxStateReportBatch{PoolID: "pool-1", Complete: true}); err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"sandbox-1", "sandbox-2"} {
				if n := reportRows(t, s, id); n != 3 {
					t.Fatalf("%s: report rows = %d, want 3", id, n)
				}
			}
		})
	}
}

// While an older server is live, no sandbox's reports move, a new sandbox gets
// no report rows, and every report goes in the old columns, where that server
// reads it. The pass moves them once it has gone.
func TestReportsStayInTheSandboxRowWhileAnOlderServerIsLive(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := t.Context()
	leave := olderServer(t, s)
	createReported(t, s, "sandbox-1")
	if n := reportRows(t, s, "sandbox-1"); n != 0 {
		t.Fatalf("a sandbox created beside an older server has %d report rows", n)
	}
	at := time.Now().UTC().Truncate(time.Second)
	batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-1", Sequence: 4, ReportedAt: at, Complete: true,
		Reports: []store.SandboxStateReport{{SandboxID: "sandbox-1", State: model.SandboxRuntimeStateRunning}}}
	if err := s.MoveReportedSandboxes(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplySandboxStateReports(ctx, batch); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{
		ProjectID: "project-1", PoolID: "pool-1", SandboxID: "sandbox-1", Status: model.RawJSON(idleStatus), ObservedAt: at, ProbeAt: at,
		LastActiveAt: &at, Meta: &sandboxmeta.Meta{Tags: map[string]string{"k": "v"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxResources(ctx, "project-1", "sandbox-1", model.RawJSON(`{"cpu":1}`), at); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateSandboxMeta(ctx, "project-1", "sandbox-1", sandboxmeta.Meta{Description: "edited"}, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	if n := reportRows(t, s, "sandbox-1"); n != 0 {
		t.Fatalf("%d report rows while an older server is live", n)
	}
	old := oldColumns(t, s, "sandbox-1")
	if string(old.AgentStatus) != idleStatus || string(old.Resources) != `{"cpu":1}` || old.StateReportSeq != 4 {
		t.Fatalf("old columns = %+v, want every report in them", old)
	}
	if held := reportsOf(t, s, "sandbox-1"); string(held.Agent.Status) != idleStatus || held.State.ReportSeq != 4 {
		t.Fatalf("reports of an unmoved sandbox = %+v, want the old columns", held)
	}
	got, err := s.GetSandbox(ctx, "project-1", "sandbox-1")
	if err != nil || got.Description == nil || *got.Description != "edited" || !got.LastActiveAt.Equal(at) {
		t.Fatalf("sandbox = %+v, %v", got, err)
	}

	leave()
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	if n := reportRows(t, s, "sandbox-1"); n != 3 {
		t.Fatalf("report rows after the older server left = %d, want 3", n)
	}
	if old := oldColumns(t, s, "sandbox-1"); old.AgentStatus != nil {
		t.Fatal("the old status was left behind")
	}
}

// An older server that returns writes the old columns of a sandbox that has
// moved. The later copy of each report is kept, its documents are cleared only
// once that server has gone, and a later report of this release is not undone.
func TestReportsOfAReturningOlderServerAreMerged(t *testing.T) {
	for name, merge := range map[string]func(context.Context, *store.Store) error{
		"the pass": func(ctx context.Context, s *store.Store) error { return s.SettleSandboxReports(ctx) },
		"a server start": func(ctx context.Context, s *store.Store) error {
			return s.Transaction(ctx, func(_ *store.Store, tx *gorm.DB) error { return store.MergeSandboxReports(tx) })
		},
	} {
		t.Run(name, func(t *testing.T) { testMergeOfAReturningOlderServer(t, merge) })
	}
}

func testMergeOfAReturningOlderServer(t *testing.T, merge func(context.Context, *store.Store) error) {
	s := wakeStores()["postgres"](t)
	ctx := t.Context()
	createReported(t, s, "sandbox-1", "sandbox-2")
	at := time.Now().UTC().Truncate(time.Second)
	for _, id := range []string{"sandbox-1", "sandbox-2"} {
		if err := s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: id, Status: model.RawJSON(`{"n":1}`), ObservedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	leave := olderServer(t, s)
	write := func(id string, at time.Time) {
		inTx(t, s, func(tx *gorm.DB) error {
			return tx.Model(&model.SandboxReportColumns{}).Where("id = ?", id).UpdateColumns(unmovedColumns(at)).Error
		})
	}
	write("sandbox-1", at.Add(time.Minute))
	write("sandbox-2", at.Add(-time.Minute))

	if err := merge(ctx, s); err != nil {
		t.Fatal(err)
	}
	merged := reportsOf(t, s, "sandbox-1")
	if merged.Agent.Activity() != "Reading" || strings.Contains(string(merged.Agent.Status), "processes") || merged.State.ReportSeq != 7 || string(merged.Resources.Resources) != `{"cpu":1}` {
		t.Fatalf("merged = %+v, want the older server's later reports", merged)
	}
	if got, err := s.GetSandbox(ctx, "project-1", "sandbox-1"); err != nil || got.AgentFacts.Title != "Fix the parser" {
		t.Fatalf("facts = %+v, %v, want those of the status kept", got.AgentFacts, err)
	}
	if kept := reportsOf(t, s, "sandbox-2").Agent; string(kept.Status) != `{"n":1}` {
		t.Fatalf("status = %s, want this release's later one kept", kept.Status)
	}
	if oldColumns(t, s, "sandbox-1").AgentStatus == nil || oldColumns(t, s, "sandbox-2").AgentStatus == nil {
		t.Fatal("the old documents were cleared while an older server is live")
	}
	leave()
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	if oldColumns(t, s, "sandbox-1").AgentStatus != nil || oldColumns(t, s, "sandbox-2").AgentStatus != nil {
		t.Fatal("the old documents were left after the older server went")
	}
	if kept := reportsOf(t, s, "sandbox-2").Agent; string(kept.Status) != `{"n":1}` {
		t.Fatalf("status = %s after clearing the old one", kept.Status)
	}
}

// An older server that deletes a moved sandbox leaves its report rows, which
// the pass deletes. It leaves the rows of a sandbox that exists.
func TestThePassDeletesTheReportsOfADeletedSandbox(t *testing.T) {
	s := newTestStore(t)
	createReported(t, s, "sandbox-1", "sandbox-2")
	inTx(t, s, func(tx *gorm.DB) error { return tx.Where("id = ?", "sandbox-1").Delete(&model.Sandbox{}).Error })
	if err := s.SettleSandboxReports(t.Context()); err != nil {
		t.Fatal(err)
	}
	if gone, kept := reportRows(t, s, "sandbox-1"), reportRows(t, s, "sandbox-2"); gone != 0 || kept != 3 {
		t.Fatalf("report rows = %d of the deleted sandbox and %d of the other, want 0 and 3", gone, kept)
	}
}

// Reports of every kind, edits and moves of the same sandboxes, all at once,
// neither deadlock nor lose a move.
func TestReportsRaceMoves(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := t.Context()
	ids := []string{"sandbox-1", "sandbox-2", "sandbox-3", "sandbox-4"}
	createReported(t, s, ids...)
	at := time.Now().UTC().Truncate(time.Second)
	for round := range 15 {
		for _, id := range ids[1:] {
			unmove(t, s, id, unmovedColumns(at.Add(time.Duration(round)*time.Minute)))
		}
		var group sync.WaitGroup
		errs := make(chan error, 64)
		run := func(fn func() error) {
			group.Go(func() {
				if err := fn(); err != nil && !errors.Is(err, store.ErrNotFound) {
					errs <- err
				}
			})
		}
		now := at.Add(time.Duration(round)*time.Minute + time.Second)
		for i, id := range ids {
			run(func() error {
				return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", PoolID: "pool-1", SandboxID: id, Status: model.RawJSON(idleStatus), ObservedAt: now, ProbeAt: now})
			})
			run(func() error {
				return s.UpdateSandboxResources(ctx, "project-1", id, model.RawJSON(`{"cpu":2}`), now)
			})
			run(func() error {
				return s.UpdateSandboxMeta(ctx, "project-1", id, sandboxmeta.Meta{Name: id, Tags: map[string]string{"round": string(rune('a' + round))}}, now)
			})
			state := []string{model.SandboxRuntimeStateRunning, model.SandboxRuntimeStateStopped}[(round+i)%2]
			run(func() error {
				batch := store.SandboxStateReportBatch{PoolID: "pool-1", BootID: "boot-2", Sequence: int64(round*10 + i), ReportedAt: now, Complete: true}
				for _, id := range ids {
					batch.Reports = append(batch.Reports, store.SandboxStateReport{SandboxID: id, State: state})
				}
				for range 4 {
					_, err := s.ApplySandboxStateReports(ctx, batch)
					if !errors.Is(err, store.ErrSandboxReportsMoved) {
						return err
					}
				}
				return store.ErrSandboxReportsMoved
			})
		}
		run(func() error { return s.SettleSandboxReports(ctx) })
		group.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("round %d: %v", round, err)
		}
		if t.Failed() {
			return
		}
	}
	if err := s.SettleSandboxReports(ctx); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if n := reportRows(t, s, id); n != 3 {
			t.Fatalf("%s has %d report rows, want 3", id, n)
		}
	}
}

// A delete races a move and reports that change nothing of the sandbox. None
// deadlocks, and no report row outlives the sandbox. Reports that record an
// event are left out: such a report can deadlock with a delete over the
// project's row, whatever table it is stored in.
func TestADeleteRacesAMoveAndReports(t *testing.T) {
	s := wakeStores()["postgres"](t)
	ctx := t.Context()
	createTestPool(t, s, "project-1", "pool-1")
	at := time.Now().UTC().Truncate(time.Second)
	for round := range 20 {
		id := "sandbox-" + string(rune('a'+round))
		if err := s.CreateSandbox(ctx, &model.Sandbox{ID: id, ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: id}); err != nil {
			t.Fatal(err)
		}
		if round%2 == 0 {
			unmove(t, s, id, map[string]any{"agent_status": `{"n":1}`, "agent_status_observed_at": at})
		}
		var group sync.WaitGroup
		errs := make(chan error, 8)
		for _, fn := range []func() error{
			func() error {
				return s.UpdateSandboxAgentStatus(ctx, store.SandboxAgentStatusReport{ProjectID: "project-1", SandboxID: id, Status: model.RawJSON(`{"n":2}`), ObservedAt: at.Add(time.Second)})
			},
			func() error {
				return s.UpdateSandboxResources(ctx, "project-1", id, model.RawJSON(`{"cpu":2}`), at)
			},
			func() error { return s.DeleteSandbox(ctx, "project-1", id) },
		} {
			group.Go(func() {
				if err := fn(); err != nil && !errors.Is(err, store.ErrNotFound) {
					errs <- err
				}
			})
		}
		group.Wait()
		close(errs)
		for err := range errs {
			t.Errorf("round %d: %v", round, err)
		}
		if n := reportRows(t, s, id); n != 0 {
			t.Fatalf("round %d: %d report rows left of the deleted sandbox", round, n)
		}
	}
}

// A listing's reports come in a fixed number of queries, whether or not the
// sandboxes have moved.
func TestSandboxReportsTakesAFixedNumberOfQueries(t *testing.T) {
	s, db := newTestStoreWithDB(t, false)
	ids := []string{"sandbox-1", "sandbox-2", "sandbox-3", "sandbox-4", "sandbox-5"}
	createReported(t, s, ids...)
	queries := 0
	if err := db.Read.Callback().Query().After("gorm:query").Register("test:count_reports", func(*gorm.DB) { queries++ }); err != nil {
		t.Fatal(err)
	}
	count := func(ids ...string) int {
		t.Helper()
		queries = 0
		reports, err := s.SandboxReports(t.Context(), ids...)
		if err != nil || len(reports) != len(ids) {
			t.Fatalf("reports = %d, %v, want %d", len(reports), err, len(ids))
		}
		return queries
	}
	if one, all := count(ids[0]), count(ids...); one != 3 || all != 3 {
		t.Fatalf("queries = %d for one sandbox and %d for five, want 3", one, all)
	}
	for _, id := range ids[1:] {
		unmove(t, s, id, unmovedColumns(time.Now().UTC()))
	}
	if two, all := count(ids[:2]...), count(ids...); two != all {
		t.Fatalf("queries with unmoved sandboxes = %d for two and %d for five, want the same", two, all)
	}
}

// The inventories an earlier release kept are dropped once no server of one is
// live, and again when one came back and made the table anew.
func TestThePassDropsTheInventoriesOnceNoOlderServerIsLive(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			s := open(t)
			var exists bool
			inTx := func(fn func(tx *gorm.DB) error) {
				t.Helper()
				if err := s.Transaction(t.Context(), func(_ *store.Store, tx *gorm.DB) error { return fn(tx) }); err != nil {
					t.Fatal(err)
				}
			}
			settled := func(when string, want bool) {
				t.Helper()
				if err := s.SettleSandboxReports(t.Context()); err != nil {
					t.Fatal(err)
				}
				inTx(func(tx *gorm.DB) error { exists = tx.Migrator().HasTable("sandbox_inventories"); return nil })
				if exists != want {
					t.Fatalf("%s: the table exists = %t, want %t", when, exists, want)
				}
			}
			settled("no table", false)
			for range 2 {
				inTx(func(tx *gorm.DB) error {
					return tx.Exec("CREATE TABLE sandbox_inventories (sandbox_id text PRIMARY KEY)").Error
				})
				if engine == "postgres" { // the only database several servers share
					leave := olderServer(t, s)
					settled("an older server is live", true)
					leave()
				}
				settled("no older server is live", false)
			}
		})
	}
}
