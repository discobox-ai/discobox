package terminal

import "testing"

// The boot's handover takes the wakes boot set aside and any its pool names
// afterwards, until a launch of the primary takes them; after that, a wake the
// pool names is not carried by some later launch, and its caller keeps it for
// the next start (ADR 26-12-05-903 §3). A launch that fails gives the handover
// back, wakes and all.
func TestHandWakeJoinsTheBootsHandoverUntilALaunchTakesIt(t *testing.T) {
	s := &Service{}
	if !s.HandWake([]string{"/w/.done/a"}) {
		t.Fatal("boot's own handover refused")
	}
	if !s.HandWake([]string{"/w/.done/b"}) {
		t.Fatal("a wake named before the launch refused")
	}
	wake := s.takeWake()
	if wake != "/w/.done/a\n/w/.done/b" {
		t.Fatalf("launch carries %q", wake)
	}
	s.returnWake(wake)
	if !s.HandWake([]string{"/w/.done/c"}) {
		t.Fatal("a wake named after a failed launch refused")
	}
	if wake := s.takeWake(); wake != "/w/.done/a\n/w/.done/b\n/w/.done/c" {
		t.Fatalf("the next launch carries %q", wake)
	}
	if s.HandWake([]string{"/w/.done/d"}) {
		t.Fatal("a wake named after the launch took the handover was accepted")
	}
	if wake := s.takeWake(); wake != "" {
		t.Fatalf("a later launch carries %q, want nothing", wake)
	}
}
