package irohd

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
)

type fakePeerStore struct {
	enrolled map[endpoint.IrohID]bool
	err      error
}

func (f fakePeerStore) EnrolledPeer(_ context.Context, peer endpoint.IrohID) (model.Peer, bool, error) {
	if f.err != nil {
		return model.Peer{}, false, f.err
	}
	if !f.enrolled[peer] {
		return model.Peer{}, false, nil
	}
	return model.Peer{ID: peer.Key(), User: "alice", ProjectID: "proj_1", Role: model.PeerRoleViewer}, true, nil
}

func testEndpointID(t *testing.T, first byte) endpoint.IrohID {
	t.Helper()
	var id endpoint.IrohID
	id[0] = first
	return id
}

// The file layer answers before the store exists at all, which is what makes it
// the way back in (ADR 0095 §3, enrolled iroh IDs).
func TestAdmissionAdmitsFromTheFileBeforeTheStoreArrives(t *testing.T) {
	dataDir := t.TempDir()
	id := testEndpointID(t, 0xaa)
	writeAuthorizedIDs(t, dataDir, "# an operator's own machine\n"+id.String()+" laptop\n")

	admission := NewAdmission(dataDir)
	if err := admission.Authorize(context.Background(), id); err != nil {
		t.Fatalf("a file-layer ID was refused before the store arrived: %v", err)
	}
}

func TestAdmissionAdmitsAnEnrolledID(t *testing.T) {
	id := testEndpointID(t, 0xbb)
	admission := NewAdmission(t.TempDir())
	admission.SetStore(fakePeerStore{enrolled: map[endpoint.IrohID]bool{id: true}})

	if err := admission.Authorize(context.Background(), id); err != nil {
		t.Fatalf("an enrolled ID was refused: %v", err)
	}
}

// What a peer is enrolled as comes from its row; the file grants the
// operator's own access, whatever a row for the same peer says (ADR
// 26-12-09-609 §1).
func TestEnrollmentReadsTheRowAndTheFileIsTheOperators(t *testing.T) {
	dataDir := t.TempDir()
	enrolled, filed := testEndpointID(t, 0xb1), testEndpointID(t, 0xb2)
	writeAuthorizedIDs(t, dataDir, filed.String()+"\n")
	admission := NewAdmission(dataDir)
	admission.SetStore(fakePeerStore{enrolled: map[endpoint.IrohID]bool{enrolled: true, filed: true}})

	got, err := admission.Enrollment(context.Background(), enrolled)
	if err != nil {
		t.Fatalf("Enrollment(enrolled) error = %v", err)
	}
	if got.Role != model.PeerRoleViewer || got.User != "alice" || got.ProjectID != "proj_1" {
		t.Fatalf("Enrollment(enrolled) = %+v, want the row", got)
	}
	got, err = admission.Enrollment(context.Background(), filed)
	if err != nil {
		t.Fatalf("Enrollment(filed) error = %v", err)
	}
	if got.Role != model.PeerRoleAdmin || got.User != "" || got.ProjectID != "" {
		t.Fatalf("Enrollment(filed) = %+v, want an admin of the whole server", got)
	}
}

func TestAdmissionRefusesAnIDInNeitherLayer(t *testing.T) {
	id := testEndpointID(t, 0xcc)
	admission := NewAdmission(t.TempDir())
	admission.SetStore(fakePeerStore{})

	err := admission.Authorize(context.Background(), id)
	if err == nil {
		t.Fatal("an unenrolled ID was admitted")
	}
	if !strings.Contains(err.Error(), "not authorized") {
		t.Fatalf("refusal = %q, want it to name authorization", err)
	}
}

// A store that cannot be read admits nobody it has not already admitted from
// the file. Failing open here would be an unauthenticated control plane.
func TestAdmissionFailsClosedWhenTheStoreErrors(t *testing.T) {
	admission := NewAdmission(t.TempDir())
	admission.SetStore(fakePeerStore{err: errors.New("database is gone")})

	if err := admission.Authorize(context.Background(), testEndpointID(t, 0xdd)); err == nil {
		t.Fatal("an unreadable store admitted a peer")
	}
}

// The decision in ADR 0095 §4 (enrolled iroh IDs): a peer arriving before the database is open
// waits for it rather than being told it is not enrolled.
func TestAdmissionWaitsForTheStore(t *testing.T) {
	id := testEndpointID(t, 0xee)
	admission := NewAdmission(t.TempDir())

	decided := make(chan error, 1)
	go func() { decided <- admission.Authorize(context.Background(), id) }()

	select {
	case err := <-decided:
		t.Fatalf("admission answered %v before the store arrived; it must wait", err)
	case <-time.After(50 * time.Millisecond):
	}

	admission.SetStore(fakePeerStore{enrolled: map[endpoint.IrohID]bool{id: true}})

	select {
	case err := <-decided:
		if err != nil {
			t.Fatalf("a waiting enrolled peer was refused: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("installing the store did not release the waiting admission check")
	}
}

// When startup fails the listener is torn down, canceling the context. A
// waiter must be answered by that rather than dying with the process.
func TestAdmissionCancellationRefusesWaiters(t *testing.T) {
	admission := NewAdmission(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())

	decided := make(chan error, 1)
	go func() { decided <- admission.Authorize(ctx, testEndpointID(t, 0xff)) }()

	select {
	case err := <-decided:
		t.Fatalf("admission answered %v before cancellation", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()

	select {
	case err := <-decided:
		if err == nil {
			t.Fatal("a canceled admission check admitted the peer")
		}
		// The peer reads this. "Shutting down" and "not enrolled" send an
		// operator to different places (ADR 0095 §4, enrolled iroh IDs).
		if !strings.Contains(err.Error(), "shutting down") {
			t.Fatalf("refusal = %q, want it to say the server is going away", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("cancellation did not release the waiting admission check")
	}
}
