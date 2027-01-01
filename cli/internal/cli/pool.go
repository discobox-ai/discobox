package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

type poolOptions struct {
	name     string
	provider string
	cpuVCPUs float64
	memory   byteSizeFlag
	storage  byteSizeFlag
	// poolMachineCPUVCPUs and poolMachineMemory size the pool's own machine
	// on a provider that runs each pool in one (ADR 26-11-23-445 §8).
	poolMachineCPUVCPUs float64
	poolMachineMemory   byteSizeFlag
	// disableAgentEndpointTLS has the pool reach its sandboxes' agents over
	// plain HTTP rather than TLS (ADR 26-10-29-481 §3).
	disableAgentEndpointTLS bool
	// profiling has the pool's processes serve Go's pprof profiles (ADR
	// 26-11-24-418 §2).
	profiling bool
	// sandboxOS is the OS a new pool's sandboxes run (ADR 26-11-11-963 §1).
	sandboxOS string
}

func (a *App) newPoolCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "pool", Aliases: []string{"pools"}, Short: "Manage discobox pools"}
	cmd.AddCommand(a.newPoolListCommand())
	cmd.AddCommand(a.newPoolGetCommand())
	cmd.AddCommand(a.newPoolCreateCommand())
	cmd.AddCommand(a.newPoolUpdateCommand())
	cmd.AddCommand(a.newPoolSetDefaultCommand())
	cmd.AddCommand(a.newPoolUnsetDefaultCommand())
	cmd.AddCommand(a.newPoolDeleteCommand())
	cmd.AddCommand(a.newPoolClearCacheCommand())
	cmd.AddCommand(a.newPoolResourcesCommand())
	cmd.AddCommand(a.newPoolConsoleCommand())
	cmd.AddCommand(a.newPoolLogsCommand())
	cmd.AddCommand(a.newPoolPprofCommand())
	cmd.AddCommand(a.newPoolSnapshotCommand())
	cmd.AddCommand(a.newPoolGuestImageCommand())
	return cmd
}

// newRootPoolCommand is the top level's pool group (ADR 26-12-15-029 §1). It
// only lists: run bare, or as `ls`, it is `admin pool ls`'s listing, so that
// somebody can find the pool to pass to `run --pool`. Making and changing a
// pool stays under `admin pool` (§2).
func (a *App) newRootPoolCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "pool", Aliases: []string{"pools"}, Short: "List the project's pools", Long: `List the project's pools.

A pool is where discoboxes run. Pass a pool's name or ID to run --pool to
place a discobox on it. "discobox pool" and "discobox pool ls" list the same
pools; creating and changing them is "discobox admin pool".`, Args: cobra.NoArgs, RunE: a.listPools}
	a.addQuietFlag(cmd)
	cmd.AddCommand(a.newPoolListCommand())
	return cmd
}

func (a *App) newPoolListCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List pools", Args: cobra.NoArgs, RunE: a.listPools}
	a.addQuietFlag(cmd)
	return cmd
}

// listPools prints the project's pools, with its default marked: the
// listing of `admin pool ls` and of the top level's `pool`.
func (a *App) listPools(cmd *cobra.Command, _ []string) error {
	projectID, err := a.projectIDValue()
	if err != nil {
		return err
	}
	client, err := a.apiClient()
	if err != nil {
		return err
	}
	bodyRes, err := client.ListPools(cmd.Context(), apiclientgen.ListPoolsParams{ProjectId: projectID})
	if err != nil {
		return err
	}
	body, err := expectResponse[apimodel.ListPoolsBody](bodyRes)
	if err != nil {
		return err
	}
	defaultPoolID, err := a.listedDefaultPoolID(cmd.Context(), client, projectID)
	if err != nil {
		return err
	}
	return a.writePools(cmd, body.GetPools(), defaultPoolID)
}

func (a *App) newPoolGetCommand() *cobra.Command {
	return &cobra.Command{Use: "get POOL", Short: "Show a pool", Args: cobra.ExactArgs(1), ValidArgsFunction: a.completePools, RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		poolID, err := a.resolvePoolID(cmd.Context(), client, projectID, args[0])
		if err != nil {
			return err
		}
		poolRes, err := client.GetPool(cmd.Context(), apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: poolID})
		if err != nil {
			return err
		}
		pool, err := expectResponse[apimodel.Pool](poolRes)
		if err != nil {
			return err
		}
		return a.writePool(cmd, pool)
	}}
}

func (a *App) newPoolCreateCommand() *cobra.Command {
	var opts poolOptions
	var telemetryOpts telemetryFlags
	cmd := &cobra.Command{Use: "create NAME", Short: "Create a pool", Long: `Create a pool.

A pool is the sharing boundary discoboxes are scheduled into, and its own
runtime host: discoboxes in the same pool share a cache volume, the pool's
CPU and memory, and a kernel/host. The pool binds to one provider instance at create
time and cannot be moved.

` + poolTelemetryHelp, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		providerID, err := a.resolveProviderID(cmd.Context(), client, projectID, opts.provider)
		if err != nil {
			return err
		}
		body := &apimodel.CreatePoolBody{Name: args[0], ProviderInstanceId: providerID}
		if cmd.Flags().Changed("cpu-vcpus") {
			body.SetCpuVcpus(apiclientgen.NewOptFloat64(opts.cpuVCPUs))
		}
		if cmd.Flags().Changed("memory") {
			body.SetMemoryBytes(apiclientgen.NewOptInt64(opts.memory.bytes))
		}
		if cmd.Flags().Changed("storage") {
			body.SetStorageBytes(apiclientgen.NewOptInt64(opts.storage.bytes))
		}
		if cmd.Flags().Changed("pool-machine-cpu-vcpus") {
			body.SetPoolMachineCpuVcpus(apiclientgen.NewOptFloat64(opts.poolMachineCPUVCPUs))
		}
		if cmd.Flags().Changed("pool-machine-memory") {
			body.SetPoolMachineMemoryBytes(apiclientgen.NewOptInt64(opts.poolMachineMemory.bytes))
		}
		if cmd.Flags().Changed("disable-agent-endpoint-tls") {
			body.SetDisableAgentEndpointTls(apiclientgen.NewOptBool(opts.disableAgentEndpointTLS))
		}
		if cmd.Flags().Changed("profiling") {
			body.SetProfiling(apiclientgen.NewOptBool(opts.profiling))
		}
		if cmd.Flags().Changed("sandbox-os") {
			body.SetSandboxOs(apiclientgen.NewOptCreatePoolBodySandboxOs(apiclientgen.CreatePoolBodySandboxOs(opts.sandboxOS)))
		}
		telemetry, err := telemetryOpts.setting(cmd, func() (apiclientgen.OptNilPoolTelemetry, error) {
			return apiclientgen.OptNilPoolTelemetry{}, nil
		})
		if err != nil {
			return err
		}
		body.SetTelemetry(telemetry)
		poolRes, err := client.CreatePool(cmd.Context(), body, apiclientgen.CreatePoolParams{ProjectId: projectID})
		if err != nil {
			return err
		}
		pool, err := expectResponse[apimodel.Pool](poolRes)
		if err != nil {
			return err
		}
		return a.writePool(cmd, pool)
	}}
	cmd.Flags().StringVar(&opts.provider, "provider", "", "Backing provider instance, by name or ID (required)")
	_ = cmd.MarkFlagRequired("provider")
	_ = cmd.RegisterFlagCompletionFunc("provider", a.completeProviders)
	cmd.Flags().StringVar(&opts.sandboxOS, "sandbox-os", "linux", "The OS the pool's discoboxes run: linux, or darwin on a VM provider whose driver boots macOS. It cannot change after the pool is created")
	_ = cmd.RegisterFlagCompletionFunc("sandbox-os", cobra.FixedCompletions([]string{"linux", "darwin"}, cobra.ShellCompDirectiveNoFileComp))
	addPoolAttributeFlags(cmd, &opts)
	addPoolTelemetryFlags(cmd, &telemetryOpts)
	return cmd
}

func (a *App) newPoolUpdateCommand() *cobra.Command {
	var opts poolOptions
	var egressOpts egressFlags
	var telemetryOpts telemetryFlags
	cmd := &cobra.Command{Use: "update POOL", Short: "Update a pool", Long: `Update a pool.

--egress-allow, --egress-deny-by-default and --egress-passthrough set the pool's
egress level, which every discobox in the pool converges onto, running ones
included. A build's own base-image pulls are not filtered by any level.

` + egressHelp + "\n\n" + poolTelemetryHelp + "\n" + poolTelemetryUpdateHelp, Args: cobra.ExactArgs(1), ValidArgsFunction: a.completePools, RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		poolID, err := a.resolvePoolID(cmd.Context(), client, projectID, args[0])
		if err != nil {
			return err
		}
		body := &apimodel.UpdatePoolBody{}
		if cmd.Flags().Changed("name") {
			body.SetName(apiclientgen.NewOptString(opts.name))
		}
		if cmd.Flags().Changed("cpu-vcpus") {
			body.SetCpuVcpus(apiclientgen.NewOptFloat64(opts.cpuVCPUs))
		}
		if cmd.Flags().Changed("memory") {
			body.SetMemoryBytes(apiclientgen.NewOptInt64(opts.memory.bytes))
		}
		if cmd.Flags().Changed("storage") {
			body.SetStorageBytes(apiclientgen.NewOptInt64(opts.storage.bytes))
		}
		if cmd.Flags().Changed("pool-machine-cpu-vcpus") {
			body.SetPoolMachineCpuVcpus(apiclientgen.NewOptFloat64(opts.poolMachineCPUVCPUs))
		}
		if cmd.Flags().Changed("pool-machine-memory") {
			body.SetPoolMachineMemoryBytes(apiclientgen.NewOptInt64(opts.poolMachineMemory.bytes))
		}
		if cmd.Flags().Changed("disable-agent-endpoint-tls") {
			body.SetDisableAgentEndpointTls(apiclientgen.NewOptBool(opts.disableAgentEndpointTLS))
		}
		if cmd.Flags().Changed("profiling") {
			body.SetProfiling(apiclientgen.NewOptBool(opts.profiling))
		}
		current := func() (*apimodel.Pool, error) {
			res, err := client.GetPool(cmd.Context(), apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: poolID})
			if err != nil {
				return nil, err
			}
			return expectResponse[apimodel.Pool](res)
		}
		telemetry, err := telemetryOpts.setting(cmd, func() (apiclientgen.OptNilPoolTelemetry, error) {
			pool, err := current()
			if err != nil {
				return apiclientgen.OptNilPoolTelemetry{}, err
			}
			return pool.Telemetry, nil
		})
		if err != nil {
			return err
		}
		body.SetTelemetry(telemetry)
		level, ok, err := egressOpts.update(cmd, func() (apimodel.EgressPolicy, error) {
			pool, err := current()
			if err != nil {
				return apimodel.EgressPolicy{}, err
			}
			return pool.Egress.Value, nil
		})
		if err != nil {
			return err
		}
		if ok {
			body.SetEgress(apiclientgen.NewOptEgressPolicy(level))
		}
		poolRes, err := client.UpdatePool(cmd.Context(), body, apiclientgen.UpdatePoolParams{ProjectId: projectID, PoolId: poolID})
		if err != nil {
			return err
		}
		pool, err := expectResponse[apimodel.Pool](poolRes)
		if err != nil {
			return err
		}
		return a.writePool(cmd, pool)
	}}
	cmd.Flags().StringVar(&opts.name, "name", "", "Pool display name")
	addPoolAttributeFlags(cmd, &opts)
	addEgressUpdateFlags(cmd, &egressOpts, "the pool")
	addPoolTelemetryUpdateFlags(cmd, &telemetryOpts)
	return cmd
}

func (a *App) newPoolSetDefaultCommand() *cobra.Command {
	return &cobra.Command{Use: "set-default POOL", Short: "Set the project default pool", Long: `Set the project default pool.

New discoboxes created without an explicit --pool are scheduled into the
project's default pool.`, Args: cobra.ExactArgs(1), ValidArgsFunction: a.completePools, RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		poolID, err := a.resolvePoolID(cmd.Context(), client, projectID, args[0])
		if err != nil {
			return err
		}
		res, err := client.SetDefaultPool(cmd.Context(), apiclientgen.SetDefaultPoolParams{ProjectId: projectID, PoolId: poolID})
		if err != nil {
			return err
		}
		project, err := expectResponse[apimodel.Project](res)
		if err != nil {
			return err
		}
		if a.output == "json" {
			return writeTerminalSafeJSON(cmd.OutOrStdout(), project)
		}
		_, err = cmd.OutOrStdout().Write([]byte("default pool set to " + poolID + "\n"))
		return err
	}}
}

func (a *App) newPoolUnsetDefaultCommand() *cobra.Command {
	return &cobra.Command{Use: "unset-default", Short: "Clear the project default pool", Long: `Clear the project default pool.

Leaves the project with no default pool, so new discoboxes must name a pool
explicitly with --pool. This is also how you release the default before
deleting that pool. With no default set, it changes nothing.`, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		project, err := a.getProject(cmd.Context(), client, projectID)
		if err != nil {
			return err
		}
		if poolID := project.DefaultPoolId.Or(""); poolID != "" {
			res, err := client.UnsetDefaultPool(cmd.Context(), apiclientgen.UnsetDefaultPoolParams{ProjectId: projectID, PoolId: poolID})
			if err != nil {
				return err
			}
			if project, err = expectResponse[apimodel.Project](res); err != nil {
				return err
			}
		}
		if a.output == "json" {
			return writeTerminalSafeJSON(cmd.OutOrStdout(), project)
		}
		_, err = cmd.OutOrStdout().Write([]byte("default pool cleared\n"))
		return err
	}}
}

// listedDefaultPoolID is the pool a listing marks the default. A discobox reads
// its project's pools but not the project (ADR 26-11-23-743 §1): refused the
// project, it lists them with no pool marked rather than failing the listing it
// may read.
func (a *App) listedDefaultPoolID(ctx context.Context, client *apiclientgen.Client, projectID string) (string, error) {
	id, err := a.defaultPoolID(ctx, client, projectID)
	if isForbidden(err) {
		return "", nil
	}
	return id, err
}

// isForbidden reports whether the server refused the caller a request (403).
func isForbidden(err error) bool {
	var refused *plainStatusError
	return errors.As(err, &refused) && refused.code == http.StatusForbidden
}

// defaultPoolID returns the project's configured default pool ID, or "" when
// none is set.
func (a *App) defaultPoolID(ctx context.Context, client *apiclientgen.Client, projectID string) (string, error) {
	project, err := a.getProject(ctx, client, projectID)
	if err != nil {
		return "", err
	}
	return project.DefaultPoolId.Or(""), nil
}

func addPoolAttributeFlags(cmd *cobra.Command, opts *poolOptions) {
	cmd.Flags().Float64Var(&opts.cpuVCPUs, "cpu-vcpus", 0, "On providers that size one VM per pool, the VM's vCPUs, which its discoboxes share; on other providers that size discoboxes, each one's default vCPUs, which its own --cpu-vcpus overrides; on providers that run each pool in a machine of its own, also that machine's vCPUs unless --pool-machine-cpu-vcpus is set, from when the machine is next made (0 = the provider's and host's default VM, and no limit on a discobox)")
	cmd.Flags().Var(&opts.memory, "memory", "On providers that size one VM per pool, the VM's memory, such as 8g or 512m, which its discoboxes share; on other providers that size discoboxes, each one's default memory, which its own --memory overrides; on providers that run each pool in a machine of its own, also that machine's memory unless --pool-machine-memory is set, from when the machine is next made (0 = the provider's and host's default VM, and no limit on a discobox)")
	cmd.Flags().Var(&opts.storage, "storage", "Storage for the pool, such as 100g; no provider accepts it today (0 = unset)")
	cmd.Flags().Float64Var(&opts.poolMachineCPUVCPUs, "pool-machine-cpu-vcpus", 0, "On providers that run each pool in a machine of its own, that machine's vCPUs, rounded up to a whole one: it runs the pool's agent, proxy and caches, and no discobox. A change takes effect when the pool's machine is next made, never by replacing a running one; recreate the pool to have it at once (0 = the pool's own --cpu-vcpus where it has one, else the provider's default)")
	cmd.Flags().Var(&opts.poolMachineMemory, "pool-machine-memory", "On providers that run each pool in a machine of its own, that machine's memory, such as 8g or 512m: it runs the pool's agent, proxy and caches, and no discobox. A change takes effect when the pool's machine is next made, never by replacing a running one; recreate the pool to have it at once (0 = the pool's own --memory where it has one, else the provider's default)")
	cmd.Flags().BoolVar(&opts.disableAgentEndpointTLS, "disable-agent-endpoint-tls", false, "Reach the pool's discoboxes' agents over plain HTTP instead of TLS; a discobox takes a change when its box is next made (a VM discobox at its next start, a container when it is replaced)")
	cmd.Flags().BoolVar(&opts.profiling, "profiling", false, "Have the pool's agent, proxy and BuildKit mediator serve Go's pprof profiles on the pool's own loopback, for \"discobox admin pool pprof\" to fetch; a change restarts the agent and proxy, and the BuildKit mediator takes it when it next starts; a pool pinned to an agent bundle from before the setting does not start with it on")
}

func (a *App) newPoolDeleteCommand() *cobra.Command {
	return &cobra.Command{Use: "rm POOL...", Aliases: []string{"delete", "remove"}, Short: "Delete pools", Long: "Delete pools.\n\n" + actionManyJSONHelp, Args: cobra.MinimumNArgs(1), ValidArgsFunction: a.completePools, RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		return a.runActionMany(cmd, args, "pool", "delete", "deleted", func(arg string) (string, error) {
			poolID, err := a.resolvePoolID(cmd.Context(), client, projectID, arg)
			if err != nil {
				return "", err
			}
			res, err := client.DeletePool(cmd.Context(), apiclientgen.DeletePoolParams{ProjectId: projectID, PoolId: poolID})
			if err != nil {
				return "", err
			}
			if err := expectNoContent[apiclientgen.DeletePoolNoContent](res); err != nil {
				return "", err
			}
			return poolID, nil
		})
	}}
}

func (a *App) newPoolClearCacheCommand() *cobra.Command {
	return &cobra.Command{Use: "clear-cache POOL", Short: "Stop a pool's discoboxes and empty its caches", Long: `Stop a pool's discoboxes and empty its caches.

Every running discobox on the pool is stopped, because the caches serve all of
them, and then the pool empties:

  - the cache its discoboxes share (package manager and tool caches)
  - its docker build cache
  - its registry of images discoboxes pushed to build from
  - its proxy's cache of downloaded packages and image layers
  - discobox images no discobox uses, other than the pool's sandbox base
    image, the newest image of its repository, and any that arrived in the
    last hour. An image whose arrival the pool's Docker daemon did not record
    is removed whenever it arrived

The command returns once they are empty. Nothing is started again afterwards: a
stopped discobox starts the next time it is used. Images a discobox pushed to
the registry are gone until it pushes them again.

A pool whose discoboxes are virtual machines shares no cache between them, so it
stops nothing: it empties its proxy's cache, and each running discobox empties
its own caches in place. A stopped one keeps its caches.`, Args: cobra.ExactArgs(1), ValidArgsFunction: a.completePools, RunE: func(cmd *cobra.Command, args []string) error {
		projectID, err := a.projectIDValue()
		if err != nil {
			return err
		}
		client, err := a.apiClient()
		if err != nil {
			return err
		}
		poolID, err := a.resolvePoolID(cmd.Context(), client, projectID, args[0])
		if err != nil {
			return err
		}
		res, err := client.ClearPoolCache(cmd.Context(), apiclientgen.ClearPoolCacheParams{ProjectId: projectID, PoolId: poolID})
		if err != nil {
			return err
		}
		body, err := expectResponse[apimodel.ClearPoolCacheBody](res)
		if err != nil {
			return err
		}
		if a.output == "json" {
			return writeJSON(cmd.OutOrStdout(), body)
		}
		out := cmd.OutOrStdout()
		for _, sandboxID := range body.StoppedSandboxIds {
			if _, err := fmt.Fprintf(out, "%s stopped\n", sandboxID); err != nil {
				return err
			}
		}
		_, err = fmt.Fprintf(out, "caches cleared for pool %s\n", poolID)
		return err
	}}
}
