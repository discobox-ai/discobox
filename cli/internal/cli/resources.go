package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/go-faster/jx"
	"github.com/spf13/cobra"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
)

// newPoolResourcesCommand implements `discobox admin pool resources`: what a
// pool is consuming and which sandbox is consuming it.
//
// The ranking is the point. Every sandbox in a pool is differenced over the
// same tick by the one agent that polls all of them (ADR 0071 on resource
// accounting), so the vCPU column is comparable between rows and adds up —
// which is what makes "who is eating this pool" a question the table answers
// rather than one it leaves to the reader.
func (a *App) newPoolResourcesCommand() *cobra.Command {
	var showProcesses bool
	cmd := &cobra.Command{
		Use:     "resources [POOL]",
		Aliases: []string{"top"},
		Short:   "Show what a pool and its discoboxes are consuming",
		Long: `Show what a pool and its discoboxes are consuming.

CPU is reported in vCPU-equivalents: 1.00 is one core saturated, 3.70 is 3.7
cores' worth. The figure is a rate the pool agent computed by differencing
cumulative counters across one tick, so every discobox in the pool was measured
over the same window and the column both ranks and sums.

The overhead line is the load that is no discobox: the pool agent itself, the
shared BuildKit builder, the pool registry, and the proxy all run in the pool
container. A pool that looks busy with idle discoboxes usually has a build in
flight.

Memory is reported twice because both numbers are true. CHARGED is what the
host bills the discobox, including page cache; RESIDENT is what its processes
hold, summed, which double-counts shared pages and routinely exceeds CHARGED.

Disk is walked on a schedule of its own, which the disk line says. A
discobox's DISK is everything that is its own: its workspace and other trees,
its container's writable layer, and the traffic the proxy recorded for it.
What is shared is counted once, against the pool: the cache, the builder's
store, the proxy's response cache and audit database, and the images every
discobox runs from. "Not attributed" is what the filesystem holds beyond all of
that; on a Docker host shared with other pools or other uses it is the
filesystem's rather than the pool's, and the images are not subtracted from it.

--processes asks the pool for the busiest processes of each running discobox,
in the JSON output too. It needs the admin role, since a command line can hold
a secret.

Without POOL the project's default pool is used.`,
		Example: `  discobox admin pool resources
  discobox admin pool resources pool_01hq
  discobox admin pool resources --processes`,
		Args:              cobra.MaximumNArgs(1),
		ValidArgsFunction: a.completePools,
		RunE: func(cmd *cobra.Command, args []string) error {
			projectID, err := a.projectIDValue()
			if err != nil {
				return err
			}
			client, err := a.apiClient()
			if err != nil {
				return err
			}
			var poolID string
			if len(args) == 1 {
				poolID, err = a.resolvePoolID(cmd.Context(), client, projectID, args[0])
			} else {
				poolID, err = a.defaultPoolID(cmd.Context(), client, projectID)
			}
			if err != nil {
				return err
			}
			if strings.TrimSpace(poolID) == "" {
				return fmt.Errorf("no pool given and this project has no default pool; pass a POOL")
			}
			poolRes, err := client.GetPool(cmd.Context(), apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: poolID})
			if err != nil {
				return err
			}
			pool, err := expectResponse[apimodel.Pool](poolRes)
			if err != nil {
				return err
			}
			// Every discobox in the project, filtered to this pool: the pool's
			// own report names them, but their consumption is recorded on their
			// own rows.
			listRes, err := client.ListSandboxes(cmd.Context(), apiclientgen.ListSandboxesParams{ProjectId: projectID, View: apiclientgen.NewOptListSandboxesView(apiclientgen.ListSandboxesViewSummary)})
			if err != nil {
				return err
			}
			list, err := expectResponse[apimodel.ListSandboxesBody](listRes)
			if err != nil {
				return err
			}
			sandboxes := sandboxesInPool(list.GetSandboxes(), poolID)
			processes := processesRead{live: pool.LiveReads.Or(false)}
			if showProcesses {
				processes = readPoolProcesses(cmd.Context(), client, projectID, pool, sandboxes)
			}
			return a.writePoolResources(cmd, pool, sandboxes, processes)
		},
	}
	cmd.Flags().BoolVar(&showProcesses, "processes", false, "Show each discobox's busiest processes")
	return cmd
}

// newSandboxResourcesCommand implements `discobox admin box resources`:
// one discobox's consumption, down to the processes inside it.
func (a *App) newSandboxResourcesCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "resources DISCOBOX",
		Aliases: []string{"top"},
		Short:   "Show what a discobox is consuming",
		Long: `Show what a discobox is consuming, down to the processes inside it.

Processes are ranked by rate rather than by total CPU used, so a test run that
started a minute ago outranks a language server that has been idling since
yesterday. They are the pool's latest sample of a running discobox, which a
member reads for their own discobox and an admin for any.

CPU is in vCPU-equivalents: 1.00 is one core saturated. VIRTUAL is address
space reserved rather than memory held, so a process that maps a large file
inflates it without consuming anything.

There is no cache figure here. The cache is one tree shared by every discobox
in the pool, so it is accounted once against the pool; see
` + "`discobox admin pool resources`" + `.`,
		Example:           `  discobox admin box resources sbx_01hq`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: a.completeSandboxes,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, projectID, sandboxID, client, err := a.selectSandbox(cmd, args[0])
			if err != nil {
				return err
			}
			sandboxRes, err := client.GetSandbox(cmd.Context(), apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
			if err != nil {
				return err
			}
			sandbox, err := expectResponse[apimodel.Sandbox](sandboxRes)
			if err != nil {
				return err
			}
			return a.writeSandboxResources(cmd, sandbox, readSandboxProcesses(cmd.Context(), client, projectID, sandbox))
		},
	}
}

// processesRead is what reading the busiest processes of discoboxes gave, by
// discobox, or why the pool did not give them. A discobox with no entry is one
// with none to show: it is not running, or its pool's agent is from before the
// read and reported none.
type processesRead struct {
	bySandbox map[string]apimodel.SandboxProcesses
	// live is whether the pool's agent answers reads of them. What a
	// discobox's stored report still holds from an older agent is then out of
	// date, and is not shown.
	live bool
	err  error
}

// readSandboxProcesses asks for the discobox's processes when its pool's agent
// says that it answers, and takes them from the discobox's stored report when
// it does not (ADR 27-01-01-163 §5).
func readSandboxProcesses(ctx context.Context, client *apiclientgen.Client, projectID string, sandbox *apimodel.Sandbox) processesRead {
	if pool, ok := sandbox.Pool.Get(); !ok || !pool.LiveReads.Or(false) {
		return reportedProcesses([]apimodel.Sandbox{*sandbox})
	}
	res, err := client.ListSandboxProcesses(ctx, apiclientgen.ListSandboxProcessesParams{ProjectId: projectID, SandboxId: sandbox.ID})
	if err != nil {
		return processesRead{live: true, err: err}
	}
	processes, err := expectResponse[apimodel.SandboxProcesses](res)
	var problem *sandboxcreate.ProblemError
	if errors.As(err, &problem) && sandboxcreate.NotRunning(problem.Status, problem.Detail) {
		// The server's words are about a request that was refused, and this is
		// a plain fact about the discobox.
		err = errors.New("the discobox is not running")
	}
	if err != nil {
		return processesRead{live: true, err: err}
	}
	return processesRead{live: true, bySandbox: map[string]apimodel.SandboxProcesses{sandbox.ID: *processes}}
}

// readPoolProcesses is the same for every running discobox of a pool, in one
// request.
func readPoolProcesses(ctx context.Context, client *apiclientgen.Client, projectID string, pool *apimodel.Pool, sandboxes []apimodel.Sandbox) processesRead {
	if !pool.LiveReads.Or(false) {
		return reportedProcesses(sandboxes)
	}
	res, err := client.ListPoolProcesses(ctx, apiclientgen.ListPoolProcessesParams{ProjectId: projectID, PoolId: pool.ID})
	if err != nil {
		return processesRead{live: true, err: err}
	}
	body, err := expectResponse[apimodel.ListPoolProcessesBody](res)
	if err != nil {
		return processesRead{live: true, err: err}
	}
	read := processesRead{live: true, bySandbox: make(map[string]apimodel.SandboxProcesses, len(body.Sandboxes))}
	for _, entry := range body.Sandboxes {
		read.bySandbox[entry.SandboxId] = entry
	}
	return read
}

// reportedProcesses is the processes that an older agent put on each
// discobox's resource report.
func reportedProcesses(sandboxes []apimodel.Sandbox) processesRead {
	read := processesRead{bySandbox: map[string]apimodel.SandboxProcesses{}}
	for _, sandbox := range sandboxes {
		consumption, ok := sandboxResourceConsumption(sandbox)
		if !ok || len(consumption.Processes) == 0 {
			continue
		}
		entry := apimodel.SandboxProcesses{SandboxId: sandbox.ID, ObservedAt: consumption.ObservedAt, Processes: consumption.Processes}
		if cpu, ok := consumption.CPU.Get(); ok {
			entry.WindowSeconds = cpu.WindowSeconds
		}
		read.bySandbox[sandbox.ID] = entry
	}
	return read
}

// poolResourceReport decodes the pool's resource blob into the shape the
// contract documents for it.
//
// The blob is carried as an open object rather than a typed field, because it
// is written by whatever agent version the pool happens to be running: a
// strictly-validated field would fail the read of the whole pool during a
// rolling upgrade, over telemetry nothing schedules on. Decoding it here means
// a blob this build cannot read costs its own line, not the pool.
func poolResourceReport(pool *apimodel.Pool) (apimodel.PoolResourceReport, bool) {
	raw, ok := pool.Resources.Get()
	if !ok {
		return apimodel.PoolResourceReport{}, false
	}
	var report apimodel.PoolResourceReport
	if !decodeOpaque(raw, &report) {
		return apimodel.PoolResourceReport{}, false
	}
	return report, true
}

// sandboxResourceConsumption is the same for a sandbox's own blob.
func sandboxResourceConsumption(sandbox apimodel.Sandbox) (apimodel.SandboxResourceConsumption, bool) {
	raw, ok := sandbox.Runtime.Resources.Get()
	if !ok {
		return apimodel.SandboxResourceConsumption{}, false
	}
	var consumption apimodel.SandboxResourceConsumption
	if !decodeOpaque(raw, &consumption) {
		return apimodel.SandboxResourceConsumption{}, false
	}
	return consumption, true
}

// decodeOpaque reassembles an open object and decodes it through the generated
// unmarshaller, reporting false rather than an error: every caller's answer to
// a blob it cannot read is the same as its answer to no blob at all.
//
// The object is rebuilt with jx rather than encoding/json. A jx.Raw is a bare
// []byte with no MarshalJSON, so encoding/json base64-encodes each field
// instead of splicing it — which decodes to nothing, silently, and reads as a
// pool that never reported.
func decodeOpaque(raw map[string]jx.Raw, into json.Unmarshaler) bool {
	if len(raw) == 0 {
		return false
	}
	var encoder jx.Encoder
	encoder.ObjStart()
	for field, value := range raw {
		encoder.FieldStart(field)
		encoder.Raw(value)
	}
	encoder.ObjEnd()
	return into.UnmarshalJSON(encoder.Bytes()) == nil
}

func sandboxesInPool(sandboxes []apimodel.Sandbox, poolID string) []apimodel.Sandbox {
	out := make([]apimodel.Sandbox, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if sandbox.PoolId.Or("") == poolID {
			out = append(out, sandbox)
		}
	}
	return out
}

func (a *App) writePoolResources(cmd *cobra.Command, pool *apimodel.Pool, sandboxes []apimodel.Sandbox, processes processesRead) error {
	warnProcessesUnread(cmd, processes)
	if a.output == "json" {
		return writeTerminalSafeJSON(cmd.OutOrStdout(), poolResourcesJSON(pool, sandboxes, processes))
	}
	out := cmd.OutOrStdout()
	// The size of the pool's own machine is the provider's record, not the
	// agent's report, so it is said whether or not the agent has reported.
	machine, sized := formatPoolMachine(*pool)
	report, reported := poolResourceReport(pool)
	if !reported {
		if sized {
			fmt.Fprintf(out, "POOL MACHINE  %s\n", machine)
		}
		// A pool that has not reported is not an idle pool. Saying so beats a
		// table of zeroes that reads like a measurement.
		fmt.Fprintf(out, "%s (%s) has not reported resource usage yet.\n", pool.ID, terminalSafe(pool.Name))
		fmt.Fprintln(out, "A pool reports every 30s once its agent is up; a pool that is not ready never will.")
		return nil
	}

	fmt.Fprintf(out, "POOL %s  %s   reported %s\n\n", pool.ID, terminalSafe(pool.Name), formatAge(report.ReportedAt))

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	if sized {
		fmt.Fprintf(tw, "POOL MACHINE\t%s\n", machine)
	}
	fmt.Fprintf(tw, "CPU\t%s\n", formatPoolCPULine(report.CPU))
	fmt.Fprintf(tw, "MEMORY\t%s\n", formatPoolMemoryLine(report.Memory))
	fmt.Fprintf(tw, "DISK\t%s\n", formatFilesystemLine(report.Storage))
	for _, line := range formatPoolDiskLines(report.Storage, sandboxes) {
		fmt.Fprintf(tw, "\t%s\n", line)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(out)

	rows := rankSandboxRows(sandboxes)
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "DISCOBOX\tNAME\tCPU\tCHARGED\tRESIDENT\tDISK\tPROC\tOBSERVED")
	for _, row := range rows {
		fmt.Fprintf(table, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			row.sandbox.ID,
			truncateTableValue(terminalSafe(sandboxName(row.sandbox)), 30),
			formatVCPUs(row.vcpus),
			formatOptBytes(row.chargedBytes),
			formatOptBytes(row.residentBytes),
			formatOptBytes(row.diskBytes),
			formatOptCount(row.processCount),
			row.observed,
		)
	}
	// The totals are the reason the rows are worth ranking. The pool's services
	// are a separate, disjoint measurement — the sandboxes run under a nested
	// runtime and are not in the pool container's cgroup — so the three lines
	// add rather than one being derived by subtracting from another.
	//
	// No separator row: a line with no tabs would end tabwriter's column block
	// and misalign the totals against the rows they total, and a row of empty
	// cells just draws trailing whitespace. The labels carry it instead.
	total := sumSandboxRows(rows)
	services := poolServicesRow(report)
	images := poolImagesRow(report)
	fmt.Fprintf(table, "discoboxes (%d)\t\t%s\t%s\t%s\t%s\t%s\t\n",
		len(rows),
		formatVCPUs(total.vcpus),
		formatOptBytes(total.chargedBytes),
		formatOptBytes(total.residentBytes),
		formatOptBytes(total.diskBytes),
		formatOptCount(total.processCount),
	)
	fmt.Fprintf(table, "pool services\t\t%s\t%s\t\t%s\t\t\n",
		formatVCPUs(services.vcpus),
		formatOptBytes(services.chargedBytes),
		formatOptBytes(services.diskBytes),
	)
	// Images and the layers that are no discobox's are neither a service
	// the pool runs nor a discobox, so they are a line of their own.
	if images.diskBytes.set {
		fmt.Fprintf(table, "images and layers\t\t\t\t\t%s\t\t\n", formatOptBytes(images.diskBytes))
	}
	fmt.Fprintf(table, "total\t\t%s\t%s\t\t%s\t\t\n",
		formatVCPUs(total.vcpus.add(services.vcpus)),
		formatOptBytes(total.chargedBytes.add(services.chargedBytes)),
		formatOptBytes(total.diskBytes.add(services.diskBytes).add(images.diskBytes)),
	)
	if err := table.Flush(); err != nil {
		return err
	}

	for _, row := range rows {
		entry, ok := processes.bySandbox[row.sandbox.ID]
		if !ok {
			continue
		}
		fmt.Fprintf(out, "\n%s  %s\n", row.sandbox.ID, truncateTableValue(terminalSafe(sandboxName(row.sandbox)), sandboxNameColumnWidth))
		if err := writeProcesses(out, entry); err != nil {
			return err
		}
	}
	// The services line is a real measurement, not a remainder, but the
	// individual services in it are not broken out yet — so name what is in it
	// rather than leaving a number nobody can act on.
	fmt.Fprintln(out, "\nPool services are the pool container itself: the pool agent, the shared BuildKit")
	fmt.Fprintln(out, "builder, the pool registry, and the proxy, with its response cache and audit")
	fmt.Fprintln(out, "trail. A build in flight lands there, not on any discobox. Images are charged to")
	fmt.Fprintln(out, "the pool, never split across the discoboxes that run them.")
	return nil
}

func (a *App) writeSandboxResources(cmd *cobra.Command, sandbox *apimodel.Sandbox, processes processesRead) error {
	warnProcessesUnread(cmd, processes)
	entry, hasProcesses := processes.bySandbox[sandbox.ID]
	if a.output == "json" {
		shown := map[string]any{"sandboxId": sandbox.ID, "name": sandboxName(*sandbox)}
		if consumption := consumptionWithProcesses(*sandbox, processes); consumption != nil {
			shown["resources"] = consumption
		}
		return writeTerminalSafeJSON(cmd.OutOrStdout(), shown)
	}
	out := cmd.OutOrStdout()
	consumption, ok := sandboxResourceConsumption(*sandbox)
	if !ok {
		fmt.Fprintf(out, "%s (%s) has no resource report yet.\n", sandbox.ID, terminalSafe(sandboxName(*sandbox)))
		fmt.Fprintln(out, "Its pool reports every 30s; a discobox that has never run never reports one.")
		return nil
	}

	fmt.Fprintf(out, "DISCOBOX %s  %s   observed %s\n\n", sandbox.ID, terminalSafe(sandboxName(*sandbox)), formatAge(consumption.ObservedAt.Or(time.Time{})))

	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(tw, "CPU\t%s\n", formatSandboxCPULine(consumption))
	fmt.Fprintf(tw, "MEMORY\t%s\n", formatSandboxMemoryLine(consumption))
	fmt.Fprintf(tw, "DISK\t%s\n", formatSandboxDiskLine(consumption))
	if count, ok := consumption.ProcessCount.Get(); ok {
		fmt.Fprintf(tw, "PROCESSES\t%d\n", count)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	if !hasProcesses {
		return nil
	}
	fmt.Fprintln(out)
	return writeProcesses(out, entry)
}

// warnProcessesUnread says on stderr why the processes are missing from what
// is shown, when the pool was asked and did not give them.
func warnProcessesUnread(cmd *cobra.Command, processes processesRead) {
	if processes.err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "Processes could not be read: %s\n", terminalSafe(processes.err.Error()))
	}
}

// writeProcesses writes one discobox's busiest processes under the age of the
// sample they come from, which grows while the discobox's agent does not
// answer. A discobox that was not measured yet is said to be, never shown as
// one with no processes.
func writeProcesses(out io.Writer, entry apimodel.SandboxProcesses) error {
	observedAt, ok := entry.ObservedAt.Get()
	if !ok || observedAt.IsZero() {
		_, err := fmt.Fprintln(out, "Processes not measured yet.")
		return err
	}
	line := "Processes observed " + formatAge(observedAt)
	if window := entry.WindowSeconds.Or(0); window > 0 {
		line += fmt.Sprintf(", over %.0fs", window)
	}
	fmt.Fprintln(out, line)
	if len(entry.Processes) == 0 {
		return nil
	}
	return writeProcessTable(out, entry.Processes)
}

func writeProcessTable(out io.Writer, processes []apimodel.ProcessConsumption) error {
	tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CPU\tRESIDENT\tVIRTUAL\tPID\tCOMMAND")
	for _, proc := range processes {
		rate := optFloat{}
		if vcpus, ok := proc.Vcpus.Get(); ok {
			rate = optFloat{value: vcpus, set: true}
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\n",
			formatVCPUs(rate),
			formatBytes(proc.ResidentBytes),
			formatBytes(proc.VirtualBytes),
			proc.Pid,
			truncateTableValue(terminalSafe(processCommand(proc)), 70),
		)
	}
	return tw.Flush()
}

// processCommand prefers the full argv, which is what identifies a process a
// person recognizes: "node" names half a sandbox, "node .../vitest" names the
// thing actually eating the box.
func processCommand(proc apimodel.ProcessConsumption) string {
	if cmdline := strings.TrimSpace(proc.Cmdline.Or("")); cmdline != "" {
		return cmdline
	}
	return proc.Command
}

// sandboxResourceRow is one discobox's figures, flattened for ranking.
//
// Every field is optional because "not measured" and "zero" are different
// claims all the way through: a discobox whose agent has not reported has no
// rate, and printing 0.00 for it would say it is idle.
type sandboxResourceRow struct {
	sandbox       apimodel.Sandbox
	vcpus         optFloat
	chargedBytes  optInt64
	residentBytes optInt64
	diskBytes     optInt64
	processCount  optInt64
	observed      string
}

type optFloat struct {
	value float64
	set   bool
}

type optInt64 struct {
	value int64
	set   bool
}

func (o optInt64) add(other optInt64) optInt64 {
	if !other.set {
		return o
	}
	return optInt64{value: o.value + other.value, set: true}
}

func (o optFloat) add(other optFloat) optFloat {
	if !other.set {
		return o
	}
	return optFloat{value: o.value + other.value, set: true}
}

// rankSandboxRows orders by CPU rate, busiest first, then by resident size so
// a pool of idle discoboxes still ranks by what it is holding rather than
// arbitrarily. A discobox with no rate at all sorts last: not measured is not
// evidence of being busy.
func rankSandboxRows(sandboxes []apimodel.Sandbox) []sandboxResourceRow {
	rows := make([]sandboxResourceRow, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		rows = append(rows, newSandboxResourceRow(sandbox))
	}
	sort.SliceStable(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if left.vcpus.set != right.vcpus.set {
			return left.vcpus.set
		}
		if left.vcpus.value != right.vcpus.value {
			return left.vcpus.value > right.vcpus.value
		}
		return left.residentBytes.value > right.residentBytes.value
	})
	return rows
}

func newSandboxResourceRow(sandbox apimodel.Sandbox) sandboxResourceRow {
	row := sandboxResourceRow{sandbox: sandbox, observed: "-"}
	consumption, ok := sandboxResourceConsumption(sandbox)
	if !ok {
		return row
	}
	if observedAt, ok := consumption.ObservedAt.Get(); ok && !observedAt.IsZero() {
		row.observed = formatAge(observedAt)
	}
	if cpu, ok := consumption.CPU.Get(); ok {
		if vcpus, ok := cpu.Vcpus.Get(); ok {
			row.vcpus = optFloat{value: vcpus, set: true}
		}
	}
	if memory, ok := consumption.Memory.Get(); ok {
		row.chargedBytes = optInt64{value: memory.CurrentBytes, set: true}
		row.residentBytes = optInt64{value: memory.ResidentBytes, set: true}
	}
	if storage, ok := consumption.Storage.Get(); ok {
		row.diskBytes = optInt64{value: storage.TotalBytes, set: true}
	}
	if count, ok := consumption.ProcessCount.Get(); ok {
		row.processCount = optInt64{value: count, set: true}
	}
	return row
}

func sumSandboxRows(rows []sandboxResourceRow) sandboxResourceRow {
	var total sandboxResourceRow
	for _, row := range rows {
		total.vcpus = total.vcpus.add(row.vcpus)
		total.chargedBytes = total.chargedBytes.add(row.chargedBytes)
		total.residentBytes = total.residentBytes.add(row.residentBytes)
		total.diskBytes = total.diskBytes.add(row.diskBytes)
		total.processCount = total.processCount.add(row.processCount)
	}
	return total
}

func formatVCPUs(value optFloat) string {
	if !value.set {
		return "-"
	}
	return fmt.Sprintf("%.2f", value.value)
}

func formatOptBytes(value optInt64) string {
	if !value.set {
		return "-"
	}
	return formatBytes(value.value)
}

func formatOptCount(value optInt64) string {
	if !value.set {
		return "-"
	}
	return fmt.Sprintf("%d", value.value)
}

func formatPoolCPULine(cpu apimodel.PoolCPUUsage) string {
	vcpus, ok := cpu.Vcpus.Get()
	if !ok {
		// The first report after an agent restart has counters but no rate.
		return "not measured yet (needs two reports)"
	}
	capacity := cpu.CapacityVcpus.Or(0)
	if capacity <= 0 {
		return fmt.Sprintf("%.2f vCPU", vcpus)
	}
	return fmt.Sprintf("%.2f of %.2f vCPU  (%.0f%%)", vcpus, capacity, vcpus/capacity*100)
}

func formatPoolMemoryLine(memory apimodel.PoolMemoryUsage) string {
	line := fmt.Sprintf("%s charged", formatBytes(memory.CurrentBytes))
	if limit := memory.LimitBytes.Or(0); limit > 0 {
		line += fmt.Sprintf(" of %s limit", formatBytes(limit))
	}
	if available := memory.AvailableBytes.Or(0); available > 0 {
		line += fmt.Sprintf(", %s free on the host", formatBytes(available))
	}
	return line
}

// formatFilesystemLine reports the filesystem under everything, which usually
// holds more than Discobox — so it says whose used figure this is.
func formatFilesystemLine(storage apimodel.PoolStorageUsage) string {
	fs := storage.Filesystem
	if fs.TotalBytes <= 0 {
		return "not reported"
	}
	return fmt.Sprintf("%s used, %s free of %s on the filesystem under %s",
		formatBytes(fs.UsedBytes), formatBytes(fs.FreeBytes), formatBytes(fs.TotalBytes), storage.Root)
}

// formatPoolDiskLines is the walked attribution, which is deliberately older
// than the filesystem line above it. It says how old, and when it will be
// refreshed, because a reader who cannot tell a stale figure from a live one
// will read the stale one as live. It names every consumer the sweep measured
// and then what the filesystem holds beyond them, so a full disk is never
// mostly unexplained.
func formatPoolDiskLines(storage apimodel.PoolStorageUsage, sandboxes []apimodel.Sandbox) []string {
	walk, ok := storage.Walk.Get()
	if !ok {
		return []string{"per-tree usage not walked yet (the first sweep runs shortly after the agent starts)"}
	}
	disk := poolDiskBreakdown(walk, sandboxes)
	lines := []string{
		fmt.Sprintf("discoboxes %s, cache %s (shared), build %s   %s",
			formatBytes(disk.sandboxes), formatBytes(walk.CacheBytes), formatBytes(walk.BuildBytes),
			formatWalkSchedule(walk)),
		fmt.Sprintf("proxy %s: response cache %s (shared), audit %s, recordings of no discobox %s",
			formatBytes(disk.proxy), formatBytes(walk.ProxyCacheBytes.Or(0)), formatBytes(walk.ProxyAuditBytes.Or(0)),
			formatBytes(walk.ProxyRecordingBytes.Or(0))),
	}
	if images, ok := walk.ImageBytes.Get(); ok {
		line := fmt.Sprintf("images %s, other layers %s", formatBytes(images), formatBytes(walk.OtherLayerBytes.Or(0)))
		if walk.DaemonShared.Or(false) {
			line += "   [on a Docker daemon shared with more than this pool]"
		}
		lines = append(lines, line)
	}
	used := storage.Filesystem.UsedBytes
	if used <= 0 {
		return lines
	}
	remainder := max(used-disk.attributed, 0)
	if disk.shared {
		// The daemon's storage may be on another filesystem, and this one
		// holds whatever else the host keeps on it: the remainder is the
		// filesystem's, not the pool's.
		return append(lines, fmt.Sprintf("not attributed %s (the filesystem's: the Docker daemon is shared, so its images and layers are not subtracted)", formatBytes(remainder)))
	}
	return append(lines, fmt.Sprintf("not attributed %s", formatBytes(remainder)))
}

// poolDisk is the walked attribution added up, for the disk lines.
type poolDisk struct {
	// sandboxes is every discobox's own, their layers and recordings
	// included.
	sandboxes int64
	// proxy is the proxy's store that no discobox owns.
	proxy int64
	// attributed is everything above and the pool's own trees, plus the
	// images and layers where they are on this filesystem: what the
	// filesystem's used figure is compared with.
	attributed int64
	// shared is whether the images and layers were measured on a daemon
	// shared with more than this pool, and so are not in attributed.
	shared bool
}

func poolDiskBreakdown(walk apimodel.PoolStorageWalk, sandboxes []apimodel.Sandbox) poolDisk {
	var rows, layers int64
	for _, sandbox := range sandboxes {
		if consumption, ok := sandboxResourceConsumption(sandbox); ok {
			if storage, ok := consumption.Storage.Get(); ok {
				rows += storage.TotalBytes
				layers += storage.LayerBytes.Or(0)
			}
		}
	}
	disk := poolDisk{
		// The sweep's own total, summed at one instant, where the agent sent
		// one; joined from the rows for an agent that predates it.
		sandboxes: walk.DataBytes.Or(rows),
		proxy:     walk.ProxyCacheBytes.Or(0) + walk.ProxyAuditBytes.Or(0) + walk.ProxyRecordingBytes.Or(0),
		shared:    walk.DaemonShared.Or(false),
	}
	// What the sweep found on another disk (a VM pool's cache disk) is not
	// in the filesystem's used figure, so it is not subtracted from it.
	disk.attributed = disk.sandboxes + walk.CacheBytes + walk.BuildBytes + disk.proxy - walk.OtherFilesystemBytes.Or(0)
	images, measured := walk.ImageBytes.Get()
	switch {
	case measured && !disk.shared:
		disk.attributed += images + walk.OtherLayerBytes.Or(0)
	case disk.shared:
		// The discoboxes' layers are on their rows, and so in the sweep's
		// total, but on a shared daemon they are on its storage, which may
		// not be this filesystem.
		disk.attributed -= layers
	}
	return disk
}

// formatWalkSchedule explains the adaptive interval in the terms that make it
// legible: what the sweep cost, and what that bought. A pool being walked every
// fifty minutes looks like neglect until you can see that a sweep of it takes a
// minute.
func formatWalkSchedule(walk apimodel.PoolStorageWalk) string {
	line := fmt.Sprintf("[walked %s in %s", formatAge(walk.ObservedAt), formatScanDuration(walk.DurationMillis))
	if walk.IntervalSeconds > 0 {
		line += fmt.Sprintf(", every %s", formatInterval(time.Duration(walk.IntervalSeconds)*time.Second))
	}
	if !walk.NextScanAt.IsZero() {
		line += fmt.Sprintf(", next %s", formatDue(walk.NextScanAt))
	}
	return line + "]"
}

func formatScanDuration(millis int64) string {
	if millis < 1000 {
		return fmt.Sprintf("%dms", millis)
	}
	return (time.Duration(millis) * time.Millisecond).Round(100 * time.Millisecond).String()
}

func formatInterval(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return d.Round(time.Minute).String()
	case d >= time.Minute:
		return d.Round(time.Second).String()
	}
	return d.Round(time.Second).String()
}

// formatDue is the mirror of formatAge: how long until something is expected,
// or how overdue it already is. Overdue is worth naming — a sweep well past its
// due time means one failed or the agent stopped.
func formatDue(at time.Time) string {
	remaining := time.Until(at)
	if remaining <= 0 {
		return fmt.Sprintf("overdue by %s", formatInterval(-remaining))
	}
	return fmt.Sprintf("in %s", formatInterval(remaining))
}

func formatSandboxCPULine(consumption apimodel.SandboxResourceConsumption) string {
	cpu, ok := consumption.CPU.Get()
	if !ok {
		return "not reported"
	}
	line := "not measured yet (needs two reports)"
	if vcpus, ok := cpu.Vcpus.Get(); ok {
		line = fmt.Sprintf("%.2f vCPU", vcpus)
		if window := cpu.WindowSeconds.Or(0); window > 0 {
			line += fmt.Sprintf("  over %.0fs", window)
		}
	}
	if limit := cpu.LimitVcpus.Or(0); limit > 0 {
		line += fmt.Sprintf("  of a %.2f vCPU limit", limit)
	} else {
		// Worth saying plainly: nothing caps a discobox today, so one really
		// can starve its pool.
		line += "  (uncapped)"
	}
	if source := consumption.Source.Or(""); source != "" {
		line += fmt.Sprintf("  [%s]", source)
	}
	return line
}

func formatSandboxMemoryLine(consumption apimodel.SandboxResourceConsumption) string {
	memory, ok := consumption.Memory.Get()
	if !ok {
		return "not reported"
	}
	line := fmt.Sprintf("%s charged, %s resident, %s virtual",
		formatBytes(memory.CurrentBytes), formatBytes(memory.ResidentBytes), formatBytes(memory.VirtualBytes))
	if file := memory.FileBytes.Or(0); file > 0 {
		line += fmt.Sprintf("  (%s of the charge is reclaimable page cache)", formatBytes(file))
	}
	return line
}

func formatSandboxDiskLine(consumption apimodel.SandboxResourceConsumption) string {
	storage, ok := consumption.Storage.Get()
	if !ok {
		return "not reported"
	}
	line := fmt.Sprintf("%s total   data %s, sources %s, config %s, secrets %s, origins %s",
		formatBytes(storage.TotalBytes),
		formatBytes(storage.DataBytes),
		formatBytes(storage.SourcesBytes),
		formatBytes(storage.ConfigBytes),
		formatBytes(storage.SecretsBytes),
		formatBytes(storage.OriginsBytes))
	if layer, ok := storage.LayerBytes.Get(); ok {
		line += fmt.Sprintf(", container layer %s", formatBytes(layer))
	}
	if recordings, ok := storage.RecordingBytes.Get(); ok {
		line += fmt.Sprintf(", proxy recordings %s", formatBytes(recordings))
	}
	return line
}

// poolServicesRow is what the pool runs that is not a discobox: the pool agent,
// the shared BuildKit builder, the pool registry, the proxy, and the mediator,
// all of which live in the pool container (ADR 0044).
//
// It is measured directly from that container's cgroup rather than derived by
// subtracting the discoboxes from a pool total. There is no such total to
// subtract from: the discoboxes run under a nested container runtime whose
// cgroups are not children of the pool container's, so the two measurements are
// disjoint and add (ADR 0071 §6 on resource accounting). Deriving it by
// subtraction produced a negative on a live pool, because the pool figure was
// smaller than the sum of the discoboxes it was supposed to contain.
func poolServicesRow(report apimodel.PoolResourceReport) sandboxResourceRow {
	row := sandboxResourceRow{}
	if vcpus, ok := report.CPU.Vcpus.Get(); ok {
		row.vcpus = optFloat{value: vcpus, set: true}
	}
	row.chargedBytes = optInt64{value: report.Memory.CurrentBytes, set: true}
	// The pool's own disk is the shared cache, the build state and the
	// proxy's store, which no discobox accounts for.
	if walk, ok := report.Storage.Walk.Get(); ok {
		row.diskBytes = optInt64{value: walk.CacheBytes + walk.BuildBytes +
			walk.ProxyCacheBytes.Or(0) + walk.ProxyAuditBytes.Or(0) + walk.ProxyRecordingBytes.Or(0), set: true}
	}
	return row
}

// poolImagesRow is the daemon's images that are Discobox's and the layers of
// the pool's containers that are no discobox's, charged to the pool once
// rather than split across the discoboxes that run them. Unset where the
// sweep did not measure them: a machine pool has none, and an agent that
// predates them does not say.
func poolImagesRow(report apimodel.PoolResourceReport) sandboxResourceRow {
	row := sandboxResourceRow{}
	if walk, ok := report.Storage.Walk.Get(); ok {
		if images, ok := walk.ImageBytes.Get(); ok {
			row.diskBytes = optInt64{value: images + walk.OtherLayerBytes.Or(0), set: true}
		}
	}
	return row
}

// formatAge is how long ago something was observed, which is what a reader of a
// 30s-interval report actually needs: an absolute timestamp makes them do the
// subtraction to find out whether they are looking at live data.
func formatAge(at time.Time) string {
	if at.IsZero() {
		return "never"
	}
	elapsed := time.Since(at)
	switch {
	case elapsed < 0:
		return "just now"
	case elapsed < time.Minute:
		return fmt.Sprintf("%ds ago", int(elapsed.Seconds()))
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed.Minutes()))
	case elapsed < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(elapsed.Hours()/24))
}

// poolResourcesJSON keeps the machine-readable form close to the wire shape:
// the pool's report as reported, and each discobox's as reported, rather than
// the flattened rows the table draws. A caller scripting against this wants the
// contract, not the layout.
func poolResourcesJSON(pool *apimodel.Pool, sandboxes []apimodel.Sandbox, processes processesRead) map[string]any {
	out := map[string]any{"poolId": pool.ID, "name": pool.Name}
	// Held by pointer: these are ogen types whose optional fields encode
	// through their own MarshalJSON, and a value in an `any` is not
	// addressable, so encoding/json would reflect over the optionals instead
	// and fail on the unset ones.
	if report, ok := poolResourceReport(pool); ok {
		out["resources"] = &report
	}
	// The pool's own machine's size asked and the size it was made at,
	// under the names and in the shape the pool's read carries them.
	if cpus, ok := pool.PoolMachineCpuVcpus.Get(); ok {
		out["poolMachineCpuVcpus"] = cpus
	}
	if memory, ok := pool.PoolMachineMemoryBytes.Get(); ok {
		out["poolMachineMemoryBytes"] = memory
	}
	if size, ok := pool.PoolMachineSize.Get(); ok {
		out["poolMachineSize"] = &size
	}
	if size, ok := pool.PoolMachineAskedSize.Get(); ok {
		out["poolMachineAskedSize"] = &size
	}
	entries := make([]map[string]any, 0, len(sandboxes))
	for _, row := range rankSandboxRows(sandboxes) {
		entry := map[string]any{"sandboxId": row.sandbox.ID, "name": sandboxName(row.sandbox)}
		if consumption := consumptionWithProcesses(row.sandbox, processes); consumption != nil {
			entry["resources"] = consumption
		}
		entries = append(entries, entry)
	}
	out["sandboxes"] = entries
	return out
}

// consumptionWithProcesses is what the discobox reported, with the processes
// its pool gave at `processes`, where the report held them. Nil when there is
// neither. One that was not measured yet has no `processes`, which an empty
// list would say it has none of.
func consumptionWithProcesses(sandbox apimodel.Sandbox, processes processesRead) *apimodel.SandboxResourceConsumption {
	consumption, reported := sandboxResourceConsumption(sandbox)
	if processes.live {
		consumption.Processes = nil
	}
	if entry := processes.bySandbox[sandbox.ID]; entry.ObservedAt.Set {
		consumption.SandboxId = sandbox.ID
		consumption.Processes = entry.Processes
		reported = true
	}
	if !reported {
		return nil
	}
	return &consumption
}
