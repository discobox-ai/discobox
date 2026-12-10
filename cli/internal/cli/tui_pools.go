package cli

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// Pools is one server's pools for the project, oldest first, with the project's
// default marked — the same listing `discobox pool list` reads, and the pools
// `discobox run --pool` resolves against.
func (d *apiDataSource) Pools(ctx context.Context, server string) ([]tui.Pool, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	sorted, defaultID, err := d.projectPools(ctx)
	if err != nil {
		return nil, err
	}
	pools := make([]tui.Pool, 0, len(sorted))
	for _, pool := range sorted {
		pools = append(pools, tui.Pool{
			ID:       pool.ID,
			Name:     strings.TrimSpace(pool.Name),
			Platform: strings.TrimSpace(pool.Platform.Or("")),
			Default:  pool.ID == defaultID,
		})
	}
	return pools, nil
}

// PoolSnapshots is every pool of the server's project, oldest first, each
// with what it holds, builds and failed to build (ADR 26-11-17-316 §7).
func (d *apiDataSource) PoolSnapshots(ctx context.Context, server string) (string, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return "", err
	}
	pools, defaultID, err := d.projectPools(ctx)
	if err != nil {
		return "", err
	}
	if len(pools) == 0 {
		return "This project has no pools.", nil
	}
	var out strings.Builder
	now := time.Now()
	for i, pool := range pools {
		if i > 0 {
			out.WriteString("\n\n")
		}
		if err := writePoolSnapshotsCard(&out, pool, pool.ID == defaultID, now); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

// StartedFrom is what one box's container or machine was made from — a
// snapshot, by its key and the plan its pool lists it under, or the base —
// followed by its pool's snapshots, where the next box of the same plan is
// seen building or failing. A pool that cannot be read is said to be, rather
// than taken as one that lists nothing.
func (d *apiDataSource) StartedFrom(ctx context.Context, server, sandboxID string) (string, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return "", err
	}
	res, err := d.client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: d.projectID, SandboxId: sandboxID})
	if err != nil {
		return "", err
	}
	sandbox, err := expectResponse[apimodel.Sandbox](res)
	if err != nil {
		return "", err
	}
	pool, poolErr := readSandboxPool(ctx, d.client, d.projectID, *sandbox)
	var out strings.Builder
	writeStartedFrom(&out, *sandbox, pool, poolErr)
	if pool != nil {
		out.WriteString("\n\n")
		if err := writePoolSnapshotsCard(&out, *pool, false, time.Now()); err != nil {
			return "", err
		}
	}
	return out.String(), nil
}

// projectPools is the project's pools, oldest first, and its default pool's
// ID: the one listing every pool read of the console's starts from. The
// default is a property of the project rather than of the pool, so it takes
// a request of its own.
func (d *apiDataSource) projectPools(ctx context.Context) ([]apimodel.Pool, string, error) {
	res, err := d.client.ListPools(ctx, apiclientgen.ListPoolsParams{ProjectId: d.projectID})
	if err != nil {
		return nil, "", err
	}
	body, err := expectResponse[apimodel.ListPoolsBody](res)
	if err != nil {
		return nil, "", err
	}
	defaultID, err := d.app.defaultPoolID(ctx, d.client, d.projectID)
	if err != nil {
		return nil, "", err
	}
	sorted := append([]apimodel.Pool(nil), body.GetPools()...)
	// Oldest first, ties by ID, so pools made in the same second keep one order.
	slices.SortFunc(sorted, func(a, b apimodel.Pool) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
	})
	return sorted, defaultID, nil
}
