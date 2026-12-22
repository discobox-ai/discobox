package poolagent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apimodel "github.com/discobox-ai/discobox/api/model"
	sandboxapi "github.com/discobox-ai/discobox/api/sandboxgen"
	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/layout"
	"github.com/discobox-ai/discobox/pkg/modelusage"
	"github.com/discobox-ai/discobox/pool-agent/sandboxruntime"
	"github.com/discobox-ai/discobox/proxy"
)

func TestVCPURateIsCPUSecondsPerWallSecond(t *testing.T) {
	start := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	// 3.7 cores' worth over 10 seconds is 37 CPU-seconds.
	rate, ok := vcpuRate(1_000_000, 1_000_000+37_000_000, start, start.Add(10*time.Second))
	if !ok {
		t.Fatal("expected a rate")
	}
	if math.Abs(rate-3.7) > 1e-9 {
		t.Errorf("rate = %v, want 3.7", rate)
	}
}

// "No rate yet" and "idle" are different claims, and the report must not
// conflate them: a consumer ranking sandboxes by load would otherwise be told a
// sandbox that has only just been seen is doing nothing.
func TestVCPURateReportsNoRateRatherThanZero(t *testing.T) {
	now := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name               string
		prevUsec, currUsec int64
		prevAt, currAt     time.Time
	}{
		{"no previous sample", 0, 5_000_000, time.Time{}, now},
		{"same instant", 1_000, 2_000, now, now},
		{"clock went backwards", 1_000, 2_000, now, now.Add(-time.Second)},
		{"counter went backwards", 9_000_000, 1_000, now, now.Add(time.Second)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, ok := vcpuRate(tc.prevUsec, tc.currUsec, tc.prevAt, tc.currAt); ok {
				t.Error("expected no rate")
			}
		})
	}
}

func sample(observedAt time.Time, usageUsec int64, procs ...sandboxapi.SandboxAgentProcessUsage) sandboxResourceSample {
	return sandboxResourceSample{Usage: sandboxapi.SandboxAgentResourceUsage{
		ObservedAt:   observedAt,
		Source:       sandboxapi.SandboxAgentResourceUsageSourceCgroup,
		CPU:          sandboxapi.SandboxAgentCPUUsage{UsageUsec: usageUsec},
		Memory:       sandboxapi.SandboxAgentMemoryUsage{CurrentBytes: 1 << 30, VirtualBytes: 1 << 31, ResidentBytes: 1 << 30},
		ProcessCount: int64(len(procs)),
		Processes:    procs,
	}}
}

func proc(pid, startTicks, cpuUsec int64, command string, rss int64) sandboxapi.SandboxAgentProcessUsage {
	return sandboxapi.SandboxAgentProcessUsage{
		Pid: pid, StartTicks: startTicks, CpuUsec: cpuUsec,
		Command: command, ResidentBytes: rss,
	}
}

type stubResourceSource struct {
	samples map[string]sandboxResourceSample
}

func (s stubResourceSource) ResourceSamples() map[string]sandboxResourceSample { return s.samples }

func TestSandboxUsageDifferencesAgainstThePreviousReport(t *testing.T) {
	base := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	source := stubResourceSource{samples: map[string]sandboxResourceSample{
		"sbx_a": sample(base, 10_000_000),
	}}
	reporter := &poolResourceReporter{samples: source, previous: map[string]sandboxResourceSample{}}

	// First report: counters, but no rate to compute yet.
	first := reporter.sandboxUsage([]string{"sbx_a"}, nil)
	if len(first) != 1 || first[0].CPU == nil || first[0].CPU.UsageUsec != 10_000_000 {
		t.Fatalf("first report = %+v", first)
	}
	if first[0].CPU.VCPUs != nil {
		t.Errorf("first report carried a rate: %v", *first[0].CPU.VCPUs)
	}

	// Second report, 20s later, 30 CPU-seconds burned: 1.5 cores.
	source.samples["sbx_a"] = sample(base.Add(20*time.Second), 10_000_000+30_000_000)
	second := reporter.sandboxUsage([]string{"sbx_a"}, nil)
	if second[0].CPU.VCPUs == nil {
		t.Fatal("second report carried no rate")
	}
	if got := *second[0].CPU.VCPUs; math.Abs(got-1.5) > 1e-9 {
		t.Errorf("vcpus = %v, want 1.5", got)
	}
	if got := second[0].CPU.WindowSeconds; math.Abs(got-20) > 1e-9 {
		t.Errorf("windowSeconds = %v, want 20", got)
	}
}

// A sandbox that stops using CPU is idle, and must report 0.0 rather than
// nothing — the opposite of the not-yet-measured case above.
func TestSandboxUsageReportsIdleAsZero(t *testing.T) {
	base := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	source := stubResourceSource{samples: map[string]sandboxResourceSample{"sbx_a": sample(base, 5_000_000)}}
	reporter := &poolResourceReporter{samples: source, previous: map[string]sandboxResourceSample{}}
	reporter.sandboxUsage([]string{"sbx_a"}, nil)

	source.samples["sbx_a"] = sample(base.Add(30*time.Second), 5_000_000)
	got := reporter.sandboxUsage([]string{"sbx_a"}, nil)
	if got[0].CPU.VCPUs == nil {
		t.Fatal("an idle sandbox reported no rate; idle is a measurement, not an absence")
	}
	if *got[0].CPU.VCPUs != 0 {
		t.Errorf("vcpus = %v, want 0", *got[0].CPU.VCPUs)
	}
}

// A sandbox that reported nothing — stopped, or unreachable this tick — still
// holds its disk, and dropping it would make a full pool look empty.
func TestSandboxUsageKeepsStorageOnlySandboxes(t *testing.T) {
	reporter := &poolResourceReporter{
		samples:  stubResourceSource{samples: map[string]sandboxResourceSample{}},
		previous: map[string]sandboxResourceSample{},
	}
	storage := []SandboxStorage{{SandboxID: "sbx_stopped", DataBytes: 4096, TotalBytes: 4096}}

	got := reporter.sandboxUsage([]string{"sbx_stopped"}, storage)
	if len(got) != 1 {
		t.Fatalf("got %d entries, want 1", len(got))
	}
	if got[0].Storage == nil || got[0].Storage.TotalBytes != 4096 {
		t.Errorf("storage = %+v, want the walked total", got[0].Storage)
	}
	// Absent, not zeroed: a zeroed currentBytes claims the sandbox holds no
	// memory, which is a different and false statement from "not measured".
	if got[0].CPU != nil || got[0].Memory != nil || got[0].ProcessCount != nil || got[0].ObservedAt != nil {
		t.Errorf("a sandbox that reported no counters carried measured fields: %+v", got[0])
	}
}

// A sandbox that vanishes must not leave a sample behind: if its ID were
// reissued, the new sandbox's first counter would be differenced against the
// dead one's.
func TestSandboxUsageForgetsSandboxesItNoLongerHosts(t *testing.T) {
	base := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	source := stubResourceSource{samples: map[string]sandboxResourceSample{"sbx_a": sample(base, 10_000_000)}}
	reporter := &poolResourceReporter{samples: source, previous: map[string]sandboxResourceSample{}}
	reporter.sandboxUsage([]string{"sbx_a"}, nil)

	reporter.sandboxUsage(nil, nil)
	if _, ok := reporter.previous["sbx_a"]; ok {
		t.Error("a sandbox no longer hosted was retained for differencing")
	}
}

// Ranking by the cumulative counter would put a long-lived idle daemon above a
// test run that has just started eating the box. Ranking by rate is the point.
func TestRankProcessesRanksByRateNotCumulative(t *testing.T) {
	base := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	// gopls has burned far more CPU in total but is doing nothing now; vitest
	// has just started and is burning 2 cores.
	previous := sample(base,
		0,
		proc(10, 100, 3_600_000_000, "gopls", 1<<30),
		proc(20, 900, 0, "vitest", 1<<28),
	).Usage
	current := []sandboxapi.SandboxAgentProcessUsage{
		proc(10, 100, 3_600_000_000, "gopls", 1<<30),
		proc(20, 900, 20_000_000, "vitest", 1<<28),
	}

	got := rankProcesses(current, base.Add(10*time.Second), previous)

	if len(got) == 0 {
		t.Fatal("no processes ranked")
	}
	if got[0].Command != "vitest" {
		t.Errorf("top process = %q, want vitest (the one actually burning CPU now)", got[0].Command)
	}
	if got[0].VCPUs == nil || math.Abs(*got[0].VCPUs-2.0) > 1e-9 {
		t.Errorf("vitest rate = %v, want 2.0", got[0].VCPUs)
	}
}

// PIDs are reused. Without the start time in the key, the recycled PID's small
// counter would be differenced against its predecessor's large one.
func TestRankProcessesDoesNotDifferenceARecycledPID(t *testing.T) {
	base := time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC)
	previous := sample(base, 0, proc(42, 100, 5_000_000_000, "old", 1<<20)).Usage
	// Same PID, different start time: a different process entirely.
	current := []sandboxapi.SandboxAgentProcessUsage{proc(42, 999_999, 1_000, "new", 1<<20)}

	got := rankProcesses(current, base.Add(10*time.Second), previous)

	if len(got) != 1 {
		t.Fatalf("got %d processes", len(got))
	}
	if got[0].VCPUs != nil {
		t.Errorf("a recycled PID was differenced against its predecessor: rate %v", *got[0].VCPUs)
	}
}

type stubRuntime struct {
	sandboxruntime.Runtime
	sandboxes []*sandboxruntime.Sandbox
	stored    []string
	err       error
	storedErr error
}

func (s stubRuntime) ListSandboxes(context.Context) ([]*sandboxruntime.Sandbox, error) {
	return s.sandboxes, s.err
}

func (s stubRuntime) StoredSandboxIDs(context.Context) ([]string, error) {
	return s.stored, s.storedErr
}

func testReporter(runtime sandboxruntime.Runtime) *poolResourceReporter {
	return &poolResourceReporter{runtime: runtime, logger: slog.New(slog.DiscardHandler), usageWait: modelUsageReadTimeout}
}

// Storage accounting must cover stopped sandboxes: they use no CPU but they
// still hold their trees.
func TestHostedSandboxIDsIncludesStoppedSandboxes(t *testing.T) {
	reporter := testReporter(stubRuntime{sandboxes: []*sandboxruntime.Sandbox{
		{SandboxID: "sbx_b", Status: sandboxruntime.StatusStopped},
		{SandboxID: "sbx_a", Status: sandboxruntime.StatusRunning},
		nil,
		{SandboxID: ""},
	}})

	ids, err := reporter.hostedSandboxIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "sbx_a" || ids[1] != "sbx_b" {
		t.Errorf("ids = %v, want [sbx_a sbx_b] sorted", ids)
	}
}

// An archived sandbox has no container at all — archiving keeps the tree and
// drops the container — and it is still occupying every byte it occupied while
// running. Enumerated from containers alone it would be invisible.
func TestHostedSandboxIDsIncludesArchivedTrees(t *testing.T) {
	reporter := testReporter(stubRuntime{
		sandboxes: []*sandboxruntime.Sandbox{{SandboxID: "sbx_live", Status: sandboxruntime.StatusRunning}},
		// sbx_live has both halves; sbx_archived is a tree and nothing else.
		stored: []string{"sbx_live", "sbx_archived", ""},
	})

	ids, err := reporter.hostedSandboxIDs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "sbx_archived" || ids[1] != "sbx_live" {
		t.Errorf("ids = %v, want [sbx_archived sbx_live] — the tree counts even with no container", ids)
	}
}

// A tree that cannot be read costs the trees, not the report: the containers
// are still worth reporting and the next tick tries again.
func TestHostedSandboxIDsSurvivesAnUnreadableTreeRoot(t *testing.T) {
	reporter := testReporter(stubRuntime{
		sandboxes: []*sandboxruntime.Sandbox{{SandboxID: "sbx_live", Status: sandboxruntime.StatusRunning}},
		storedErr: errors.New("permission denied"),
	})

	ids, err := reporter.hostedSandboxIDs(context.Background())
	if err != nil {
		t.Fatalf("an unreadable tree root failed the whole report: %v", err)
	}
	if len(ids) != 1 || ids[0] != "sbx_live" {
		t.Errorf("ids = %v, want the container that was readable", ids)
	}
}

func TestHostedSandboxIDsPropagatesRuntimeError(t *testing.T) {
	reporter := testReporter(stubRuntime{err: errors.New("boom")})
	if _, err := reporter.hostedSandboxIDs(context.Background()); err == nil {
		t.Error("expected the runtime error to propagate")
	}
}

func TestScanPoolStorageSeparatesEachSandboxTree(t *testing.T) {
	root := t.TempDir()
	// layout is rooted at an absolute container path, so the walk is exercised
	// through treeBytes directly against real directories here.
	write := func(dir string, size int) string {
		full := filepath.Join(root, dir)
		if err := os.MkdirAll(full, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(full, "f"), make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		return full
	}
	small := write("small", 100)
	large := write("large", 200_000)

	smallBytes := treeBytes(context.Background(), small)
	largeBytes := treeBytes(context.Background(), large)
	if smallBytes <= 0 || largeBytes <= 0 {
		t.Fatalf("treeBytes returned %d and %d", smallBytes, largeBytes)
	}
	if largeBytes <= smallBytes {
		t.Errorf("large tree (%d) did not exceed small tree (%d)", largeBytes, smallBytes)
	}
	// A tree that does not exist is zero, not an error: that is the truth for a
	// sandbox not yet created or already reaped.
	if got := treeBytes(context.Background(), filepath.Join(root, "absent")); got != 0 {
		t.Errorf("absent tree = %d, want 0", got)
	}
}

func TestWalkPoolTreesReportsEveryRequestedSandbox(t *testing.T) {
	// The trees are under an empty root, so every figure is zero — but the
	// shape must still name every sandbox asked about rather than dropping the
	// ones with nothing on disk.
	walk, ok := walkPoolTrees(context.Background(), layout.ContainerAt(t.TempDir()), "prj_1", "pool_1", []string{"sbx_a", "sbx_b"}, nil)
	if !ok {
		t.Fatal("sweep reported cancellation")
	}
	if len(walk.Sandboxes) != 2 {
		t.Fatalf("got %d sandboxes, want 2", len(walk.Sandboxes))
	}
	if walk.Sandboxes[0].SandboxID != "sbx_a" || walk.Sandboxes[1].SandboxID != "sbx_b" {
		t.Errorf("sandboxes = %+v", walk.Sandboxes)
	}
	if walk.ObservedAt.IsZero() {
		t.Error("a completed sweep must carry the moment it describes")
	}
}

func TestPoolFilesystemNamesTheContainerRoot(t *testing.T) {
	storage := poolFilesystem(layout.Container())
	if storage.Root != layout.ContainerRoot {
		t.Errorf("root = %q, want %q", storage.Root, layout.ContainerRoot)
	}
	// The walk is a separate, slower concern and is never filled in here.
	if storage.Walk != nil {
		t.Error("the cheap statfs path performed a walk")
	}
}

func TestFilesystemUsageFromBlocksExcludesReservedBlocks(t *testing.T) {
	// 1000 blocks total, 300 free, of which only 200 are available to an
	// unprivileged writer: 100 blocks are reserved and are neither used nor
	// available.
	usage := filesystemUsageFromBlocks(4096, 1000, 300, 200)

	if usage.TotalBytes != 1000*4096 {
		t.Errorf("total = %d", usage.TotalBytes)
	}
	if usage.UsedBytes != 700*4096 {
		t.Errorf("used = %d, want %d", usage.UsedBytes, 700*4096)
	}
	if usage.FreeBytes != 200*4096 {
		t.Errorf("free = %d, want %d", usage.FreeBytes, 200*4096)
	}
}

func TestFilesystemUsageFromBlocksSaturatesRatherThanOverflowing(t *testing.T) {
	usage := filesystemUsageFromBlocks(1<<20, math.MaxUint64, 0, 0)
	if usage.TotalBytes != math.MaxInt64 {
		t.Errorf("total = %d, want saturation at MaxInt64", usage.TotalBytes)
	}
}

func TestReadCgroupUsageReportsAbsenceRatherThanZeroes(t *testing.T) {
	if _, ok := readCgroupUsage(filepath.Join(t.TempDir(), "absent")); ok {
		t.Error("a missing cgroup hierarchy reported usage")
	}

	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cpu.stat"),
		[]byte("usage_usec 500\nuser_usec 300\nsystem_usec 200\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "memory.current"), []byte("2048\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	usage, ok := readCgroupUsage(root)
	if !ok {
		t.Fatal("expected usage")
	}
	if usage.CPUUsageUsec != 500 || usage.MemoryCurrentBytes != 2048 {
		t.Errorf("usage = %+v", usage)
	}
}

// The request this agent sends is hand-written, while the control plane decodes
// it into the type generated from server.yaml. Nothing but this test holds the
// two in agreement: a renamed or retyped field would otherwise be dropped in
// silence and show up as a resource report full of zeroes.
func TestPoolResourceReportRequestMatchesTheGeneratedContract(t *testing.T) {
	rate := 3.71
	poolRate := 8.1
	sandboxObservedAt := time.Date(2026, 8, 27, 11, 59, 57, 0, time.UTC)
	processCount := int64(42)
	sent := PoolResourceReportRequest{
		Report: PoolReport{
			ReportedAt: time.Date(2026, 8, 27, 12, 0, 0, 0, time.UTC),
			CPU: PoolCPUUsage{
				UsageUsec: 900_000_000, UserUsec: 700_000_000, SystemUsec: 200_000_000,
				VCPUs: &poolRate, WindowSeconds: 30, CapacityVCPUs: 16,
			},
			Memory: PoolMemoryUsage{CurrentBytes: 24 << 30, PeakBytes: 26 << 30, AvailableBytes: 8 << 30},
			Storage: PoolStorage{
				Root:       layout.ContainerRoot,
				Filesystem: FilesystemUsage{TotalBytes: 500 << 30, UsedBytes: 120 << 30, FreeBytes: 380 << 30},
				Walk: &PoolStorageWalk{
					ObservedAt:      time.Date(2026, 8, 27, 11, 52, 0, 0, time.UTC),
					DurationMillis:  11400,
					IntervalSeconds: 570,
					NextScanAt:      time.Date(2026, 8, 27, 12, 1, 30, 0, time.UTC),
					CacheBytes:      41 << 30,
					BuildBytes:      9 << 30,
					// Per-sandbox results ride the sandbox entries, never the
					// pool's storage record, so this must not reach the wire.
					Sandboxes: []SandboxStorage{{SandboxID: "sbx_a", DataBytes: 2048, TotalBytes: 6144}},
				},
			},
		},
		Sandboxes: []SandboxResourceUsage{{
			SandboxID:    "sbx_a",
			ObservedAt:   &sandboxObservedAt,
			Source:       "cgroup",
			CPU:          &SandboxCPUUsage{UsageUsec: 8_204_113_000, VCPUs: &rate, WindowSeconds: 30},
			Memory:       &SandboxMemoryUsage{CurrentBytes: 6 << 30, VirtualBytes: 12 << 30, ResidentBytes: 5 << 30},
			ProcessCount: &processCount,
			Processes:    []ProcessResourceUsage{{PID: 100, Command: "node", Cmdline: "node vitest", CPUUsec: 90, VCPUs: &rate, ResidentBytes: 1 << 30}},
			Storage:      &SandboxStorage{SandboxID: "sbx_a", DataBytes: 2048, TotalBytes: 6144},
		}},
	}

	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	var got apimodel.ReportPoolResourcesBody
	if err := got.UnmarshalJSON(body); err != nil {
		t.Fatalf("the control plane could not decode this agent's report: %v\n%s", err, body)
	}

	if !got.Report.ReportedAt.Equal(sent.Report.ReportedAt) {
		t.Errorf("reportedAt = %v, want %v", got.Report.ReportedAt, sent.Report.ReportedAt)
	}
	if got.Report.CPU.UsageUsec != sent.Report.CPU.UsageUsec || got.Report.CPU.Vcpus.Or(0) != poolRate {
		t.Errorf("pool cpu = %+v", got.Report.CPU)
	}
	if got.Report.CPU.CapacityVcpus.Or(0) != 16 {
		t.Errorf("capacityVcpus = %v, want 16", got.Report.CPU.CapacityVcpus.Or(0))
	}
	if got.Report.Memory.CurrentBytes != sent.Report.Memory.CurrentBytes || got.Report.Memory.AvailableBytes.Or(0) != 8<<30 {
		t.Errorf("pool memory = %+v", got.Report.Memory)
	}
	if got.Report.Storage.Root != layout.ContainerRoot {
		t.Errorf("pool storage root = %q", got.Report.Storage.Root)
	}
	if got.Report.Storage.Filesystem.FreeBytes != 380<<30 || got.Report.Storage.Filesystem.UsedBytes != 120<<30 {
		t.Errorf("filesystem = %+v", got.Report.Storage.Filesystem)
	}
	walk, ok := got.Report.Storage.Walk.Get()
	if !ok {
		t.Fatal("the walk did not survive the encoding")
	}
	if walk.CacheBytes != 41<<30 || walk.BuildBytes != 9<<30 {
		t.Errorf("walked totals = %+v", walk)
	}
	// The schedule is what makes a cached figure honest, so it has to cross.
	if walk.DurationMillis != 11400 || walk.IntervalSeconds != 570 {
		t.Errorf("walk schedule = %+v", walk)
	}
	if walk.ObservedAt.IsZero() || walk.NextScanAt.IsZero() {
		t.Errorf("walk timestamps = %+v", walk)
	}
	// Per-sandbox disk lives on the sandbox entries alone. Sending it on the
	// pool's walk record too would be the same figure in two places, free to
	// disagree the moment one is refreshed and the other is not.
	var raw struct {
		Report struct {
			Storage struct {
				Walk map[string]any `json:"walk"`
			} `json:"storage"`
		} `json:"report"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("re-decode request: %v", err)
	}
	if _, duplicated := raw.Report.Storage.Walk["sandboxes"]; duplicated {
		t.Error("per-sandbox storage was duplicated onto the pool's walk record")
	}

	if len(got.Sandboxes) != 1 {
		t.Fatalf("got %d sandboxes", len(got.Sandboxes))
	}
	sandbox := got.Sandboxes[0]
	if sandbox.SandboxId != "sbx_a" || sandbox.Source.Or("") != "cgroup" {
		t.Errorf("sandbox identity = %+v", sandbox)
	}
	cpu, ok := sandbox.CPU.Get()
	if !ok || cpu.UsageUsec != 8_204_113_000 || cpu.Vcpus.Or(0) != rate {
		t.Errorf("sandbox cpu = %+v (present=%v)", cpu, ok)
	}
	memory, ok := sandbox.Memory.Get()
	if !ok || memory.VirtualBytes != 12<<30 || memory.ResidentBytes != 5<<30 {
		t.Errorf("sandbox memory = %+v (present=%v)", memory, ok)
	}
	if sandbox.ProcessCount.Or(0) != 42 {
		t.Errorf("processCount = %v", sandbox.ProcessCount.Or(0))
	}
	if len(sandbox.Processes) != 1 || sandbox.Processes[0].Command != "node" {
		t.Errorf("processes = %+v", sandbox.Processes)
	}
	if storage, ok := sandbox.Storage.Get(); !ok || storage.TotalBytes != 6144 {
		t.Errorf("sandbox storage = %+v (present=%v)", storage, ok)
	}
}

// A stopped sandbox is not an unmeasured one. It is never polled, so it has no
// sample at all, and it contributes a known zero — conflating that with "no
// rate yet" meant a pool with one stopped sandbox never reported a total.
func TestTotalUsageCountsAStoppedSandboxAsZero(t *testing.T) {
	rate := 2.5
	running := SandboxResourceUsage{SandboxID: "sbx_a", CPU: &SandboxCPUUsage{VCPUs: &rate}}
	stopped := SandboxResourceUsage{SandboxID: "sbx_b"}
	services := 0.5
	report := PoolReport{
		CPU:    PoolCPUUsage{VCPUs: &services, CapacityVCPUs: 8},
		Memory: PoolMemoryUsage{CurrentBytes: 1 << 30, CapacityBytes: 16 << 30},
	}

	total := totalUsage(report, []SandboxResourceUsage{running, stopped})

	if total.VCPUs == nil {
		t.Fatal("a stopped sandbox suppressed the total")
	}
	if math.Abs(*total.VCPUs-3.0) > 1e-9 {
		t.Errorf("total = %v, want 3.0 (0.5 services + 2.5 running + 0 stopped)", *total.VCPUs)
	}
	if total.SandboxCount != 2 {
		t.Errorf("sandboxCount = %d, want 2", total.SandboxCount)
	}
}

// A sandbox that was sampled once and not yet twice genuinely has not been
// measured, and no total covering it is complete.
func TestTotalUsageIsAbsentWhileASandboxIsStillUnmeasured(t *testing.T) {
	services := 0.5
	unmeasured := SandboxResourceUsage{SandboxID: "sbx_a", CPU: &SandboxCPUUsage{UsageUsec: 1}}
	report := PoolReport{CPU: PoolCPUUsage{VCPUs: &services, CapacityVCPUs: 8}}

	if total := totalUsage(report, []SandboxResourceUsage{unmeasured}); total.VCPUs != nil {
		t.Errorf("total = %v, want absent while a sandbox is unmeasured", *total.VCPUs)
	}
}

// The services' own rate is part of the sum, so a pool that has not measured
// itself has no total either.
func TestTotalUsageIsAbsentWithoutAServicesRate(t *testing.T) {
	rate := 2.5
	report := PoolReport{CPU: PoolCPUUsage{CapacityVCPUs: 8}}

	total := totalUsage(report, []SandboxResourceUsage{{SandboxID: "sbx_a", CPU: &SandboxCPUUsage{VCPUs: &rate}}})
	if total.VCPUs != nil {
		t.Errorf("total = %v, want absent without a services rate", *total.VCPUs)
	}
	// Capacity is not a measurement and is always carried.
	if total.CapacityVCPUs != 8 {
		t.Errorf("capacity = %v, want 8", total.CapacityVCPUs)
	}
}

// The data total is summed at sweep time rather than left to a reader, because
// the parts land on different rows — each sandbox's own — and a reader joining
// them can catch one refreshed and another not.
func TestWalkPoolTreesSumsEverySandboxIntoTheDataTotal(t *testing.T) {
	walk, ok := walkPoolTrees(context.Background(), layout.ContainerAt(t.TempDir()), "prj_1", "pool_1", []string{"sbx_a", "sbx_b"}, nil)
	if !ok {
		t.Fatal("sweep reported cancellation")
	}
	var sum int64
	for _, sb := range walk.Sandboxes {
		sum += sb.TotalBytes
	}
	if walk.DataBytes != sum {
		t.Errorf("dataBytes = %d, want the sandboxes' own trees summed (%d)", walk.DataBytes, sum)
	}
	// The shared cache is not in it: it belongs to no sandbox, and folding it
	// in would count one tree against every discobox that can see it.
	if walk.DataBytes != 0 && walk.DataBytes == walk.CacheBytes {
		t.Errorf("the shared cache leaked into the sandboxes' data total")
	}
}

// The pool's snapshots ride the report as the runtime lists them, and the
// control plane decodes them into the generated type: a renamed field would
// otherwise be dropped in silence and read as a pool holding none (#339).
func TestPoolSnapshotsMatchTheGeneratedContract(t *testing.T) {
	builtAt := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	size := int64(3 << 30)
	started := builtAt.Add(time.Minute)
	plan := sandboxruntime.SnapshotPlanName{
		Base:    "sha256:base",
		Agent:   "sha256:" + strings.Repeat("c", 64),
		Bundles: agentlayer.Pins{{Name: "discobox-platform", Digest: "sha256:" + strings.Repeat("a", 64)}, {Name: "discobox-harness-shell", Digest: "sha256:" + strings.Repeat("b", 64)}},
		Off:     []string{"docker"},
	}
	sent := PoolResourceReportRequest{Report: PoolReport{
		ReportedAt: builtAt,
		Storage:    PoolStorage{Root: layout.ContainerRoot},
		Snapshots: &sandboxruntime.SnapshotReport{
			Held:     []sandboxruntime.HeldSnapshot{{Key: "k1", Plan: &plan, BuiltAt: builtAt, SizeBytes: &size, LastUsedAt: &builtAt, Boxes: 2}, {Key: "k0", BuiltAt: builtAt}},
			Building: []sandboxruntime.BuildingSnapshot{{Key: "k2", Plan: plan, RequestedAt: builtAt, StartedAt: &started}, {Key: "k3", Plan: plan, RequestedAt: started}},
			Failed:   []sandboxruntime.FailedSnapshot{{Key: "k4", Plan: &plan, FailedAt: builtAt, RetryAfter: builtAt.Add(time.Hour), Error: "feature go failed: exit status 2"}, {Key: "k5", FailedAt: builtAt, RetryAfter: builtAt.Add(time.Hour)}},
		},
	}, Sandboxes: []SandboxResourceUsage{}}
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got apimodel.ReportPoolResourcesBody
	if err := got.UnmarshalJSON(body); err != nil {
		t.Fatalf("the control plane could not decode this agent's report: %v\n%s", err, body)
	}
	snapshots, ok := got.Report.Snapshots.Get()
	if !ok {
		t.Fatalf("the snapshots did not survive the encoding:\n%s", body)
	}
	if len(snapshots.Held) != 2 || len(snapshots.Building) != 2 || len(snapshots.Failed) != 2 {
		t.Fatalf("snapshots = %+v", snapshots)
	}
	held := snapshots.Held[0]
	heldPlan, ok := held.Plan.Get()
	if held.Key != "k1" || held.Boxes != 2 || held.SizeBytes.Or(0) != size || !held.BuiltAt.Equal(builtAt) || !held.LastUsedAt.Set || !ok {
		t.Errorf("held = %+v", held)
	}
	if heldPlan.Base != plan.Base || heldPlan.Agent.Or("") != plan.Agent || len(heldPlan.Bundles) != 2 || heldPlan.Bundles[1].Name != "discobox-harness-shell" || len(heldPlan.Off) != 1 {
		t.Errorf("held plan = %+v", heldPlan)
	}
	if snapshots.Held[1].Plan.Set || snapshots.Held[1].SizeBytes.Set {
		t.Errorf("a snapshot with no plan or size reported one: %+v", snapshots.Held[1])
	}
	if b := snapshots.Building[0]; b.Key != "k2" || !b.StartedAt.Set || b.Plan.Base != plan.Base {
		t.Errorf("building = %+v", b)
	}
	if snapshots.Building[1].StartedAt.Set {
		t.Error("a queued build reported a start")
	}
	if f := snapshots.Failed[0]; f.Key != "k4" || f.Error.Or("") != "feature go failed: exit status 2" || !f.RetryAfter.Equal(builtAt.Add(time.Hour)) {
		t.Errorf("failed = %+v", f)
	}

	// A report whose listing failed carries none, which a reader tells from
	// a pool that has none.
	sent.Report.Snapshots = nil
	if body, err = json.Marshal(sent); err != nil {
		t.Fatal(err)
	}
	got = apimodel.ReportPoolResourcesBody{}
	if err := got.UnmarshalJSON(body); err != nil {
		t.Fatal(err)
	}
	if got.Report.Snapshots.Set {
		t.Error("a report with no listing carried snapshots")
	}
}

// What a sandbox started from rides each state observation in the shape the
// control plane decodes (#339).
func TestSandboxStateStartedFromMatchesTheGeneratedContract(t *testing.T) {
	sent := SandboxStateRequest{
		BootID:     "boot_1",
		Sequence:   1,
		ReportedAt: time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC),
		Complete:   true,
		States: []SandboxState{
			{SandboxID: "sbx_a", State: "running", StartedFrom: sandboxStartedFrom(&sandboxruntime.StartedFrom{Snapshot: "k1"})},
			{SandboxID: "sbx_b", State: "stopped", StartedFrom: sandboxStartedFrom(&sandboxruntime.StartedFrom{})},
			{SandboxID: "sbx_c", State: "stopped", StartedFrom: sandboxStartedFrom(nil)},
		},
	}
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got apimodel.ReportPoolSandboxStatesBody
	if err := got.UnmarshalJSON(body); err != nil {
		t.Fatalf("the control plane could not decode this agent's states: %v\n%s", err, body)
	}
	if from, ok := got.States[0].StartedFrom.Get(); !ok || from.From != "snapshot" || from.Snapshot.Or("") != "k1" {
		t.Errorf("sbx_a started from %+v", got.States[0].StartedFrom)
	}
	if from, ok := got.States[1].StartedFrom.Get(); !ok || from.From != "base" || from.Snapshot.Set {
		t.Errorf("sbx_b started from %+v", got.States[1].StartedFrom)
	}
	if got.States[2].StartedFrom.Set {
		t.Errorf("sbx_c, which said nothing, started from %+v", got.States[2].StartedFrom)
	}
}

// The sandboxes a complete sync holds and could not read cross to the
// control plane as the generated contract names them, and a batch with none
// sends no field at all, so a server older than it still takes that batch
// (ADR 26-12-05-569 §§1, 4).
func TestSandboxStateUnreadMatchesTheGeneratedContract(t *testing.T) {
	sent := SandboxStateRequest{
		BootID:     "boot_1",
		Sequence:   1,
		ReportedAt: time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC),
		Complete:   true,
		States:     []SandboxState{{SandboxID: "sbx_a", State: "running"}},
		Unread:     []string{"sbx_b"},
	}
	body, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var got apimodel.ReportPoolSandboxStatesBody
	if err := got.UnmarshalJSON(body); err != nil {
		t.Fatalf("the control plane could not decode this agent's states: %v\n%s", err, body)
	}
	if !slices.Equal(got.Unread, []string{"sbx_b"}) {
		t.Errorf("unread decoded as %v, want [sbx_b]", got.Unread)
	}

	sent.Unread = nil
	body, err = json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["unread"]; ok {
		t.Errorf("a batch with nothing unread sends the field: %s", body)
	}
}

type stubUsage struct {
	asked map[string]time.Time
	usage map[string]proxy.AuditUsage
}

func (s *stubUsage) Usage(_ context.Context, sandboxID string, since time.Time) (proxy.AuditUsage, error) {
	s.asked[sandboxID] = since
	return s.usage[sandboxID], nil
}

// Standing is not what these tests read.
func (*stubUsage) Standing(context.Context, string) (proxy.AuditStanding, error) {
	return proxy.AuditStanding{}, nil
}

// Each sandbox's entry carries its tokens as the proxy counted them, with the
// task asked from its last send, and a sandbox nothing was counted for
// carries none.
func TestTheReportCarriesEachSandboxsModelUsage(t *testing.T) {
	runtime := sandboxruntime.NewMemorySandboxRuntime()
	sent := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if err := runtime.RecordSend(context.Background(), "sbx_a", sent); err != nil {
		t.Fatal(err)
	}
	usage := &stubUsage{asked: map[string]time.Time{}, usage: map[string]proxy.AuditUsage{
		"sbx_a": {SeriesID: "series-1", Models: []modelusage.ModelCounts{{Model: "m", Requests: 1, Counts: modelusage.Counts{Input: 5}}}},
	}}
	reporter := testReporter(runtime)
	reporter.audit = usage
	sandboxes := []SandboxResourceUsage{{SandboxID: "sbx_a"}, {SandboxID: "sbx_b"}}
	reporter.attachModelUsage(context.Background(), sandboxes)

	if !usage.asked["sbx_a"].Equal(sent) || !usage.asked["sbx_b"].IsZero() {
		t.Fatalf("task asked from %v, want each sandbox's last send", usage.asked)
	}
	if sandboxes[0].Models == nil || sandboxes[0].Models.SeriesID != "series-1" {
		t.Fatalf("sbx_a's models = %+v, want its usage", sandboxes[0].Models)
	}
	if sandboxes[1].Models != nil {
		t.Fatalf("sbx_b's models = %+v, want none", sandboxes[1].Models)
	}
}

// stalledUsage is a pool proxy that never answers a usage read.
type stalledUsage struct{}

func (stalledUsage) Usage(ctx context.Context, _ string, _ time.Time) (proxy.AuditUsage, error) {
	<-ctx.Done()
	return proxy.AuditUsage{}, ctx.Err()
}

func (stalledUsage) Standing(ctx context.Context, _ string) (proxy.AuditStanding, error) {
	<-ctx.Done()
	return proxy.AuditStanding{}, ctx.Err()
}

type recordingResourceClient struct {
	sent     chan PoolResourceReportRequest
	deadline chan time.Duration
}

func (c recordingResourceClient) ReportPoolResources(ctx context.Context, req PoolResourceReportRequest) error {
	deadline, _ := ctx.Deadline()
	c.deadline <- time.Until(deadline)
	c.sent <- req
	return nil
}

// A pool proxy that never answers a usage read costs the report its model
// tokens, not the report: the reads stop at their own deadline, and the
// report goes out with the time the reads left it, without models.
func TestAStalledUsageReadStillSendsTheReport(t *testing.T) {
	client := recordingResourceClient{sent: make(chan PoolResourceReportRequest, 1), deadline: make(chan time.Duration, 1)}
	reporter := &poolResourceReporter{
		logger:   slog.New(slog.DiscardHandler),
		identity: &Identity{},
		runtime: stubRuntime{Runtime: sandboxruntime.NewMemorySandboxRuntime(), sandboxes: []*sandboxruntime.Sandbox{
			{SandboxID: "sbx_a", Status: sandboxruntime.StatusRunning},
			{SandboxID: "sbx_b", Status: sandboxruntime.StatusStopped},
		}},
		samples:   stubResourceSource{},
		client:    client,
		audit:     stalledUsage{},
		usageWait: 50 * time.Millisecond,
		storage:   &storageScanner{},
		previous:  map[string]sandboxResourceSample{},
	}

	start := time.Now()
	reporter.report(context.Background())
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("the report took %v, want it bounded by the usage reads' own deadline", took)
	}
	select {
	case req := <-client.sent:
		if len(req.Sandboxes) != 2 {
			t.Fatalf("sandboxes = %+v, want both", req.Sandboxes)
		}
		for _, sandbox := range req.Sandboxes {
			if sandbox.Models != nil {
				t.Errorf("%s's models = %+v, want none from a proxy that never answered", sandbox.SandboxID, sandbox.Models)
			}
		}
	default:
		t.Fatal("no report was sent")
	}
	if left := <-client.deadline; left < resourceReportTimeout-5*time.Second {
		t.Errorf("the report had %v of its deadline left, want nearly all of %v", left, resourceReportTimeout)
	}
}

// slowFirstUsage never answers for one sandbox, and answers every other.
type slowFirstUsage struct{ stalled string }

func (s slowFirstUsage) Usage(ctx context.Context, sandboxID string, _ time.Time) (proxy.AuditUsage, error) {
	if sandboxID == s.stalled {
		<-ctx.Done()
		return proxy.AuditUsage{}, ctx.Err()
	}
	return proxy.AuditUsage{SeriesID: "series-" + sandboxID}, nil
}

func (slowFirstUsage) Standing(context.Context, string) (proxy.AuditStanding, error) {
	return proxy.AuditStanding{}, nil
}

// A sandbox whose read always spends the reads' time does not starve the
// ones sorted after it: the next tick starts after the read that stopped.
func TestAStalledFirstSandboxDoesNotStarveTheRest(t *testing.T) {
	reporter := testReporter(sandboxruntime.NewMemorySandboxRuntime())
	reporter.audit = slowFirstUsage{stalled: "sbx_a"}
	reporter.usageWait = 50 * time.Millisecond
	read := map[string]bool{}
	for range 2 {
		sandboxes := []SandboxResourceUsage{{SandboxID: "sbx_a"}, {SandboxID: "sbx_b"}, {SandboxID: "sbx_c"}}
		reporter.attachModelUsage(context.Background(), sandboxes)
		for _, sandbox := range sandboxes {
			if sandbox.Models != nil {
				read[sandbox.SandboxID] = true
			}
		}
	}
	if !read["sbx_b"] || !read["sbx_c"] || read["sbx_a"] {
		t.Fatalf("sandboxes read over two ticks = %v, want sbx_b and sbx_c", read)
	}
}
