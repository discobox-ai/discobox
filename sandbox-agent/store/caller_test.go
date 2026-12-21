package store

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// testCaller is who a test's operations are made by, where the test does not
// say otherwise.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}

var (
	operator = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_1", Credential: execcaller.PeerCredential("peer_1")}
	overSSH  = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_1", Credential: execcaller.SSHKeyCredential("key_1")}
	box      = execcaller.Caller{Kind: execcaller.KindSandbox, ID: "sbx_1", User: "user_1"}
	agent    = execcaller.Agent("service API")
	server   = execcaller.Server("rex reconnect")
	nobody   = execcaller.Caller{}
)

// The events query selects what execcaller.Caller.Matches does, for every kind
// of caller and for events from before callers were recorded, whose columns are
// NULL; and it selects before the limit, so a page is a page of matches.
func TestListEventsFiltersByCallerAsMatchesDoes(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	callers := []execcaller.Caller{operator, overSSH, box, agent, server, nobody}
	for _, caller := range callers {
		if err := st.RecordExecEvent(ctx, "ex_1", caller, "exec.started", "started", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.write.Exec(`INSERT INTO exec_events (id, exec_id, type, created_at) VALUES ('old', 'ex_1', 'exec.started', ?)`, time.Now().UTC()).Error; err != nil {
		t.Fatal(err)
	}
	callers = append(callers, nobody)
	for _, filter := range []string{
		"user", "sandbox", "agent", "server", "person", "unknown", "user_1", "sbx_1", "peer:peer_1", "ssh-key:key_1", "peer_1", "service API", "User",
	} {
		var want []execcaller.Caller
		for _, caller := range callers {
			if caller.Matches(filter) {
				want = append(want, caller)
			}
		}
		events, err := st.ListEvents(ctx, ExecEventFilter{Caller: filter, Ascending: true})
		if err != nil {
			t.Fatal(err)
		}
		var got []execcaller.Caller
		for _, event := range events {
			got = append(got, event.Caller)
		}
		if !slices.Equal(got, want) {
			t.Errorf("caller=%s listed %+v, want %+v", filter, got, want)
		}
	}
	events, err := st.ListEvents(ctx, ExecEventFilter{Caller: "user_1", Limit: 1})
	if err != nil || len(events) != 1 || events[0].Caller != overSSH {
		t.Fatalf("the newest of user_1's events = %+v, %v", events, err)
	}
}

// An exec's record keeps who created it across a reopen, and never takes
// another's: a record is written once. One from before the columns were added
// has nobody.
func TestExecRecordKeepsItsCaller(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "harness.db")
	st := openStore(ctx, t, path)
	for _, exec := range []execs.Exec{{ID: "ex_1", Caller: box}, {ID: "ex_1", Caller: operator}, {ID: "ex_2"}} {
		if err := st.SaveExecRecord(ctx, exec); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.write.Exec(`UPDATE exec_records SET caller_kind = NULL, caller_id = NULL, caller_user = NULL, caller_credential = NULL, caller_reason = NULL WHERE exec_id = 'ex_2'`).Error; err != nil {
		t.Fatal(err)
	}
	reopened := openStore(ctx, t, path)
	for id, want := range map[string]execcaller.Caller{"ex_1": box, "ex_2": nobody} {
		if got, ok, err := reopened.LoadExecRecord(ctx, id); err != nil || !ok || got.Caller != want {
			t.Errorf("%s's caller = %+v (%v, %v), want %+v", id, got.Caller, ok, err, want)
		}
	}
}

// Only the events table is searched by caller, so only it pays for the
// indexes.
func TestOnlyEventsAreIndexedByCaller(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "harness.db"))
	for table, want := range map[string][]string{
		"exec_events":  {"caller_credential", "caller_id", "caller_kind"},
		"exec_records": nil,
	} {
		var got []string
		if err := st.read.Raw(`SELECT info.name FROM pragma_index_list(?) AS list, pragma_index_info(list.name) AS info
			WHERE info.name LIKE 'caller_%' ORDER BY info.name`, table).Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s has indexes on %v, want %v", table, got, want)
		}
	}
}
