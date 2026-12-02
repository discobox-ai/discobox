package attention

import (
	"reflect"
	"testing"
	"time"
)

func TestObserveAnnouncesOnlyWhatWasNotThereLastTime(t *testing.T) {
	var seen Seen
	box := Box{Server: "local", ID: "sbx_1"}

	if got := seen.Observe(box, Approval, []string{"req_1"}); !reflect.DeepEqual(got, []string{"req_1"}) {
		t.Fatalf("first request = %v, want it new", got)
	}
	if got := seen.Observe(box, Approval, []string{"req_1"}); got != nil {
		t.Fatalf("same request again = %v, want nothing new", got)
	}
	// One answered and another filed: the count is the same, and the new one
	// is still new.
	if got := seen.Observe(box, Approval, []string{"req_2"}); !reflect.DeepEqual(got, []string{"req_2"}) {
		t.Fatalf("replaced request = %v, want req_2", got)
	}
	// Kinds are remembered apart.
	if got := seen.Observe(box, Refusal, []string{"req_2"}); !reflect.DeepEqual(got, []string{"req_2"}) {
		t.Fatalf("refusal named like a request = %v, want it new", got)
	}
	// Servers are remembered apart: IDs are unique only within one.
	if got := seen.Observe(Box{Server: "other", ID: "sbx_1"}, Approval, []string{"req_2"}); !reflect.DeepEqual(got, []string{"req_2"}) {
		t.Fatalf("same ID on another server = %v, want it new", got)
	}
}

// A read that comes back without a box's occurrences (its server did not
// answer) does not make them new when the next read has them again; a
// refusal recorded again, with a new first-seen, is new.
func TestAnOccurrenceMissingFromOneReadIsNotNewAgain(t *testing.T) {
	var seen Seen
	box := Box{ID: "sbx_1"}
	name := RefusalName("sec_1", "api.github.com", time.Unix(100, 0))
	seen.Observe(box, Refusal, []string{name})
	seen.Observe(box, Refusal, nil)
	if got := seen.Observe(box, Refusal, []string{name}); got != nil {
		t.Fatalf("refusal back after an empty read = %v, want nothing new", got)
	}
	again := RefusalName("sec_1", "api.github.com", time.Unix(200, 0))
	if got := seen.Observe(box, Refusal, []string{again}); !reflect.DeepEqual(got, []string{again}) {
		t.Fatalf("refusal recorded again = %v, want it new", got)
	}
	seen.Forget(box)
	if got := seen.Observe(box, Refusal, []string{name}); !reflect.DeepEqual(got, []string{name}) {
		t.Fatalf("after Forget = %v, want it new", got)
	}
}

func TestRefusalNameIsTheSameInstantInAnyZone(t *testing.T) {
	at := time.Date(2026, 12, 2, 10, 0, 0, 5, time.UTC)
	if RefusalName("s", "h", at) != RefusalName("s", "h", at.In(time.FixedZone("x", 3600))) {
		t.Fatal("refusal name depends on the time zone")
	}
}
