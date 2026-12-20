// Package store contains database access methods.
package store

import (
	"context"
	"errors"
	"strings"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/encryption"
)

var (
	ErrNotFound           = apperrors.ErrNotFound
	ErrGenerationConflict = apperrors.ErrGenerationConflict
	// ErrInUse indicates a resource cannot be deleted because another live
	// resource still references it.
	ErrInUse = errors.New("resource is in use")
)

// isUniqueIndexViolation reports whether err is the unique index refusing a
// write, as each database the server runs on words it: SQLite by the index's
// columns ("UNIQUE constraint failed: <table>.<column>, ..."), Postgres by the
// index's name. columns are the index's, in its order.
func isUniqueIndexViolation(err error, index, table string, columns ...string) bool {
	qualified := make([]string, len(columns))
	for i, column := range columns {
		qualified[i] = table + "." + column
	}
	text := err.Error()
	return strings.Contains(text, "UNIQUE constraint failed: "+strings.Join(qualified, ", ")) ||
		strings.Contains(text, `unique constraint "`+index+`"`)
}

// Store owns GORM handles for application persistence.
type Store struct {
	write   *gorm.DB
	read    *gorm.DB
	txWrite *gorm.DB
	txRead  *gorm.DB

	// keyring seals what the store keeps encrypted. Nil stores it unsealed.
	keyring *encryption.Keyring

	// sandboxEvents is set on a store bound to a transaction: the sandboxes
	// it changed, whose events it records before it commits.
	sandboxEvents *sandboxEventBatch
}

type Option func(*Store)

// WithKeyring seals what the store keeps encrypted with keyring, built over
// this store's EncryptionKeys (ADR 26-11-02-902).
func WithKeyring(keyring *encryption.Keyring) Option {
	return func(s *Store) {
		s.keyring = keyring
	}
}

func New(write, read *gorm.DB, options ...Option) *Store {
	if read == nil {
		read = write
	}
	s := &Store{write: write, read: read}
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
