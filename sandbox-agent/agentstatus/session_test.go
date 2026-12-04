package agentstatus

import (
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// The session's title is the OSC title its own program set, carried on the
// exec record from the shim's emulator — and nothing else: a session that
// never titled itself reports no title, rather than borrowing the sandbox's
// name or prompt, which the record already carries elsewhere.
func TestComputeSessionStatusTitleIsTheOSCTitleOrNothing(t *testing.T) {
	terminals := []execs.Exec{
		{ID: "exec-1", Status: execs.StatusRunning, Title: "✳ fixing the reaper", Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}},
		{ID: "exec-2", Status: execs.StatusRunning, Metadata: map[string]string{"harnessId": "claude-code"}},
	}
	statuses := ComputeSessionStatus(terminals, nil, time.Time{})
	if statuses[0].Title != "✳ fixing the reaper" {
		t.Fatalf("title = %q, want the OSC title", statuses[0].Title)
	}
	if !statuses[0].Primary {
		t.Fatal("primary = false, want true")
	}
	if statuses[1].Title != "" {
		t.Fatalf("title = %q, want empty for a session that never titled itself", statuses[1].Title)
	}
}

// Only terminals are sessions: one-shot commands have no harness metadata
// and never appear. A terminal that has ended still does, carrying the exec
// status it ended with, for as long as its record exists.
func TestComputeSessionStatusReportsOnlyTerminals(t *testing.T) {
	all := []execs.Exec{
		{ID: "primary", Status: execs.StatusRunning, Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}},
		{ID: "one-shot", Status: execs.StatusRunning},
		{ID: "old-shell", Status: execs.StatusExited, Metadata: map[string]string{"harnessId": "shell"}},
		{ID: "crashed", Status: execs.StatusFailed, Metadata: map[string]string{"harnessId": "claude-code"}},
	}
	statuses := ComputeSessionStatus(all, nil, time.Time{})
	if len(statuses) != 3 {
		t.Fatalf("statuses = %+v, want the three terminals", statuses)
	}
	execStatus := map[string]string{}
	for _, st := range statuses {
		execStatus[st.TerminalID] = st.ExecStatus
	}
	if _, ok := execStatus["one-shot"]; ok {
		t.Fatal("one-shot exec should not be reported as a session")
	}
	if execStatus["old-shell"] != string(execs.StatusExited) || execStatus["crashed"] != string(execs.StatusFailed) {
		t.Fatalf("ended terminals should report the exec status they ended with, got %v", execStatus)
	}
}

// A session's status is what its program reported, carried from the shim,
// and nothing when it reported nothing.
func TestComputeSessionStatusCarriesTheReportedStatus(t *testing.T) {
	reported := &programstatus.Status{State: programstatus.Blocked, Kind: programstatus.Question, App: "claude-code"}
	statuses := ComputeSessionStatus([]execs.Exec{
		{ID: "exec-1", Status: execs.StatusRunning, ProgramStatus: reported, Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}},
		{ID: "exec-2", Status: execs.StatusRunning, Metadata: map[string]string{"harnessId": "codex"}},
	}, nil, time.Time{})
	if statuses[0].ProgramStatus == nil || *statuses[0].ProgramStatus != *reported {
		t.Fatalf("status = %+v, want the reported one", statuses[0].ProgramStatus)
	}
	if statuses[1].ProgramStatus != nil {
		t.Fatalf("status = %+v for a program that reported nothing", statuses[1].ProgramStatus)
	}
}

// The primary session of a box tagged as waiting, whose program has ended its
// turn, is blocked on what the tag names; the box's other terminals, and a
// primary that reported nothing, are as their programs reported
// (ADR 26-12-04-064 §§2-3).
func TestComputeSessionStatusJoinsTheWaitingTagOntoThePrimary(t *testing.T) {
	reportedAt := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	taggedAt := reportedAt.Add(time.Minute)
	idle := func() *programstatus.Status {
		return &programstatus.Status{State: programstatus.Idle, App: "claude-code", ReportedAt: reportedAt}
	}
	statuses := ComputeSessionStatus([]execs.Exec{
		{ID: "primary", Status: execs.StatusRunning, ProgramStatus: idle(), Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}},
		{ID: "other", Status: execs.StatusRunning, ProgramStatus: idle(), Metadata: map[string]string{"harnessId": "claude-code"}},
		{ID: "silent", Status: execs.StatusExited, Metadata: map[string]string{"harnessId": "claude-code", "primary": "true"}},
	}, map[string]string{"needs-input": ""}, taggedAt)
	primary := statuses[0].ProgramStatus
	if primary == nil || primary.State != programstatus.Blocked || primary.Kind != programstatus.NeedsInput || !primary.ReportedAt.Equal(taggedAt) {
		t.Fatalf("primary = %+v, want blocked:needs-input from when it was tagged", primary)
	}
	if other := statuses[1].ProgramStatus; other == nil || other.State != programstatus.Idle {
		t.Fatalf("other terminal = %+v, want idle as reported", other)
	}
	if silent := statuses[2].ProgramStatus; silent != nil {
		t.Fatalf("silent primary = %+v, want no status from a tag alone", silent)
	}
}
