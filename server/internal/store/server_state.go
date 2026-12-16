package store

import (
	"context"

	"gorm.io/gorm/clause"

	"github.com/discobox-ai/discobox/server/internal/model"
)

func (s *Store) GetServerState(ctx context.Context, key string) (*model.ServerState, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var state model.ServerState
	if err := read.First(&state, "key = ?", key).Error; err != nil {
		return nil, mapNotFound(err)
	}
	return &state, nil
}

func (s *Store) CreateServerState(ctx context.Context, state *model.ServerState) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	return write.Create(state).Error
}

// CreateServerStateIfAbsent writes state unless its key is already written,
// and reports whether it did: of two servers writing one key at once, the
// first wins and the other is not an error.
func (s *Store) CreateServerStateIfAbsent(ctx context.Context, state *model.ServerState) (bool, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	result := write.Clauses(clause.OnConflict{DoNothing: true}).Create(state)
	return result.RowsAffected == 1, result.Error
}

// UpdateServerState replaces the value stored under state's key.
func (s *Store) UpdateServerState(ctx context.Context, state *model.ServerState) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.Model(&model.ServerState{}).Where("key = ?", state.Key).Update("value", state.Value)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteServerState(ctx context.Context, key string) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	result := write.Delete(&model.ServerState{}, "key = ?", key)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}
