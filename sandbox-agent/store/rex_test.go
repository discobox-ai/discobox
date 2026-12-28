package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// A run is written by the agent and by its keeper, a process of its own, so a
// later run of the exec is out of an earlier one's reach.
func TestRexRunsAreWrittenOnlyByTheirOwnUnit(t *testing.T) {
	ctx := context.Background()
	st := openStore(ctx, t, filepath.Join(t.TempDir(), "agent.db"))
	run := execs.RexRun{
		ExecID: "ex_1", Unit: "discobox-exec-ex_1-2", BlockID: "block-1", Instance: "instance", Restores: true,
		UID: 1000, GID: 1000, Groups: []uint32{27, 998}, HadRunner: true,
	}
	if err := st.SaveRexRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	const earlier = "discobox-exec-ex_1-1"
	for _, err := range []error{
		st.RecordRexEnd(ctx, run.ExecID, earlier, execs.RexExited),
		st.SetRexRecord(ctx, run.ExecID, earlier, execs.RexRecordCleared),
		st.SetRexRunnerStarted(ctx, run.ExecID, earlier),
		st.SetRexRecord(ctx, run.ExecID, run.Unit, execs.RexRecordTrusted),
		st.SetRexRunnerStarted(ctx, run.ExecID, run.Unit),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	run.Record, run.RunnerStarted = execs.RexRecordTrusted, true
	runs, err := st.ListRexRuns(ctx)
	if err != nil || !reflect.DeepEqual(runs, []execs.RexRun{run}) {
		t.Fatalf("runs = %+v, %v, want %+v", runs, err, run)
	}
	if err := st.DeleteRexRun(ctx, run.ExecID); err != nil {
		t.Fatal(err)
	}
	if runs, err := st.ListRexRuns(ctx); err != nil || len(runs) != 0 {
		t.Fatalf("runs after delete = %+v, %v", runs, err)
	}
}
