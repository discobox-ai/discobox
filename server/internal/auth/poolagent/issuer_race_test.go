package poolagentauth

import (
	"context"
	"errors"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// racingStore is the store of a server that loses the race to make the issuer
// key: the key is absent when it looks, and before its create the winner
// commits one, so its create is refused as a duplicate. Its reads see every
// commit, as the Store a Manager is given must.
type racingStore struct {
	*memoryStore
	winner *Manager
	won    string
}

func (s *racingStore) CreateServerState(ctx context.Context, state *model.ServerState) error {
	if s.won == "" {
		won, err := s.winner.EnsureTrustKey(ctx)
		if err != nil {
			return err
		}
		s.won = won
	}
	if _, err := s.GetServerState(ctx, state.Key); err == nil {
		return errors.New(`ERROR: duplicate key value violates unique constraint "server_states_pkey" (SQLSTATE 23505)`)
	}
	return s.memoryStore.CreateServerState(ctx, state)
}

// A server that loses the race to create the issuer key uses the key the
// winner committed, rather than failing with the refused create (#1977).
func TestLostIssuerKeyCreateUsesTheWinnersKey(t *testing.T) {
	ctx := context.Background()
	shared := newMemoryStore()
	states := &racingStore{memoryStore: shared, winner: NewManager(shared, nil)}

	loserKey, err := NewManager(states, nil).EnsureTrustKey(ctx)
	if err != nil {
		t.Fatalf("loser ensure trust key: %v, want the winner's key", err)
	}
	if states.won == "" {
		t.Fatal("the loser's create did not race the winner's")
	}
	if loserKey != states.won {
		t.Fatalf("loser key = %q, want the winner's %q", loserKey, states.won)
	}
}
