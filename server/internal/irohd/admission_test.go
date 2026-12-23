package irohd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/endpoint"
)

type fakePeerStore struct {
	enrolled map[endpoint.IrohID]bool
	err      error
}

func (f fakePeerStore) PeerExists(_ context.Context, peer endpoint.IrohID) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.enrolled[peer], nil
}

func testEndpointID(t *testing.T, first byte) endpoint.IrohID {
	t.Helper()
	var id endpoint.IrohID
	id[0] = first
	return id
}

// The file layer answers without asking the store, even one that cannot be
// read, which is what makes it the way back in (ADR 0095 §3, enrolled iroh
// IDs).
func TestAdmissionAdmitsFromTheFileWithoutTheStore(t *testing.T) {
	dataDir := t.TempDir()
	id := testEndpointID(t, 0xaa)
	writeAuthorizedIDs(t, dataDir, "# an operator's own machine\n"+id.String()+" laptop\n")

	admission := NewAdmission(dataDir, fakePeerStore{err: errors.New("database is gone")})
	if err := admission.Authorize(context.Background(), id); err != nil {
		t.Fatalf("a file-layer ID was refused on an unreadable store: %v", err)
	}
}

func TestAdmissionAdmitsAnEnrolledID(t *testing.T) {
	id := testEndpointID(t, 0xbb)
	admission := NewAdmission(t.TempDir(), fakePeerStore{enrolled: map[endpoint.IrohID]bool{id: true}})

	if err := admission.Authorize(context.Background(), id); err != nil {
		t.Fatalf("an enrolled ID was refused: %v", err)
	}
}

func TestAdmissionRefusesAnIDInNeitherLayer(t *testing.T) {
	id := testEndpointID(t, 0xcc)
	admission := NewAdmission(t.TempDir(), fakePeerStore{})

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
	admission := NewAdmission(t.TempDir(), fakePeerStore{err: errors.New("database is gone")})

	if err := admission.Authorize(context.Background(), testEndpointID(t, 0xdd)); err == nil {
		t.Fatal("an unreadable store admitted a peer")
	}
}
