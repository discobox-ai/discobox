package peers_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/database"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/resources/peers"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func newStore(t *testing.T) *store.Store {
	t.Helper()
	db, err := database.New(database.Config{DSN: ":memory:"})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Fatalf("close db: %v", err)
		}
	})
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate db: %v", err)
	}
	return store.New(db.Write, db.Read)
}

// A real peer ID, in the display form an operator pastes and the compact form
// it is stored as.
var (
	testPeer   = testPeerID()
	displayID  = testPeer.String()
	compactID  = testPeer.Key()
	shoutingID = strings.ToUpper(displayID)
)

func testPeerID() endpoint.IrohID {
	var key [32]byte
	key[0] = 0xaa
	id, err := endpoint.IrohIDFromPublicKey(key[:])
	if err != nil {
		panic(err)
	}
	return id
}

func statusOf(t *testing.T, err error) int {
	t.Helper()
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) {
		t.Fatalf("error %v carries no HTTP status", err)
	}
	return status.StatusCode()
}

// Enrolling parses strictly: this value is the address peers are admitted by,
// and a truncated ID is a different identity rather than a prefix of this one.
// Prefixes are for naming a row, which is what revocation does.
func TestCreateRejectsAnythingThatIsNotAPeerID(t *testing.T) {
	svc := peers.NewService(newStore(t), t.TempDir(), nil)

	for _, bad := range []string{"", "   ", "d1", "not-a-peer", compactID + "zz", "%",
		"aa11223344556677889900aabbccddeeff00112233445566778899aabbccddee"} {
		_, err := svc.CreatePeer(context.Background(), apimodel.CreatePeerBody{PeerId: bad, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin)})
		if err == nil {
			t.Fatalf("CreatePeer(%q) succeeded, want a rejection", bad)
		}
		if got := statusOf(t, err); got != http.StatusBadRequest {
			t.Fatalf("CreatePeer(%q) status = %d, want 400", bad, got)
		}
	}
}

// The stored ID is the one an operator will compare against authorized_ids and
// against what `discobox admin peer id` printed, so it is normalized once here
// rather than at every point of comparison — dashes and case wash out.
func TestCreateNormalizesThePeerID(t *testing.T) {
	store := newStore(t)
	svc := peers.NewService(store, t.TempDir(), nil)

	enrolled, err := svc.CreatePeer(context.Background(), apimodel.CreatePeerBody{
		PeerId: "  " + shoutingID + "  ",
		Name:   apigen.NewOptString(" laptop "),
		Role:   apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin),
	})
	if err != nil {
		t.Fatalf("CreatePeer() error = %v", err)
	}
	// What comes back is the one written form, whatever was sent in.
	if enrolled.ID != displayID {
		t.Fatalf("returned ID = %q, want the written form %q", enrolled.ID, displayID)
	}
	if enrolled.Name != "laptop" {
		t.Fatalf("stored name = %q, want %q", enrolled.Name, "laptop")
	}

	// Storage keys on the compact form, so a prefix match is a prefix of one
	// stable string rather than of whatever hyphenation somebody pasted.
	row, err := store.GetPeer(context.Background(), compactID)
	if err != nil {
		t.Fatalf("GetPeer(compact) error = %v", err)
	}
	if row.ID != compactID {
		t.Fatalf("row ID = %q, want the compact form %q", row.ID, compactID)
	}
}

// Enrolling twice is a conflict rather than a silent second row: two rows for
// one identity would make revoking it look like it worked while the other
// still admits the peer.
func TestCreateRefusesADuplicate(t *testing.T) {
	svc := peers.NewService(newStore(t), t.TempDir(), nil)
	ctx := context.Background()

	if _, err := svc.CreatePeer(ctx, apimodel.CreatePeerBody{PeerId: displayID, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin)}); err != nil {
		t.Fatalf("first CreatePeer() error = %v", err)
	}
	_, err := svc.CreatePeer(ctx, apimodel.CreatePeerBody{PeerId: shoutingID, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin)})
	if err == nil {
		t.Fatal("enrolling the same ID twice succeeded")
	}
	if got := statusOf(t, err); got != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409", got)
	}
}

// An enrollment names what the peer acts as (ADR 26-12-09-609 §1): a role,
// always; a user exactly when a project; and a project that exists. A peer
// on the whole server is only ever the operator's admin.
func TestCreateScopesTheEnrollment(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	if err := st.UpsertProject(ctx, &model.Project{ID: "proj_1", OwnerUserID: "user_default", Name: "proj-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	svc := peers.NewService(st, t.TempDir(), nil)
	opt := apigen.NewOptString
	for _, tc := range []struct {
		name string
		body apimodel.CreatePeerBody
	}{
		{"no role", apimodel.CreatePeerBody{User: opt("alice"), ProjectId: opt("proj_1")}},
		{"an unknown role", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole("owner"), User: opt("alice"), ProjectId: opt("proj_1")}},
		{"a viewer with no project", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleViewer), User: opt("alice")}},
		{"a member with no user", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleMember), ProjectId: opt("proj_1")}},
		{"a project admin with no user", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin), ProjectId: opt("proj_1")}},
		{"a whole-server admin with a user", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin), User: opt("alice")}},
		{"a project that is not there", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleViewer), User: opt("alice"), ProjectId: opt("proj_none")}},
		{"a user that is not a name", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleViewer), User: opt("Alice Smith"), ProjectId: opt("proj_1")}},
		{"a user spelled as a user ID", apimodel.CreatePeerBody{Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleViewer), User: opt("peer:alice"), ProjectId: opt("proj_1")}},
	} {
		tc.body.PeerId = displayID
		_, err := svc.CreatePeer(ctx, tc.body)
		if err == nil {
			t.Fatalf("%s: enrolled, want a refusal", tc.name)
		}
		if got := statusOf(t, err); got != http.StatusBadRequest {
			t.Fatalf("%s: status %d, want 400 (%v)", tc.name, got, err)
		}
	}

	enrolled, err := svc.CreatePeer(ctx, apimodel.CreatePeerBody{PeerId: displayID, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleMember), User: opt(" alice "), ProjectId: opt("proj_1")})
	if err != nil {
		t.Fatalf("enroll a member: %v", err)
	}
	if enrolled.User != "alice" || enrolled.ProjectID != "proj_1" || enrolled.Role != model.PeerRoleMember || enrolled.UserID() != "peer:alice" {
		t.Fatalf("enrolled %+v, want alice, a member of proj_1", enrolled)
	}
	listed, err := svc.ListPeers(ctx)
	if err != nil || len(listed) != 1 || listed[0].User != "alice" || listed[0].ProjectID != "proj_1" || listed[0].Role != model.PeerRoleMember {
		t.Fatalf("ListPeers() = %+v, %v; want the member", listed, err)
	}
}

func TestDeleteReportsWhatItCouldNotFind(t *testing.T) {
	svc := peers.NewService(newStore(t), t.TempDir(), nil)

	err := svc.DeletePeer(context.Background(), "d1zzzzz")
	if err == nil {
		t.Fatal("revoking an ID that is not enrolled succeeded")
	}
	if got := statusOf(t, err); got != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", got)
	}
	if !strings.Contains(err.Error(), "d1zzzzz") {
		t.Fatalf("error %q does not name what was looked up", err)
	}
}

// Deleting a peer that is not enrolled serves a 404 and still matches the
// store's not-found sentinel, so an in-process caller can tolerate "already
// gone" with errors.Is.
func TestDeleteMissingPeerKeepsNotFoundSentinel(t *testing.T) {
	svc := peers.NewService(newStore(t), t.TempDir(), nil)
	err := svc.DeletePeer(context.Background(), displayID)
	if got := statusOf(t, err); got != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", got, http.StatusNotFound)
	}
	if !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("errors.Is(%v, store.ErrNotFound) = false, want true", err)
	}
}

// A peer in the authorized_ids file is admitted as the operator before any
// enrollment of it is read, so enrolling it with less is refused rather than
// listed and never applied. Enrolling it as an admin of the whole server
// changes nothing it holds, and is not refused.
func TestCreateRefusesNarrowingAFilePeer(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertProject(ctx, &model.Project{ID: "proj_1", OwnerUserID: "user_default", Name: "proj-1"}); err != nil {
		t.Fatalf("create project: %v", err)
	}
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dataDir, "authorized_ids"), []byte(displayID+"\n"), 0o600); err != nil {
		t.Fatalf("write authorized_ids: %v", err)
	}
	svc := peers.NewService(st, dataDir, nil)
	_, err := svc.CreatePeer(ctx, apimodel.CreatePeerBody{PeerId: displayID, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleViewer), User: apigen.NewOptString("alice"), ProjectId: apigen.NewOptString("proj_1")})
	if err == nil || statusOf(t, err) != http.StatusConflict || !strings.Contains(err.Error(), "authorized_ids") {
		t.Fatalf("narrowing a file peer: %v, want a 409 naming the file", err)
	}
	if _, err := svc.CreatePeer(ctx, apimodel.CreatePeerBody{PeerId: displayID, Role: apigen.NewOptCreatePeerBodyRole(apigen.CreatePeerBodyRoleAdmin)}); err != nil {
		t.Fatalf("enrolling a file peer as the operator: %v", err)
	}
}
