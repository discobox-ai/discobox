package sandboxdiagnostic

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestIDsSortByTimeAndAreValid(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 21, 1, 2, 3, 0, time.UTC)
	first, second := NewID(at), NewID(at.Add(time.Millisecond))
	if !ValidID(first) || !ValidID(second) {
		t.Fatalf("NewID made invalid IDs %q, %q", first, second)
	}
	if first >= second {
		t.Fatalf("%q does not sort before %q, made a millisecond later", first, second)
	}
	if first == NewID(at) {
		t.Fatal("two IDs of one moment are the same")
	}
	// The ULID specification's own example of a timestamp.
	if got := NewID(time.UnixMilli(1469918176385))[:10]; got != "01ARYZ6S41" {
		t.Fatalf("time part = %q, want 01ARYZ6S41", got)
	}
	for _, bad := range []string{"", "../../etc/passwd", strings.ToLower(first), "8" + first[1:], first + "0", first[:25] + "U", first[:25] + "/"} {
		if ValidID(bad) {
			t.Errorf("ValidID(%q) = true", bad)
		}
	}
}

// Every byte a box can write is bounded as it is serialized, where a control
// byte takes six.
func TestBoundHoldsWhateverTheTextIs(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"control":  strings.Repeat("\x01", 100_000),
		"quotes":   strings.Repeat(`"\`, 100_000),
		"html":     strings.Repeat("<&>\u2028", 50_000),
		"invalid":  strings.Repeat("\xff", 100_000),
		"wide":     strings.Repeat("\U0001F980", 50_000),
		"lines":    strings.Repeat("Dec 21 box systemd[1]: something failed\n", 5_000),
		"one line": strings.Repeat("a", 200_000),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			steps := make([]Step, 400)
			for i := range steps {
				steps[i] = Step{Name: "step", Signals: []Signal{{Name: "bytes", Value: text}}}
			}
			calls := make([]AbandonedCall, 300)
			for i := range calls {
				calls[i] = AbandonedCall{Operation: "stop"}
			}
			document := Document{
				ID: NewID(time.Now()), SandboxID: "sbx", At: time.Now(),
				Operation: Operation{ID: "op", Kind: "start", Message: text, Step: text, Outcome: OutcomeFailed, Status: Status{Error: text}},
				Steps:     &Steps{Steps: steps},
				Pool:      &Pool{StartedReason: text, Pins: strings.SplitAfter(text[:4000], "\n"), AbandonedCalls: calls, Status: Status{Error: text}},
				Provider:  &Provider{ID: text, LogTail: text, Failure: text, ExitReason: text, Status: Status{Error: text}},
				Guest:     &Guest{SystemState: text, Jobs: text, FailedUnits: text, Journal: text, Status: Status{Error: text}},
			}
			document.Bound()
			for section, got := range map[string][2]int{
				"operation": {size(document.Operation), OperationBytes},
				"steps":     {size(document.Steps), StepsBytes},
				"pool":      {size(document.Pool), PoolBytes},
				"provider":  {size(document.Provider), ProviderBytes},
				"guest":     {size(document.Guest), GuestBytes},
			} {
				if got[0] > got[1] {
					t.Errorf("%s is %d bytes, over its %d", section, got[0], got[1])
				}
			}
			if got := size(document); got > MaxDocumentBytes {
				t.Errorf("the document is %d bytes, over %d", got, MaxDocumentBytes)
			}
			if !document.Operation.Truncated || !document.Guest.Truncated || !document.Provider.Truncated || !document.Steps.Truncated || !document.Pool.Truncated {
				t.Errorf("a trimmed section does not say so: %+v", document.Operation.Status)
			}
			if document.Guest.Journal == "" {
				t.Error("the journal was dropped whole")
			}
			if _, err := json.Marshal(document); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestBoundKeepsTheEndAndWholeJournalLines(t *testing.T) {
	t.Parallel()
	var journal strings.Builder
	for i := range 3000 {
		journal.WriteString("line " + strings.Repeat("x", 20) + " " + time.Unix(int64(i), 0).UTC().Format(time.TimeOnly) + "\n")
	}
	guest := Guest{SystemState: "degraded", Journal: journal.String()}
	guest.bound()
	if !guest.Truncated || !strings.HasPrefix(guest.Journal, "line ") || !strings.HasSuffix(journal.String(), guest.Journal) {
		t.Fatalf("journal starts %.40q, truncated %v; want whole lines from the end", guest.Journal, guest.Truncated)
	}
	if got := size(guest); got < GuestBytes-200 {
		t.Fatalf("the journal was cut to %d bytes of %d", got, GuestBytes)
	}
	small := Guest{SystemState: "running", Journal: "all of it\n"}
	small.bound()
	if small.Truncated || small.Journal != "all of it\n" {
		t.Fatalf("a small section was changed: %+v", small)
	}
}
