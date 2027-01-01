package handlers

import (
	"context"
	"errors"
	"slices"
	"testing"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/sandboxmeta"
	"github.com/discobox-ai/discobox/server/internal/model"
	svcapi "github.com/discobox-ai/discobox/server/internal/services"
)

// usageSandboxService has the sandboxes "used", with a stored usage, and
// "unused", without, and records each usage lookup.
type usageSandboxService struct {
	svcapi.SandboxService
	err     error
	lookups [][]string
}

func (s *usageSandboxService) ListSandboxes(context.Context, string, string, []string, []sandboxmeta.Selector, string) ([]model.Sandbox, error) {
	return []model.Sandbox{{ID: "used", ProjectID: "project-1"}, {ID: "unused", ProjectID: "project-1"}}, nil
}

func (s *usageSandboxService) GetSandbox(_ context.Context, _, id string) (*model.Sandbox, error) {
	return &model.Sandbox{ID: id, ProjectID: "project-1"}, nil
}

func (s *usageSandboxService) UpgradeBasis(context.Context, string) (svcapi.SandboxUpgradeBasis, error) {
	return svcapi.SandboxUpgradeBasis{}, nil
}

func (s *usageSandboxService) SandboxModelUsage(_ context.Context, ids ...string) (map[string]model.RawJSON, error) {
	s.lookups = append(s.lookups, ids)
	if s.err != nil {
		return nil, s.err
	}
	return map[string]model.RawJSON{"used": model.RawJSON(`{"models":[{"model":"m","requests":3}]}`)}, nil
}

func (s *usageSandboxService) SandboxReports(context.Context, string) (model.SandboxReports, error) {
	return model.SandboxReports{}, nil
}

func (s *usageSandboxService) ListSandboxReports(context.Context, ...string) (map[string]model.SandboxReports, error) {
	return nil, nil
}

func listUsage(t *testing.T, service *usageSandboxService) []apimodel.Sandbox {
	t.Helper()
	res, err := New(svcapi.Services{Sandboxes: service}).ListSandboxes(t.Context(), serverapi.ListSandboxesParams{ProjectId: "project-1"})
	if err != nil {
		t.Fatal(err)
	}
	body, ok := res.(*apimodel.ListSandboxesBody)
	if !ok || len(body.Sandboxes) != 2 {
		t.Fatalf("listing = %#v", res)
	}
	return body.Sandboxes
}

// A listing serves each sandbox its own usage from one lookup, and a read of
// one sandbox serves its usage too.
func TestSandboxesAreServedTheirModelUsage(t *testing.T) {
	service := &usageSandboxService{}
	listed := listUsage(t, service)
	if usage, ok := listed[0].Usage.Get(); !ok || usage.Total.Requests != 3 {
		t.Errorf("usage of the used sandbox = %+v (set %v)", usage, ok)
	}
	if listed[1].Usage.Set {
		t.Errorf("the unused sandbox was served a usage: %+v", listed[1].Usage)
	}
	if len(service.lookups) != 1 || !slices.Equal(service.lookups[0], []string{"used", "unused"}) {
		t.Errorf("usage lookups of a listing = %v, want one for both sandboxes", service.lookups)
	}

	res, err := New(svcapi.Services{Sandboxes: service}).GetSandbox(t.Context(), serverapi.GetSandboxParams{ProjectId: "project-1", SandboxId: "used"})
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := res.(*apimodel.Sandbox); !ok || got.Usage.Value.Total.Requests != 3 {
		t.Errorf("read of the used sandbox = %#v", res)
	}
}

// A failed usage lookup does not fail the request: the sandboxes are served
// without usage.
func TestAFailedModelUsageLookupStillServesTheSandboxes(t *testing.T) {
	for _, sandbox := range listUsage(t, &usageSandboxService{err: errors.New("disk I/O error")}) {
		if sandbox.Usage.Set {
			t.Errorf("%s was served a usage", sandbox.ID)
		}
	}
}
