package poolhealth

import "testing"

// Only a low disk or a failed host keeps a pool from taking sandboxes: ok,
// unmeasured and impaired conditions do not, and the messages of those that do are
// joined in the order reported, a condition with none naming its status.
func TestUnhealthyAndMessages(t *testing.T) {
	conditions := []Condition{
		{Type: TypeHost, Status: StatusFailed, Message: "the pool's host cannot write its disk: read-only file system"},
		{Type: "other", Status: StatusOK},
		{Type: TypeDisk, Status: StatusLow},
		{Type: "unmeasured", Status: StatusUnknown},
		{Type: TypeGitCache, Status: StatusImpaired, Message: "the git cache fails to pack"},
	}
	unhealthy := Unhealthy(conditions)
	if len(unhealthy) != 2 || unhealthy[0].Type != TypeHost || unhealthy[1].Type != TypeDisk {
		t.Fatalf("unhealthy = %#v, want the failed host and the low disk, in order", unhealthy)
	}
	if got, want := Messages(unhealthy), "the pool's host cannot write its disk: read-only file system; disk is low"; got != want {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	if c, ok := Find(conditions, TypeDisk); !ok || c.Status != StatusLow {
		t.Fatalf("find disk = %#v, %t", c, ok)
	}
	if _, ok := Find(conditions, "missing"); ok {
		t.Fatal("found a condition that was not reported")
	}
}

// An impaired condition is wrong without holding the pool; ok and unmeasured
// ones are neither.
func TestWrong(t *testing.T) {
	for status, want := range map[string]bool{StatusOK: false, StatusUnknown: false, StatusImpaired: true, StatusLow: true, StatusFailed: true} {
		if got := Wrong(status); got != want {
			t.Errorf("Wrong(%q) = %t, want %t", status, got, want)
		}
		if got := HealthyStatus(status); got != (status != StatusLow && status != StatusFailed) {
			t.Errorf("HealthyStatus(%q) = %t", status, got)
		}
	}
}
