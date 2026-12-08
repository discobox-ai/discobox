//go:build !windows

package execs

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programresume"
)

// body is a report's body, as the screen hands it to the resumer.
func body(token string, report programresume.Report) []byte {
	sequence := programresume.Sequence(token, report)
	return []byte(strings.TrimSuffix(strings.TrimPrefix(sequence, "\x1b]"), "\x1b\\"))
}

// Once the terminal is closing, its process gone, the record is kept: its
// owner may still report the argv that resumes it, as an editor saving its
// session on the way out does, and a report the terminal can no longer check
// is ignored rather than taken for a reason to remove the record.
func TestEndingTerminalKeepsItsRecord(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("a root terminal takes no OSC 7577 reports")
	}
	exited := make(chan struct{})
	restarts := &fakeRestarts{}
	s, err := newResumer("exec_ending", "claude-code", nil, restarts, exited)
	if err != nil {
		t.Fatal(err)
	}
	// The test process owns the record, as it would once its first report
	// was checked against the terminal.
	self, err := inspectProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.owner, s.ownerIdentity = os.Getpid(), self.identity
	s.mu.Unlock()
	close(exited)

	now := time.Now()
	s.handle(body(s.token, programresume.Report{PID: 1, Time: now, Argv: []string{"evil"}}))
	s.handle(body(s.token, programresume.Report{PID: os.Getpid(), Time: now, Argv: []string{"vim", "-S", "Session.vim"}}))
	s.close()

	sets := restarts.all("exec_ending")
	if len(sets) == 0 {
		t.Fatal("stored nothing, want the owner's last report")
	}
	last := sets[len(sets)-1]
	want := &RestartCommand{Argv: []string{"vim", "-S", "Session.vim"}, UID: int64(os.Getuid()), Scope: "claude-code"}
	if last.reason != "registered" || !equalRestart(last.restart, want) {
		for _, set := range sets {
			t.Logf("stored %s %+v", set.reason, set.restart)
		}
		t.Fatalf("last stored %s %+v, want %+v registered", last.reason, last.restart, want)
	}
	for _, set := range sets {
		if set.restart == nil {
			t.Fatalf("removed the record (%s) while the terminal was ending", set.reason)
		}
	}
}
