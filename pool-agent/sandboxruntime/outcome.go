package sandboxruntime

import (
	"context"
	"errors"
	"net"

	"github.com/discobox-ai/vm/pkg/machine"
	"github.com/moby/moby/client"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrStalled marks a power operation whose outcome the pool does not know
// (ADR 26-12-12-853 §1): a step whose bound ran out, a provider or guest
// that did not answer, a stop its driver could not confirm. The box may come
// up, or go down, after all, so it is not a failure: the server records it
// apart from one and asks again. Only PowerOutcome marks an error with it.
var ErrStalled = errors.New("the pool lost sight of the operation, and does not know how it ended")

// errOutcomeUnknown marks an error, where it is made, as one whose outcome is
// not known though no sentinel says so: a stop whose driver failed and whose
// machine or container is not then read stopped. PowerOutcome reads it.
var errOutcomeUnknown = errors.New("outcome unknown")

// outcomeUnknown marks err with errOutcomeUnknown, leaving its text as it is.
func outcomeUnknown(err error) error {
	if err == nil {
		return nil
	}
	return &unknownOutcomeError{err: err}
}

type unknownOutcomeError struct{ err error }

func (e *unknownOutcomeError) Error() string   { return e.err.Error() }
func (e *unknownOutcomeError) Unwrap() []error { return []error{e.err, errOutcomeUnknown} }

// stalledError is a power operation's error that PowerOutcome found stalled.
// Its text is the error's own: it says where the operation was lost.
type stalledError struct{ err error }

func (e *stalledError) Error() string   { return e.err.Error() }
func (e *stalledError) Unwrap() []error { return []error{e.err, ErrStalled} }

// PowerOutcome classifies the error a power operation (a create, start,
// restart, ensure-running, stop, archive or delete) ended with as failed or
// stalled (ADR 26-12-12-853 §1). It returns a definite "no" as it is, and an
// error whose outcome is not known marked ErrStalled. An error nothing here
// recognizes stays failed, as before: a new error shape is classified on
// purpose, not by default.
//
// A refusal, a known exit and the sandbox agent's own wait are definite
// whatever else they carry, so they are read first. A driver's errors are
// read by DriverUnanswered, the one reading the server's discovm provider
// calls too, with ErrUnreachable added for a guest operation and ErrExists,
// which the next create answers by removing the machine (ADR 26-12-09-772
// §2).
func PowerOutcome(err error) error {
	if err == nil || errors.Is(err, ErrStalled) || definiteOutcome(err) || !unknownOutcome(err) {
		return err
	}
	return &stalledError{err: err}
}

// definiteOutcome is an error that answers the operation: what the box is,
// or a step that ran to its end and said no.
func definiteOutcome(err error) bool {
	for _, refusal := range []error{
		ErrNotFound, ErrNoContainer, ErrArchived, ErrAlreadyExists, ErrImageUnavailable,
		ErrHarnessChangeRefused, ErrStartNotAuthorized, ErrSnapshotPending, ErrPowerDownRefused,
		ErrNotRunning, ErrUnsupported, ErrRuntimeConfigRefused, ErrRuntimeConfigUnsupported,
		errAgentNeverUp, machine.ErrUnsupported,
	} {
		if errors.Is(err, refusal) {
			return true
		}
	}
	var lost *guestInitLostError
	return errors.As(err, &lost)
}

// unknownOutcome is an error that says the pool stopped seeing the operation:
// a step its window cut, a provider or guest that did not answer, or a site
// that marked it (errOutcomeUnknown). A Docker pool's provider is its Docker
// daemon, and the moby client answers one it cannot reach with an error of
// its own (client.IsErrConnectionFailed) in place of the transport's, so it
// is read apart from DriverUnanswered.
func unknownOutcome(err error) bool {
	var cut *placeStepCut
	if errors.As(err, &cut) || errors.Is(err, errOutcomeUnknown) || client.IsErrConnectionFailed(err) {
		return true
	}
	if errors.Is(err, machine.ErrUnreachable) || errors.Is(err, machine.ErrExists) {
		return true
	}
	return DriverUnanswered(err)
}

// DriverUnanswered reports whether err is a disco-vm driver's service not
// answering, rather than answering with a refusal: machine.ErrUnavailable,
// which a driver over HTTP gives for a 502, 503 or 504 (archil's REST API),
// a deadline, and the transports the linked remote drivers use, a network
// connection (archil's HTTP client fails as one; context.DeadlineExceeded is
// a net.Error too) and gRPC (boxd's API). It is the one reading of a
// driver's errors, which the server's discovm provider reads a pool
// machine's through too: a remote driver on another transport is added here.
func DriverUnanswered(err error) bool {
	var netErr net.Error
	if errors.Is(err, machine.ErrUnavailable) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &netErr) {
		return true
	}
	switch status.Code(err) {
	case codes.Unavailable, codes.DeadlineExceeded:
		return true
	}
	return false
}
