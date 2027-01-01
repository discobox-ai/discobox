package sandboxcreate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// Reading what a discobox that is not ready yet is being made to do, off the
// discobox's own record (ADR 0060).
//
// Provisioning is the pool agent's work, not this client's, so nothing here is
// an observation this process could make: the phase and the pull counts are
// recorded on the sandbox as they happen, and a client that wants to narrate a
// wait reads them. Rendering lives in this package rather than in a frontend
// for the same reason the Step constants do — two spellings of one phase is a
// difference users would read as a difference in behavior — and because both
// waits that narrate provisioning are reached from here: the wait for a
// discobox to park ready for its source, and the wait for an attach.

// ProvisionProgressFresh bounds how old a recorded phase may be and still be
// reported as what is happening now.
//
// The record is the last report and is never cleared, so a sandbox that
// finished provisioning yesterday still carries the phase it finished in. Work
// that is genuinely underway reports continuously — the pull reports twice a
// second, the pool restates materializing a source on every read of the
// sandbox's clone and waiting for the agent every ten seconds of a slow boot,
// and every other phase is published as it is entered — so a
// phase that has not been restated in this long is describing the past.
const ProvisionProgressFresh = 30 * time.Second

// ProvisionStatus is one line saying what a sandbox that is not ready yet is
// doing, or "" when there is nothing left for a client to wait on.
//
// The order is most specific first: a recorded phase beats an inference from
// state, because the phase is an observation from the process doing the work
// and the state is what the control plane has settled on.
func ProvisionStatus(sandbox *apimodel.Sandbox) Step {
	if sandbox == nil {
		return ""
	}
	runtime := sandbox.Runtime
	if Repairing(sandbox) {
		// Ahead of the state, which a repair leaves reading `failed` until it
		// lands: the failure it names is the one being repaired, and its
		// message went when the repair was recorded. The phase is the rebuild's
		// own and the more current of the two things to say, so it takes the
		// line once there is one.
		if phase := recordedPhase(runtime); phase != "" {
			return StepRepairing + ": " + phase
		}
		if cause := AutomaticRepairCause(sandbox); cause != "" {
			return StepRepairing + ": " + Step(cause)
		}
		return StepRepairing
	}
	switch runtime.State {
	case apiclientgen.SandboxRuntimeStateFailed:
		if message := strings.TrimSpace(runtime.ErrorMessage.Or("")); message != "" {
			return "the discobox failed: " + Step(message)
		}
		return "the discobox failed"
	case apiclientgen.SandboxRuntimeStateArchived:
		// Archived is answered rather than waited on (ADR 0022 §5), so an
		// attach against one fails fast and this never has time to matter. It
		// is named anyway so the line is never silently wrong.
		return "the discobox is archived"
	case apiclientgen.SandboxRuntimeStateAwaitingSource:
		if phase := recordedPhase(runtime); phase != "" {
			return phase
		}
		return "waiting for source delivery"
	}
	if provisioned(sandbox) {
		return ""
	}
	// A live agent still preparing has passed the pool's boot/source phases.
	// Its display state is the current report; a recent pool phase is past.
	if runtime.State == apiclientgen.SandboxRuntimeStateReady && runtime.Generation == runtime.ObservedGeneration &&
		runtime.RuntimeState.Or("") == apiclientgen.SandboxRuntimeRuntimeStateRunning && runtime.DisplayState.Or("") == apiclientgen.SandboxRuntimeDisplayStateStarting {
		if preparation := agentPreparation(runtime); preparation != "" {
			return preparation
		}
		return "preparing the discobox"
	}
	if phase := recordedPhase(runtime); phase != "" {
		return phase
	}
	// No phase to report. Either nothing hosts the sandbox yet, or the phase
	// has aged out, and in both cases the coarse answer is the honest one.
	if runtime.State == apiclientgen.SandboxRuntimeStatePending {
		// The truthful answer, and a thin one: the interesting half is what the
		// pool is busy doing instead, which lives on the pool. A caller holding
		// one refines this with PoolProvisionStatus.
		return StepWaitingForPool
	}
	switch runtime.RuntimeState.Or("") {
	case apiclientgen.SandboxRuntimeRuntimeStateStarting:
		return "starting the discobox"
	case apiclientgen.SandboxRuntimeRuntimeStateSuspended:
		return "resuming the discobox"
	}
	return "preparing the discobox"
}

// RecordedProvision is the provisioning a discobox's agent last reported
// (`runtime.agentStatus.provision`, its provision.json, ADR 26-10-16-423 §6),
// and false when it reported none. In a compact listing's row it is what is
// unfinished of it (`runtime.agentSummary.provision`), and false once every
// feature is ready. It is the one reader of that record: every string in it
// was written by the box, and is escaped where printed.
func RecordedProvision(runtime apimodel.SandboxRuntime) (provisionspec.Status, bool) {
	var raw []byte
	if agent, ok := runtime.AgentStatus.Get(); ok {
		raw = agent["provision"]
	} else if left, ok := runtime.AgentSummary.Value.Provision.Get(); ok {
		encoded, err := json.Marshal(left)
		if err != nil {
			return provisionspec.Status{}, false
		}
		raw = encoded
	}
	if len(raw) == 0 {
		return provisionspec.Status{}, false
	}
	var status provisionspec.Status
	if err := json.Unmarshal(raw, &status); err != nil {
		return provisionspec.Status{}, false
	}
	return status, true
}

// ProvisionFailure is why a discobox's provisioning failed, from its agent's
// report, or "" when it has not. It is the server's rule for a running
// discobox reading `error`: provisioning not ready, with an error. The text is
// the box's, unescaped; every caller escapes it for where it prints.
func ProvisionFailure(runtime apimodel.SandboxRuntime) string {
	status, ok := RecordedProvision(runtime)
	if !ok || status.Ready || strings.TrimSpace(status.Error) == "" {
		return ""
	}
	return "discobox preparation failed: " + strings.TrimSpace(status.Error)
}

// agentPreparation describes the readiness gate from the agent's own report.
// Pending precedes the feature plan, while the agent loads its pinned bundles.
// Async features do not delay a harness, and must not appear to hold attach up.
func agentPreparation(runtime apimodel.SandboxRuntime) Step {
	status, ok := RecordedProvision(runtime)
	if !ok {
		return ""
	}
	if status.Ready {
		return "connecting to the terminal"
	}
	if failed := ProvisionFailure(runtime); failed != "" {
		return Step(OneLine(failed))
	}
	if status.State == provisionspec.StatePending && len(status.Features) == 0 {
		return "loading provisioning bundles"
	}
	var active []string
	required := 0
	for _, name := range slices.Sorted(maps.Keys(status.Features)) {
		feature := status.Features[name]
		if feature.Async || feature.State == provisionspec.StateOff {
			continue
		}
		required++
		if feature.State == provisionspec.StateReady {
			continue
		}
		if feature.State == provisionspec.StateProvisioning && feature.Step != "" {
			item := OneLine(name) + " / " + OneLine(feature.Step)
			if progress := ProgressText(feature.Progress, time.Now()); progress != "" {
				item += ": " + progress
			}
			active = append(active, item)
		}
	}
	if required == 0 {
		return ""
	}
	activity := "preparing features"
	if len(active) > 0 {
		activity = "provisioning " + strings.Join(active, ", ")
	}
	return Step(activity)
}

// ProgressStalled is how long what a box receives may stand still before a
// step's progress says nothing is arriving, rather than what has
// (ADR 26-11-24-336 §7).
const ProgressStalled = 30 * time.Second

// ProgressText renders how far a running step has got, or "" when it says
// nothing yet: what the step says it is doing, how far in bytes or percent,
// and, for a step that counts no bytes of its own, what the box has received
// since it started, or how long nothing has arrived:
//
//	installing @anthropic-ai/claude-code — 18.4 MiB received
//	installing nodejs (amd64), 62%
//	go1.25.4.linux-amd64.tar.gz from go.dev, 12.0 MiB of 70.1 MiB (17%)
//	installing @anthropic-ai/claude-code — nothing received for 45s
//
// What the box received is the box's count, never the step's download, so it
// carries no percentage; a box that cannot count it reports none, and no
// stall is said of it. Every part is the box's word: the detail is escaped,
// and a total smaller than what is done is shown as no total.
func ProgressText(progress *provisionspec.Progress, now time.Time) string {
	if progress == nil {
		return ""
	}
	var parts []string
	if detail := OneLine(progress.Detail); detail != "" {
		parts = append(parts, detail)
	}
	done, total := max(progress.Done, 0), max(progress.Total, 0)
	switch {
	case total > 0 && done <= total:
		parts = append(parts, fmt.Sprintf("%s of %s (%d%%)", humanBytes(done), humanBytes(total), done*100/total))
	case done > 0:
		parts = append(parts, humanBytes(done))
	case progress.Percent > 0:
		parts = append(parts, fmt.Sprintf("%d%%", min(progress.Percent, 100)))
	}
	line := strings.Join(parts, ", ")
	if done > 0 || total > 0 {
		return line
	}
	// A box that could not count what it received says neither.
	var received string
	if !progress.ReceivedAt.IsZero() {
		if still := now.Sub(progress.ReceivedAt); still >= ProgressStalled {
			received = "nothing received for " + still.Truncate(5*time.Second).String()
		} else if progress.Received > 0 {
			received = humanBytes(progress.Received) + " received"
		}
	}
	switch {
	case received == "":
		return line
	case line == "":
		return received
	}
	return line + " — " + received
}

// StepRepairing is what a discobox says while a repair of it has been recorded
// and has not landed (ADR 26-10-12-711 §8).
const StepRepairing Step = "repairing the discobox"

// Repairing reports whether a repair of the sandbox, typed or automatic, is in
// flight.
//
// It is the server's displayState and nothing derived from it. A repair leaves
// the existence state reading `failed` until it lands, so every wait that takes
// `failed` for an answer asks this first: that failure is the one being
// repaired, not the wait's result.
func Repairing(sandbox *apimodel.Sandbox) bool {
	return sandbox != nil && sandbox.Runtime.DisplayState.Or("") == apiclientgen.SandboxRuntimeDisplayStateRepairing
}

// AutomaticRepairCause says why a repair nobody typed is running: what was
// being done to the discobox when it was found failed with no container, and
// the failure the repair answers. It is "" for a typed repair, and for a
// sandbox no repair is in flight on.
//
// The record outlives the repair (it is replaced by the next one), so its
// generation is what says the repair in flight is the one it describes.
func AutomaticRepairCause(sandbox *apimodel.Sandbox) string {
	if !Repairing(sandbox) {
		return ""
	}
	repair, ok := sandbox.Runtime.AutomaticRepair.Get()
	if !ok || repair.Generation != sandbox.Runtime.Generation {
		return ""
	}
	cause := "it had failed with no container"
	if trigger := OneLine(repair.Trigger); trigger != "" {
		cause = trigger + " found it failed with no container"
	}
	if failure := OneLine(repair.Failure.Or("")); failure != "" {
		cause += " (" + failure + ")"
	}
	return cause
}

// OneLine makes a recorded message fit to show on one row of a terminal: its
// white space is folded, and every rune a terminal would act on rather than
// show — a control, ESC among them, or an invisible format character such as a
// bidirectional override — is written as its Go escape.
//
// A status has one line, and a failure is whatever the thing that failed
// printed: a container runtime's error can quote an image name or a path as it
// was given. Shown raw, a sequence in it is an instruction to the reader's
// terminal.
func OneLine(value string) string {
	var b strings.Builder
	for _, r := range strings.Join(strings.Fields(value), " ") {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteRune(r)
		b.WriteString(quoted[1 : len(quoted)-1])
	}
	return b.String()
}

// provisioned reports whether the sandbox has nothing left to provision: the
// reconciler has finished the intent it is acting on, that intent settled as
// ready, and the container is up.
//
// The server projects blocking agent provisioning into displayState. Older
// servers omit that field; retain their lifecycle/runtime reading.
func provisioned(sandbox *apimodel.Sandbox) bool {
	runtime := sandbox.Runtime
	return runtime.DisplayState.Or(apiclientgen.SandboxRuntimeDisplayStateRunning) == apiclientgen.SandboxRuntimeDisplayStateRunning &&
		runtime.Generation == runtime.ObservedGeneration &&
		runtime.State == apiclientgen.SandboxRuntimeStateReady &&
		runtime.RuntimeState.Or("") == apiclientgen.SandboxRuntimeRuntimeStateRunning
}

// recordedPhase renders the pool agent's last provisioning report, or "" when
// there is none or it is too old to be describing the present.
func recordedPhase(runtime apimodel.SandboxRuntime) Step {
	progress, ok := runtime.ProvisionProgress.Get()
	if !ok {
		return ""
	}
	if observed, ok := runtime.ProvisionProgressAt.Get(); ok {
		if time.Since(observed) > ProvisionProgressFresh {
			return ""
		}
	}
	if pull, ok := progress.Pull.Get(); ok && progress.Phase == apiclientgen.SandboxProvisionPhasePullingImage {
		return pullLine(pull)
	}
	if clone, ok := progress.Clone.Get(); ok {
		switch progress.Phase {
		case apiclientgen.SandboxProvisionPhaseFetchingSource:
			return cloneLine(clone, "pool fetching ")
		case apiclientgen.SandboxProvisionPhaseMaterializingSource:
			return cloneLine(clone, "sandbox checking out ")
		}
	}
	switch progress.Phase {
	case apiclientgen.SandboxProvisionPhasePullingImage:
		return "pulling the discobox image"
	case apiclientgen.SandboxProvisionPhasePreparingVolumes:
		return "preparing the discobox's storage"
	case apiclientgen.SandboxProvisionPhaseFetchingSource:
		return "pool fetching source"
	case apiclientgen.SandboxProvisionPhaseMaterializingSource:
		// The sandbox clones every source itself, from the remote or from the
		// pool's origin for one delivered from the client's machine.
		return "sandbox checking out source"
	case apiclientgen.SandboxProvisionPhaseCreatingContainer:
		return "creating the container"
	case apiclientgen.SandboxProvisionPhaseStartingContainer:
		return "starting the container"
	case apiclientgen.SandboxProvisionPhaseWaitingForAgent:
		return "waiting for the discobox to come up"
	case apiclientgen.SandboxProvisionPhaseWaitingForSnapshot:
		// Its own egress restricts it, so its features come from a snapshot
		// its pool is building: minutes, which the user may wait out.
		line := "waiting for the pool's snapshot of its features"
		if reason := strings.TrimSpace(progress.Reason.Or("")); reason != "" {
			line += ": " + OneLine(reason)
		}
		return Step(line)
	}
	// A phase this build does not know is still worth reporting: the server is
	// newer than this CLI, and its own word for what it is doing beats a blank
	// line.
	if phase := strings.TrimSpace(string(progress.Phase)); phase != "" {
		return Step(strings.ReplaceAll(phase, "_", " "))
	}
	return ""
}

// pullLine renders an image pull with both of its ratios.
//
// Neither ratio is progress toward a fixed target — both totals grow while the
// manifest is walked — so this reports them as the pair of counts they are and
// never as a percentage, which would visibly go backwards.
//
// A layer being fetched again after its transfer ended is named on the line
// for as long as it is.
//
// An image loaded from the image cache is read into the daemon whole before
// any of it is extracted, so once extraction is reported the line counts that
// instead: the bytes read are already all of them, and the minutes left are in
// the layers.
func pullLine(pull apimodel.SandboxPullProgress) Step {
	line := "pulling " + imageLabel(pull.Image)
	current, total, layersComplete := pull.Current.Or(0), pull.Total.Or(0), pull.LayersComplete.Or(0)
	var extracting string
	if pull.Extracted.IsSet() || pull.LayersExtracted.IsSet() {
		extracting = "extracting "
		current, layersComplete = pull.Extracted.Or(0), pull.LayersExtracted.Or(0)
	}
	switch {
	case total > 0:
		line += fmt.Sprintf(" — %s%s of %s", extracting, humanBytes(current), humanBytes(total))
	case current > 0:
		line += fmt.Sprintf(" — %s%s", extracting, humanBytes(current))
	}
	if layers := pull.Layers.Or(0); layers > 0 {
		line += fmt.Sprintf(", %d/%d layers", layersComplete, layers)
	}
	if retry, ok := pull.Retry.Get(); ok {
		// Said for as long as the layer is being fetched again, in the words
		// the server's image download uses, so a count that pauses or steps
		// back reads as the retry it is.
		line += fmt.Sprintf(", retrying layer %d", retry.Layer)
		if layers := pull.Layers.Or(0); layers > 0 {
			line += fmt.Sprintf(" of %d", layers)
		}
		if kept := retry.Kept.Or(0); kept > 0 {
			line += " after its transfer ended at " + humanBytes(kept)
		}
	}
	return Step(line)
}

// cloneLine renders a pool fetch or sandbox checkout: which source — the remote it
// comes from, which is where the time goes on a slow clone — and how far in.
//
// Unlike the pull's, the object counts are a percentage: git knows each
// stage's total before the stage starts, so the ratio only moves forward.
// The bytes are what git has shown, which it starts showing only once the
// clone is slow enough to need a throughput.
func cloneLine(clone apimodel.SandboxCloneProgress, operation string) Step {
	line := operation + displaySafe(clone.Source)
	objects, total, received := clone.Objects.Or(0), clone.ObjectsTotal.Or(0), clone.Bytes.Or(0)
	percent := func() string {
		return fmt.Sprintf("%d%%", objects*100/total)
	}
	switch stage, _ := clone.Stage.Get(); stage {
	case apiclientgen.CloneProgressStageCounting:
		line += " — waiting for the remote to pack it"
	case apiclientgen.CloneProgressStageReceiving:
		var parts []string
		if received > 0 {
			parts = append(parts, humanBytes(received))
		}
		if total > 0 {
			parts = append(parts, fmt.Sprintf("%s of %d objects", percent(), total))
		}
		if len(parts) > 0 {
			line += " — " + strings.Join(parts, ", ")
		}
	case apiclientgen.CloneProgressStageResolving:
		line += " — "
		if received > 0 {
			line += humanBytes(received) + " received, "
		}
		line += "resolving deltas"
		if total > 0 {
			line += " " + percent()
		}
	}
	return Step(line)
}

// displaySafe escapes every rune a terminal would act on rather than show,
// as its Go escape. A source's name can come from a URL that repository
// content declared (ADR 0056), and printed raw an escape sequence in it is an
// instruction to the reader's terminal (cli/REVIEW.md).
func displaySafe(value string) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsPrint(r) {
			b.WriteRune(r)
			continue
		}
		quoted := strconv.QuoteRune(r)
		b.WriteString(quoted[1 : len(quoted)-1])
	}
	return b.String()
}

// imageLabel shortens an image reference to the part that identifies it. A
// status line has one line, and the registry host and namespace are the same
// for every image a given deployment pulls.
//
// A digest is cut to its first bytes for the same reason. A pinned reference is
// the intended form for the guest image, and its full digest is 71 characters
// of a line that also has to carry a byte count — long enough to push the
// numbers off the end of a terminal. The short form still tells two builds
// apart, which is all a status line needs it for; the whole digest is in the
// server's log.
func imageLabel(image string) string {
	image = strings.TrimSpace(image)
	if image == "" {
		return "the discobox image"
	}
	if slash := strings.LastIndex(image, "/"); slash >= 0 && slash+1 < len(image) {
		image = image[slash+1:]
	}
	name, digest, ok := strings.Cut(image, "@")
	if !ok {
		return image
	}
	if _, hex, ok := strings.Cut(digest, ":"); ok {
		digest = hex
	}
	const shortDigest = 12
	if len(digest) > shortDigest {
		digest = digest[:shortDigest]
	}
	return name + "@" + digest
}

// humanBytes renders a byte count the way a download reports one.
func humanBytes(bytes int64) string {
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	value, exponent := float64(bytes)/unit, 0
	for value >= unit && exponent < 3 {
		value /= unit
		exponent++
	}
	return fmt.Sprintf("%.1f %ciB", value, "KMGT"[exponent])
}

// StepWaitingForPool is what a sandbox says while no pool has taken it yet.
//
// A named constant because it is the one status a caller acts on rather than
// merely prints: it is the cue to go and ask the pool what it is doing, and
// comparing against a string literal in two packages is how those two drift.
const StepWaitingForPool Step = "waiting for the pool agent to become ready"

// PoolProvisionStatus is one line saying what a pool host is being brought
// through, or "" when its driver has nothing current to report.
//
// This is the other half of StepWaitingForPool. A sandbox waiting for a pool
// says only that it is waiting; the pool is where the minutes are actually
// going — fetching a VM disk image, booting the machine, pulling the pool-agent
// image — and the driver doing that work records it as it happens.
func PoolProvisionStatus(pool *apimodel.Pool) Step {
	if pool == nil {
		return ""
	}
	progress, ok := pool.ProvisionProgress.Get()
	if !ok {
		return ""
	}
	// The same freshness rule the sandbox's own phase gets, for the same
	// reason: the record is the last report and is never cleared, so a pool
	// that came up yesterday still carries the phase it finished in.
	if observed, ok := pool.ProvisionProgressAt.Get(); ok {
		if time.Since(observed) > ProvisionProgressFresh {
			return ""
		}
	}
	if pull, ok := progress.Pull.Get(); ok {
		switch progress.Phase {
		case apiclientgen.PoolProvisionPhaseFetchingVMImage, apiclientgen.PoolProvisionPhasePullingPoolImage:
			return pullLine(pull)
		}
	}
	if progress.Phase == apiclientgen.PoolProvisionPhasePreloadingImages {
		line := Step("preloading images (one-time setup per image version)")
		if pull, ok := progress.Pull.Get(); ok {
			line += Step(": " + strings.TrimPrefix(string(pullLine(pull)), "pulling "))
		}
		return line
	}
	switch progress.Phase {
	case apiclientgen.PoolProvisionPhaseFetchingVMImage:
		return "fetching the VM image"
	case apiclientgen.PoolProvisionPhaseStartingVM:
		return "starting the VM"
	case apiclientgen.PoolProvisionPhaseWaitingForDocker:
		return "waiting for Docker in the VM"
	case apiclientgen.PoolProvisionPhaseSyncingDevelopmentImages:
		// Only a development server ever reports this, and on a VM backend it
		// is minutes: the images are built from the local checkout on the
		// pool's own Docker. "preparing" rather than "building" because the
		// same phase covers copying them from a developer's daemon.
		return "preparing the development images"
	case apiclientgen.PoolProvisionPhasePullingPoolImage:
		return "pulling the pool's image"
	case apiclientgen.PoolProvisionPhaseStartingPoolAgent:
		return "starting the pool agent"
	case apiclientgen.PoolProvisionPhaseWaitingForPoolAgent:
		return "waiting for the pool agent to come up"
	}
	// A phase this build does not know is still worth reporting: the server is
	// newer than this CLI, and its own word for what it is doing beats a blank.
	if phase := strings.TrimSpace(string(progress.Phase)); phase != "" {
		return Step(strings.ReplaceAll(phase, "_", " "))
	}
	return ""
}

// PoolReader is the one call a status needs beyond the sandbox itself.
type PoolReader interface {
	GetPool(context.Context, apiclientgen.GetPoolParams) (apiclientgen.GetPoolRes, error)
}

// Status is what a client waiting on a discobox should say it is waiting for.
//
// ProvisionStatus answers from the sandbox alone, and for the longest stretch
// of a cold start its answer is StepWaitingForPool — true, and nearly useless,
// because those minutes are going into work only the pool records. So when that
// is the answer, the pool is asked what it is doing instead.
//
// Every caller narrating a wait goes through this rather than through
// ProvisionStatus. Refining at the call site is what left the launcher and the
// create path still saying "waiting for a pool to take it" after the wait that
// prompted this had been taught better: one of three call sites had it.
func Status(ctx context.Context, pools PoolReader, projectID string, sandbox *apimodel.Sandbox) Step {
	step := ProvisionStatus(sandbox)
	if step != StepWaitingForPool || pools == nil || sandbox == nil {
		return step
	}
	poolID := sandbox.PoolId.Or("")
	if poolID == "" {
		return step
	}
	res, err := pools.GetPool(ctx, apiclientgen.GetPoolParams{ProjectId: projectID, PoolId: poolID})
	if err != nil {
		// An unreadable pool says nothing rather than something wrong: the read
		// can fail for reasons with no bearing on provisioning, and the wait
		// itself is entitled to report those.
		return step
	}
	pool, ok := res.(*apimodel.Pool)
	if !ok {
		return step
	}
	if poolStep := PoolProvisionStatus(pool); poolStep != "" {
		return poolStep
	}
	return step
}
