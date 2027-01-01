package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"gorm.io/gorm"

	"github.com/discobox-ai/discobox/pkg/secretformat"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/encryption"
	"github.com/discobox-ai/discobox/server/internal/lockorder"
	"github.com/discobox-ai/discobox/server/internal/model"
)

func (s *Store) sealSecretForWrite(ctx context.Context, secret *model.Secret) (*model.Secret, error) {
	if secret.ID == "" {
		if err := secret.BeforeCreate(nil); err != nil {
			return nil, err
		}
	}
	persisted := *secret
	// A format nobody set is the value's shape, read here on every write, for
	// every writer at once — the secrets service, harness save-back,
	// an anonymous inline value, an OAuth refresh — so none of them can store
	// a credential whose sentinel says nothing about what it stands for. An
	// OAuth secret's access token is in Token too, and is what a sentinel for
	// it has to look like. It is read on a write that keeps the value as well,
	// not only one that replaces it: a stored shape is only as current as the
	// provider table was when it was read, and a rename is as good a moment as
	// any to bring it up to date. A format a person set is theirs, and no
	// write replaces it.
	if secret.Type == model.SecretTypeSSHKey {
		persisted.Format = secretformat.DefaultSentinelFormat
	} else if !secret.FormatSet {
		persisted.Format = s.valueFormat(ctx, secret, secret.Format)
	}
	ciphertext, err := s.keyring.SealForWrite(s.keyContext(ctx), encryption.SecretValue(secret.ProjectID, secret.ID), secret.EncryptedValue)
	if err != nil {
		return nil, fmt.Errorf("encrypt secret value: %w", err)
	}
	persisted.EncryptedValue = ciphertext
	return &persisted, nil
}

// OpenSecretValue decrypts a secret's value and deserializes it.
func (s *Store) OpenSecretValue(ctx context.Context, secret *model.Secret) (*model.SecretValue, error) {
	plaintext, err := s.OpenSecretPlaintext(ctx, secret)
	if err != nil || plaintext == nil {
		return nil, err
	}
	var val model.SecretValue
	if err := json.Unmarshal(plaintext, &val); err != nil {
		return nil, fmt.Errorf("unmarshal secret value: %w", err)
	}
	return &val, nil
}

// OpenSecretPlaintext decrypts a secret's value without reading it as a
// SecretValue: for a caller that needs a field the model no longer has, such
// as the startup step that converts a retired secret type. Nil when the
// secret has no value.
func (s *Store) OpenSecretPlaintext(ctx context.Context, secret *model.Secret) ([]byte, error) {
	if secret == nil || len(secret.EncryptedValue) == 0 {
		return nil, nil
	}
	// Open reads a row written unsealed, or by an earlier release, too.
	plaintext, err := s.keyring.Open(s.keyContext(ctx), encryption.SecretValue(secret.ProjectID, secret.ID), secret.EncryptedValue)
	if err != nil {
		return nil, fmt.Errorf("decrypt secret value: %w", err)
	}
	return plaintext, nil
}

// SecretsOfType lists every secret of a type, in every project, anonymous ones
// included, oldest first: for a startup step that rewrites a type.
func (s *Store) SecretsOfType(ctx context.Context, secretType string) ([]model.Secret, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return nil, err
	}
	var out []model.Secret
	err = write.Where("type = ?", secretType).Order("created_at ASC").Find(&out).Error
	return out, err
}

// valueFormat is the shape of secret's value, or fallback when there is no
// value to read one from — a gate, or a row whose key has moved on.
func (s *Store) valueFormat(ctx context.Context, secret *model.Secret, fallback string) string {
	val, err := s.OpenSecretValue(ctx, secret)
	if err != nil || val == nil {
		return fallback
	}
	if token := strings.TrimSpace(val.Token); token != "" {
		return secretformat.Describe(token)
	}
	return fallback
}

// RefreshSecretFormats re-reads the format of every secret whose format
// nobody set, and stores it where it changed. Run at startup, it is the
// upgrade path for the shapes already stored: rows written before every value
// write recorded one, and rows whose shape was read under an older provider
// table — an Anthropic key stored as sk-ant-{alnum:5}- before the kind marker
// was kept — would otherwise go on minting that shape until somebody replaced
// the value. It is idempotent, so it runs every time rather than once, and a
// row it cannot read is left as it is rather than failing the start.
//
// Only the format column is written: this is a correction of what the store
// says about the value, not a write of the secret, and it must not move the
// revision an OAuth refresh uses as its generation guard.
func (s *Store) RefreshSecretFormats(ctx context.Context) error {
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	var rows []model.Secret
	if err := write.Where("format_set = ?", false).Find(&rows).Error; err != nil {
		return err
	}
	for i := range rows {
		secret := &rows[i]
		format := s.valueFormat(ctx, secret, secret.Format)
		if format == secret.Format {
			continue
		}
		if err := write.Model(&model.Secret{}).
			Where("project_id = ? AND id = ? AND format_set = ?", secret.ProjectID, secret.ID, false).
			UpdateColumn("format", format).Error; err != nil {
			return err
		}
	}
	return nil
}

// SentinelFormat is the template a sentinel for secret is minted from: the
// format stored with its value, or, for a row written before every value
// write recorded one, the shape read from the value itself. Every minter —
// a person's or harness config's binding, an approved agent use's binding —
// asks here, so a secret's sentinels cannot differ by which path minted them.
func (s *Store) SentinelFormat(ctx context.Context, secret *model.Secret) string {
	if secret.Type == model.SecretTypeSSHKey {
		return secretformat.DefaultSentinelFormat
	}
	if format := strings.TrimSpace(secret.Format); format != "" {
		return format
	}
	return s.valueFormat(ctx, secret, secretformat.DefaultSentinelFormat)
}

func (s *Store) CreateSecret(ctx context.Context, secret *model.Secret) error {
	secret.PersonSet = secret.PersonSet || model.PersonWrite(ctx)
	// A new secret's value is written now, whichever writer made it — the
	// secrets service, harness save-back, an anonymous inline value.
	if secret.ValueUpdatedAt == nil {
		secret.ValueWritten(time.Now().UTC(), secret.ValueExpiresAt)
	}
	sealed, err := s.sealSecretForWrite(ctx, secret)
	if err != nil {
		return err
	}
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	if err := write.Create(sealed).Error; err != nil {
		return err
	}
	*secret = *sealed
	return nil
}

func (s *Store) GetSecret(ctx context.Context, projectID, secretID string) (*model.Secret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.Secret](read.Where("project_id = ?", projectID), "id", secretID)
}

// ListSignIns reads the sign-ins made from a client for a harness config
// (ADR 26-12-15-359 §2), oldest first. In a transaction it reads the
// transaction's rows, so a writer that locked the config sees every sign-in
// committed before it.
func (s *Store) ListSignIns(ctx context.Context, projectID, configID string) ([]model.Secret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var signIns []model.Secret
	if err := read.Where("project_id = ? AND sign_in_harness_config_id = ?", projectID, configID).Order("created_at, id").Find(&signIns).Error; err != nil {
		return nil, err
	}
	return signIns, nil
}

// SignedInHarnessConfigs reads the IDs of a project's harness configs that
// hold a sign-in made from a client (ADR 26-12-15-359 §2), each once.
func (s *Store) SignedInHarnessConfigs(ctx context.Context, projectID string) ([]string, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var configIDs []string
	if err := read.Model(&model.Secret{}).Distinct("sign_in_harness_config_id").
		Where("project_id = ? AND sign_in_harness_config_id <> ''", projectID).
		Order("sign_in_harness_config_id").Pluck("sign_in_harness_config_id", &configIDs).Error; err != nil {
		return nil, err
	}
	return configIDs, nil
}

// GetSecretByName reads a project's secret by its name, which is unique in
// the project.
func (s *Store) GetSecretByName(ctx context.Context, projectID, name string) (*model.Secret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var rows []model.Secret
	if err := read.Where("project_id = ? AND name = ?", projectID, name).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrNotFound
	}
	return &rows[0], nil
}

// SecretListOption narrows what a listing of secrets answers with.
type SecretListOption func(*secretListOptions)

type secretListOptions struct {
	delegatedTo []BindingTarget
	delegating  bool
}

// DelegatedTo lists only the secrets a live delegate binding covering a
// discobox is of — on it, its harness config or its project (targets, from
// SandboxBindingTargets): the ones it may hand on, and so the only ones it has
// reason to see or name (ADR 26-10-27-880 §3).
func DelegatedTo(targets []BindingTarget) SecretListOption {
	return func(options *secretListOptions) { options.delegatedTo, options.delegating = targets, true }
}

func (s *Store) ListSecrets(ctx context.Context, projectID string, listOptions ...SecretListOption) ([]model.Secret, error) {
	var options secretListOptions
	for _, option := range listOptions {
		if option != nil {
			option(&options)
		}
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Where("project_id = ? AND anonymous = ?", projectID, false)
	if options.delegating {
		var clauses []string
		var args []any
		for _, target := range options.delegatedTo {
			if target.UseOnly {
				continue
			}
			clauses = append(clauses, "(target_kind = ? AND target_id = ?)")
			args = append(args, target.Kind, target.ID)
		}
		if len(clauses) == 0 {
			return nil, nil
		}
		query = query.Where("id IN (?)", read.Model(&model.SecretBinding{}).Select("secret_id").
			Where("project_id = ? AND delegate", projectID).
			Where(strings.Join(clauses, " OR "), args...).
			Where("expires_at IS NULL OR expires_at > ?", time.Now().UTC()))
	}
	var out []model.Secret
	err = query.Order("created_at ASC").Find(&out).Error
	return out, err
}

func (s *Store) UpdateSecret(ctx context.Context, secret *model.Secret) error {
	// Whether this write replaces the credential, which is what decides
	// whether a recorded rejection of it is still true (ADR 0132 §4).
	//
	// The test is plaintext against plaintext, so it holds the same with a
	// sealer and without one (#880): a caller replacing a value hands over
	// plaintext, a caller renaming hands back the row it read, sealed or not,
	// and both are opened before they are compared with what is stored. A
	// writer handing over the value already stored replaces nothing: the same
	// bytes are the same credential an upstream refused, and only a writer
	// that stamps the value restarts its lifetime (below).
	//
	// It lives here rather than in each service because "the value was
	// replaced" has more than one writer — the secrets service, harness
	// save-back's update-in-place, and whatever is added next — and a rule
	// enforced in one of them is a rule the others walk around.
	stored, replacedValue, err := s.SecretValueReplaced(ctx, secret)
	if err != nil {
		return err
	}
	if secret.PersonSet, err = s.tokenURLSetByPerson(ctx, stored, secret, replacedValue); err != nil {
		return err
	}
	// A replaced value is a new value, and its lifetime starts now
	// (ADR 26-09-25-122 §1). A writer that stamped it already — with the
	// expiry the value carries — keeps its stamp; every other writer gets one
	// here, so no path can put a new value behind an old value's clock.
	//
	// A writer can also stamp a value it did not change: a refresh whose
	// command printed the token already stored (`gh auth token` hands back the
	// same token for as long as its login lasts) has still vouched for it now,
	// so its lifetime restarts. Leaving the stamp behind would keep the value
	// stale, and every resolve would ask for it again.
	restamped := stored != nil && stampedSince(secret, stored)
	if replacedValue && !restamped {
		secret.ValueWritten(time.Now().UTC(), nil)
	}
	sealed, err := s.sealSecretForWrite(ctx, secret)
	if err != nil {
		return err
	}
	// The write and the retraction are one act, the way DeleteSecret's cascade
	// is: a row saying a credential was refused, standing against a credential
	// that is no longer there, is the state this must not leave behind. The
	// same goes for an ask for a new value, which the write has answered.
	if err := s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		// A new value answers what waits for one and clears what was refused
		// of the old one, and a restamp only the first. Another write moves
		// neither.
		if err := lockSecrets(tx, sealed.ProjectID, secretScope{
			SecretLocks: SecretLocks{SecretIDs: []string{sealed.ID}},
			strength:    lockorder.Update, requests: replacedValue || restamped, refusals: replacedValue,
		}); err != nil {
			return err
		}
		// When the value stays, so do the fields that describe it: they have
		// a writer of their own (MarkSecretValueStale), and a row read before
		// that write must not put the old ones back (store DESIGN, "Field
		// Ownership on Whole-Row Writes"). A restamp is the exception: its
		// stamp is newer than the stored one, so it was not read before it.
		//
		// The revision advances in SQL rather than from the copy the caller
		// read, so a concurrent writer's advance is never written back over.
		omit := []string{"revision"}
		if !replacedValue && !restamped {
			omit = append(omit, "value_updated_at", "value_expires_at")
		}
		if err := tx.Omit(omit...).Save(sealed).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Secret{}).Where("project_id = ? AND id = ?", sealed.ProjectID, sealed.ID).
			UpdateColumn("revision", gorm.Expr("revision + 1")).Error; err != nil {
			return err
		}
		if err := tx.Model(&model.Secret{}).Select("revision").Where("project_id = ? AND id = ?", sealed.ProjectID, sealed.ID).
			Scan(&sealed.Revision).Error; err != nil {
			return err
		}
		if !replacedValue && !restamped {
			return nil
		}
		if err := txStore.answerRefreshRequestsTx(tx, sealed.ProjectID, sealed.ID, &model.SecretRefreshAnswer{
			AnsweredAt: time.Now().UTC(),
			Via:        model.SecretRefreshViaUpdate,
		}); err != nil {
			return err
		}
		// A restamp keeps what was recorded against the value: the bytes are
		// the same, so it is the same credential an upstream refused. It still
		// answers the ask for a new value, which it has.
		if !replacedValue {
			return nil
		}
		return txStore.clearSecretRejections(tx, sealed.ProjectID, sealed.ID)
	}); err != nil {
		return err
	}
	*secret = *sealed
	return nil
}

// tokenURLSetByPerson is the PersonSet a write of secret over stored records:
// whether a person set where the value renews (ADR 26-12-14-049 §5). A write
// that keeps the value keeps the record. One by anybody else that replaces it
// is theirs, and a person's is a person's only when it moves the token URL.
func (s *Store) tokenURLSetByPerson(ctx context.Context, stored, secret *model.Secret, replaced bool) (bool, error) {
	if !replaced {
		return stored.PersonSet, nil
	}
	if !model.PersonWrite(ctx) {
		return false, nil
	}
	before, err := s.OpenSecretValue(ctx, stored)
	if err != nil {
		return false, err
	}
	after, err := s.OpenSecretValue(ctx, secret)
	if err != nil {
		return false, err
	}
	if before != nil && after != nil && before.TokenURL == after.TokenURL {
		return stored.PersonSet, nil
	}
	return true, nil
}

// stampedSince reports whether the writer stamped the value's write time
// itself, past what is stored.
func stampedSince(secret, stored *model.Secret) bool {
	if secret.ValueUpdatedAt == nil {
		return false
	}
	return stored == nil || stored.ValueUpdatedAt == nil || secret.ValueUpdatedAt.After(*stored.ValueUpdatedAt)
}

// SecretValueReplaced reports whether an update carries a different credential
// than the row already holds, with the stored row when there is one. A secret
// that does not exist yet, or a write carrying no value at all, replaces
// nothing. A writer that clears what described the old credential (its
// account and plan, ADR 26-11-19-219 §3) asks this first, so handing back the
// value already stored clears nothing.
func (s *Store) SecretValueReplaced(ctx context.Context, secret *model.Secret) (*model.Secret, bool, error) {
	if len(secret.EncryptedValue) == 0 || secret.ID == "" {
		return nil, false, nil
	}
	stored, err := s.GetSecret(ctx, secret.ProjectID, secret.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// Each side may be sealed, sealed by an earlier release, or in the clear,
	// and sealing is not deterministic, so only their plaintexts compare.
	// A stored value that does not open (a row whose key has moved on:
	// PrepareEncryption opens only what it re-seals) has no plaintext to
	// compare, so its bytes are compared instead. A writer handing over a new
	// value then replaces it, which is how such a secret is mended, and one
	// handing back the row it read does not. Refusing the write instead would
	// leave the secret impossible to update, and fail the start that retires
	// an exchange secret it could not read.
	storedPlain, err := s.OpenSecretPlaintext(ctx, stored)
	if err != nil {
		return stored, !bytes.Equal(stored.EncryptedValue, secret.EncryptedValue), nil //nolint:nilerr // a value that does not open is compared as bytes
	}
	written, err := s.OpenSecretPlaintext(ctx, secret)
	if err != nil {
		return nil, false, err
	}
	return stored, !bytes.Equal(storedPlain, written), nil
}

// MarkSecretValueStale makes a secret's current value stale from at, without
// touching the value: an upstream refused it, and the next resolve asks for a
// new one (ADR 26-09-25-122 §3). It reports whether it did: a value written at
// or after writtenBefore is not the one that was refused, and is left alone,
// decided in the write itself so a renewal committing in between cannot be
// marked stale by a report about the value it replaced.
func (s *Store) MarkSecretValueStale(ctx context.Context, projectID, secretID string, at, writtenBefore time.Time) (bool, error) {
	write, err := s.getWrite(ctx)
	if err != nil {
		return false, err
	}
	res := write.Model(&model.Secret{}).
		Where("project_id = ? AND id = ? AND (value_updated_at IS NULL OR value_updated_at < ?)", projectID, secretID, writtenBefore).
		UpdateColumn("value_expires_at", at)
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected > 0, nil
}

// FindPendingRefreshRequest returns the open refresh request on a secret, or
// ErrNotFound. There is at most one: staleness belongs to the secret, not to
// the discobox that noticed it.
func (s *Store) FindPendingRefreshRequest(ctx context.Context, projectID, secretID string) (*model.SecretRefreshRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var req model.SecretRefreshRequest
	err = read.Where("project_id = ? AND secret_id = ? AND status = ?",
		projectID, secretID, model.SecretRefreshStatusPending).
		Order("created_at DESC").First(&req).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &req, nil
}

// CreateSecretRefreshRequest opens a refresh request. A second open one on the
// same secret is a constraint error the caller reads as already open.
//
// The secret is held for share, so that a write that replaces its value and
// answers what waits for it either sees this request or comes first.
func (s *Store) CreateSecretRefreshRequest(ctx context.Context, req *model.SecretRefreshRequest) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockSandboxes(tx, req.ProjectID, lockorder.NoKeyUpdate, req.SandboxID); err != nil {
			return err
		}
		if err := lockIDs(tx, &model.Secret{}, lockorder.Share, req.SecretID); err != nil {
			return err
		}
		if err := tx.Create(req).Error; err != nil {
			return err
		}
		txStore.attentionChanged(req.SandboxID)
		return nil
	})
}

// GetSecretRefreshRequest reads one refresh request of a project.
func (s *Store) GetSecretRefreshRequest(ctx context.Context, projectID, requestID string) (*model.SecretRefreshRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.SecretRefreshRequest](read.Where("project_id = ?", projectID), "id", requestID)
}

// ListSecretRefreshRequests lists a project's refresh requests, oldest first,
// optionally in one status.
func (s *Store) ListSecretRefreshRequests(ctx context.Context, projectID, status string) ([]model.SecretRefreshRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Where("project_id = ?", projectID)
	if status = strings.TrimSpace(status); status != "" {
		query = query.Where("status = ?", status)
	}
	var out []model.SecretRefreshRequest
	err = query.Order("created_at ASC, id ASC").Find(&out).Error
	return out, err
}

// SetRefreshRequestSandbox records the discobox that most recently needed an
// open refresh request's value, so the window's banner follows the work.
//
// The request moves from the discobox that needed it before to this one, and
// both are noted: its approval leaves the one and joins the other.
func (s *Store) SetRefreshRequestSandbox(ctx context.Context, projectID, requestID, sandboxID string) error {
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		open, err := lockOpenRefreshRequest(tx, projectID, requestID, sandboxID)
		if err != nil || open == nil || open.SandboxID == sandboxID {
			return err
		}
		if err := tx.Model(&model.SecretRefreshRequest{}).Where("id = ?", open.ID).Update("sandbox_id", sandboxID).Error; err != nil {
			return err
		}
		txStore.attentionChanged(open.SandboxID, sandboxID)
		return nil
	})
}

// lockOpenRefreshRequest locks one refresh request that is still open, after
// the discobox that waits on it, the one it moves to, if any, and its secret,
// which a writer of a new value holds while it answers what waits. It answers
// nil for a request that is not open.
func lockOpenRefreshRequest(tx *gorm.DB, projectID, requestID, movesTo string) (*model.SecretRefreshRequest, error) {
	read := func(db *gorm.DB) (*model.SecretRefreshRequest, error) {
		var rows []model.SecretRefreshRequest
		if err := db.Where("project_id = ? AND id = ? AND status = ?", projectID, requestID, model.SecretRefreshStatusPending).
			Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
			return nil, err
		}
		return &rows[0], nil
	}
	open, err := read(tx)
	if err != nil || open == nil {
		return nil, err
	}
	if err := lockSandboxes(tx, projectID, lockorder.NoKeyUpdate, open.SandboxID, movesTo); err != nil {
		return nil, err
	}
	if err := lockIDs(tx, &model.Secret{}, lockorder.Share, open.SecretID); err != nil {
		return nil, err
	}
	if open, err = read(tx.Clauses(locking(lockorder.NoKeyUpdate))); err != nil || open == nil {
		return nil, err
	}
	if open.SandboxID != "" && !settled(tx, "sandboxes", open.SandboxID, lockorder.NoKeyUpdate) {
		return nil, errLocksMoved
	}
	return open, nil
}

// AnswerRefreshRequest closes one open refresh request with how it was
// answered. It returns ErrGenerationConflict when the request is no longer
// open: somebody answered first.
func (s *Store) AnswerRefreshRequest(ctx context.Context, projectID, requestID string, answer *model.SecretRefreshAnswer) error {
	return s.closeRefreshRequest(ctx, projectID, requestID, func(open *gorm.DB) *gorm.DB {
		return open.Select("status", "answer", "closed_at").
			Updates(&model.SecretRefreshRequest{Status: model.SecretRefreshStatusAnswered, Answer: answer, ClosedAt: closedAt(answer.AnsweredAt)})
	})
}

// DismissRefreshRequest closes one open refresh request without a value. It
// returns ErrGenerationConflict when the request is no longer open.
func (s *Store) DismissRefreshRequest(ctx context.Context, projectID, requestID string) error {
	return s.closeRefreshRequest(ctx, projectID, requestID, func(open *gorm.DB) *gorm.DB {
		return open.Updates(map[string]any{"status": model.SecretRefreshStatusDismissed, "closed_at": closedAt(time.Now())})
	})
}

// closeRefreshRequest applies closing to one open refresh request and notes
// the discobox it was waiting on. It returns ErrGenerationConflict when the
// request is no longer open.
func (s *Store) closeRefreshRequest(ctx context.Context, projectID, requestID string, closing func(open *gorm.DB) *gorm.DB) error {
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		open, err := lockOpenRefreshRequest(tx, projectID, requestID, "")
		if err != nil {
			return err
		}
		if open == nil {
			return ErrGenerationConflict
		}
		if err := closing(tx.Model(&model.SecretRefreshRequest{}).Where("id = ?", open.ID)).Error; err != nil {
			return err
		}
		txStore.attentionChanged(open.SandboxID)
		return nil
	})
}

// answerRefreshRequestsTx closes every open refresh request on a secret with
// one answer: a new value was written, so none of them is waiting on anything.
func (s *Store) answerRefreshRequestsTx(tx *gorm.DB, projectID, secretID string, answer *model.SecretRefreshAnswer) error {
	open := tx.Model(&model.SecretRefreshRequest{}).
		Where("project_id = ? AND secret_id = ? AND status = ?", projectID, secretID, model.SecretRefreshStatusPending)
	var waiting []string
	if err := open.Session(&gorm.Session{}).Pluck("sandbox_id", &waiting).Error; err != nil {
		return err
	}
	if err := open.Select("status", "answer", "closed_at").
		Updates(&model.SecretRefreshRequest{Status: model.SecretRefreshStatusAnswered, Answer: answer, ClosedAt: closedAt(answer.AnsweredAt)}).Error; err != nil {
		return err
	}
	s.attentionChanged(waiting...)
	return nil
}

// UpdateSecretValueIfUnchanged replaces a secret's encrypted value only if its
// row is still at prevRevision. It is the atomic swap the OAuth
// refresh relies on: a concurrent refresh in another process advances revision,
// so the loser sees zero rows affected (ErrGenerationConflict) and re-reads the
// winner's freshly rotated credential instead of clobbering it with a stale one.
func (s *Store) UpdateSecretValueIfUnchanged(ctx context.Context, secret *model.Secret, prevRevision int64) error {
	sealed, err := s.sealSecretForWrite(ctx, secret)
	if err != nil {
		return err
	}
	write, err := s.getWrite(ctx)
	if err != nil {
		return err
	}
	// The format rides with the value, as on every other value write; one a
	// person set is left alone.
	columns := map[string]any{"encrypted_value": sealed.EncryptedValue, "revision": prevRevision + 1}
	if !sealed.FormatSet {
		columns["format"] = sealed.Format
	}
	result := write.Model(&model.Secret{}).
		Where("project_id = ? AND id = ? AND revision = ?", sealed.ProjectID, sealed.ID, prevRevision).
		Updates(columns)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrGenerationConflict
	}
	sealed.Revision = prevRevision + 1
	*secret = *sealed
	return nil
}

// DeleteSecret deletes a secret with everything that names it. Inside a larger
// transaction, the caller has locked it first, with what else that
// transaction writes (LockSecrets).
func (s *Store) DeleteSecret(ctx context.Context, projectID, secretID string) error {
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		sec, err := firstByID[model.Secret](tx.Where("project_id = ?", projectID), "id", secretID)
		if err != nil {
			return err
		}
		secretID = sec.ID
		if err := txStore.LockSecrets(ctx, projectID, SecretLocks{SecretIDs: []string{secretID}}); err != nil {
			return err
		}
		// Null the encrypted value before the row is deleted below, so the
		// ciphertext is overwritten rather than only unlinked with its row.
		if err := tx.Model(sec).Update("encrypted_value", nil).Error; err != nil {
			return err
		}
		// Its bindings go with it, each with its event, and the sentinels
		// that delivered them, so nothing dangles.
		if _, err := deleteSecretBindingsBySecretTx(tx, projectID, secretID); err != nil {
			return err
		}
		if err := deleteSandboxSecretsBySecret(tx, secretID); err != nil {
			return err
		}
		if err := tx.Where("secret_id = ?", secretID).Delete(&model.SecretPlanObservation{}).Error; err != nil {
			return err
		}
		var waiting []string
		if err := tx.Model(&model.SecretRefreshRequest{}).
			Where("project_id = ? AND secret_id = ? AND status = ?", projectID, secretID, model.SecretRefreshStatusPending).
			Pluck("sandbox_id", &waiting).Error; err != nil {
			return err
		}
		if err := deleteMatching(tx, &model.SecretRefreshRequest{}, "project_id = ? AND secret_id = ? AND status = ?", projectID, secretID, model.SecretRefreshStatusPending); err != nil {
			return err
		}
		txStore.attentionChanged(waiting...)
		if err := txStore.clearSecretRejections(tx, projectID, secretID); err != nil {
			return err
		}
		return tx.Delete(sec).Error
	})
}

// CreateSecretRequest files a request. One for a sandbox is filed under the
// project lock and refused once the sandbox is archived, being deleted or gone,
// as an API access request is: the archive or delete that closes its open
// requests (DenySandboxOpenRequestsTx) takes the same lock, so no request is
// filed after it to wait on an agent that is gone.
func (s *Store) CreateSecretRequest(ctx context.Context, req *model.SecretRequest) error {
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		if req.SandboxID != "" {
			if err := lockProject(tx, req.ProjectID); err != nil {
				return err
			}
			if err := lockSandboxes(tx, req.ProjectID, lockorder.NoKeyUpdate, req.SandboxID); err != nil {
				return err
			}
			box, err := firstByID[model.Sandbox](tx.Where("project_id = ?", req.ProjectID), "id", req.SandboxID)
			if err != nil {
				return err
			}
			if box.DesiredState == model.DesiredStateDeleted || box.DesiredState == model.DesiredStateArchived {
				return apperrors.NewStatusError(http.StatusConflict, "an archived or deleting sandbox cannot request a credential")
			}
		}
		if err := tx.Create(req).Error; err != nil {
			return err
		}
		txStore.attentionChanged(req.SandboxID)
		return nil
	})
}

// FindPendingAgentCredentialRequests returns the open protocol-originated
// requests that ask exactly what ask does, newest first: the same sandbox,
// credential name, variable (or none), lifetime and parts, with the same
// routes in each (ADR 26-11-02-022 §4). Approving either of two such asks
// grants the same thing, so a retry reuses the first. Routes — each host
// asked for being one — are compared as a set (ADR 26-10-02-393 §3). The
// policies a part was asked by and the justification are left out: they do
// not change what approval grants, so a retry relabeled is still a retry.
//
// It keys on what is asked rather than on the secret the way the reactive
// path does, because a protocol request names no secret: choosing one is
// part of the approval.
func (s *Store) FindPendingAgentCredentialRequests(ctx context.Context, ask *model.SecretRequest) ([]model.SecretRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var found []model.SecretRequest
	err = read.Where("project_id = ? AND sandbox_id = ? AND name = ? AND env_name = ? AND ttl_seconds = ? AND use_asked = ? AND use_add = ? AND delegate_asked = ? AND status = ?",
		ask.ProjectID, ask.SandboxID, ask.Name, ask.EnvName, ask.TTL, ask.Use.Asked, ask.Use.Add, ask.Delegate.Asked, model.SecretRequestStatusPending).
		Order("created_at DESC").Find(&found).Error
	if err != nil {
		return nil, err
	}
	out := found[:0]
	for _, req := range found {
		if model.SameRouteSet(req.Use.Routes, ask.Use.Routes) && model.SameRouteSet(req.Delegate.Routes, ask.Delegate.Routes) {
			out = append(out, req)
		}
	}
	return out, nil
}

func (s *Store) GetSecretRequest(ctx context.Context, projectID, requestID string) (*model.SecretRequest, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	return firstByID[model.SecretRequest](read.Where("project_id = ?", projectID), "id", requestID)
}

// SecretRequestListOption narrows what a listing of secret requests answers
// with.
type SecretRequestListOption func(*secretRequestListOptions)

type secretRequestListOptions struct {
	owner string
}

// OwnedBy lists only the requests a discobox owns: those filed by a discobox
// it created (ADR 26-09-30-782 §2). A request no discobox filed, or whose
// discobox is gone, has no owner and is never listed.
func OwnedBy(sandboxID string) SecretRequestListOption {
	return func(options *secretRequestListOptions) { options.owner = sandboxID }
}

// ListSecretRequests returns a project's secret requests, optionally filtered to
// a single status.
func (s *Store) ListSecretRequests(ctx context.Context, projectID, status string, listOptions ...SecretRequestListOption) ([]model.SecretRequest, error) {
	var options secretRequestListOptions
	for _, option := range listOptions {
		if option != nil {
			option(&options)
		}
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	query := read.Where("project_id = ?", projectID)
	if status = strings.TrimSpace(status); status != "" {
		query = query.Where("status = ?", status)
	}
	if options.owner != "" {
		query = query.Where("sandbox_id IN (?)", read.Model(&model.Sandbox{}).Select("id").
			Where("project_id = ? AND parent_sandbox_id = ?", projectID, options.owner))
	}
	var out []model.SecretRequest
	err = query.Order("created_at ASC").Find(&out).Error
	return out, err
}

// UpdateSecretRequestIfPending atomically transitions a SecretRequest out of
// pending status. It returns ErrGenerationConflict if the request is no longer
// pending (concurrent approve or deny beat this caller).
func (s *Store) UpdateSecretRequestIfPending(ctx context.Context, req *model.SecretRequest) error {
	if req.Status != model.SecretRequestStatusPending && req.DecidedAt == nil {
		req.DecidedAt = closedAt(time.Now())
	}
	return s.inSandboxTx(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockSandboxes(tx, req.ProjectID, lockorder.NoKeyUpdate, req.SandboxID); err != nil {
			return err
		}
		result := tx.Model(&model.SecretRequest{}).
			Where("project_id = ? AND id = ? AND status = ?", req.ProjectID, req.ID, model.SecretRequestStatusPending).
			Select("*").
			Updates(req)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrGenerationConflict
		}
		txStore.attentionChanged(req.SandboxID)
		return nil
	})
}

// AnswerOpenRefreshRequests closes every open refresh request on a secret
// with the answer given, for a writer that knows more about the value than an
// ordinary update does.
func (s *Store) AnswerOpenRefreshRequests(ctx context.Context, projectID, secretID string, answer *model.SecretRefreshAnswer) error {
	return s.RestartingTransaction(ctx, func(txStore *Store, tx *gorm.DB) error {
		if err := lockSecrets(tx, projectID, secretScope{
			SecretLocks: SecretLocks{SecretIDs: []string{secretID}},
			strength:    lockorder.NoKeyUpdate, requests: true,
		}); err != nil {
			return err
		}
		return txStore.answerRefreshRequestsTx(tx, projectID, secretID, answer)
	})
}

// denySandboxSecretRequestsTx closes a sandbox's open secret requests as
// denied by system, each part with it (DenySandboxOpenRequestsTx).
func denySandboxSecretRequestsTx(tx *gorm.DB, projectID, sandboxID string) error {
	if err := lockMatching(tx, &model.SecretRequest{}, lockorder.NoKeyUpdate,
		"project_id = ? AND sandbox_id = ? AND status = ?", projectID, sandboxID, model.SecretRequestStatusPending); err != nil {
		return err
	}
	return tx.Model(&model.SecretRequest{}).
		Where("project_id = ? AND sandbox_id = ? AND status = ?",
			projectID, sandboxID, model.SecretRequestStatusPending).
		Updates(map[string]any{
			"status": model.SecretRequestStatusDenied, "decided_at": closedAt(time.Now()), "decided_by": model.SecretBindingActorSystem,
			"use_outcome":      gorm.Expr("CASE WHEN use_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
			"delegate_outcome": gorm.Expr("CASE WHEN delegate_asked THEN ? ELSE '' END", model.SecretRequestPartDenied),
		}).Error
}

// closedAt is when a request was decided or a refresh closed, in UTC: the
// refresh trail bounds its reads by it, and SQLite compares times as text.
func closedAt(at time.Time) *time.Time {
	at = at.UTC()
	return &at
}
