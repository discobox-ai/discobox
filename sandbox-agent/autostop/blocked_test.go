package autostop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/programstatus"
	"github.com/discobox-ai/discobox/sandbox-agent/approvalwait"
)

// An idle sandbox waiting on a person — its primary's program reports blocked,
// or a wait for an answer is in flight through its credentials relay — asks
// for blocked rather than idle; a sandbox that is not idle asks for neither
// (ADR 26-12-02-054 §§1–2).
func TestIdleWhileWaitingOnAPersonIsBlocked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  *programstatus.Status
		readErr error
		waiting bool
		blocked bool
	}{
		{"nothing", nil, nil, false, false},
		{"primary blocked", &programstatus.Status{State: programstatus.Blocked}, nil, false, true},
		{"primary idle", &programstatus.Status{State: programstatus.Idle}, nil, false, false},
		{"wait in flight", nil, nil, true, true},
		{"wait in flight, primary unreadable", nil, errors.New("shim unavailable"), true, true},
		{"primary unreadable", nil, errors.New("shim unavailable"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{now: epoch}
			p := newPolicy(t, c, nil)
			p.primaryStatus = func(context.Context) (*programstatus.Status, error) { return tc.status, tc.readErr }
			p.waits = &approvalwait.Tracker{}
			now := epoch.Add(time.Hour)
			c.Set(now)
			if tc.waiting {
				p.waits.Pending(approvalwait.KindRequest, "sr_1", now.Add(-2*time.Second))
			}
			state := p.Evaluate(context.Background(), now)
			if !state.Idle || state.Blocked != tc.blocked {
				t.Fatalf("idle %v blocked %v, want idle and blocked %v", state.Idle, state.Blocked, tc.blocked)
			}
			_, idleErr := p.Confirm(context.Background(), ReasonIdle)
			_, blockedErr := p.Confirm(context.Background(), ReasonBlocked)
			if (idleErr == nil) == tc.blocked || (blockedErr == nil) != tc.blocked {
				t.Fatalf("confirm idle %v, blocked %v; want only %v confirmed", idleErr, blockedErr, map[bool]Reason{true: ReasonBlocked, false: ReasonIdle}[tc.blocked])
			}
			// Not idle: blocked is not reported, however the sandbox waits.
			if state := p.Evaluate(context.Background(), epoch.Add(time.Minute)); state.Idle || state.Blocked {
				t.Fatalf("before the idle timeout: idle %v blocked %v", state.Idle, state.Blocked)
			}
		})
	}
}

// A confirmed blocked power-down leaves a note for the next start naming each
// wait and how to resume it, or saying the program reported blocked
// (ADR 26-12-02-054 §4).
func TestConfirmingBlockedLeavesANoteForTheNextStart(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	c.Set(epoch.Add(time.Hour))
	p.waits = &approvalwait.Tracker{}
	p.waits.Pending(approvalwait.KindTrust, "tr_1", c.Now())
	p.waits.Pending(approvalwait.KindRequest, "sr_1", c.Now())
	if _, err := p.Confirm(context.Background(), ReasonBlocked); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(p.wakeDir, WakeNextDir, BlockedNote)
	data, err := os.ReadFile(note)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"discobox-access wait request sr_1", "discobox-access wait trust tr_1"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("note %q lacks %q", data, want)
		}
	}
	// It is a note, not a wake: a boot hands it over.
	if requests := ReadRequests(p.wakeDir); len(requests) != 0 {
		t.Fatalf("wakes = %+v, want none", requests)
	}
	paths, err := p.TakeDueWakes()
	if err != nil || len(paths) != 1 || filepath.Base(paths[0]) != BlockedNote {
		t.Fatalf("handed over %v, %v; want the note", paths, err)
	}

	p.waits = nil
	p.primaryStatus = func(context.Context) (*programstatus.Status, error) {
		return &programstatus.Status{State: programstatus.Blocked}, nil
	}
	if _, err := p.Confirm(context.Background(), ReasonBlocked); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(note); err != nil || !strings.Contains(string(data), "reported blocked") {
		t.Fatalf("note = %q, %v; want the program's report named", data, err)
	}
}

// A link planted in the run user's wake directory does not lead the note
// outside it.
func TestTheBlockedNoteDoesNotFollowALinkOutOfTheWakeDirectory(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	c.Set(epoch.Add(time.Hour))
	p.primaryStatus = func(context.Context) (*programstatus.Status, error) {
		return &programstatus.Status{State: programstatus.Blocked}, nil
	}
	outside := t.TempDir()
	if err := os.MkdirAll(p.wakeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(p.wakeDir, WakeNextDir)); err != nil {
		t.Fatal(err)
	}
	// The power-down is still confirmed: the note is best effort.
	if _, err := p.Confirm(context.Background(), ReasonBlocked); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, BlockedNote)); !os.IsNotExist(err) {
		t.Fatalf("note written through the link: %v", err)
	}
}

// A box that never set a wake has no wake directory: the note makes it, and
// gives it and everything it makes there to the run user, so discobox-power,
// run as that user, can still write a wake or a note in it. Nothing staged is
// left behind.
func TestTheBlockedNoteMakesTheWakeDirectoryTheRunUsers(t *testing.T) {
	c := &clock{now: epoch}
	p := newPolicy(t, c, nil)
	c.Set(epoch.Add(time.Hour))
	p.primaryStatus = func(context.Context) (*programstatus.Status, error) {
		return &programstatus.Status{State: programstatus.Blocked}, nil
	}
	p.wakeDir = filepath.Join(t.TempDir(), "home", ".discobox", "wake")
	// Ownership is POSIX-only (the agent runs in a Linux or macOS guest):
	// Windows has no uid to hand them to, so there only the making is checked.
	if runtime.GOOS != "windows" {
		p.wakeOwner = &Owner{UID: os.Getuid(), GID: os.Getgid()}
	}
	if _, err := p.Confirm(context.Background(), ReasonBlocked); err != nil {
		t.Fatal(err)
	}
	// Owned by the test's own user here; a root agent hands them over by the
	// same Lchown.
	for _, dir := range []string{filepath.Dir(p.wakeDir), p.wakeDir, filepath.Join(p.wakeDir, WakeNextDir)} {
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Fatalf("%s: %v", dir, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(p.wakeDir, WakeNextDir))
	if err != nil || len(entries) != 1 || entries[0].Name() != BlockedNote {
		t.Fatalf("next-start notes = %v, %v; want the note alone", entries, err)
	}
}
