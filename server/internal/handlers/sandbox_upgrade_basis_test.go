package handlers

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
	svcapi "github.com/discobox-ai/discobox/server/internal/services"
)

// basisSandboxService lists no sandboxes and answers UpgradeBasis with basis.
type basisSandboxService struct {
	svcapi.SandboxService
	basis func(context.Context) error
}

func (s basisSandboxService) ListSandboxes(context.Context, string, string, []string, []sandboxmeta.Selector, string) ([]model.Sandbox, error) {
	return nil, nil
}

func (s basisSandboxService) UpgradeBasis(ctx context.Context, _ string) (svcapi.SandboxUpgradeBasis, error) {
	return svcapi.SandboxUpgradeBasis{}, s.basis(ctx)
}

func (s basisSandboxService) SandboxModelUsage(context.Context, ...string) (map[string]model.RawJSON, error) {
	return nil, nil
}

func (s basisSandboxService) SandboxReports(context.Context, string) (model.SandboxReports, error) {
	return model.SandboxReports{}, nil
}

func (s basisSandboxService) ListSandboxReports(context.Context, ...string) (map[string]model.SandboxReports, error) {
	return nil, nil
}

// listLog lists sandboxes under ctx and returns what the handler logged.
func listLog(ctx context.Context, t *testing.T, basis func(context.Context) error) string {
	t.Helper()
	var out bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	h := New(svcapi.Services{Sandboxes: basisSandboxService{basis: basis}})
	if _, err := h.ListSandboxes(ctx, serverapi.ListSandboxesParams{ProjectId: "project-1"}); err != nil {
		t.Fatalf("list sandboxes: %v", err)
	}
	return out.String()
}

// A client that hangs up during the lookup is not a lookup failure. SQLite
// reports the canceled statement as its own error, which does not wrap
// context.Canceled.
func TestAListingWhoseClientHungUpLogsNoUpgradeBasisWarning(t *testing.T) {
	for _, lookupErr := range []error{context.Canceled, errors.New("interrupted (9)")} {
		t.Run(lookupErr.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			logged := listLog(ctx, t, func(context.Context) error {
				cancel()
				return lookupErr
			})
			if logged != "" {
				t.Fatalf("a hung-up listing logged:\n%s", logged)
			}
		})
	}
}

func TestAListingWhoseUpgradeBasisFailsLogsAWarning(t *testing.T) {
	logged := listLog(t.Context(), t, func(context.Context) error { return errors.New("disk I/O error") })
	if !strings.Contains(logged, "level=WARN") || !strings.Contains(logged, "disk I/O error") {
		t.Fatalf("a failed lookup logged %q, want a WARN naming the error", logged)
	}
}
