package poolagent

import (
	"context"
	"crypto/ed25519"
	"log/slog"
	"slices"
	"sort"
	"time"

	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	workerapi "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/discobox/proxy"
)

const (
	// resourceReportInterval paces the resource report. It is deliberately
	// slower than the status poll it reads samples from: this loop walks every
	// tree the pool owns on every report, with nothing cached, and that walk is
	// what the wider interval pays for (ADR 0071 resource accounting §7).
	resourceReportInterval = 30 * time.Second
	// resourceReportTimeout bounds one report, for the same reason the status
	// heartbeat is bounded: an unbounded post against a wedged control plane
	// would stall every later report.
	resourceReportTimeout = 30 * time.Second
	// modelUsageReadTimeout bounds all of one report's model usage reads from
	// the pool proxy, together, inside resourceReportTimeout. The report did
	// not wait on the proxy before it carried model tokens, and a stalled read
	// must not cost it the pool's CPU, memory and disk accounting:
	// the reads stop when this passes, and the report goes without the model
	// tokens it has not read.
	modelUsageReadTimeout = 10 * time.Second
	// rankedProcesses is how many processes are kept of one sandbox, per
	// ranking. The sandbox itself offers a wider candidate list; this is
	// what survives being ranked by rate.
	rankedProcesses = 5
)

// PoolResourceClient pushes this pool's resource accounting to the control
// plane.
type PoolResourceClient interface {
	ReportPoolResources(ctx context.Context, req PoolResourceReportRequest) error
}

// PoolResourceReportRequest is one resource report: what this pool is using,
// and what each sandbox on it is using, in one delivery (ADR 0071 resource accounting).
//
// Every rate here was computed by this agent, from cumulative counters, over
// one tick. That is what makes the per-sandbox figures rankable: one component
// polls every sandbox in the pool, so all of them are measured over the same
// window and the ranking compares like with like. Rates computed independently
// inside each sandbox would each cover a slightly different window.
type PoolResourceReportRequest struct {
	ControlPlaneURL string             `json:"-"`
	ProjectID       string             `json:"-"`
	PoolID          string             `json:"-"`
	PrivateKey      ed25519.PrivateKey `json:"-"`

	// Report is the pool-wide half, which the control plane stores verbatim on
	// the pool row. It is nested rather than inlined so that the shape stored
	// and the shape reported are the same object and cannot drift apart.
	Report    PoolReport             `json:"report"`
	Sandboxes []SandboxResourceUsage `json:"sandboxes"`
}

// PoolReport is what this pool's own services are using.
//
// CPU and Memory come from the pool container's own cgroup: this agent,
// buildkitd, the registry, the proxy, and the mediator. They deliberately
// exclude the sandboxes, which run under a nested container runtime whose
// cgroups are not children of this one — so the pool's total load is this plus
// the per-sandbox figures, an addition of two disjoint measurements.
//
// It was originally the other way round: the pool figure was taken for a total
// and the services derived by subtracting the sandboxes from it. On a live pool
// that produced a pool total *smaller* than its own sandboxes' sum, because the
// two sets never overlapped (ADR 0071 resource accounting §6).
type PoolReport struct {
	ReportedAt time.Time       `json:"reportedAt"`
	CPU        PoolCPUUsage    `json:"cpu"`
	Memory     PoolMemoryUsage `json:"memory"`
	Storage    PoolStorage     `json:"storage"`
	// Total is everything Discobox runs on this host — these services plus
	// every sandbox — against what is dedicated to it. It is added here rather
	// than left to a reader because the operands land on different rows, and a
	// reader joining them can catch one refreshed and another not; computed
	// here they are always the same instant.
	Total PoolTotalUsage `json:"total"`
}

// PoolTotalUsage is what Discobox as a whole costs on this host, and what it
// has to spend.
//
// Capacity is the host's, which is what this agent can measure. Where an
// operator set a smaller size on the pool it is that size that is really
// dedicated, and a consumer holding the pool record prefers it — a size of
// zero means "sized by the host" (model.PoolManifest), so the
// substitution belongs where both numbers are known, not here.
type PoolTotalUsage struct {
	// VCPUs is nil when any part of the sum was not measured, rather than a
	// partial total presented as a whole one.
	VCPUs         *float64 `json:"cpuVcpus,omitempty"`
	CapacityVCPUs float64  `json:"capacityVcpus"`
	MemoryBytes   int64    `json:"memoryBytes"`
	CapacityBytes int64    `json:"capacityBytes"`
	SandboxCount  int64    `json:"sandboxCount"`
}

// PoolCPUUsage is the pool services' cumulative CPU counter and the rate
// derived from it.
type PoolCPUUsage struct {
	UsageUsec  int64 `json:"usageUsec"`
	UserUsec   int64 `json:"userUsec"`
	SystemUsec int64 `json:"systemUsec"`
	// VCPUs is nil when there was no previous sample to difference — the first
	// report after this agent started, above all. That is deliberately not
	// zero: "not measured yet" and "idle" are different claims, and a consumer
	// ranking pools by load must not be told a starting pool is idle.
	VCPUs         *float64 `json:"vcpus,omitempty"`
	WindowSeconds float64  `json:"windowSeconds,omitempty"`
	// CapacityVCPUs is how many CPUs the host has, so a rate has something to
	// be read against.
	CapacityVCPUs float64 `json:"capacityVcpus,omitempty"`
}

// PoolMemoryUsage is what the pool's own services hold, as the pool container's
// cgroup charges them.
type PoolMemoryUsage struct {
	CurrentBytes int64 `json:"currentBytes"`
	PeakBytes    int64 `json:"peakBytes,omitempty"`
	LimitBytes   int64 `json:"limitBytes,omitempty"`
	// AvailableBytes is what the host still has free, which is what the pool
	// is actually bounded by when the cgroup carries no limit.
	AvailableBytes int64 `json:"availableBytes,omitempty"`
	// CapacityBytes is how much memory the host has, so a figure has something
	// to be read against — the counterpart of PoolCPUUsage.CapacityVCPUs.
	CapacityBytes int64 `json:"capacityBytes,omitempty"`
}

// SandboxResourceUsage is one sandbox's consumption, as this agent computed it
// from the counters that sandbox reported.
// Every measured field is optional, and omitted rather than zeroed when this
// sandbox reported no counters — stopped, unreachable this tick, or running an
// agent that does not report them. A zeroed `currentBytes` is a claim that the
// sandbox holds no memory, which is a different and false statement from "not
// measured". Storage is separate and usually still present: a stopped sandbox
// uses no CPU but still holds its disk.
type SandboxResourceUsage struct {
	SandboxID  string     `json:"sandboxId"`
	ObservedAt *time.Time `json:"observedAt,omitempty"`
	// Source is what the sandbox said its own totals came from: "cgroup" is
	// authoritative, "machine" means the sandbox is a whole machine and the
	// totals are its kernel's, "proc" means it could read neither and a
	// per-process rollup stood in, which sees no page cache.
	Source       string              `json:"source,omitempty"`
	CPU          *SandboxCPUUsage    `json:"cpu,omitempty"`
	Memory       *SandboxMemoryUsage `json:"memory,omitempty"`
	ProcessCount *int64              `json:"processCount,omitempty"`
	Storage      *SandboxStorage     `json:"storage,omitempty"`
	// Models is the sandbox's model tokens as the pool proxy counted them,
	// with those since its latest send (ADR 26-12-01-953 §§5–6). It is copied
	// from the proxy, not differenced: a token count needs no shared window.
	// Absent for a sandbox nothing was counted for.
	Models *SandboxModelUsage `json:"models,omitempty"`
}

// SandboxModelUsage is a sandbox's model tokens as the report carries them,
// the control plane's SandboxModelUsageReport. It is this agent's, mapped from
// the proxy's answer (modelUsageReport), so the proxy's control API and the
// report's contract each change on their own.
type SandboxModelUsage struct {
	// SeriesID names the proxy's running total; a total that starts again is
	// a new series.
	SeriesID string                   `json:"seriesId,omitempty"`
	Models   []modelusage.ModelCounts `json:"models"`
	Task     *SandboxTaskUsage        `json:"task,omitempty"`
	Plans    []modelusage.Plan        `json:"plans,omitempty"`
}

// SandboxTaskUsage is the tokens of a sandbox's responses since its latest
// send. Start is later than Since when the responses before it are no longer
// kept.
type SandboxTaskUsage struct {
	Since  time.Time                `json:"since"`
	Start  time.Time                `json:"start"`
	Models []modelusage.ModelCounts `json:"models"`
}

// modelUsageReport maps the proxy's answer onto the report's shape.
func modelUsageReport(usage proxy.AuditUsage) *SandboxModelUsage {
	report := &SandboxModelUsage{SeriesID: usage.SeriesID, Models: usage.Models, Plans: usage.Plans}
	if report.Models == nil {
		report.Models = []modelusage.ModelCounts{}
	}
	if task := usage.Task; task != nil {
		report.Task = &SandboxTaskUsage{Since: task.Since, Start: task.Start, Models: task.Models}
		if report.Task.Models == nil {
			report.Task.Models = []modelusage.ModelCounts{}
		}
	}
	return report
}

// SandboxCPUUsage carries both the counter and the rate: the counter so a
// consumer can difference across any two reports it kept, the rate so it does
// not have to.
type SandboxCPUUsage struct {
	UsageUsec     int64    `json:"usageUsec"`
	UserUsec      int64    `json:"userUsec"`
	SystemUsec    int64    `json:"systemUsec"`
	VCPUs         *float64 `json:"vcpus,omitempty"`
	WindowSeconds float64  `json:"windowSeconds,omitempty"`
	LimitVCPUs    float64  `json:"limitVcpus,omitempty"`
}

// SandboxMemoryUsage reports what the sandbox costs the pool and what its
// processes hold, which are different numbers and both true (ADR 0071 resource accounting §4).
type SandboxMemoryUsage struct {
	CurrentBytes  int64 `json:"currentBytes"`
	PeakBytes     int64 `json:"peakBytes,omitempty"`
	AnonBytes     int64 `json:"anonBytes,omitempty"`
	FileBytes     int64 `json:"fileBytes,omitempty"`
	LimitBytes    int64 `json:"limitBytes,omitempty"`
	VirtualBytes  int64 `json:"virtualBytes"`
	ResidentBytes int64 `json:"residentBytes"`
}

// startPoolResourceReporter runs the standing loop that reports what this pool
// and its sandboxes are using.
//
// It never affects sandbox lifecycle. A failed scan, a sandbox that reported no
// counters, or a failed push is logged and skipped for this report; the next
// tick is the retry, exactly as it is for the status poll this loop reads from.
func startPoolResourceReporter(
	ctx context.Context,
	logger *slog.Logger,
	root layout.Root,
	bootstrap Bootstrap,
	identity *Identity,
	runtime sandboxruntime.Runtime,
	samples sandboxResourceSource,
	client PoolResourceClient,
	usage sandboxUsageSource,
) {
	if runtime == nil || client == nil || identity == nil || samples == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	reporter := &poolResourceReporter{
		logger:    logger,
		root:      root,
		bootstrap: bootstrap,
		identity:  identity,
		runtime:   runtime,
		samples:   samples,
		client:    client,
		usage:     usage,
		usageWait: modelUsageReadTimeout,
		previous:  map[string]sandboxResourceSample{},
	}
	// The disk walk runs on its own adaptive schedule rather than this tick.
	// Reading CPU and memory is a handful of small files; walking disk is one
	// pass over every inode the pool owns, and a schedule that suits one suits
	// the other only by accident (ADR 0071 resource accounting §7).
	reporter.storage = newStorageScanner(logger, root, bootstrap, reporter.hostedSandboxIDs, runtime.DiskUsage)
	reporter.storage.start(ctx)
	go func() {
		ticker := time.NewTicker(resourceReportInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				reporter.report(ctx)
			}
		}
	}()
}

// sandboxResourceSource hands over the most recent counters the status poller
// collected. The two loops share one poll of each sandbox rather than each
// making their own: the counters are a by-product of a call the status poller
// already makes every 15 seconds, and polling a sandbox twice to read the same
// two numbers would be waste, not independence.
type sandboxResourceSource interface {
	ResourceSamples() map[string]sandboxResourceSample
	// KeepProcesses keeps a sandbox's processes as this loop ranked them, to
	// answer reads of them from (ADR 27-01-01-163 §2). They are not reported.
	// run is the sample's that they were ranked from.
	KeepProcesses(run uint64, processes workerapimodel.SandboxProcesses)
}

// sandboxResourceSample is one sandbox's counters as of its last status poll,
// decoded out of the payload the poller relays untouched.
type sandboxResourceSample struct {
	Usage sandboxapi.SandboxAgentResourceUsage
	// run names the run of the sandbox it was taken of. A rate is between two
	// samples of one run: a new run's counters start again from zero, and its
	// processes can have the IDs and start times of the last one's.
	run uint64
}

// sandboxUsageSource reads a sandbox's model tokens from the pool proxy, and
// those since a time. proxy.ControlClient is the implementation.
type sandboxUsageSource interface {
	Usage(ctx context.Context, sandboxID string, taskSince time.Time) (proxy.AuditUsage, error)
}

type poolResourceReporter struct {
	logger    *slog.Logger
	root      layout.Root
	bootstrap Bootstrap
	identity  *Identity
	runtime   sandboxruntime.Runtime
	samples   sandboxResourceSource
	client    PoolResourceClient
	usage     sandboxUsageSource
	// usageWait is modelUsageReadTimeout, held here so a test can shorten it.
	usageWait time.Duration
	// usageAfter is the sandbox whose read the last tick's reads stopped on,
	// out of time: the next tick starts after it. Empty when they all ran.
	usageAfter string
	storage    *storageScanner

	// previous is the last sample this loop differenced against, per sandbox,
	// plus the pool's own under poolCgroupKey. It is this loop's own memory and
	// deliberately not the poller's: the poller holds the newest sample, while
	// what a rate needs is the one from the previous report.
	previous     map[string]sandboxResourceSample
	previousPool cgroupUsage
	previousAt   time.Time
}

func (r *poolResourceReporter) report(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, resourceReportTimeout)
	defer cancel()

	sandboxIDs, err := r.hostedSandboxIDs(ctx)
	if err != nil {
		r.logger.Warn("list sandboxes for resource report", "error", err)
		return
	}
	now := time.Now().UTC()
	// The filesystem is stat'd on every report because it costs one syscall and
	// is the figure that answers "am I about to run out of disk". The walked
	// attribution is whatever the scanner last completed, carrying its own
	// timestamps so a reader can see how old it is.
	storage := poolFilesystem(r.root)
	storage.Walk = r.storage.Snapshot()
	request := PoolResourceReportRequest{
		ControlPlaneURL: r.bootstrap.ControlPlaneURL,
		ProjectID:       r.bootstrap.ProjectID,
		PoolID:          r.bootstrap.PoolID,
		PrivateKey:      r.identity.PrivateKey,
		Report:          PoolReport{ReportedAt: now, Storage: storage},
	}
	request.Report.CPU, request.Report.Memory = r.poolUsage(now)
	request.Sandboxes = r.sandboxUsage(sandboxIDs, walkedSandboxStorage(storage.Walk))
	r.attachModelUsage(ctx, request.Sandboxes)
	request.Report.Total = totalUsage(request.Report, request.Sandboxes)

	if err := r.client.ReportPoolResources(ctx, request); err != nil {
		r.logger.Warn("push pool resource report", "poolId", r.bootstrap.PoolID, "error", err)
	}
}

// attachModelUsage adds each sandbox's model tokens to its entry, with the
// task its latest send began. A sandbox the proxy could not answer for is
// reported without them this tick; the next is the retry. The reads share
// usageWait, on a context of their own, so the report's own deadline is
// left for the rest of it once they stop, and the next tick's reads start
// after the one they stopped on, so a slow sandbox does not starve the ones
// sorted after it.
func (r *poolResourceReporter) attachModelUsage(ctx context.Context, sandboxes []SandboxResourceUsage) {
	if r.usage == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, r.usageWait)
	defer cancel()
	// The sandboxes come sorted, so a tick that started from the first each
	// time would leave the same ones unread whenever those before them spend
	// the time: each tick starts after the read the last one stopped on.
	start := 0
	if r.usageAfter != "" {
		start = max(0, slices.IndexFunc(sandboxes, func(sb SandboxResourceUsage) bool { return sb.SandboxID > r.usageAfter }))
	}
	r.usageAfter = ""
	for k := range sandboxes {
		i := (start + k) % len(sandboxes)
		if err := ctx.Err(); err != nil {
			r.usageAfter = sandboxes[(i+len(sandboxes)-1)%len(sandboxes)].SandboxID
			r.logger.Warn("model usage reads stopped; the report goes without the rest", "unread", len(sandboxes)-k, "error", err)
			return
		}
		sandboxID := sandboxes[i].SandboxID
		since, err := r.runtime.LastSend(ctx, sandboxID)
		if err != nil {
			r.logger.Warn("read a sandbox's last send", "sandboxId", sandboxID, "error", err)
		}
		usage, err := r.usage.Usage(ctx, sandboxID, since)
		if err != nil {
			r.logger.Warn("read a sandbox's model usage", "sandboxId", sandboxID, "error", err)
			continue
		}
		if usage.SeriesID == "" && len(usage.Models) == 0 && len(usage.Plans) == 0 {
			continue
		}
		sandboxes[i].Models = modelUsageReport(usage)
	}
}

// hostedSandboxIDs is every sandbox occupying anything on this pool: the ones
// with a container, running or stopped, and the ones that are only a tree.
//
// Neither half can be dropped. A stopped sandbox uses no CPU and still holds
// its disk, so skipping it the way the status poll does would make a full pool
// look empty. An archived one has no container at all — archiving keeps the
// durable tree by intent (ADR 0022 §6) — and its disk is exactly what somebody
// deciding whether to purge it needs to see; enumerated from containers alone
// it would be invisible while occupying gigabytes.
//
// A tree with no live sandbox behind it is reported too. That is honest: it is
// occupying the disk regardless, and which trees still answer to a sandbox is
// the control plane's judgement to make, against the rows it holds.
func (r *poolResourceReporter) hostedSandboxIDs(ctx context.Context) ([]string, error) {
	sandboxes, err := r.runtime.ListSandboxes(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(sandboxes))
	for _, sb := range sandboxes {
		if sb != nil && sb.SandboxID != "" {
			seen[sb.SandboxID] = struct{}{}
		}
	}
	// A failure to read the trees costs the trees, not the report: the
	// containers are still worth reporting, and the next tick tries again.
	stored, err := r.runtime.StoredSandboxIDs(ctx)
	if err != nil {
		r.logger.Warn("list stored sandbox trees", "poolId", r.bootstrap.PoolID, "error", err)
	}
	for _, id := range stored {
		if id != "" {
			seen[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// totalUsage adds the two disjoint halves — the pool's own services and every
// sandbox on it — into what Discobox costs on this host.
//
// The CPU total is absent unless every part of it was measured, because a sum
// that silently dropped an unmeasured sandbox would read as a smaller load
// rather than as an incomplete one — the same mistake as reporting an
// unmeasured sandbox as idle.
//
// "Unmeasured" is narrower than "has no rate". A sandbox with no sample at all
// was not polled, and only running sandboxes are polled, so it is stopped and
// contributes a known zero. A sandbox that was sampled and still has no rate is
// the one that has not been measured yet: the agent has one counter for it and
// needs two. Conflating them meant a pool with a single stopped sandbox never
// reported a total at all.
func totalUsage(report PoolReport, sandboxes []SandboxResourceUsage) PoolTotalUsage {
	total := PoolTotalUsage{
		CapacityVCPUs: report.CPU.CapacityVCPUs,
		CapacityBytes: report.Memory.CapacityBytes,
		MemoryBytes:   report.Memory.CurrentBytes,
		SandboxCount:  int64(len(sandboxes)),
	}
	measured := report.CPU.VCPUs != nil
	sum := 0.0
	if measured {
		sum = *report.CPU.VCPUs
	}
	for _, sandbox := range sandboxes {
		if sandbox.Memory != nil {
			total.MemoryBytes += sandbox.Memory.CurrentBytes
		}
		if sandbox.CPU == nil {
			// Never sampled, so not running: a known zero.
			continue
		}
		if sandbox.CPU.VCPUs == nil {
			// Sampled once and not yet twice, so no total covering it can be
			// complete.
			measured = false
			continue
		}
		sum += *sandbox.CPU.VCPUs
	}
	if measured {
		total.VCPUs = &sum
	}
	return total
}

// walkedSandboxStorage is the last sweep's per-sandbox results, or nothing when
// no sweep has finished. Each entry is attached to its own sandbox below rather
// than traveling on the pool's storage record too: one figure, one place.
func walkedSandboxStorage(walk *PoolStorageWalk) []SandboxStorage {
	if walk == nil {
		return nil
	}
	return walk.Sandboxes
}

func (r *poolResourceReporter) poolUsage(now time.Time) (PoolCPUUsage, PoolMemoryUsage) {
	cpu := PoolCPUUsage{CapacityVCPUs: availableCPUVCPUs()}
	memory := PoolMemoryUsage{AvailableBytes: availableMemoryBytes(), CapacityBytes: totalMemoryBytes()}
	usage, ok := readCgroupUsage(poolCgroupRoot)
	if !ok {
		return cpu, memory
	}
	cpu.UsageUsec = usage.CPUUsageUsec
	cpu.UserUsec = usage.CPUUserUsec
	cpu.SystemUsec = usage.CPUSystemUsec
	if rate, ok := vcpuRate(r.previousPool.CPUUsageUsec, usage.CPUUsageUsec, r.previousAt, now); ok {
		cpu.VCPUs = &rate
		cpu.WindowSeconds = windowSeconds(r.previousAt, now)
	}
	memory.CurrentBytes = usage.MemoryCurrentBytes
	memory.PeakBytes = usage.MemoryPeakBytes
	memory.LimitBytes = usage.MemoryLimitBytes

	r.previousPool = usage
	r.previousAt = now
	return cpu, memory
}

// sandboxUsage differences this tick's counters against the last report's, for
// every sandbox that reported any, and attaches the storage already walked for
// it.
//
// A sandbox with counters but no previous sample is still reported: the
// counters and its disk are real, and only the rate is missing. A sandbox that
// reported no counters at all — stopped, unreachable, or on a platform without
// this accounting — is reported with its storage alone.
func (r *poolResourceReporter) sandboxUsage(sandboxIDs []string, storage []SandboxStorage) []SandboxResourceUsage {
	current := r.samples.ResourceSamples()
	byID := make(map[string]*SandboxStorage, len(storage))
	for i := range storage {
		byID[storage[i].SandboxID] = &storage[i]
	}

	out := make([]SandboxResourceUsage, 0, len(sandboxIDs))
	for _, sandboxID := range sandboxIDs {
		entry := SandboxResourceUsage{SandboxID: sandboxID, Storage: byID[sandboxID]}
		if sample, ok := current[sandboxID]; ok {
			previous := r.previous[sandboxID]
			if previous.run != sample.run {
				previous = sandboxResourceSample{}
			}
			r.applySample(&entry, sample, previous)
		}
		out = append(out, entry)
	}
	// Keep only what this tick saw, so a reaped sandbox's sample cannot sit in
	// memory forever and cannot be differenced against if its ID is reissued.
	next := make(map[string]sandboxResourceSample, len(current))
	for _, sandboxID := range sandboxIDs {
		if sample, ok := current[sandboxID]; ok {
			next[sandboxID] = sample
		}
	}
	r.previous = next
	return out
}

func (r *poolResourceReporter) applySample(entry *SandboxResourceUsage, sample, previous sandboxResourceSample) {
	usage := sample.Usage
	observedAt := usage.ObservedAt
	entry.ObservedAt = &observedAt
	entry.Source = string(usage.Source)
	processCount := usage.ProcessCount
	entry.ProcessCount = &processCount
	entry.CPU = &SandboxCPUUsage{
		UsageUsec:  usage.CPU.UsageUsec,
		UserUsec:   usage.CPU.UserUsec,
		SystemUsec: usage.CPU.SystemUsec,
		LimitVCPUs: usage.CPU.LimitVcpus.Or(0),
	}
	if rate, ok := vcpuRate(previous.Usage.CPU.UsageUsec, usage.CPU.UsageUsec, previous.Usage.ObservedAt, usage.ObservedAt); ok {
		entry.CPU.VCPUs = &rate
		entry.CPU.WindowSeconds = windowSeconds(previous.Usage.ObservedAt, usage.ObservedAt)
	}
	entry.Memory = &SandboxMemoryUsage{
		CurrentBytes:  usage.Memory.CurrentBytes,
		PeakBytes:     usage.Memory.PeakBytes.Or(0),
		AnonBytes:     usage.Memory.AnonBytes.Or(0),
		FileBytes:     usage.Memory.FileBytes.Or(0),
		LimitBytes:    usage.Memory.LimitBytes.Or(0),
		VirtualBytes:  usage.Memory.VirtualBytes,
		ResidentBytes: usage.Memory.ResidentBytes,
	}
	// A sandbox whose agent has stopped answering offers the last report's
	// sample again, which has no rate against itself. What was ranked from it
	// then stands, with its age.
	if usage.ObservedAt.Equal(previous.Usage.ObservedAt) {
		return
	}
	ranked := workerapimodel.SandboxProcesses{
		SandboxId:  entry.SandboxID,
		ObservedAt: workerapi.NewOptDateTime(observedAt),
		Processes:  rankProcesses(usage.Processes, usage.ObservedAt, previous.Usage),
	}
	if entry.CPU.WindowSeconds > 0 {
		ranked.WindowSeconds = workerapi.NewOptFloat64(entry.CPU.WindowSeconds)
	}
	r.samples.KeepProcesses(sample.run, ranked)
}

// rankProcesses turns the sandbox's candidate list into the answer to "what is
// using this", by differencing each process against itself in the previous
// sample and keeping the busiest by rate and the largest by resident size.
//
// Ranking by rate rather than by the cumulative counter is the point. A
// language server that has been up for a day outranks a test run that started
// two minutes ago on cumulative CPU, and is not what anyone means by "what is
// using all the CPU".
func rankProcesses(candidates []sandboxapi.SandboxAgentProcessUsage, observedAt time.Time, previous sandboxapi.SandboxAgentResourceUsage) []workerapimodel.ProcessUsage {
	if len(candidates) == 0 {
		return []workerapimodel.ProcessUsage{}
	}
	before := make(map[processKey]sandboxapi.SandboxAgentProcessUsage, len(previous.Processes))
	for _, proc := range previous.Processes {
		before[processKey{pid: proc.Pid, startTicks: proc.StartTicks}] = proc
	}

	all := make([]workerapimodel.ProcessUsage, 0, len(candidates))
	for _, proc := range candidates {
		entry := workerapimodel.ProcessUsage{
			Pid:           proc.Pid,
			Command:       proc.Command,
			CpuUsec:       proc.CpuUsec,
			VirtualBytes:  proc.VirtualBytes,
			ResidentBytes: proc.ResidentBytes,
		}
		if prior, ok := before[processKey{pid: proc.Pid, startTicks: proc.StartTicks}]; ok {
			if rate, ok := vcpuRate(prior.CpuUsec, proc.CpuUsec, previous.ObservedAt, observedAt); ok {
				entry.Vcpus = workerapi.NewOptFloat64(rate)
			}
		}
		if cmdline := proc.Cmdline.Or(""); cmdline != "" {
			entry.Cmdline = workerapi.NewOptString(cmdline)
		}
		all = append(all, entry)
	}
	return topProcesses(all)
}

// topProcesses is the union of the busiest by rate and the largest by resident
// size, deduplicated by PID and capped. A process with no rate yet sorts last
// among the busy, since "not measured" is not evidence of being busy.
func topProcesses(all []workerapimodel.ProcessUsage) []workerapimodel.ProcessUsage {
	byCPU := make([]workerapimodel.ProcessUsage, len(all))
	copy(byCPU, all)
	sort.SliceStable(byCPU, func(i, j int) bool {
		return byCPU[i].Vcpus.Or(0) > byCPU[j].Vcpus.Or(0)
	})
	byRSS := make([]workerapimodel.ProcessUsage, len(all))
	copy(byRSS, all)
	sort.SliceStable(byRSS, func(i, j int) bool {
		return byRSS[i].ResidentBytes > byRSS[j].ResidentBytes
	})

	seen := make(map[int64]bool, rankedProcesses*2)
	out := make([]workerapimodel.ProcessUsage, 0, rankedProcesses*2)
	for _, ranked := range [][]workerapimodel.ProcessUsage{byCPU, byRSS} {
		for i := 0; i < rankedProcesses && i < len(ranked); i++ {
			if seen[ranked[i].Pid] {
				continue
			}
			seen[ranked[i].Pid] = true
			out = append(out, ranked[i])
		}
	}
	return out
}
