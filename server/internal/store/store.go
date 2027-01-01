// Package store contains database access methods.
package store

import (
	"context"
	"errors"
	"sync/atomic"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
)

var (
	ErrNotFound           = apperrors.ErrNotFound
	ErrGenerationConflict = apperrors.ErrGenerationConflict
	// ErrInUse indicates a resource cannot be deleted because another live
	// resource still references it.
	ErrInUse = errors.New("resource is in use")
)

// Store owns GORM handles for application persistence.
type Store struct {
	write *gorm.DB
	read  *gorm.DB
	// currentRead is database.DB.CurrentRead: it sees every committed write
	// without queueing behind SQLite's one write connection. Nil reads the
	// write handle instead, which is as current and slower.
	currentRead *gorm.DB
	txWrite     *gorm.DB
	txRead      *gorm.DB

	// keyring seals what the store keeps encrypted. Nil stores it unsealed.
	keyring *encryption.Keyring

	// reclaim gives the database file back the pages a bulk delete freed. Nil
	// leaves them in the file.
	reclaim func(context.Context) error

	// sandboxEvents is set on a store bound to a transaction: the sandboxes
	// it changed, whose events it records before it commits.
	sandboxEvents *sandboxEventBatch
	// locks is set with it: the row locks the transaction has taken.
	locks *lockorder.Tx

	// older is whether a server from before sandbox_latest_events shares the
	// database (SetOlderServers). Every copy of the store shares it.
	older *atomic.Bool
}

type Option func(*Store)

// WithKeyring seals what the store keeps encrypted with keyring, built over
// this store's EncryptionKeys (ADR 26-11-02-902).
func WithKeyring(keyring *encryption.Keyring) Option {
	return func(s *Store) {
		s.keyring = keyring
	}
}

// WithReclaim has the store give the database file back its free pages through
// reclaim, database.DB's ReclaimFreePages, when ReclaimFreePages is called.
func WithReclaim(reclaim func(context.Context) error) Option {
	return func(s *Store) {
		s.reclaim = reclaim
	}
}

// WithCurrentRead gives the store the handle that getCurrentRead returns
// outside a transaction (database.DB.CurrentRead). OnCurrentRead,
// SandboxFromCurrentRead, the event log reads, and the child authority
// recheck read on it.
func WithCurrentRead(read *gorm.DB) Option {
	return func(s *Store) {
		s.currentRead = read
	}
}

func New(write, read *gorm.DB, options ...Option) *Store {
	if read == nil {
		read = write
	}
	s := &Store{write: write, read: read, older: &atomic.Bool{}}
	for _, option := range options {
		if option != nil {
			option(s)
		}
	}
	return s
}

func (s *Store) getRead(ctx context.Context) (*gorm.DB, error) {
	if s.txRead != nil {
		return s.txRead.WithContext(ctx), nil
	}
	write, read, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	if read == nil {
		read = write
	}
	return read.WithContext(ctx), nil
}

// getCurrentRead is a read that sees every committed write.
func (s *Store) getCurrentRead(ctx context.Context) (*gorm.DB, error) {
	if s != nil && s.txWrite == nil && s.currentRead != nil {
		return s.currentRead.WithContext(ctx), nil
	}
	return s.getWrite(ctx)
}

func (s *Store) getWrite(ctx context.Context) (*gorm.DB, error) {
	if s.txWrite != nil {
		return s.txWrite.WithContext(ctx), nil
	}
	write, _, err := s.resolve(ctx)
	if err != nil {
		return nil, err
	}
	return write.WithContext(ctx), nil
}

func (s *Store) resolve(_ context.Context) (*gorm.DB, *gorm.DB, error) {
	if s == nil || s.write == nil {
		return nil, nil, errors.New("database write handle is required")
	}
	read := s.read
	if read == nil {
		read = s.write
	}
	return s.write, read, nil
}

func (s *Store) withTx(write, read *gorm.DB) *Store {
	if read == nil {
		read = write
	}
	return &Store{
		write:   s.write,
		read:    s.read,
		txWrite: write,
		txRead:  read,
		keyring: s.keyring,
		older:   s.older,
	}
}

func mapNotFound(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// WithPrimaryRead binds security decisions to the authoritative database. A
// configured read replica may lag a release, API disable, or egress change.
func (s *Store) WithPrimaryRead() *Store {
	current := *s
	current.read = s.write
	current.txRead = s.txWrite
	return &current
}

// OnCurrentRead is the store with every read on the current-read handle. Like
// WithPrimaryRead it sees every committed write, but on SQLite it does not
// wait for the write connection, so it is the one for a read that is polled.
func (s *Store) OnCurrentRead() *Store {
	current := s.WithPrimaryRead()
	if s.currentRead != nil {
		current.read = s.currentRead
	}
	return current
}
