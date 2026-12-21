package reconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/server/internal/metrictest"
)

const failuresMetric = "discobox.reconcile.failures"

type reconcilerFunc func(ctx context.Context, id string) (Result, error)

func (f reconcilerFunc) Reconcile(ctx context.Context, id string) (Result, error) { return f(ctx, id) }

// Every failed attempt is counted, a settled failure among them, and a
// requeue or a success is not.
func TestFailuresAreCountedByAttempt(t *testing.T) {
	metrics := metrictest.Install(t)
	e, db := testEngine(t)
	errKnown := errors.New("known to the type")
	var runs atomic.Int32
	reconciler := reconcilerFunc(func(context.Context, string) (Result, error) {
		switch runs.Add(1) {
		case 1:
			return Result{}, errors.New("resource sbx_1 failed")
		case 2:
			panic("boom")
		case 3:
			return Result{}, fmt.Errorf("call: %w", context.DeadlineExceeded)
		case 4:
			return RequeueAfter(time.Millisecond), nil
		case 5:
			// The type's name for it wins over the timeout it wraps.
			return Result{}, errors.Join(errKnown, context.DeadlineExceeded)
		default:
			return Result{Failure: errKnown}, nil
		}
	})
	if err := e.Register("thing", reconciler, WithErrorType(func(err error) string {
		if errors.Is(err, errKnown) {
			return "known"
		}
		return ""
	})); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	if err := e.MarkDirty(context.Background(), "thing", "sbx_1"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the row to settle", func() bool { return runs.Load() == 6 && rowCount(t, db) == 0 })
	want := map[string]float64{
		"error.type=other,kind=thing":   1,
		"error.type=panic,kind=thing":   1,
		"error.type=timeout,kind=thing": 1,
		"error.type=known,kind=thing":   2,
	}
	if got := metrics.Collect(t, failuresMetric); !maps.Equal(got, want) {
		t.Fatalf("failures = %v, want %v", got, want)
	}
}

// A run cut short by the engine stopping is not a failure of its resource.
func TestARunCutShortByStopIsNotCounted(t *testing.T) {
	metrics := metrictest.Install(t)
	e, _ := testEngine(t)
	running := make(chan struct{})
	if err := e.Register("thing", reconcilerFunc(func(ctx context.Context, _ string) (Result, error) {
		close(running)
		<-ctx.Done()
		return Result{}, ctx.Err()
	})); err != nil {
		t.Fatal(err)
	}
	start(t, e)
	if err := e.MarkDirty(context.Background(), "thing", "a"); err != nil {
		t.Fatal(err)
	}
	<-running
	if err := e.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Collect(t, failuresMetric); len(got) != 0 {
		t.Fatalf("failures = %v, want none", got)
	}
}

func TestErrorTypeOfAFencedRunIsTheFence(t *testing.T) {
	classify := func(error) string { return "known" }
	if got := errorType(errors.Join(errFenced, context.Canceled), classify); got != "claim_lost" {
		t.Fatalf("error type = %q, want claim_lost", got)
	}
	if got := errorType(Superseded("generation changed"), nil); got != "superseded" {
		t.Fatalf("error type = %q, want superseded", got)
	}
	if got := errorType(context.Canceled, nil); got != "canceled" {
		t.Fatalf("error type = %q, want canceled", got)
	}
}
