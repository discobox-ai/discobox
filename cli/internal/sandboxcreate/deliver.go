package sandboxcreate

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/discobox-ai/x/gitutil"
	"golang.org/x/sync/errgroup"
)

// sourceDeliveryClient is the control-plane surface a push needs: the phase to
// wait on, and the call that reports the push complete.
type sourceDeliveryClient interface {
	PullSandboxSource(context.Context, *apimodel.PullSandboxSourceBody, apiclientgen.PullSandboxSourceParams) (apiclientgen.PullSandboxSourceRes, error)
	GetSandbox(context.Context, apiclientgen.GetSandboxParams) (apiclientgen.GetSandboxRes, error)
	// GetPool is what Status needs to say more than "waiting for a pool to
	// take it" for the stretch of the wait that is exactly that.
	GetPool(context.Context, apiclientgen.GetPoolParams) (apiclientgen.GetPoolRes, error)
	CompleteSandboxSourcePush(context.Context, *apimodel.CompleteSandboxSourcePushBody, apiclientgen.CompleteSandboxSourcePushParams) (apiclientgen.CompleteSandboxSourcePushRes, error)
}

const (
	// awaitSourcePollInterval paces the wait for the sandbox to be provisioned
	// far enough to receive a push.
	//
	// It is also how often the phase this wait narrates is re-read. A pull
	// publishes twice a second, so a second's granularity is at most one report
	// behind — which is a byte counter that moves once a second rather than
	// twice, and half the requests over a wait that can run for minutes.
	awaitSourcePollInterval = time.Second
	// awaitSourceStall bounds that wait by silence rather than by total elapsed
	// time; see StallClock for why. A client that gives up leaves the sandbox
	// to the server's own timeout.
	awaitSourceStall = 5 * time.Minute
)

// pushDeliveredSource is one source of a sandbox the server expects a client
// to deliver, and the key it was created under: empty for the primary source,
// and the source code reference key for a reference.
type pushDeliveredSource struct {
	key    string
	source apimodel.GitSource
}

// pushDeliveredSources are the sandbox's sources the server expects a client
// to deliver, primary first.
//
// The server records this, not the client, and records it per source. Every
// source created now is delivered into its pool's cache (ADR 26-10-10-545 §1);
// a discobox created before that may hold one pushed into a repository of its
// own, or one it cloned itself, which nobody delivers.
func pushDeliveredSources(sandbox *apimodel.Sandbox) []pushDeliveredSource {
	if sandbox == nil {
		return nil
	}
	awaiting := sandbox.Runtime.State == apiclientgen.SandboxRuntimeStateAwaitingSource
	var out []pushDeliveredSource
	if source, ok := sandbox.Config.Source.Get(); ok && sourceAwaitsDelivery(source, awaiting) {
		out = append(out, pushDeliveredSource{source: source})
	}
	references, ok := sandbox.Config.SourceCodeReferences.Get()
	if !ok {
		return out
	}
	keys := make([]string, 0, len(references))
	for key := range references {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if source := references[key]; sourceAwaitsDelivery(source, awaiting) {
			out = append(out, pushDeliveredSource{key: key, source: source})
		}
	}
	return out
}

// sourceAwaitsDelivery reports whether a client delivers source: one recorded
// as delivered into a pool cache or pushed, and — in a discobox that is
// parked waiting for it — a local source recorded as cloned. That last one was
// served live from the developer's own Git directory, which no pool does now
// (ADR 26-10-10-545 §8); a discobox created then and never run has nothing to
// clone until a client pushes.
func sourceAwaitsDelivery(source apimodel.GitSource, awaiting bool) bool {
	switch source.Delivery.Or(apiclientgen.GitSourceDeliveryClone) {
	case apiclientgen.GitSourceDeliveryPush, apiclientgen.GitSourceDeliveryCache:
		return true
	default:
		return awaiting && strings.TrimSpace(source.LocalDirectory.Or("")) != ""
	}
}

// DeliverSource delivers a sandbox's sources and reports them delivered,
// returning once the sandbox is free to start on them. Each source out of a
// repository on this machine is delivered from the local source the create
// resolved, which is the only place a throwaway repository's commits exist;
// a remote-URL source is delivered by whichever client can read the URL.
//
// Every source is delivered before any of them is reported: the sandbox
// starts on that report, and starting it while a source is still missing
// would run the harness against an incomplete workspace.
//
// A source delivered into its pool's cache does not wait for the sandbox, so
// a create's sources are on their way while its image is pulled (ADR
// 26-10-10-545 §3). One pushed into a repository of its own — a discobox
// created before a pool cached Git — waits for the sandbox to park, because
// that repository is made with it.
//
// It is a no-op unless the server expects a delivery, so callers can invoke it
// unconditionally after create.
func DeliverSource(ctx context.Context, client sourceDeliveryClient, projectID string, sandbox *apimodel.Sandbox, local *LocalSources, serverURL, token string, report Report, options DeliveryOptions) (deliveryErr error) {
	defer local.Close()
	if err := local.lockPending(ctx, sandbox); err != nil {
		if delivered, readErr := sourceDelivered(ctx, client, projectID, sandbox.ID); readErr == nil && delivered {
			return nil
		}
		return err
	}
	defer func() {
		if deliveryErr == nil {
			deliveryErr = local.removeConfirmedPending()
		}
	}()

	if err := options.Credentials.Validate(); err != nil {
		return err
	}
	pending := pushDeliveredSources(sandbox)
	if len(pending) == 0 && !sandbox.Runtime.SourceDeliveredAt.IsSet() {
		// A record with no delivery owed is not confirmation that a staged create's
		// source was delivered. Keep anything retained until an authoritative ack.
		if local.RetainedSources() != "" {
			return fmt.Errorf("discobox has no source delivery to confirm")
		}
		return nil
	}
	if sandbox.Runtime.SourceDeliveredAt.IsSet() {
		// Delivered already is delivered: whoever reported it delivered the
		// same pinned commits this would (ADR 26-09-24-005).
		return nil
	}
	parked := false
	for _, entry := range pending {
		parked = parked || !deliveredToCache(entry.source)
	}
	if parked {
		// A repository made for one sandbox only exists once the sandbox is
		// provisioned, so there is nothing to push into until it parks.
		report.step(StepAwaitingSource)
		delivered, err := awaitSourceRequested(ctx, client, projectID, sandbox.ID, report)
		if err != nil || delivered {
			return err
		}
	}
	// One step for the delivery as a whole rather than one per repository: a
	// sandbox cut from several sources delivers them together, and naming
	// each would be a line that changes faster than it can be read.
	report.step(StepDeliveringSource)
	// Deliveries run together, and a frontend's line is not theirs to write
	// to at once.
	var reporting sync.Mutex
	serialized := Report(func(step Step) {
		reporting.Lock()
		defer reporting.Unlock()
		report.step(step)
	})
	var credentialUI sync.Mutex
	cache := cacheDelivery{credentialUI: &credentialUI, client: client, serverURL: serverURL, projectID: projectID, sandboxID: sandbox.ID, token: token, report: serialized, options: options}
	pushed := make(apiclientgen.CompleteSandboxSourcePushBodySources, len(pending))
	// Sources delivered into a cache go all at once: each is its own
	// namespace, in its own cache or the same one, and nothing orders them.
	var group errgroup.Group
	for _, entry := range pending {
		commit, branch, snapshotRef, err := pushRefs(entry.source)
		if err != nil {
			return err
		}
		slug := strings.TrimSpace(entry.source.Slug.Or(""))
		if slug == "" {
			return fmt.Errorf("discobox source has no slug to address its repository")
		}
		pushed[slug] = commit
		if deliveredToCache(entry.source) {
			group.Go(func() error { return cache.deliver(ctx, entry, local) })
			continue
		}
		repoRoot, err := local.pushRoot(entry.key)
		if err != nil {
			return err
		}
		originURL, err := sandboxgit.OriginURL(serverURL, projectID, sandbox.ID, entry.source)
		if err != nil {
			return err
		}
		serialized.step(StepPushingSource)
		leaseRef := sandboxgit.OriginLeaseRef(sandbox.ID, slug, pushBranch(branch))
		if err := pushSource(ctx, repoRoot, originURL, token, leaseRef, commit, branch, snapshotRef); err != nil {
			// Another client can be delivering this discobox at the same time:
			// an attach to it from a second terminal while this create pushes,
			// or the other way round (ADR 26-09-24-005 §3). Both send the same pinned
			// commit, but each expects the branch it creates not to exist yet,
			// so the one that loses the ref update is refused. A delivery is
			// idempotent, so a refused push is not believed until it has been
			// read against the discobox and made once more: by then either the
			// other delivery has been reported, and there is nothing left to
			// do, or the branch holds this commit and the push is a no-op.
			delivered, readErr := sourceDelivered(ctx, client, projectID, sandbox.ID)
			if readErr == nil && delivered {
				return nil
			}
			if err := pushSource(ctx, repoRoot, originURL, token, leaseRef, commit, branch, snapshotRef); err != nil {
				return err
			}
		}
	}
	if err := group.Wait(); err != nil {
		return err
	}
	if err := completeSourcePush(ctx, client, projectID, sandbox.ID, pushed); err != nil {
		// The same overlap as a refused push, one step later: the other
		// delivery reported first and the discobox has moved on, so this
		// report is refused as not awaiting its source. That is a delivery
		// made, not a failed one.
		if delivered, readErr := sourceDelivered(ctx, client, projectID, sandbox.ID); readErr == nil && delivered {
			return nil
		}
		return err
	}
	return nil
}

// sourceDelivered reports whether a delivery of the sandbox's sources has been
// reported, by this client or any other.
func sourceDelivered(ctx context.Context, client sourceDeliveryClient, projectID, sandboxID string) (bool, error) {
	res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return false, err
	}
	sandbox, err := expectSandbox(res)
	if err != nil {
		return false, err
	}
	return sandbox.Runtime.SourceDeliveredAt.IsSet(), nil
}

// pushRefs reads what to push from the source the server recorded. The commit
// is the one this client resolved at create, so pushing anything else would
// deliver something the sandbox is not configured to check out.
func pushRefs(source apimodel.GitSource) (commit, branch, snapshotRef string, err error) {
	checkout, ok := source.Checkout.Get()
	if !ok {
		return "", "", "", fmt.Errorf("discobox source does not name a commit to push")
	}
	commit = strings.TrimSpace(checkout.Commit.Or(""))
	if commit == "" {
		return "", "", "", fmt.Errorf("discobox source does not name a commit to push")
	}
	if strings.TrimSpace(checkout.RefType.Or("")) == runSourceRefTypeBranch {
		branch = strings.TrimSpace(checkout.RefName.Or(""))
	}
	if workspace, ok := source.Workspace.Get(); ok {
		if workspace.Mode.Or(apiclientgen.GitSourceWorkspaceModeClean) == apiclientgen.GitSourceWorkspaceModeDirty {
			snapshotRef = strings.TrimSpace(workspace.SnapshotRef.Or(""))
			if snapshotRef == "" {
				return "", "", "", fmt.Errorf("dirty workspace does not name a snapshot ref to push")
			}
		}
	}
	return commit, branch, snapshotRef, nil
}

// pushRoot is the repository a delivery of the source filed under key runs out
// of. Only a source from a directory on this machine has one — a remote-URL
// source is delivered out of this client's cache of its remote — so a local
// source without one is a delivery this client cannot make.
func (s *LocalSources) pushRoot(key string) (string, error) {
	if s != nil {
		for _, source := range s.sources {
			if source.key == key && strings.TrimSpace(source.repoRoot) != "" {
				return source.repoRoot, nil
			}
		}
	}
	if key == "" {
		return "", fmt.Errorf("the discobox expects a source push, but its source was not resolved from a local repository")
	}
	return "", fmt.Errorf("the discobox expects a push for source %s, but it was not resolved from a local repository", key)
}

// awaitSourceRequested waits until the sandbox is parked waiting for its
// source. Pushing earlier would race the repository into existence.
//
// It also answers whether somebody else's delivery has been reported in the
// meantime — another client attaching to the same parked discobox — in which
// case there is nothing left to push, and the state it would otherwise wait
// for may already be gone.
//
// The wait narrates itself out of the reads it is already making. What it is
// waiting for is the provisioning that has to finish before the sandbox can
// park — the image pull above all — and the pool agent records that on the
// sandbox as it happens (ADR 0060). Every poll already holds the whole record,
// so saying what the wait is for costs nothing but reading a field that arrived
// anyway; without it, the longest wait in a create is the one that says the
// least about itself.
func awaitSourceRequested(ctx context.Context, client sourceDeliveryClient, projectID, sandboxID string, report Report) (delivered bool, err error) {
	stall := NewStallClock(awaitSourceStall)
	// last is what the caller's line says, which starting out is the step
	// reported just above. Comparing against that rather than against nothing is
	// what makes a report mean the line changed.
	last := StepAwaitingSource
	for {
		res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		if err != nil {
			return false, err
		}
		sandbox, err := expectSandbox(res)
		if err != nil {
			return false, err
		}
		if sandbox.Runtime.SourceDeliveredAt.IsSet() {
			return true, nil
		}
		switch sandbox.Runtime.State {
		case apiclientgen.SandboxRuntimeStateAwaitingSource:
			return false, nil
		case apiclientgen.SandboxRuntimeStateFailed:
			// A repair in flight still reads failed, and is waited on like any
			// other rebuild: the failure is the one it is answering.
			if Repairing(sandbox) {
				break
			}
			return false, fmt.Errorf("discobox failed before it could receive its source: %s", sandbox.Runtime.ErrorMessage.Or("unknown error"))
		}
		// A sandbox with nothing left to provision reports no phase, which
		// leaves the previous line standing rather than blanking it: the wait is
		// still on, and the client's own step is the truest thing left to say.
		if phase := Status(ctx, client, projectID, sandbox); phase != "" && phase != last {
			last = phase
			report.step(phase)
			// Something happened, so the clock starts again.
			stall.Progressed()
		}
		if stall.Expired() {
			return false, fmt.Errorf("gave up after %s with no further progress toward the discobox being ready for its source (last: %s)", awaitSourceStall, last)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(awaitSourcePollInterval):
		}
	}
}

// AwaitCreateFinished waits until the server has finished the create that a
// source delivery caused, so that a start sent next does not queue behind it
// (ADR 26-12-22-301 §2). It returns the create's error if the create failed.
//
// Like awaitSourceRequested it has no total limit: it gives up once the create
// has reported nothing new for awaitSourceStall.
func AwaitCreateFinished(ctx context.Context, client sourceDeliveryClient, projectID, sandboxID string, report Report) error {
	stall := NewStallClock(awaitSourceStall)
	last := StepAwaitingCreate
	report.step(last)
	for {
		res, err := client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: projectID, SandboxId: sandboxID})
		if err != nil {
			return err
		}
		sandbox, err := expectSandbox(res)
		if err != nil {
			return err
		}
		runtime := sandbox.Runtime
		if runtime.DesiredState != apiclientgen.SandboxRuntimeDesiredStatePresent {
			return fmt.Errorf("it was archived or deleted in the meantime")
		}
		if runtime.ObservedGeneration == runtime.Generation {
			switch runtime.State {
			case apiclientgen.SandboxRuntimeStateReady:
				return nil
			case apiclientgen.SandboxRuntimeStateFailed:
				return fmt.Errorf("its create failed: %s", displaySafe(runtime.ErrorMessage.Or("unknown error")))
			}
		}
		// The source is delivered, so a discobox the server has not acted on
		// yet is not waiting for it, which is what its status would say.
		phase := StepAwaitingCreate
		if runtime.State != apiclientgen.SandboxRuntimeStateAwaitingSource {
			phase = Status(ctx, client, projectID, sandbox)
		} else if recorded := recordedPhase(runtime); recorded != "" {
			phase = recorded
		}
		if phase != "" && phase != last {
			last = phase
			report.step(phase)
			stall.Progressed()
		}
		if stall.Expired() {
			return fmt.Errorf("gave up after %s with no further progress toward the discobox being ready to start (last: %s)", awaitSourceStall, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(awaitSourcePollInterval):
		}
	}
}

// pushSource sends the commit, and any workspace snapshot, into the source's
// origin repository, which the sandbox then clones (ADR 0058 §4).
//
// The commit is pushed to its branch by explicit refspec rather than by pushing
// the local branch: the local branch may have moved on since create, and the
// sandbox must receive the commit its source names. The snapshot ref carries a
// dirty workspace's uncommitted changes, which the sandbox re-applies on top.
//
// The branch is left alone when the origin already holds the commit, by this
// client's own record of what it put there (originHolds). A delivery can be owed
// long after the origin was first filled — a discobox that ran, was sent newer
// commits by `discobox push`, and came back to awaiting its source — and pushing
// the pinned commit onto a branch that has moved past it is a non-fast-forward
// the origin refuses, every time. The lease is recorded only for a push that
// moved the branch; rewinding it to the older commit would make the next
// `discobox push` read its own earlier push as somebody else's.
func pushSource(ctx context.Context, repoRoot, repoURL, token, leaseRef, commit, branch, snapshotRef string) error {
	held := originHolds(ctx, repoRoot, leaseRef, commit)
	refspecs := make([]string, 0, 2)
	if !held {
		refspecs = append(refspecs, commit+":refs/heads/"+pushBranch(branch))
	}
	if snapshotRef != "" {
		refspecs = append(refspecs, "+"+snapshotRef+":"+snapshotRef)
	}
	if len(refspecs) == 0 {
		return nil
	}
	args := []string{"push", repoURL}
	args = append(args, refspecs...)
	args, env := sandboxgit.PushConfig(token, repoURL, args)
	if _, err := sandboxgit.Output(ctx, repoRoot, nil, env, args...); err != nil {
		return fmt.Errorf("push source to discobox: %w", err)
	}
	if !held {
		// The commit just delivered is the lease every later `discobox push` of
		// this source leases against (ADR 0058 §6). A failure to record it must
		// not fail the delivery: the source is delivered either way, and the
		// only cost is that the next push has no lease to hold.
		_ = gitutil.UpdateRef(ctx, repoRoot, leaseRef, commit)
	}
	return nil
}

// originHolds reports that this client's lease — the commit it last pushed to
// the branch — is the commit or a descendant of it, so the origin's branch
// already reaches it. No lease, or one this repository cannot relate to the
// commit, is not knowing, and the branch is pushed as for a first delivery.
func originHolds(ctx context.Context, repoRoot, leaseRef, commit string) bool {
	lease, err := gitutil.Output(ctx, repoRoot, nil, nil, "rev-parse", "--verify", "--quiet", leaseRef+"^{commit}")
	if err != nil || strings.TrimSpace(lease) == "" {
		return false
	}
	_, err = gitutil.Output(ctx, repoRoot, nil, nil, "merge-base", "--is-ancestor", commit, strings.TrimSpace(lease))
	return err == nil
}

// pushBranch is the branch a commit lands on in the origin repository: the
// source's own branch, or the conventional one for a source that names none —
// checked out at a bare commit or tag. The sandbox checks out the commit itself;
// this only gives the push somewhere to land, and gives the origin a HEAD.
func pushBranch(branch string) string {
	if branch != "" {
		return branch
	}
	return sandboxgit.SourcePushBranch
}

func completeSourcePush(ctx context.Context, client sourceDeliveryClient, projectID, sandboxID string, pushed apiclientgen.CompleteSandboxSourcePushBodySources) error {
	res, err := client.CompleteSandboxSourcePush(ctx,
		&apimodel.CompleteSandboxSourcePushBody{Sources: pushed},
		apiclientgen.CompleteSandboxSourcePushParams{ProjectId: projectID, SandboxId: sandboxID})
	if err != nil {
		return err
	}
	if _, ok := res.(*apimodel.Sandbox); ok {
		return nil
	}
	return ResponseError(res)
}

func expectSandbox(res any) (*apimodel.Sandbox, error) {
	if sandbox, ok := res.(*apimodel.Sandbox); ok {
		return sandbox, nil
	}
	return nil, ResponseError(res)
}

// PendingSourcePush is one source a discobox is waiting to be given: the slug
// that addresses its repository, and the key its local repository has to be
// filed under for DeliverSource to find it.
type PendingSourcePush struct {
	// Key files this source's repository in a LocalSources: empty for the
	// primary source, and the source code reference key for a reference.
	Key string
	// Slug names the source's repository in the discobox, and is what a --dir
	// override addresses.
	Slug string
	// Source is what the discobox was created against: the commit it will check
	// out, and the workspace snapshot it will restore on top of it.
	Source apimodel.GitSource
	// Remote is the URL of a source that is a remote and no directory on any
	// machine. Such a source needs no repository here: any client that can
	// read the URL delivers it (ADR 26-10-10-545 §1).
	Remote string
}

// PendingSourcePushes are the sources a discobox expects a client to deliver,
// primary first. It is empty for a discobox created before a pool cached Git
// whose sources it cloned itself.
//
// A create delivers these itself, out of the repositories it just resolved.
// This is for the other way in: a discobox parked in awaiting_source long after
// that create — because the delivery failed, or the pool was wedged when it
// ran — which can be delivered again from the repositories still on this
// machine, or from its remote.
func PendingSourcePushes(sandbox *apimodel.Sandbox) []PendingSourcePush {
	pending := pushDeliveredSources(sandbox)
	if len(pending) == 0 {
		return nil
	}
	out := make([]PendingSourcePush, 0, len(pending))
	for _, entry := range pending {
		push := PendingSourcePush{
			Key:    entry.key,
			Slug:   strings.TrimSpace(entry.source.Slug.Or("")),
			Source: entry.source,
		}
		if deliveredToCache(entry.source) {
			push.Remote = remoteURLSource(entry.source)
		}
		out = append(out, push)
	}
	return out
}

// NewLocalSources files repositories that already exist on this machine as the
// sources a delivery pushes out of, keyed as PendingSourcePush.Key gives them.
//
// Unlike the LocalSources a create builds, these own nothing: every repository
// here was on this machine before the call and stays after it, so Close
// releases nothing.
func NewLocalSources(roots map[string]string) *LocalSources {
	local := &LocalSources{}
	keys := make([]string, 0, len(roots))
	for key := range roots {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		local.AddRepository(key, roots[key])
	}
	return local
}

// CheckDeliverable reports whether source can still be delivered out of
// repoRoot, so a delivery that cannot finish is refused before any of it is
// pushed rather than halfway through.
//
// What a discobox checks out was fixed when it was created, so delivering it
// later means finding those exact objects here: the commit, and for a discobox
// created from a dirty working tree the snapshot commit holding those
// uncommitted changes. Either can be gone — a branch deleted, a snapshot ref
// pruned. Non-Git sources are checked against their retained repository after
// RecoverSource validates the recorded identity and captured snapshot object.
func CheckDeliverable(ctx context.Context, repoRoot string, source apimodel.GitSource) error {
	slug := strings.TrimSpace(source.Slug.Or(""))
	commit, _, snapshotRef, err := pushRefs(source)
	if err != nil {
		return err
	}
	if _, err := gitutil.Output(ctx, repoRoot, nil, nil, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Errorf("source %q is pinned to commit %s, which is not in %s anymore", slug, commit, repoRoot)
	}
	if snapshotRef == "" {
		return nil
	}
	if _, err := gitutil.Output(ctx, repoRoot, nil, nil, "rev-parse", "--verify", "--quiet", snapshotRef+"^{commit}"); err != nil {
		return fmt.Errorf("source %q carried uncommitted changes, and the snapshot holding them (%s) is gone from %s", slug, snapshotRef, repoRoot)
	}
	return nil
}

// AddRepository records an existing repository alongside recovered directory snapshots.
func (s *LocalSources) AddRepository(key, root string) {
	s.sources = append(s.sources, localSource{key: key, repoRoot: root})
}
