package reconcile

import (
	"context"
	"testing"
	"time"
)

// A timer armed from a time read back in UTC, as RequeueAt(*sb.WakeAt) is, is
// claimed once it is due, on a server whose local zone is not UTC. SQLite
// compares stored times as text, so a UTC not_before compared with a local
// now is due only once the local wall clock reaches the UTC one.
func TestClaimDueUTCTimerOnNonUTCServer(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("UTC-7", -7*60*60)
	t.Cleanup(func() { time.Local = local })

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
