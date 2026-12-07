package callbudget

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestBudgetTakesAMarginOff(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"2000":   1800 * time.Millisecond, // a tenth off a short budget
		"300000": 295 * time.Second,       // at most five seconds off a long one
	} {
		got, ok := Budget(value)
		if !ok || got != want {
			t.Fatalf("Budget(%q) = %v, %v; want %v", value, got, ok, want)
		}
	}
	for _, value := range []string{"", "0", "-5", "soon", "1.5"} {
		if _, ok := Budget(value); ok {
			t.Fatalf("Budget(%q) named a budget, want none", value)
		}
	}
}

// Only a call the server marked carries its budget: a create's own waits, or
// a caller's deadline, are not the agent's to follow.
func TestSetSendsTheTimeLeftOnlyOnAMarkedCall(t *testing.T) {
	deadline, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"marked, with a deadline":    {Tell(deadline), true},
		"marked, with no deadline":   {Tell(context.Background()), false},
		"a deadline, but not marked": {deadline, false},
	} {
		req := httptest.NewRequestWithContext(tc.ctx, http.MethodPatch, "/x", nil)
		req.Header.Set(Header, "1") // never passed on from elsewhere
		Set(req)
		value := req.Header.Get(Header)
		if !tc.want {
			if value != "" {
				t.Fatalf("%s: header = %q, want none", name, value)
			}
			continue
		}
		ms, err := strconv.ParseInt(value, 10, 64)
		if err != nil || ms <= 50_000 || ms > 60_000 {
			t.Fatalf("%s: header = %q, want the time left on a minute", name, value)
		}
	}
}

// The agent ends a handler at its budget, with ErrSpent as the cause, whether
// or not the client went away.
func TestMiddlewareEndsTheHandlerAtItsBudget(t *testing.T) {
	ended := make(chan error, 1)
	handler := Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
		ended <- context.Cause(r.Context())
	}))
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPatch, "/x", nil)
	req.Header.Set(Header, "1000")
	start := time.Now()
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if cause := <-ended; !errors.Is(cause, ErrSpent) {
		t.Fatalf("handler ended with %v, want ErrSpent", cause)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("handler ended after %v, want its 900ms budget", elapsed)
	}

	served := false
	Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, served = r.Context().Deadline()
		served = !served
	})).ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/x", nil))
	if !served {
		t.Fatal("a request with no budget was given a deadline")
	}
}
