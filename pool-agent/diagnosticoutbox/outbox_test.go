package diagnosticoutbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
)

func testOutbox(t *testing.T) *Outbox {
	t.Helper()
	root := t.TempDir()
	return New(filepath.Join(root, "diagnostics"), filepath.Join(root, "locks", "diagnostics"))
}

// at is the n-th second of the test's clock, for IDs in a known order.
func at(n int) time.Time { return time.UnixMilli(1_790_000_000_000 + int64(n)*1000) }

func document(n int, sandboxID string, first bool) sandboxdiagnostic.Document {
	return sandboxdiagnostic.Document{ID: sandboxdiagnostic.NewID(at(n)), SandboxID: sandboxID, At: at(n), First: first}
}

func pending(t *testing.T, o *Outbox, sandboxID string) []string {
	t.Helper()
	documents, err := o.Pending(sandboxID)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, document := range documents {
		ids = append(ids, document.ID)
	}
	return ids
}

// An entry still being written is not sent, its whole version is what is sent
// once it is finished, and it leaves the outbox once it is taken.
func TestAnEntryIsSentOnceItIsWhole(t *testing.T) {
	ctx, o := context.Background(), testOutbox(t)
	doc := document(1, "sbx_1", true)
	entry, err := o.Begin(doc)
	if err != nil {
		t.Fatal(err)
	}
	var sent []sandboxdiagnostic.Document
	send := func(_ context.Context, document sandboxdiagnostic.Document) error {
		sent = append(sent, document)
		return nil
	}
	retries := map[string]retry{}
	if wait := o.sendDue(ctx, slog.Default(), send, retries); len(sent) != 0 || wait > firstRetry {
		t.Fatalf("sent %d of an entry still being written, next look in %s", len(sent), wait)
	}
	doc.Operation.Message = "whole"
	if err := entry.Finish(doc); err != nil {
		t.Fatal(err)
	}
	o.sendDue(ctx, slog.Default(), send, retries)
	if len(sent) != 1 || sent[0].ID != doc.ID || sent[0].Operation.Message != "whole" || !sent[0].First {
		t.Fatalf("sent %+v", sent)
	}
	if left, err := os.ReadDir(o.dir); err != nil || len(left) != 0 {
		t.Fatalf("left in the outbox: %v, %v", left, err)
	}
}

// A writer that exits lets go of its mark, and the version it began with is
// sent.
func TestAnEntryItsWriterLeftIsSentAsItBegan(t *testing.T) {
	o := testOutbox(t)
	doc := document(1, "sbx_1", true)
	entry, err := o.Begin(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := entry.mark.Release(); err != nil {
		t.Fatal(err)
	}
	var sent []string
	o.sendDue(context.Background(), slog.Default(), func(_ context.Context, document sandboxdiagnostic.Document) error {
		sent = append(sent, document.ID)
		return nil
	}, map[string]retry{})
	if !slices.Equal(sent, []string{doc.ID}) {
		t.Fatalf("sent %v", sent)
	}
	if left, err := os.ReadDir(o.dir); err != nil || len(left) != 0 {
		t.Fatalf("left in the outbox: %v, %v", left, err)
	}
}

// A failed post is sent again, later each time; a refusal the control plane
// will never take back, and a post failing for keptFor, drop the entry.
func TestAnEntryNotTakenIsSentAgainUntilItIsRefusedOrOld(t *testing.T) {
	ctx, o := context.Background(), testOutbox(t)
	doc := document(1, "sbx_1", true)
	begin := func() {
		t.Helper()
		entry, err := o.Begin(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := entry.Finish(doc); err != nil {
			t.Fatal(err)
		}
	}
	posts, answer := 0, errors.New("connection refused")
	send := func(context.Context, sandboxdiagnostic.Document) error { posts++; return answer }
	retries := map[string]retry{}
	begin()
	want := firstRetry
	for range 8 {
		o.sendDue(ctx, slog.Default(), send, retries)
		again := retries[doc.ID]
		if again.after != want {
			t.Fatalf("sent again after %s, want %s", again.after, want)
		}
		want = min(want*2, lastRetry)
		posted := posts
		o.sendDue(ctx, slog.Default(), send, retries)
		if posts != posted {
			t.Fatal("sent again before it was due")
		}
		again.at = time.Time{}
		retries[doc.ID] = again
	}
	// Refused for good.
	answer = fmt.Errorf("post: %w", &RefusedError{Type: sandboxdiagnostic.ErrorTypeInvalid})
	o.sendDue(ctx, slog.Default(), send, retries)
	if ids := pending(t, o, "sbx_1"); len(ids) != 0 || len(retries) != 0 {
		t.Fatalf("a refused entry is still kept: %v, %v", ids, retries)
	}
	// Too old.
	answer = errors.New("connection refused")
	begin()
	files, err := o.files()
	if err != nil || len(files) != 1 {
		t.Fatalf("files = %v, %v", files, err)
	}
	old := time.Now().Add(-keptFor - time.Minute)
	if err := os.Chtimes(files[0].path, old, old); err != nil {
		t.Fatal(err)
	}
	o.sendDue(ctx, slog.Default(), send, retries)
	if ids := pending(t, o, "sbx_1"); len(ids) != 0 {
		t.Fatalf("an entry that failed for a day is still kept: %v", ids)
	}
}

// One agent of a handover sends: the other waits for the outbox's lock.
func TestOneAgentSendsAtATime(t *testing.T) {
	o := testOutbox(t)
	other := New(o.dir, o.lock)
	ctx, cancel := context.WithCancel(context.Background())
	sending := make(chan string, 4)
	run := func(ctx context.Context, name string, o *Outbox) chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			o.Send(ctx, slog.Default(), func(context.Context, sandboxdiagnostic.Document) error {
				sending <- name
				return nil
			})
		}()
		return done
	}
	put := func(o *Outbox, n int) {
		t.Helper()
		doc := document(n, "sbx_1", false)
		entry, err := o.Begin(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := entry.Finish(doc); err != nil {
			t.Fatal(err)
		}
	}
	sent := func(want string) {
		t.Helper()
		select {
		case got := <-sending:
			if got != want {
				t.Fatalf("%s sent it, want %s", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never sent it", want)
		}
	}
	first := run(ctx, "first", o)
	put(o, 1)
	sent("first")
	otherCtx, stop := context.WithCancel(context.Background())
	second := run(otherCtx, "second", other)
	put(o, 2)
	sent("first")
	cancel()
	<-first
	put(other, 3)
	sent("second")
	stop()
	<-second
}

// The outbox keeps a sandbox's newest entries and the newest that began a run
// of failures, and under its byte cap drops the oldest that began none first.
func TestTheOutboxKeepsTheNewestAndTheNewestFirst(t *testing.T) {
	entry := func(id, sandboxID string, first bool, size int64) file {
		return file{id: id, sandboxID: sandboxID, first: first, size: size}
	}
	for _, test := range []struct {
		name  string
		files []file
		want  string
	}{
		{"per sandbox", []file{
			entry("1", "a", true, 1), entry("2", "a", true, 1), entry("3", "a", false, 1), entry("4", "a", false, 1),
			entry("5", "a", false, 1), entry("6", "a", false, 1), entry("7", "b", false, 1),
		}, "3 1"},
		{"a first among the newest", []file{
			entry("1", "a", true, 1), entry("2", "a", false, 1), entry("3", "a", true, 1), entry("4", "a", false, 1),
		}, "1"},
		{"over the byte cap", []file{
			entry("1", "a", true, maxBytes/2), entry("2", "b", false, maxBytes/2), entry("3", "c", false, maxBytes/2),
		}, "2"},
		{"firsts alone over the byte cap", []file{
			entry("1", "a", true, maxBytes/2), entry("2", "b", true, maxBytes/2), entry("3", "c", true, 1),
		}, "1"},
	} {
		var ids []string
		for _, file := range dropped(test.files) {
			ids = append(ids, file.id)
		}
		if got := strings.Join(ids, " "); got != test.want {
			t.Errorf("%s: dropped %q, want %q", test.name, got, test.want)
		}
	}
}

// A document that names no file of the outbox is refused, and a file that is
// no entry is left alone.
func TestOnlyAnEntrysNameIsTaken(t *testing.T) {
	o := testOutbox(t)
	for _, doc := range []sandboxdiagnostic.Document{
		{ID: "../escape", SandboxID: "sbx_1"},
		{ID: sandboxdiagnostic.NewID(at(1))},
		{ID: sandboxdiagnostic.NewID(at(1)), SandboxID: "../sbx"},
	} {
		if _, err := o.Begin(doc); err == nil {
			t.Errorf("Begin took %q of %q", doc.ID, doc.SandboxID)
		}
	}
	if err := os.MkdirAll(o.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(o.dir, "notes.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if sandboxes, err := o.Sandboxes(); err != nil || len(sandboxes) != 0 {
		t.Fatalf("sandboxes = %v, %v", sandboxes, err)
	}
}
