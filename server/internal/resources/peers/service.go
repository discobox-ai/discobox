// Package peers implements the enrolled peer resource (ADR 0095, enrolled iroh
// IDs): a machine permitted to connect to this server, managed through the API,
// beside the server-wide authorized_ids file that is not. An enrollment names
// the user the peer acts as, its project and its role (ADR 26-12-09-609 §1).
package peers

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/discobox-ai/discobox/pkg/endpoint"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/irohd"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

type Service struct {
	store *store.Store
	// dataDir holds the authorized_ids file, which admits a peer as the
	// operator ahead of any enrollment of it.
	dataDir string
	// revoked is told when a peer is revoked, so what the peer holds open
	// ends now rather than at the admission gate's next re-check. Nil when
	// the server does not listen on iroh.
	revoked func()
}

func NewService(store *store.Store, dataDir string, revoked func()) *Service {
	return &Service{store: store, dataDir: dataDir, revoked: revoked}
}

func (s *Service) ListPeers(ctx context.Context) ([]model.Peer, error) {
	peers, err := s.store.ListPeers(ctx)
	if err != nil {
		return nil, err
	}
	for i := range peers {
		peers[i] = display(peers[i])
	}
	return peers, nil
}

func (s *Service) CreatePeer(ctx context.Context, input services.CreatePeerBody) (*model.Peer, error) {
	// Enrolling parses strictly, because this value is an address that peers
	// will be admitted by: a truncated ID is a different identity, not a
	// prefix of this one, and a mistyped one fails its check symbol here
	// rather than becoming an enrollment that admits nobody (ADR 0097 §1).
	// Lookup is the operation that accepts a prefix; enrollment is not.
	parsed, err := endpoint.ParseIrohID(input.PeerId)
	if err != nil {
		return nil, apperrors.NewStatusError(http.StatusBadRequest, err.Error())
	}
	enrolled, err := s.scope(ctx, input)
	if err != nil {
		return nil, err
	}
	id := parsed.Key()
	_, existing, err := s.store.EnrolledPeer(ctx, parsed)
	if err != nil {
		return nil, err
	}
	if existing {
		return nil, apperrors.NewStatusError(http.StatusConflict, "peer "+parsed.String()+" is already enrolled; to change what it may do, remove it and enroll it again")
	}
	// Admission reads the file first and answers a peer in it as the
	// operator, so a narrower enrollment of the same ID would be listed and
	// never applied (ADR 26-12-09-609 §6).
	if enrolled.Role != model.PeerRoleAdmin || enrolled.ProjectID != "" {
		fileIDs, err := irohd.LoadAuthorizedIDs(s.dataDir)
		if err != nil {
			return nil, err
		}
		if fileIDs.Allows(parsed) {
			return nil, apperrors.NewStatusError(http.StatusConflict, "peer "+parsed.String()+" is in the server's authorized_ids file, which admits it as an admin of the whole server; remove it from that file to enroll it with less")
		}
	}
	enrolled.ID = id
	enrolled.Name = strings.TrimSpace(input.Name.Or(""))
	if err := s.store.CreatePeer(ctx, &enrolled); err != nil {
		return nil, err
	}
	stored, err := s.store.GetPeer(ctx, id)
	if err != nil {
		return nil, err
	}
	out := display(*stored)
	return &out, nil
}

// userNamePattern is what a peer's user may be called: a name that reads the
// same in a listing, a log line and a record, and that leaves the user ID it
// makes (model.PeerUserIDPrefix) unambiguous.
var userNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// scope checks what the enrollment names it acts as (ADR 26-12-09-609 §1): a
// role always, said out loud, since full access is never what an omitted
// field gives; a user exactly when a project, which a viewer and a member
// always name; and a project that exists. A peer on the whole server has no
// user: it is the operator, acting as the default user.
func (s *Service) scope(ctx context.Context, input services.CreatePeerBody) (model.Peer, error) {
	role := model.PeerRole(input.Role.Or(""))
	if !role.Valid() {
		return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "a peer's role is required: viewer, member or admin")
	}
	user := strings.TrimSpace(input.User.Or(""))
	projectID := strings.TrimSpace(input.ProjectId.Or(""))
	if user != "" && !userNamePattern.MatchString(user) {
		return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "a peer's user is lower-case letters, digits, '.', '_' and '-', starting with a letter or digit, at most 63 characters")
	}
	if role != model.PeerRoleAdmin && projectID == "" {
		return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "a "+string(role)+" peer needs a project to act in")
	}
	if projectID != "" && user == "" {
		return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "a peer enrolled in a project needs a user to act as there")
	}
	if projectID == "" && user != "" {
		return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "an admin of the whole server acts as the server's default user and takes no user; name a project to enroll a peer as a user")
	}
	if projectID != "" {
		project, err := s.store.GetProject(ctx, projectID)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return model.Peer{}, apperrors.NewStatusError(http.StatusBadRequest, "project "+projectID+" not found")
			}
			return model.Peer{}, err
		}
		projectID = project.ID
	}
	return model.Peer{User: user, ProjectID: projectID, Role: role}, nil
}

func (s *Service) DeletePeer(ctx context.Context, idOrPrefix string) error {
	if err := s.store.DeletePeer(ctx, endpoint.NormalizePeerID(idOrPrefix)); err != nil {
		return apperrors.NotFound(err, "no enrolled peer matches "+idOrPrefix)
	}
	if s.revoked != nil {
		s.revoked()
	}
	return nil
}

// display renders a stored peer for a reader.
//
// The database keys on the compact form so a prefix match is a prefix of one
// stable string, but that is storage: everywhere a peer ID is read — the API,
// the CLI, a log line, an authorized_ids file — it is the one written form,
// dashes and all (ADR 0097 §5). Letting the stored spelling out would mean an
// operator comparing `discobox admin peer id` against `peer ls` sees two
// strings and has to know they are the same identity.
func display(peer model.Peer) model.Peer {
	id, err := endpoint.ParseIrohID(peer.ID)
	if err != nil {
		// A row that is not a peer ID cannot be rendered as one. Returning it
		// unchanged shows an operator what is actually in the table, which is
		// what they need to fix it.
		return peer
	}
	peer.ID = id.String()
	return peer
}
