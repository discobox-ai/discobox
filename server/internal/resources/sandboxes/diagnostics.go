package sandboxes

import (
	"context"
	"encoding/json"
	"fmt"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// ListSandboxDiagnostics lists what the sandbox's pool recorded each time a
// power operation on it failed or stalled (ADR 26-12-12-243 §5).
func (s *Service) ListSandboxDiagnostics(ctx context.Context, projectID, sandboxID string) ([]services.SandboxDiagnosticSummary, error) {
	if _, err := s.store.GetSandbox(ctx, projectID, sandboxID); err != nil {
		return nil, apperrors.NotFound(err, "sandbox not found")
	}
	diagnostics, err := s.store.ListSandboxDiagnostics(ctx, projectID, sandboxID)
	if err != nil {
		return nil, err
	}
	summaries := make([]services.SandboxDiagnosticSummary, 0, len(diagnostics))
	for _, diagnostic := range diagnostics {
		summary := services.SandboxDiagnosticSummary{
			ID:          diagnostic.ID,
			OperationId: diagnostic.OperationID,
			Operation:   diagnostic.Operation,
			Outcome:     serverapi.SandboxDiagnosticSummaryOutcome(diagnostic.Outcome),
			At:          diagnostic.At,
			ReceivedAt:  diagnostic.ReceivedAt,
			First:       diagnostic.First,
		}
		if diagnostic.Step != "" {
			summary.Step = serverapi.NewOptString(diagnostic.Step)
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// GetSandboxDiagnostic returns one of the sandbox's diagnostic snapshots.
func (s *Service) GetSandboxDiagnostic(ctx context.Context, projectID, sandboxID, diagnosticID string) (*services.SandboxDiagnostic, error) {
	diagnostic, err := s.store.GetSandboxDiagnostic(ctx, projectID, sandboxID, diagnosticID)
	if err != nil {
		return nil, apperrors.NotFound(err, "diagnostic snapshot not found")
	}
	var document services.SandboxDiagnostic
	if err := json.Unmarshal(diagnostic.Document, &document); err != nil {
		return nil, fmt.Errorf("decode sandbox diagnostic: %w", err)
	}
	return &document, nil
}
