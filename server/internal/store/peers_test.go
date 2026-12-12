package store_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// Two peer IDs whose stored forms differ from the first symbol, so a prefix of
// one names only that one.
var (
	testPeerA = testPeerKey(0xaa)
	testPeerB = testPeerKey(0xbb)
)

func testPeerKey(first byte) string { return testPeer(first).Key() }

func testPeer(first byte) endpoint.IrohID {
	var key [32]byte
	key[0] = first
	id, err := endpoint.IrohIDFromPublicKey(key[:])
	if err != nil {
		panic(err)
	}
	return id
}

func enrollIrohIDs(t *testing.T, ids ...string) *store.Store {
	t.Helper()
	s := newTestStore(t)
	for _, id := range ids {
		if err := s.CreatePeer(context.Background(), &model.Peer{ID: id}); err != nil {
			t.Fatalf("CreatePeer(%s) error = %v", id, err)
		}
	}
	return s
}

// A LIKE wildcard in the lookup value must not resolve to a row.
//
// firstByID's non-generated branch builds `id LIKE value || '%'`, and a peer
// ID has no `_` separator, so it takes that branch every time. Without the
// charset check, `%` matches every row — and on a server with exactly one
// enrollment the "unambiguous prefix" rule would then revoke a credential the
// caller never named (ADR 0095 §2, enrolled iroh IDs).
func TestGetPeerRejectsLikeWildcards(t *testing.T) {
	s := enrollIrohIDs(t, testPeerA)

	for _, lookup := range []string{"%", "_", "aa%", "a_", "%%", strings.Repeat("_", 64)} {
		if _, err := s.GetPeer(context.Background(), lookup); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetPeer(%q) error = %v, want store.ErrNotFound", lookup, err)
		}
	}
	if err := s.DeletePeer(context.Background(), "%"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("DeletePeer(%q) error = %v, want store.ErrNotFound", "%", err)
	}
	if _, err := s.GetPeer(context.Background(), testPeerA); err != nil {
		t.Fatalf("the enrollment was removed by a wildcard lookup: %v", err)
	}
}

func TestGetPeerResolvesFullIDAndUniquePrefix(t *testing.T) {
	s := enrollIrohIDs(t, testPeerA, testPeerB)

	for _, lookup := range []string{testPeerA, testPeerA[:4], testPeerA[:12]} {
		got, err := s.GetPeer(context.Background(), lookup)
		if err != nil {
			t.Fatalf("GetPeer(%q) error = %v", lookup, err)
		}
		if got.ID != testPeerA {
			t.Fatalf("GetPeer(%q) = %s, want %s", lookup, got.ID, testPeerA)
		}
	}

	// Shared by both enrollments, so it names neither.
	if _, err := s.GetPeer(context.Background(), "d1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an ambiguous prefix resolved: %v", err)
	}
	if _, err := s.GetPeer(context.Background(), testPeerKey(0xcc)[:12]); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("an unmatched prefix resolved: %v", err)
	}
}

// Admission asks about an identity, and gets an answer that does not depend on
// how that identity happens to be spelled.
//
// This is the bug that shipped past three test suites: rows are keyed on the
// compact form, admission held the display form, and every peer enrolled
// through the API was refused at the gate. Taking the identity rather than a
// string is what makes the two unable to differ.
func TestEnrolledPeerAnswersForTheIdentity(t *testing.T) {
	peerA, peerB := testPeer(0xaa), testPeer(0xbb)
	s := enrollIrohIDs(t, peerA.Key())

	enrolled, exists, err := s.EnrolledPeer(context.Background(), peerA)
	if err != nil {
		t.Fatalf("EnrolledPeer() error = %v", err)
	}
	if !exists || enrolled.ID != peerA.Key() {
		t.Fatalf("EnrolledPeer() = %+v, %v; want the enrolled row", enrolled, exists)
	}
	// An enrollment made with no role, as every one before roles existed
	// was, is an admin of the whole server (ADR 26-12-09-609 §6).
	if enrolled.Role != model.PeerRoleAdmin || enrolled.User != "" || enrolled.ProjectID != "" {
		t.Fatalf("a roleless enrollment reads back as %+v, want an admin of the whole server", enrolled)
	}
	if _, exists, err = s.EnrolledPeer(context.Background(), peerB); err != nil || exists {
		t.Fatalf("EnrolledPeer(other) = %v, %v; want not enrolled", exists, err)
	}
}

func TestDeletePeerRemovesOnlyTheNamedRow(t *testing.T) {
	s := enrollIrohIDs(t, testPeerA, testPeerB)

	if err := s.DeletePeer(context.Background(), uniquePrefix(testPeerA, testPeerB)); err != nil {
		t.Fatalf("DeletePeer() error = %v", err)
	}
	remaining, err := s.ListPeers(context.Background())
	if err != nil {
		t.Fatalf("ListPeers() error = %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != testPeerB {
		t.Fatalf("remaining = %v, want only %s", remaining, testPeerB)
	}
	if err := s.DeletePeer(context.Background(), uniquePrefix(testPeerA, testPeerB)); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second delete error = %v, want store.ErrNotFound", err)
	}
}

// uniquePrefix returns the shortest prefix of a that b does not share.
func uniquePrefix(a, b string) string {
	for i := 1; i <= len(a); i++ {
		if i > len(b) || a[:i] != b[:i] {
			return a[:i]
		}
	}
	panic("ids are not distinct")
}

// The version tag is a prefix of every peer ID, so it names none of them.
//
// The dangerous case is a server with exactly one enrolled peer: "d1" matches
// that one row, the "unambiguous prefix" rule resolves it, and revoking it
// takes away the only enrolled way in. Found by running `discobox admin peer
// rm d1` against a real server, not by a test.
func TestVersionPrefixAloneNamesNoPeer(t *testing.T) {
	s := enrollIrohIDs(t, testPeerA)

	for _, lookup := range []string{"d", "d1", "D1", "d1-"} {
		if _, err := s.GetPeer(context.Background(), lookup); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("GetPeer(%q) error = %v, want store.ErrNotFound", lookup, err)
		}
		if err := s.DeletePeer(context.Background(), lookup); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("DeletePeer(%q) error = %v, want store.ErrNotFound", lookup, err)
		}
	}
	if _, err := s.GetPeer(context.Background(), testPeerA); err != nil {
		t.Fatalf("the enrollment was revoked by a lookup that named nobody: %v", err)
	}

	// One symbol past the version is a real prefix and still resolves.
	if _, err := s.GetPeer(context.Background(), testPeerA[:len("d1")+1]); err != nil {
		t.Fatalf("a prefix one symbol past the version did not resolve: %v", err)
	}
}

// A lookup and an enrollment must reach the same row from the same typing.
//
// Crockford folds i/l to 1 and o to 0, so an operator who read a 1 as an l
// enrolls the right peer; revoking with the same string has to find it, or the
// two halves of the same identity diverge on exactly the input the alphabet
// exists to absorb (ADR 0097 §5).
func TestLookupFoldsTheSameConfusablesAsEnrollment(t *testing.T) {
	peer := testPeer(0xaa)
	s := enrollIrohIDs(t, peer.Key())

	typed := strings.NewReplacer("1", "l", "0", "O").Replace(peer.String())
	if typed == peer.String() {
		t.Skip("this peer ID has no confusable characters to mistype")
	}
	found, err := s.GetPeer(context.Background(), endpoint.NormalizePeerID(typed))
	if err != nil {
		t.Fatalf("GetPeer(%q) error = %v; the same typing enrolled it", typed, err)
	}
	if found.ID != peer.Key() {
		t.Fatalf("resolved %q, want %q", found.ID, peer.Key())
	}
}

// Deleting a project revokes the peers enrolled in it, and only those: a
// peer of the whole server, or of another project, keeps its enrollment.
func TestDeleteProjectRevokesItsPeers(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	for _, project := range []*model.Project{
		{ID: "proj_gone", OwnerUserID: "user_default", Name: "gone"},
		{ID: "proj_kept", OwnerUserID: "user_default", Name: "kept"},
	} {
		if err := s.UpsertProject(ctx, project); err != nil {
			t.Fatalf("create project: %v", err)
		}
	}
	inGone, inKept, whole := testPeer(0xa1), testPeer(0xa2), testPeer(0xa3)
	for _, peer := range []*model.Peer{
		{ID: inGone.Key(), User: "alice", ProjectID: "proj_gone", Role: model.PeerRoleMember},
		{ID: inKept.Key(), User: "bob", ProjectID: "proj_kept", Role: model.PeerRoleViewer},
		{ID: whole.Key(), Role: model.PeerRoleAdmin},
	} {
		if err := s.CreatePeer(ctx, peer); err != nil {
			t.Fatalf("enroll %s: %v", peer.ID, err)
		}
	}
	if err := s.DeleteProject(ctx, "proj_gone"); err != nil {
		t.Fatalf("DeleteProject() error = %v", err)
	}
	for peer, want := range map[endpoint.IrohID]bool{inGone: false, inKept: true, whole: true} {
		if _, enrolled, err := s.EnrolledPeer(ctx, peer); err != nil || enrolled != want {
			t.Errorf("peer %s enrolled = %v, %v; want %v", peer.Short(), enrolled, err, want)
		}
	}
}
