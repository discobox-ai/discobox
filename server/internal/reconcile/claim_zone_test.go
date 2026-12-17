package reconcile

import (
	"context"
	"os"
	"testing"
	"time"
)

// TestMain runs the whole package with a local zone that is not UTC, for
// TestClaimDueUTCTimerOnNonUTCServer. It sets time.Local before any test
// runs because a test cannot: database/sql's transaction goroutines read it,
// can outlive the test that started them, and cannot be waited for.
func TestMain(m *testing.M) {
	time.Local = time.FixedZone("UTC-7", -7*60*60)
	os.Exit(m.Run())
}

// A timer armed from a time read back in UTC, as RequeueAt(*sb.WakeAt) is, is
// claimed once it is due, on a server whose local zone is not UTC. SQLite
// compares stored times as text, so a UTC not_before compared with a local
// now is due only once the local wall clock reaches the UTC one.
func TestClaimDueUTCTimerOnNonUTCServer(t *testing.T) {
	if _, offset := time.Now().Zone(); offset != -7*60*60 {
		t.Fatalf("local zone is %d seconds from UTC, want UTC-7 from TestMain", offset)
	}

	e, db := testEngine(t)
	e.ctx = context.Background()
	due := time.Now().UTC().Add(-time.Hour)
	if err := db.Create(&dirtyRow{ResourceType: "sandboxPower", ResourceID: "sbx_1", NotBefore: due}).Error; err != nil {
		t.Fatalf("insert: %v", err)
	}

	if _, ok := e.claimOne([]string{"sandboxPower"}); !ok {
		t.Fatalf("a timer due at %s (an hour ago) was not claimed with the server's zone at UTC-7", due.Format(time.RFC3339))
	}
}
