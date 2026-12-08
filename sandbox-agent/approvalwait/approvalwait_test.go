package approvalwait

import (
	"slices"
	"testing"
	"time"
)

func TestAWaitIsInFlightUntilSettledOrStale(t *testing.T) {
	var tracker Tracker
	start := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	tracker.Pending(KindTrust, "tr_1", start)
	tracker.Pending(KindRequest, "sr_2", start)
	tracker.Pending(KindRequest, "sr_1", start.Add(30*time.Second))

	want := []Wait{{KindRequest, "sr_1"}, {KindRequest, "sr_2"}, {KindTrust, "tr_1"}}
	if got := tracker.InFlight(start.Add(time.Second)); !slices.Equal(got, want) {
		t.Fatalf("in flight = %+v, want %+v", got, want)
	}
	tracker.Settled(KindRequest, "sr_2")
	// A minute after the last pending answer, a wait has ended: its poller
	// would have refreshed it.
	want = []Wait{{KindRequest, "sr_1"}}
	if got := tracker.InFlight(start.Add(Freshness)); !slices.Equal(got, want) {
		t.Fatalf("in flight a minute on = %+v, want %+v", got, want)
	}
	if got := tracker.InFlight(start.Add(30*time.Second + Freshness)); len(got) != 0 {
		t.Fatalf("in flight once stale = %+v, want none", got)
	}
}

func TestANilTrackerRecordsNothing(t *testing.T) {
	var tracker *Tracker
	tracker.Pending(KindRequest, "sr_1", time.Now())
	tracker.Settled(KindRequest, "sr_1")
	if got := tracker.InFlight(time.Now()); got != nil {
		t.Fatalf("nil tracker in flight = %+v", got)
	}
}
