package edgeauth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestCarryAndRestore(t *testing.T) {
	sent := http.Header{}
	sent.Set("Authorization", "Bearer t")
	Carry(sent)
	if got := sent.Get(Header); got != "Bearer t" {
		t.Fatalf("Carry put %q in %s", got, Header)
	}

	// The edge stripped Authorization: the copy is taken back.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set(Header, "Bearer t")
	Restore(r)
	if got := r.Header.Get("Authorization"); got != "Bearer t" || r.Header.Get(Header) != "" {
		t.Fatalf("after a stripping edge: Authorization %q, %s %q", got, Header, r.Header.Get(Header))
	}

	// Authorization arrived: it wins, and the copy still goes.
	r = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.Header.Set("Authorization", "Bearer real")
	r.Header.Set(Header, "Bearer other")
	Restore(r)
	if got := r.Header.Get("Authorization"); got != "Bearer real" || r.Header.Get(Header) != "" {
		t.Fatalf("with Authorization: %q, %s %q", got, Header, r.Header.Get(Header))
	}

	// Nothing to carry: nothing is set.
	empty := http.Header{}
	Carry(empty)
	if empty.Get(Header) != "" {
		t.Fatal("Carry set a header with no Authorization to copy")
	}
}
