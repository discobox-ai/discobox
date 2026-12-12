package irohd

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// enrollments is a peer store whose enrollments change under a running gate,
// as the API's revocations do.
type enrollments struct {
	mu       sync.Mutex
	enrolled map[endpoint.IrohID]bool
	err      error
}

func (e *enrollments) EnrolledPeer(_ context.Context, peer endpoint.IrohID) (model.Peer, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.enrolled[peer] {
		return model.Peer{}, false, e.err
	}
	return model.Peer{ID: peer.Key(), Role: model.PeerRoleAdmin}, true, e.err
}

func (e *enrollments) set(peer endpoint.IrohID, enrolled bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.enrolled[peer] = enrolled
	e.err = err
}

func ended(ctx context.Context, within time.Duration) bool {
	select {
	case <-ctx.Done():
		return true
	case <-time.After(within):
		return false
	}
}

// Revoking a peer and asking for a re-check ends every request that peer
// holds open, with the refusal as the cause, and nothing another peer holds.
func TestAdmissionEndsWhatARevokedPeerHoldsOpen(t *testing.T) {
	revoked, kept := testEndpointID(t, 0x11), testEndpointID(t, 0x22)
	store := &enrollments{enrolled: map[endpoint.IrohID]bool{revoked: true, kept: true}}
	admission := NewAdmission(t.TempDir())
	admission.SetStore(store)

	first, releaseFirst := admission.Hold(context.Background(), revoked)
	defer releaseFirst()
	second, releaseSecond := admission.Hold(context.Background(), revoked)
	defer releaseSecond()
	other, releaseOther := admission.Hold(context.Background(), kept)
	defer releaseOther()

	// A re-check while the peer is still enrolled ends nothing.
	admission.Recheck()
	if ended(first, 200*time.Millisecond) {
		t.Fatalf("an enrolled peer's request ended: %v", context.Cause(first))
	}

	store.set(revoked, false, nil)
	admission.Recheck()
	for _, ctx := range []context.Context{first, second} {
		if !ended(ctx, 5*time.Second) {
			t.Fatal("a revoked peer's open request is still running")
		}
		if cause := context.Cause(ctx); !errors.Is(cause, errNotAuthorized) {
			t.Fatalf("cause = %v, want the refusal", cause)
		}
	}
	if other.Err() != nil {
		t.Fatalf("another peer's request ended: %v", context.Cause(other))
	}
}

// A re-check that cannot tell — the database is not answering, or startup has
// not installed it — ends nothing: the peer's next request is refused all the
// same, and a blip is not a revocation.
func TestAdmissionKeepsWhatAPeerHoldsWhenItCannotTell(t *testing.T) {
	peer := testEndpointID(t, 0x33)

	notStarted := NewAdmission(t.TempDir())
	ctx, release := notStarted.Hold(context.Background(), peer)
	defer release()
	notStarted.recheckPeer(peer)
	if ctx.Err() != nil {
		t.Fatalf("a request ended before the store arrived: %v", context.Cause(ctx))
	}

	store := &enrollments{enrolled: map[endpoint.IrohID]bool{}, err: errors.New("database is down")}
	admission := NewAdmission(t.TempDir())
	admission.SetStore(store)
	ctx, release = admission.Hold(context.Background(), peer)
	defer release()
	admission.recheckPeer(peer)
	if ctx.Err() != nil {
		t.Fatalf("a request ended on an unreadable store: %v", context.Cause(ctx))
	}
}

// A line removed from authorized_ids never passes through the API, so
// nothing asks for a re-check; the next one ends what the peer holds open.
func TestAdmissionEndsWhatAPeerHoldsOnceItLeavesAuthorizedIDs(t *testing.T) {
	dataDir := t.TempDir()
	peer := testEndpointID(t, 0x44)
	writeAuthorizedIDs(t, dataDir, peer.String()+" laptop\n")
	admission := NewAdmission(dataDir)
	admission.SetStore(&enrollments{enrolled: map[endpoint.IrohID]bool{}})

	ctx, release := admission.Hold(context.Background(), peer)
	defer release()
	admission.recheckPeer(peer)
	if ctx.Err() != nil {
		t.Fatalf("a peer in authorized_ids had its request ended: %v", context.Cause(ctx))
	}

	writeAuthorizedIDs(t, dataDir, "")
	admission.recheckPeer(peer)
	if ctx.Err() == nil {
		t.Fatal("a peer removed from authorized_ids still holds its request open")
	}
}

// The re-checking goroutine runs only while something is held: once every
// request is released it stops, and the next Hold starts it again.
func TestAdmissionStopsRecheckingOnceNothingIsHeld(t *testing.T) {
	peer := testEndpointID(t, 0x55)
	admission := NewAdmission(t.TempDir())
	admission.SetStore(&enrollments{enrolled: map[endpoint.IrohID]bool{peer: true}})

	_, release := admission.Hold(context.Background(), peer)
	release()
	admission.Recheck()
	deadline := time.Now().Add(5 * time.Second)
	for {
		admission.mu.Lock()
		enforcing := admission.enforcing
		admission.mu.Unlock()
		if !enforcing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the re-check goroutine still runs with nothing held")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ctx, release := admission.Hold(context.Background(), peer)
	defer release()
	admission.mu.Lock()
	enforcing := admission.enforcing
	admission.mu.Unlock()
	if !enforcing || ctx.Err() != nil {
		t.Fatalf("a new hold: enforcing %v, err %v; want re-checking again", enforcing, ctx.Err())
	}
}
