package programstatus

import (
	"testing"
	"time"
)

// What a job in another process group said it was doing stops counting once
// it has left the foreground; its results, and reports from an unknown
// group, stay.
func TestEffectiveInDropsLiveRecordsOfGroupsNotInFront(t *testing.T) {
	var set Set
	now := time.Now()
	set.Apply(Report{Record: Record{ID: "job", State: Working}}, now, 20)
	set.Apply(Report{Record: Record{ID: "result", State: Done}}, now, 20)
	set.Apply(Report{Record: Record{ID: "shell", State: Idle}}, now, 0)
	if got, ok := set.EffectiveIn(0); !ok || got.State != Working {
		t.Fatalf("foreground unknown: %+v, %v", got, ok)
	}
	if got, ok := set.EffectiveIn(20); !ok || got.State != Working {
		t.Fatalf("job in front: %+v, %v", got, ok)
	}
	if got, ok := set.EffectiveIn(10); !ok || got.State != Done || set.Len() != 2 {
		t.Fatalf("job gone from the foreground: %+v, %v, %d records", got, ok, set.Len())
	}
}
