package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

func startIfRevision(revision string) services.StartSandboxBody {
	return services.StartSandboxBody{IfPowerRevision: serverapi.NewOptString(revision)}
}

func requireStatus(t *testing.T, err error, want int) {
	t.Helper()
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != want {
		t.Fatalf("err = %v, want a %d", err, want)
	}
}

// requireSuperseded is a conflict that a client can tell from a start's others.
func requireSuperseded(t *testing.T, err error) {
	t.Helper()
	requireStatus(t, err, http.StatusConflict)
	var refusal apperrors.StatusError
	if !errors.As(err, &refusal) || refusal.Type != apimodel.ErrorTypeStartSuperseded {
		t.Fatalf("err = %#v, want the superseded start's problem type", err)
	}
}

// A start that names the revision its caller read is taken while that is still
// the sandbox's, and is itself an instruction: it moves the revision, so the
// same value is refused the next time (ADR 26-12-22-301 §3).
func TestAStartOnTheRevisionItsCallerReadIsTakenOnce(t *testing.T) {
	svc, p := readyStartFixture(t)
	read := storedSandbox(t, svc).WakeEpoch
	body := startIfRevision(strconv.FormatInt(read, 10))
	if _, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", body); err != nil {
		t.Fatal(err)
	}
	if got := storedSandbox(t, svc).WakeEpoch; got != read+1 {
		t.Fatalf("epoch = %d, want the start to have moved it to %d", got, read+1)
	}
	_, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", body)
	requireSuperseded(t, err)
	if n := p.starts.Load(); n != 1 {
		t.Fatalf("starts = %d, want the second never sent", n)
	}
}

// A stop taken since the caller read the revision wins over its start, which
// changes nothing: not the revision, and so not a wait another start is in.
func TestAStopSinceTheRevisionWasReadWinsOverTheStart(t *testing.T) {
	svc, p := readyStartFixture(t)
	read := storedSandbox(t, svc).WakeEpoch
	if _, err := svc.StopSandbox(useContext(t), "project-1", "sb-1", services.StopSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	stopped := storedSandbox(t, svc).WakeEpoch
	_, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", startIfRevision(strconv.FormatInt(read, 10)))
	requireSuperseded(t, err)
	if n := p.starts.Load(); n != 0 {
		t.Fatalf("starts = %d, want none", n)
	}
	if got := storedSandbox(t, svc).WakeEpoch; got != stopped {
		t.Fatalf("epoch = %d, want %d: a refused start moved it", got, stopped)
	}
}

func TestAStartRefusesARevisionNoServerGave(t *testing.T) {
	svc, p := readyStartFixture(t)
	_, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", startIfRevision("yesterday"))
	requireStatus(t, err, http.StatusBadRequest)
	if n := p.starts.Load(); n != 0 {
		t.Fatalf("starts = %d, want none", n)
	}
}

// The repair of a sandbox still owed its source answers with its own revision.
// A stop taken while the rebuild ran is newer than the repair, so the start
// that follows the delivery must lose to it.
func TestAnOwedRepairAnswersWithItsOwnRevision(t *testing.T) {
	svc, p := owedFixture(t)
	gate := make(chan struct{})
	p.createGate.Store(&gate)
	// Released however the test ends: the fixture's cleanup waits for the create.
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	type answer struct {
		revision int64
		err      error
	}
	done := make(chan answer, 1)
	ctx := useContext(t)
	go func() {
		sb, err := svc.RepairSandbox(ctx, "project-1", "sb-1")
		if err != nil {
			done <- answer{err: err}
			return
		}
		done <- answer{revision: sb.WakeEpoch}
	}()
	waitFor(t, func() bool { return p.creates.Load() > 0 })
	repair := storedSandbox(t, svc).WakeEpoch
	// The pool has no container to stop during the rebuild and says so. The stop
	// was accepted before the pool was asked, so it still counts as newer.
	_, _ = svc.StopSandbox(ctx, "project-1", "sb-1", services.StopSandboxBody{})
	release()
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	if got.revision != repair {
		t.Fatalf("revision = %d, want the repair's own %d", got.revision, repair)
	}
	if now := storedSandbox(t, svc).WakeEpoch; now == repair {
		t.Fatal("the stop did not move the revision")
	}
}

// The pool asks again before it runs a start, and refuses with one error both a
// start that a newer instruction replaced and one it could not check. Only the
// first is told to the client as superseded.
func TestAStartThePoolRefusesAsStaleIsSupersededOnlyIfItWasReplaced(t *testing.T) {
	refused := fmt.Errorf("%w: authorize start", sandbox.ErrStartNotAuthorized)
	t.Run("replaced", func(t *testing.T) {
		svc, p := readyStartFixture(t)
		p.startCall = func(ctx context.Context, _ sandbox.SandboxRef) error {
			// Another server on the same database takes a stop.
			if _, err := svc.cancelSandboxWake(ctx, "project-1", "sb-1", sandboxStop, nil); err != nil {
				t.Error(err)
			}
			return refused
		}
		_, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", services.StartSandboxBody{})
		requireSuperseded(t, err)
	})
	t.Run("not checked", func(t *testing.T) {
		svc, p := readyStartFixture(t)
		p.startCall = func(context.Context, sandbox.SandboxRef) error { return refused }
		_, err := svc.StartSandbox(useContext(t), "project-1", "sb-1", services.StartSandboxBody{})
		requireStatus(t, err, http.StatusConflict)
		var refusal apperrors.StatusError
		if errors.As(err, &refusal) && refusal.Type != "" {
			t.Fatalf("type = %q, want none: nothing replaced the start", refusal.Type)
		}
	})
}
