package pools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

const (
	// A snapshot's operation is in its sandbox's every event, so it is held to
	// what a power operation's kind is (PoolPowerOperation.kind).
	maxDiagnosticNameBytes = 64
	maxDiagnosticStepBytes = 256
	// maxDiagnosticLoggedErrorBytes bounds the operation's error in the
	// server's log.
	maxDiagnosticLoggedErrorBytes = 1 << 10
)

// ReportSandboxDiagnostic records a diagnostic snapshot a pool agent took of a
// sandbox it hosts (ADR 26-12-12-243 §4). Each refusal the pool agent is to
// stop on has a problem type of its own; it asks again after anything else.
//
// The snapshot is logged once, without its guest section: that is the
// sandbox's content, and a server's log travels further than its database.
func (s *Service) ReportSandboxDiagnostic(ctx context.Context, poolID string, input services.SandboxDiagnostic) error {
	poolID = strings.TrimSpace(poolID)
	if poolID == "" {
		return apperrors.NewStatusError(http.StatusBadRequest, "poolId is required")
	}
	principal, ok := auth.PrincipalFromContext(ctx)
	if !ok || principal.Type != auth.PrincipalTypePool || principal.PoolID != poolID {
		return apperrors.NewStatusError(http.StatusForbidden, "pool agent is not authorized to report sandbox diagnostics")
	}
	pool, err := s.store.GetPoolByID(ctx, poolID)
	if err != nil {
		return apperrors.NotFound(err, "pool not found")
	}
	input.ServerVersion = serverapi.NewOptString(version.String())
	// The row keeps the time as it was sent: the API's own encoding, which the
	// document goes through, keeps seconds.
	at := input.At
	document, err := cleanDiagnostic(&input)
	if err != nil {
		return invalidDiagnostic(err.Error())
	}
	operation := input.Operation
	switch {
	case !sandboxdiagnostic.ValidID(input.ID):
		return invalidDiagnostic("id is not a ULID")
	case input.SandboxId == "":
		return invalidDiagnostic("sandboxId is required")
	case at.IsZero():
		return invalidDiagnostic("at is required")
	case operation.ID == "" || len(operation.ID) > maxDiagnosticNameBytes:
		return invalidDiagnostic("operation.id is required and at most 64 bytes")
	case operation.Kind == "" || len(operation.Kind) > maxDiagnosticNameBytes:
		return invalidDiagnostic("operation.kind is required and at most 64 bytes")
	}
	step := truncateBytes(operation.Step.Or(""), maxDiagnosticStepBytes)
	recorded, err := s.store.RecordSandboxDiagnostic(ctx, &model.SandboxDiagnostic{
		ID:          input.ID,
		ProjectID:   pool.ProjectID,
		SandboxID:   input.SandboxId,
		PoolID:      poolID,
		OperationID: operation.ID,
		Operation:   operation.Kind,
		Outcome:     string(operation.Outcome),
		Step:        step,
		At:          at,
		ReceivedAt:  time.Now(),
		First:       input.First,
		Document:    document,
	})
	switch {
	case errors.Is(err, store.ErrNotFound):
		return apperrors.StatusError{
			Status: http.StatusConflict, Message: "the pool does not host this sandbox",
			Cause: err, Type: sandboxdiagnostic.ErrorTypeNotHosted,
		}
	case errors.Is(err, store.ErrDiagnosticTaken):
		return invalidDiagnostic(err.Error())
	case err != nil:
		return err
	}
	if recorded {
		slog.WarnContext(ctx, "sandbox power operation "+string(operation.Outcome),
			"sandbox_id", input.SandboxId, "pool_id", poolID,
			"operation", operation.Kind, "operation_id", operation.ID,
			"outcome", string(operation.Outcome), "step", step, "diagnostic_id", input.ID,
			"error", truncateBytes(operation.Message.Or(""), maxDiagnosticLoggedErrorBytes))
	}
	return nil
}

func invalidDiagnostic(message string) error {
	return apperrors.StatusError{
		Status: http.StatusBadRequest, Message: "invalid diagnostic snapshot: " + message,
		Type: sandboxdiagnostic.ErrorTypeInvalid,
	}
}

// cleanDiagnostic removes the control characters from every string of a
// snapshot, in place, and returns it serialized. The strings hold what a
// guest and a provider wrote, and a terminal would act on their escapes.
func cleanDiagnostic(diagnostic *services.SandboxDiagnostic) ([]byte, error) {
	encoded, err := json.Marshal(diagnostic)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var document any
	if err := decoder.Decode(&document); err != nil {
		return nil, err
	}
	cleaned, err := json.Marshal(cleanStrings(document))
	if err != nil {
		return nil, err
	}
	var out services.SandboxDiagnostic
	if err := json.Unmarshal(cleaned, &out); err != nil {
		return nil, fmt.Errorf("decode the cleaned snapshot: %w", err)
	}
	*diagnostic = out
	return cleaned, nil
}

func cleanStrings(value any) any {
	switch value := value.(type) {
	case string:
		return strings.Map(func(r rune) rune {
			if r < 0x20 && r != '\t' && r != '\n' || r >= 0x7f && r <= 0x9f {
				return -1
			}
			return r
		}, value)
	case []any:
		for i := range value {
			value[i] = cleanStrings(value[i])
		}
	case map[string]any:
		for key := range value {
			value[key] = cleanStrings(value[key])
		}
	}
	return value
}

// truncateBytes is the start of text, at most limit bytes, cut between
// characters.
func truncateBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}
