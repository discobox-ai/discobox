package cli

import (
	"context"
	"sort"
	"strings"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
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
	// The server's listing carries each pool's provider instance by ID only
	// (store.ListPools preloads nothing), so the names come from the
	// project's instance listing, the one the create form reads. A caller
	// refused that listing still gets its pools, with the IDs.
	names, err := d.providerNames(ctx)
	if err != nil {
		return nil, err
	}
	pools := make([]tui.Pool, 0, len(sorted))
	for _, pool := range sorted {
		out := toTUIPool(pool, defaultID)
		if out.Provider == "" {
			out.Provider = names[pool.ProviderInstanceId]
		}
		pools = append(pools, out)
	}
	return pools, nil
}

// providerNames is the project's provider instances' names by ID, already
// made safe to draw, or none for a caller refused the listing.
func (d *apiDataSource) providerNames(ctx context.Context) (map[string]string, error) {
	providers, err := d.listProviderInstances(ctx)
	if isForbidden(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make(map[string]string, len(providers))
	for _, p := range providers {
		names[p.ID] = p.Name
	}
	return names, nil
}

// toTUIPool is a pool as the console draws it. Every text in it came from the
// server and is only ever drawn, so it is made safe to draw here, once, the
// way the file listing's names are (tui_files.go).
func toTUIPool(pool apimodel.Pool, defaultID string) tui.Pool {
	out := tui.Pool{
		ID:           pool.ID,
		Name:         terminalSafe(strings.TrimSpace(pool.Name)),
		Platform:     terminalSafe(strings.TrimSpace(pool.Platform.Or(""))),
		Default:      pool.ID == defaultID,
		State:        terminalSafe(string(pool.State)),
		Ready:        pool.Ready,
		Removing:     pool.DesiredState == apiclientgen.PoolDesiredStateDeleted,
		ProviderID:   terminalSafe(pool.ProviderInstanceId),
		Message:      sandboxcreate.OneLine(pool.ErrorMessage.Or("")),
		CPUVCPUs:     pool.CpuVcpus,
		MemoryBytes:  pool.MemoryBytes,
		StorageBytes: pool.StorageBytes,
	}
	if provider, ok := pool.ProviderInstance.Get(); ok {
		out.Provider = terminalSafe(strings.TrimSpace(provider.Name))
	}
	return out
}

// ProviderInstances is one server's provider instances for the project, the
// listing `discobox admin provider ls` reads, for the Pools page's create
// form (ADR 26-12-15-029 §3).
func (d *apiDataSource) ProviderInstances(ctx context.Context, server string) ([]tui.ProviderInstance, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return nil, err
	}
	return d.listProviderInstances(ctx)
}

// listProviderInstances reads the project's provider instances on a data
// source already on its server.
func (d *apiDataSource) listProviderInstances(ctx context.Context) ([]tui.ProviderInstance, error) {
	res, err := d.client.ListSandboxProviderInstances(ctx, apiclientgen.ListSandboxProviderInstancesParams{ProjectId: d.projectID})
	if err != nil {
		return nil, err
	}
	body, err := expectResponse[apimodel.ListSandboxProviderInstancesBody](res)
	if err != nil {
		return nil, err
	}
	providers := make([]tui.ProviderInstance, 0, len(body.GetProviders()))
	for _, provider := range body.GetProviders() {
		name := strings.TrimSpace(provider.Name)
		if name == "" {
			name = provider.ID
		}
		providers = append(providers, tui.ProviderInstance{
			ID:       provider.ID,
			Name:     terminalSafe(name),
			Type:     terminalSafe(provider.Type),
			Disabled: provider.Disabled,
		})
	}
	return providers, nil
}

// CreatePool is `discobox admin pool create` from the Pools page: a name, a
// provider instance, the sandbox OS, and only the sizes given, so the
// provider's default holds for the rest.
func (d *apiDataSource) CreatePool(ctx context.Context, server string, pool tui.NewPool) (tui.Pool, error) {
	d, err := d.on(ctx, server)
	if err != nil {
		return tui.Pool{}, err
	}
	body := &apimodel.CreatePoolBody{Name: pool.Name, ProviderInstanceId: pool.ProviderID}
	if pool.SandboxOS != "" {
		body.SetSandboxOs(apiclientgen.NewOptCreatePoolBodySandboxOs(apiclientgen.CreatePoolBodySandboxOs(pool.SandboxOS)))
	}
	if pool.CPUVCPUs > 0 {
		body.SetCpuVcpus(apiclientgen.NewOptFloat64(pool.CPUVCPUs))
	}
	if pool.MemoryBytes > 0 {
		body.SetMemoryBytes(apiclientgen.NewOptInt64(pool.MemoryBytes))
	}
	if pool.StorageBytes > 0 {
		body.SetStorageBytes(apiclientgen.NewOptInt64(pool.StorageBytes))
	}
	res, err := d.client.CreatePool(ctx, body, apiclientgen.CreatePoolParams{ProjectId: d.projectID})
	if err != nil {
		return tui.Pool{}, err
	}
	created, err := expectResponse[apimodel.Pool](res)
	if err != nil {
		return tui.Pool{}, err
	}
	return toTUIPool(*created, ""), nil
}

// UpdatePool is `discobox admin pool update`, sending only what the edit set.
func (d *apiDataSource) UpdatePool(ctx context.Context, server, poolID string, update tui.PoolUpdate) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	body := &apimodel.UpdatePoolBody{}
	if update.Name != nil {
		body.SetName(apiclientgen.NewOptString(*update.Name))
	}
	if update.CPUVCPUs != nil {
		body.SetCpuVcpus(apiclientgen.NewOptFloat64(*update.CPUVCPUs))
	}
	if update.MemoryBytes != nil {
		body.SetMemoryBytes(apiclientgen.NewOptInt64(*update.MemoryBytes))
	}
	if update.StorageBytes != nil {
		body.SetStorageBytes(apiclientgen.NewOptInt64(*update.StorageBytes))
	}
	res, err := d.client.UpdatePool(ctx, body, apiclientgen.UpdatePoolParams{ProjectId: d.projectID, PoolId: poolID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Pool](res)
	return err
}

// DeletePool is `discobox admin pool rm` for one pool.
func (d *apiDataSource) DeletePool(ctx context.Context, server, poolID string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.DeletePool(ctx, apiclientgen.DeletePoolParams{ProjectId: d.projectID, PoolId: poolID})
	if err != nil {
		return err
	}
	return expectNoContent[apiclientgen.DeletePoolNoContent](res)
}

// SetDefaultPool is `discobox admin pool set-default`.
func (d *apiDataSource) SetDefaultPool(ctx context.Context, server, poolID string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.SetDefaultPool(ctx, apiclientgen.SetDefaultPoolParams{ProjectId: d.projectID, PoolId: poolID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Project](res)
	return err
}

// UnsetDefaultPool is `discobox admin pool unset-default`, for the pool the
// page shows as the default. The server refuses to delete the default pool,
// so this is the step before removing it.
func (d *apiDataSource) UnsetDefaultPool(ctx context.Context, server, poolID string) error {
	d, err := d.on(ctx, server)
	if err != nil {
		return err
	}
	res, err := d.client.UnsetDefaultPool(ctx, apiclientgen.UnsetDefaultPoolParams{ProjectId: d.projectID, PoolId: poolID})
	if err != nil {
		return err
	}
	_, err = expectResponse[apimodel.Project](res)
	return err
}

// PoolSnapshots is every pool of the server's project, oldest first, each
// with what it holds, builds and failed to build, or why it did not say (ADR
// 27-01-01-163 §3).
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
	reads := readEachPoolSnapshots(ctx, d.client, d.projectID, pools)
	now := time.Now()
	for i, pool := range pools {
		if i > 0 {
			out.WriteString("\n\n")
		}
		if err := writePoolSnapshotsCard(&out, pool, reads[i], pool.ID == defaultID, now); err != nil {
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
	var read poolSnapshotsRead
	if pool != nil {
		read = readPoolSnapshots(ctx, d.client, d.projectID, *pool)
	}
	var out strings.Builder
	writeStartedFrom(&out, *sandbox, pool, poolErr, read)
	if pool != nil {
		out.WriteString("\n\n")
		if err := writePoolSnapshotsCard(&out, *pool, read, false, time.Now()); err != nil {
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
	defaultID, err := d.app.listedDefaultPoolID(ctx, d.client, d.projectID)
	if err != nil {
		return nil, "", err
	}
	sorted := append([]apimodel.Pool(nil), body.GetPools()...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].CreatedAt.Before(sorted[j].CreatedAt) })
	return sorted, defaultID, nil
}
