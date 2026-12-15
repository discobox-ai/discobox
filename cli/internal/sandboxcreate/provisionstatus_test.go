package sandboxcreate

import (
	"fmt"
	"strings"
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// provisioning builds a sandbox whose runtime says what the test is about.
func provisioning(runtime apimodel.SandboxRuntime) *apimodel.Sandbox {
	return &apimodel.Sandbox{Runtime: runtime}
}

// recentProgress is a phase reported just now, which is what the pool agent
// does for as long as the work is underway.
func recentProgress(phase apiclientgen.SandboxProvisionPhase) apimodel.SandboxRuntime {
	return apimodel.SandboxRuntime{
		State: apiclientgen.SandboxRuntimeStatePending,
		ProvisionProgress: apiclientgen.NewOptSandboxProvisionProgress(
			apimodel.SandboxProvisionProgress{Phase: phase},
		),
		ProvisionProgressAt: apiclientgen.NewOptDateTime(time.Now()),
	}
}

// A waiting client says what the sandbox is doing, and the recorded phase beats
// every inference that could be drawn from state.
func TestProvisionStatusPrefersTheRecordedPhase(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase apiclientgen.SandboxProvisionPhase
		want  Step
	}{
		{"pull", apiclientgen.SandboxProvisionPhasePullingImage, "pulling the discobox image"},
		{"volumes", apiclientgen.SandboxProvisionPhasePreparingVolumes, "preparing the discobox's storage"},
		{"source", apiclientgen.SandboxProvisionPhaseMaterializingSource, "sandbox checking out source"},
		{"create", apiclientgen.SandboxProvisionPhaseCreatingContainer, "creating the container"},
		{"start", apiclientgen.SandboxProvisionPhaseStartingContainer, "starting the container"},
		{"agent", apiclientgen.SandboxProvisionPhaseWaitingForAgent, "waiting for the discobox to come up"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProvisionStatus(provisioning(recentProgress(tc.phase))); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

// A box its own egress restricts waits for its pool's snapshot, and says why.
func TestProvisionStatusSaysWhyItWaitsForASnapshot(t *testing.T) {
	runtime := recentProgress(apiclientgen.SandboxProvisionPhaseWaitingForSnapshot)
	progress := runtime.ProvisionProgress.Value
	progress.Reason = apiclientgen.NewOptString("its plan's snapshot is being built, started 3m0s ago")
	runtime.ProvisionProgress = apiclientgen.NewOptSandboxProvisionProgress(progress)
	got := ProvisionStatus(provisioning(runtime))
	if want := Step("waiting for the pool's snapshot of its features: its plan's snapshot is being built, started 3m0s ago"); got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}

// A phase this build has never heard of is still the server's own word for what
// it is doing, and beats saying nothing. A CLI is routinely older than the
// control plane it talks to.
func TestProvisionStatusReportsAnUnknownPhase(t *testing.T) {
	got := ProvisionStatus(provisioning(recentProgress("warming_the_cache")))
	if got != "warming the cache" {
		t.Fatalf("status = %q, want the unknown phase spelled out", got)
	}
}

// The record is the last report and is never cleared, so a phase that stopped
// being restated is describing the past. Reporting it would leave a status line
// insisting on work that finished long ago.
func TestProvisionStatusIgnoresAStalePhase(t *testing.T) {
	runtime := recentProgress(apiclientgen.SandboxProvisionPhasePullingImage)
	runtime.ProvisionProgressAt = apiclientgen.NewOptDateTime(time.Now().Add(-2 * ProvisionProgressFresh))

	got := ProvisionStatus(provisioning(runtime))
	if got != "waiting for the pool agent to become ready" {
		t.Fatalf("status = %q, want the state-based answer once the phase has aged out", got)
	}
}

// Nothing is reported for a sandbox with nothing left to provision. The wait
// that remains is inside it — the harness install and the terminal launch — and
// no channel reports that upward (ADR 0060), so the caller keeps its own line
// rather than being handed a wrong one.
func TestProvisionStatusSaysNothingAboutAUsableSandbox(t *testing.T) {
	runtime := recentProgress(apiclientgen.SandboxProvisionPhaseWaitingForAgent)
	runtime.State = apiclientgen.SandboxRuntimeStateReady
	runtime.RuntimeState = apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning)
	runtime.Generation, runtime.ObservedGeneration = 3, 3

	if got := ProvisionStatus(provisioning(runtime)); got != "" {
		t.Fatalf("status = %q, want nothing for a sandbox that is already up", got)
	}
}

// An unconverged sandbox is not usable however ready its state reads: the
// reconciler is still acting on newer intent, which is exactly the window in
// which a pushed source is being materialized.
func TestProvisionStatusWaitsOnAnUnconvergedSandbox(t *testing.T) {
	runtime := apimodel.SandboxRuntime{
		State:              apiclientgen.SandboxRuntimeStateReady,
		RuntimeState:       apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning),
		Generation:         4,
		ObservedGeneration: 3,
	}
	if got := ProvisionStatus(provisioning(runtime)); got != "preparing the discobox" {
		t.Fatalf("status = %q, want the sandbox still treated as provisioning", got)
	}
}

// A failure is an answer, not a phase, and it carries the reason the reconciler
// recorded rather than a generic line.
func TestProvisionStatusReportsAFailureWithItsReason(t *testing.T) {
	runtime := apimodel.SandboxRuntime{
		State:        apiclientgen.SandboxRuntimeStateFailed,
		ErrorMessage: apiclientgen.NewOptString("pull image: not found"),
	}
	if got := ProvisionStatus(provisioning(runtime)); got != "the discobox failed: pull image: not found" {
		t.Fatalf("status = %q, want the recorded reason", got)
	}
}

// repairing is a failed sandbox a repair has been recorded for and has not
// landed on: the state still reads failed, the message went with the intent,
// and the generation is one nothing has observed.
func repairing(repair apiclientgen.OptSandboxAutomaticRepair) apimodel.SandboxRuntime {
	return apimodel.SandboxRuntime{
		State:              apiclientgen.SandboxRuntimeStateFailed,
		DisplayState:       apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateRepairing),
		Generation:         5,
		ObservedGeneration: 4,
		AutomaticRepair:    repair,
	}
}

// automaticRepair is the record of a repair nobody typed.
func automaticRepair(generation int64, failure string) apiclientgen.OptSandboxAutomaticRepair {
	repair := apimodel.SandboxAutomaticRepair{Generation: generation, StartedAt: time.Now(), Trigger: "exec attach"}
	if failure != "" {
		repair.Failure = apiclientgen.NewOptString(failure)
	}
	return apiclientgen.NewOptSandboxAutomaticRepair(repair)
}

// A repair in flight is not the failure it is answering. The state still reads
// failed until the repair lands, and saying "the discobox failed" over an
// attach that is about to connect is the one line that would be wrong
// (ADR 26-10-12-711 §8).
func TestProvisionStatusSaysARepairIsRunningRatherThanThatItFailed(t *testing.T) {
	got := ProvisionStatus(provisioning(repairing(apiclientgen.OptSandboxAutomaticRepair{})))
	if got != "repairing the discobox" {
		t.Fatalf("status = %q, want a typed repair said plainly", got)
	}
}

// A repair nobody typed says what set it off and the failure it answers:
// nobody asked for it, so the line is the only place it is explained.
func TestProvisionStatusNamesWhatAnAutomaticRepairAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repair apiclientgen.OptSandboxAutomaticRepair
		want   Step
	}{
		{"with the failure", automaticRepair(5, "create container:\n EOF"), "repairing the discobox: exec attach found it failed with no container (create container: EOF)"},
		{"with no failure recorded", automaticRepair(5, ""), "repairing the discobox: exec attach found it failed with no container"},
		// The record is kept after its repair lands, so one from an earlier
		// generation describes a repair that is over: this one was typed.
		{"an earlier repair's record", automaticRepair(3, "EOF"), "repairing the discobox"},
	} {
		if got := ProvisionStatus(provisioning(repairing(tc.repair))); got != tc.want {
			t.Errorf("%s: status = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The rebuild a repair runs reports its phases like any other, and the phase
// is what is happening now. It stays one line, and still says it is a repair.
func TestProvisionStatusShowsARepairsPhase(t *testing.T) {
	runtime := repairing(automaticRepair(5, "EOF"))
	runtime.ProvisionProgress = apiclientgen.NewOptSandboxProvisionProgress(
		apimodel.SandboxProvisionProgress{Phase: apiclientgen.SandboxProvisionPhaseCreatingContainer},
	)
	runtime.ProvisionProgressAt = apiclientgen.NewOptDateTime(time.Now())
	if got := ProvisionStatus(provisioning(runtime)); got != "repairing the discobox: creating the container" {
		t.Fatalf("status = %q, want the repair's phase", got)
	}
}

// The cause is only a repair in flight's. Once it has landed the record is
// history, and a line built from it would describe a repair that is over.
func TestAutomaticRepairCauseIsOnlyARepairInFlights(t *testing.T) {
	landed := repairing(automaticRepair(5, "EOF"))
	landed.DisplayState = apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateRunning)
	if got := AutomaticRepairCause(provisioning(landed)); got != "" {
		t.Fatalf("cause = %q, want none for a repair that has landed", got)
	}
}

// A sandbox parked waiting for its push says so. Nothing server-side can move
// it along — the client owes it the source (ADR 0039) — so this is the one
// phase a user can act on.
func TestProvisionStatusNamesTheSourcePush(t *testing.T) {
	runtime := apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStateAwaitingSource}
	if got := ProvisionStatus(provisioning(runtime)); got != "waiting for source delivery" {
		t.Fatalf("status = %q, want the push named", got)
	}
}

// A sandbox cloning its source says which source and how far in, for as long
// as the pool restates it: a full clone of a large remote is often most of
// the wait, and "waiting for the pool agent" was what it said instead (#138).
func TestProvisionStatusNamesTheCloneAndHowFarItHasGot(t *testing.T) {
	const source = "github.com/discobox-ai/discobox"
	for _, tc := range []struct {
		name  string
		clone apimodel.SandboxCloneProgress
		want  Step
	}{
		{"not started", apimodel.SandboxCloneProgress{Source: source}, "sandbox checking out " + source},
		{"control characters", apimodel.SandboxCloneProgress{Source: "example.com/a\x1b[2Jb\u202e"}, `sandbox checking out example.com/a\x1b[2Jb\u202e`},
		{"counting", apimodel.SandboxCloneProgress{
			Source: source,
			Stage:  apiclientgen.NewOptCloneProgressStage(apiclientgen.CloneProgressStageCounting),
		}, "sandbox checking out " + source + " — waiting for the remote to pack it"},
		{"receiving", apimodel.SandboxCloneProgress{
			Source:       source,
			Stage:        apiclientgen.NewOptCloneProgressStage(apiclientgen.CloneProgressStageReceiving),
			Objects:      apiclientgen.NewOptInt64(17739),
			ObjectsTotal: apiclientgen.NewOptInt64(35477),
			Bytes:        apiclientgen.NewOptInt64(15623782),
		}, "sandbox checking out " + source + " — 14.9 MiB, 50% of 35477 objects"},
		{"receiving before a throughput", apimodel.SandboxCloneProgress{
			Source:       source,
			Stage:        apiclientgen.NewOptCloneProgressStage(apiclientgen.CloneProgressStageReceiving),
			Objects:      apiclientgen.NewOptInt64(3),
			ObjectsTotal: apiclientgen.NewOptInt64(4),
		}, "sandbox checking out " + source + " — 75% of 4 objects"},
		{"resolving", apimodel.SandboxCloneProgress{
			Source:       source,
			Stage:        apiclientgen.NewOptCloneProgressStage(apiclientgen.CloneProgressStageResolving),
			Objects:      apiclientgen.NewOptInt64(2576),
			ObjectsTotal: apiclientgen.NewOptInt64(25762),
			Bytes:        apiclientgen.NewOptInt64(28940697),
		}, "sandbox checking out " + source + " — 27.6 MiB received, resolving deltas 9%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, phase := range []apiclientgen.SandboxProvisionPhase{
				apiclientgen.SandboxProvisionPhaseMaterializingSource,
				apiclientgen.SandboxProvisionPhaseFetchingSource,
			} {
				runtime := recentProgress(phase)
				progress := runtime.ProvisionProgress.Value
				progress.Clone = apiclientgen.NewOptSandboxCloneProgress(tc.clone)
				runtime.ProvisionProgress = apiclientgen.NewOptSandboxProvisionProgress(progress)
				want := tc.want
				if phase == apiclientgen.SandboxProvisionPhaseFetchingSource {
					want = Step(strings.Replace(string(want), "sandbox checking out ", "pool fetching ", 1))
				}
				for _, state := range []apiclientgen.SandboxRuntimeState{apiclientgen.SandboxRuntimeStatePending, apiclientgen.SandboxRuntimeStateAwaitingSource} {
					runtime.State = state
					if got := ProvisionStatus(provisioning(runtime)); got != want {
						t.Fatalf("phase %s state %s: status = %q, want %q", phase, state, got, want)
					}
				}
			}
		})
	}
}

// The pull's numbers are reported as the pair of counts they are. Both totals
// grow while the manifest is walked, so a percentage would visibly go
// backwards.
func TestPullLineReportsBothRatiosAndNoPercentage(t *testing.T) {
	line := string(pullLine(apimodel.SandboxPullProgress{
		Image:          "ghcr.io/discobox-ai/discobox-harness-codex:latest",
		Current:        apiclientgen.NewOptInt64(150 * 1024 * 1024),
		Total:          apiclientgen.NewOptInt64(400 * 1024 * 1024),
		Layers:         apiclientgen.NewOptInt(9),
		LayersComplete: apiclientgen.NewOptInt(4),
	}))
	want := "pulling discobox-harness-codex:latest — 150.0 MiB of 400.0 MiB, 4/9 layers"
	if line != want {
		t.Fatalf("pull line = %q, want %q", line, want)
	}
}

// A pull that has not been told any layer sizes yet reports what it has rather
// than a ratio against zero.
func TestPullLineHandlesAnUnsizedPull(t *testing.T) {
	line := string(pullLine(apimodel.SandboxPullProgress{
		Image:   "discobox-shell:latest",
		Current: apiclientgen.NewOptInt64(2048),
	}))
	if line != "pulling discobox-shell:latest — 2.0 KiB" {
		t.Fatalf("pull line = %q", line)
	}
}

// A recorded failure is whatever the thing that failed printed, and it is
// shown on a status line, in a table cell, and in the console. A sequence in
// it must reach the screen as text, not as an instruction to the terminal.
func TestOneLineEscapesWhatATerminalWouldActOn(t *testing.T) {
	got := OneLine("pull \x1b[2Kimage:\n  \u202enot\u009bfound \tdone")
	want := `pull \x1b[2Kimage: \u202enot\u009bfound done`
	if got != want {
		t.Fatalf("OneLine = %q, want %q", got, want)
	}
	if plain := "do request: Post \"http://127.0.0.1:32892/sandboxes\": EOF — café"; OneLine(plain) != plain {
		t.Fatalf("OneLine(%q) = %q, want ordinary text untouched", plain, OneLine(plain))
	}
}

func TestProvisionStatusIncludesAgentPreparation(t *testing.T) {
	runtime := apimodel.SandboxRuntime{
		State:        apiclientgen.SandboxRuntimeStateReady,
		RuntimeState: apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning),
		DisplayState: apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateStarting),
	}
	if got := ProvisionStatus(provisioning(runtime)); got != "preparing the discobox" {
		t.Fatalf("status = %q, want preparation while the running agent provisions", got)
	}
	runtime.ProvisionProgress = apiclientgen.NewOptSandboxProvisionProgress(apimodel.SandboxProvisionProgress{Phase: apiclientgen.SandboxProvisionPhaseMaterializingSource})
	runtime.ProvisionProgressAt = apiclientgen.NewOptDateTime(time.Now())
	if got := ProvisionStatus(provisioning(runtime)); got != "preparing the discobox" {
		t.Fatalf("recent pool phase hid agent preparation: %q", got)
	}
	runtime.State = apiclientgen.SandboxRuntimeStatePending
	if got := ProvisionStatus(provisioning(runtime)); got != "sandbox checking out source" {
		t.Fatalf("pending source delivery was hidden: %q", got)
	}
	runtime.State = apiclientgen.SandboxRuntimeStateReady
	runtime.Generation = 2
	if got := ProvisionStatus(provisioning(runtime)); got != "sandbox checking out source" {
		t.Fatalf("in-flight source delivery was hidden: %q", got)
	}
	runtime.ObservedGeneration = 2
	runtime.DisplayState.SetTo(apiclientgen.SandboxRuntimeDisplayStateRunning)
	if got := ProvisionStatus(provisioning(runtime)); got != "" {
		t.Fatalf("ready status = %q", got)
	}
}

func TestProvisionStatusDescribesBlockingPreparation(t *testing.T) {
	for _, tc := range []struct{ name, report, want string }{
		{"bundles", `{"state":"pending","ready":false,"features":{}}`, "loading provisioning bundles"},
		{"node", `{"state":"provisioning","ready":false,"features":{"core":{"state":"ready"},"node":{"state":"provisioning","step":"install"},"claude-code":{"state":"pending"},"nix":{"state":"provisioning","async":true,"step":"download"}}}`, "provisioning node / install"},
		{"failure", `{"state":"failed","ready":false,"error":"node install failed","features":{}}`, "discobox preparation failed: node install failed"},
		{"terminal", `{"state":"provisioning","ready":true,"features":{}}`, "connecting to the terminal"},
		{"untrusted", `{"state":"provisioning","ready":false,"features":{"node\u001b[31m":{"state":"provisioning","step":"install\nnow"}}}`, `provisioning node\x1b[31m / install now`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStateReady, Generation: 1, ObservedGeneration: 1, RuntimeState: apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning), DisplayState: apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateStarting)}
			runtime.AgentStatus = apiclientgen.NewOptNilSandboxRuntimeAgentStatus(apiclientgen.SandboxRuntimeAgentStatus{"provision": []byte(tc.report)})
			if got := ProvisionStatus(provisioning(runtime)); string(got) != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

// A running step's progress: what it says, how far, and what the box has
// received or how long nothing has arrived (ADR 26-11-24-336 §7).
func TestProgressText(t *testing.T) {
	now := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-2 * time.Second)
	for _, tc := range []struct {
		name     string
		progress *provisionspec.Progress
		want     string
	}{
		{"none", nil, ""},
		{"nothing yet", &provisionspec.Progress{ReceivedAt: recent}, ""},
		{"npm", &provisionspec.Progress{Detail: "installing @anthropic-ai/claude-code", Received: 18 << 20, ReceivedAt: recent}, "installing @anthropic-ai/claude-code — 18.0 MiB received"},
		{"apt", &provisionspec.Progress{Detail: "installing nodejs (amd64)", Percent: 62, ReceivedAt: recent}, "installing nodejs (amd64), 62%"},
		{"stalled", &provisionspec.Progress{Detail: "installing @anthropic-ai/claude-code", Received: 100, ReceivedAt: now.Add(-47 * time.Second)}, "installing @anthropic-ai/claude-code — nothing received for 45s"},
		{"stalled, no detail", &provisionspec.Progress{ReceivedAt: now.Add(-3 * time.Minute)}, "nothing received for 3m0s"},
		{"received only", &provisionspec.Progress{Received: 512, ReceivedAt: recent}, "512 B received"},
		{"download", &provisionspec.Progress{Detail: "downloading go.tar.gz from go.dev", Done: 12 << 20, Total: 48 << 20, Received: 13 << 20, ReceivedAt: now.Add(-time.Hour)}, "downloading go.tar.gz from go.dev, 12.0 MiB of 48.0 MiB (25%)"},
		{"no total", &provisionspec.Progress{Done: 3 << 10, ReceivedAt: recent}, "3.0 KiB"},
		{"a total under done", &provisionspec.Progress{Done: 3 << 10, Total: 1, ReceivedAt: recent}, "3.0 KiB"},
		{"escaped", &provisionspec.Progress{Detail: "bad\u001b[31m\nline", ReceivedAt: recent}, `bad\x1b[31m line`},
		{"no count", &provisionspec.Progress{Detail: "x"}, "x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProgressText(tc.progress, now); got != tc.want {
				t.Fatalf("ProgressText = %q, want %q", got, tc.want)
			}
		})
	}
}

// The wait for a box says how far each blocking feature's step has got.
func TestProvisionStatusCarriesAStepsProgress(t *testing.T) {
	at := time.Now().UTC().Format(time.RFC3339Nano)
	report := fmt.Sprintf(`{"state":"provisioning","ready":false,"features":{"core":{"state":"ready"},"claude-code":{"state":"provisioning","step":"cli","progress":{"detail":"installing @anthropic-ai/claude-code","received":19293798,"receivedAt":%q}}}}`, at)
	runtime := apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStateReady, Generation: 1, ObservedGeneration: 1, RuntimeState: apiclientgen.NewOptSandboxRuntimeRuntimeState(apiclientgen.SandboxRuntimeRuntimeStateRunning), DisplayState: apiclientgen.NewOptSandboxRuntimeDisplayState(apiclientgen.SandboxRuntimeDisplayStateStarting)}
	runtime.AgentStatus = apiclientgen.NewOptNilSandboxRuntimeAgentStatus(apiclientgen.SandboxRuntimeAgentStatus{"provision": []byte(report)})
	want := "provisioning claude-code / cli: installing @anthropic-ai/claude-code — 18.4 MiB received"
	if got := ProvisionStatus(provisioning(runtime)); string(got) != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}
