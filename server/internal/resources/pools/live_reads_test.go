package pools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	poolapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// liveReadPoolProvider is a pool that answers a live read, or fails it.
type liveReadPoolProvider struct {
	stubPoolProvider
	err error
}

func (p *liveReadPoolProvider) PoolSnapshots(context.Context, *model.Pool) (*poolapimodel.PoolSnapshots, error) {
	if p.err != nil {
		return nil, p.err
	}
	var snapshots poolapimodel.PoolSnapshots
	return &snapshots, snapshots.UnmarshalJSON([]byte(`{"held":[],"building":[],"failed":[{"key":"k1","failedAt":"` + time.Now().UTC().Format(time.RFC3339) + `","retryAfter":"2027-01-01T12:00:00Z","error":"SECRET"}]}`))
}

func (p *liveReadPoolProvider) PoolProcesses(context.Context, *model.Pool) (*poolapimodel.PoolProcesses, error) {
	if p.err != nil {
		return nil, p.err
	}
	return &poolapimodel.PoolProcesses{Sandboxes: []poolapimodel.SandboxProcesses{{SandboxId: "box-a"}}}, nil
}

// A live read hands on what the pool answers, with a failure's text withheld
// from a viewer. A pool that does not answer is an error that names it, and one
// whose agent is from before the reads says to upgrade it.
func TestLiveReadsAnswerForThePool(t *testing.T) {
	ctx := t.Context()
	appStore, _ := newPoolReconcilerTestStore(t)
	provider := &liveReadPoolProvider{}
	manager := sandbox.NewProviderManager(appStore)
	manager.RegisterProvider("hosted", provider)
	if err := appStore.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "provider-1", ProjectID: "project-1", Type: "hosted", Name: "hosted"}); err != nil {
		t.Fatal(err)
	}
	if err := appStore.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "project-1", PoolManifest: model.PoolManifest{Name: "pool-1", ProviderInstanceID: "provider-1"}}); err != nil {
		t.Fatal(err)
	}
	svc := NewService(appStore, manager, NewControlPlane(appStore, manager, nil), &recordedDelivery{}, sandbox.EndpointPolicy{})

	for role, want := range map[string]string{model.ProjectRoleView: services.FailureTextWithheld, model.ProjectRoleMember: "SECRET"} {
		reader := auth.WithPrincipal(ctx, auth.Principal{Type: auth.PrincipalTypePerson, UserID: model.PersonUserPrefix + "a:b", ProjectRole: role})
		snapshots, err := svc.PoolSnapshots(reader, "project-1", "pool-1")
		if err != nil || snapshots.Failed[0].Error.Or("") != want {
			t.Errorf("%s: snapshots = %+v, %v; want the error %q", role, snapshots, err, want)
		}
	}
	if processes, err := svc.PoolProcesses(ctx, "project-1", "pool-1"); err != nil || len(processes.Sandboxes) != 1 {
		t.Errorf("processes = %+v, %v", processes, err)
	}
	if _, err := svc.PoolSnapshots(ctx, "project-1", "pool-none"); statusOf(err) != http.StatusNotFound {
		t.Errorf("no such pool = %v, want 404", err)
	}
	for _, tc := range []struct {
		err    error
		status int
		says   string
	}{
		{errors.New("dial tcp: refused"), http.StatusServiceUnavailable, "pool-1 could not be asked"},
		{fmt.Errorf("read the snapshots: %w", context.DeadlineExceeded), http.StatusServiceUnavailable, "pool-1 did not answer within 10s"},
		{apperrors.NewStatusError(http.StatusInternalServerError, "list the pool's snapshots: the image store is away"), http.StatusInternalServerError, "list the pool's snapshots: the image store is away"},
		{fmt.Errorf("no route: %w", sandbox.ErrPoolAgentUnsupported), http.StatusConflict, "upgrade the pool"},
	} {
		provider.err = tc.err
		_, snapshotsErr := svc.PoolSnapshots(ctx, "project-1", "pool-1")
		_, processesErr := svc.PoolProcesses(ctx, "project-1", "pool-1")
		for _, err := range []error{snapshotsErr, processesErr} {
			if statusOf(err) != tc.status || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("%v answered %v, want %d saying %q", tc.err, err, tc.status, tc.says)
			}
		}
	}
}
