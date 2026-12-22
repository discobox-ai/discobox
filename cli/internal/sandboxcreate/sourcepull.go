package sandboxcreate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
)

// DeliveryOptions carries the resolved client policy and frontend capabilities.
type DeliveryOptions struct {
	Credentials       GitCredentials
	ConfigPath        string
	RunCredential     func(context.Context, *exec.Cmd) error
	ConfirmCredential func(context.Context, string) (bool, error)
	// AskAgain has a source that did not deliver for want of a credential,
	// or that the pool pulled with one of the box's git route bindings,
	// pulled once more with no credential before this machine lends for it
	// or fetches it (ADR 26-12-21-520 §4). A delivery after the create sets
	// it: a person may have fixed or given a binding since the create's pull.
	AskAgain bool
}

// waitForPull waits only when this client's cache does not hold the commit.
// Old servers have no per-source state and retain their client delivery path.
func (d cacheDelivery) waitForPull(ctx context.Context, slug, remote, commit string) (bool, error) {
	cache, err := clientCachePath(remote)
	if err != nil {
		return false, err
	}
	if _, err := sandboxgit.Output(ctx, cache, nil, nil, "cat-file", "-e", commit+"^{commit}"); err == nil {
		return false, nil
	}
	stall := NewStallClock(awaitSourceStall)
	var lastStep Step
	askAgain := d.options.AskAgain
	for {
		res, err := d.client.GetSandbox(ctx, apiclientgen.GetSandboxParams{ProjectId: d.projectID, SandboxId: d.sandboxID})
		if err != nil {
			return false, err
		}
		sb, err := expectSandbox(res)
		if err != nil {
			return false, err
		}
		if sb.Runtime.State == apiclientgen.SandboxRuntimeStateFailed {
			return false, fmt.Errorf("sandbox failed while pulling source: %s", sb.Runtime.ErrorMessage.Or("unknown error"))
		}
		if sb.Runtime.SourceDeliveredAt.IsSet() {
			return true, nil
		}
		states, known := sb.Runtime.SourceDeliveries.Get()
		state, found := states[slug]
		if !known || !found {
			return false, nil
		}
		bound := len(state.Bindings) > 0
		failed := state.Status != "pending" && state.Status != sourcecache.Delivered
		if failed && bound && !askAgain {
			// A bound source that did not deliver gets no credential from
			// this machine and is not fetched here (ADR 26-12-21-520 §4).
			return false, &BoundSourceError{Slug: slug, Reason: displaySafe(deliveryOf(state).BoundFailure())}
		}
		// A delivery after the create asks the pool once more, with no
		// credential, before it lends or fetches here: a binding may have
		// been fixed, or given, since the create's pull. A source that a
		// binding now covers is pulled with it, and this machine's
		// credential is never offered for it.
		if failed && askAgain && (bound || state.Status == sourcecache.NeedsCredential) {
			askAgain = false
			switch outcome, err := d.pullAgain(ctx, slug); {
			case err != nil:
				return false, err
			case outcome == pulledAgain:
				return true, nil
			case outcome == refusedAgain:
				state.Bindings, state.Status = nil, sourcecache.NeedsCredential
			default:
				// The pool could not pull it, and no binding covers it.
				return false, nil
			}
		}
		switch state.Status {
		case "pending":
		case sourcecache.Delivered:
			return true, nil
		case sourcecache.NeedsCredential:
			if d.credentialUI != nil {
				d.credentialUI.Lock()
				defer d.credentialUI.Unlock()
			}
			lend, err := chooseCredentialDelivery(ctx, d.options, remote, state.Host.Or("")+"/"+state.Path.Or(""))
			if errors.Is(err, ErrNeedsCredentialPolicy) {
				return false, fmt.Errorf("%w; retry with discobox attach --git-credentials=local %s", err, d.sandboxID)
			}
			if err != nil || !lend {
				return false, err
			}
			delivered, err := d.lend(ctx, slug, state)
			if !delivered && err == nil {
				d.report.step(Step("pool pull could not finish; downloading on this machine"))
			}
			return delivered, err
		default:
			return false, nil
		}
		step := Status(ctx, d.client, d.projectID, sb)
		if !strings.HasPrefix(string(step), "pool fetching ") {
			waiting := Step("waiting for pool to fetch " + displaySafe(strings.TrimPrefix(sourcecache.RemoteKey(remote), "remote/")))
			if step != "" {
				waiting += " — " + step
			}
			step = waiting
		}
		if step != lastStep {
			lastStep = step
			stall.Progressed()
		}
		d.report.step(step)
		if stall.Expired() {
			return false, fmt.Errorf("timed out waiting for pool source pull")
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(pinPollInterval):
		}
	}
}

// What asking the pool for a source again came to (pullAgain).
type pullAgainOutcome int

const (
	// pulledAgain is a source the pool delivered.
	pulledAgain pullAgainOutcome = iota
	// refusedAgain is a remote no binding covers that refused the pool's
	// anonymous pull: the client's policy decides, as for any such source.
	refusedAgain
	// unpulledAgain is a remote no binding covers that the pool could not
	// pull for another reason: this machine fetches it.
	unpulledAgain
)

// pullAgain asks the pool once more for a source that did not deliver, with
// no credential: the pool decides again from the box's bindings as they are
// now. A bound pull that failed is an error naming the binding and the
// remote's answer (424), and so is any answer it cannot read.
func (d cacheDelivery) pullAgain(ctx context.Context, slug string) (pullAgainOutcome, error) {
	d.report.step(Step("asking the pool to fetch source " + displaySafe(slug) + " again"))
	res, err := d.client.PullSandboxSource(ctx, &apimodel.PullSandboxSourceBody{}, apiclientgen.PullSandboxSourceParams{ProjectId: d.projectID, SandboxId: d.sandboxID, Slug: slug})
	if err != nil {
		return 0, err
	}
	switch res := res.(type) {
	case *apimodel.Sandbox:
		return pulledAgain, nil
	case *apiclientgen.ErrorModelStatusCode:
		switch res.StatusCode {
		case http.StatusUnauthorized:
			return refusedAgain, nil
		case http.StatusConflict:
			return unpulledAgain, nil
		case http.StatusFailedDependency:
			return 0, &BoundSourceError{Slug: slug, Reason: displaySafe(res.Response.Detail.Or(res.Response.Title.Or("")))}
		}
		return 0, fmt.Errorf("source %q: %s", slug, displaySafe(res.Response.Detail.Or(res.Response.Title.Or(""))))
	}
	return 0, fmt.Errorf("source %q: the server answered its pull with %T", slug, res)
}

// deliveryOf is the API's account of a source's delivery, as sourcecache
// states it.
func deliveryOf(state apimodel.SourceDelivery) sourcecache.Delivery {
	return sourcecache.Delivery{Status: state.Status, Protocol: state.Protocol.Or(""), Host: state.Host.Or(""), Path: state.Path.Or(""), Bindings: sourceBindings(state.Bindings), Answer: state.Answer.Or("")}
}

func (d cacheDelivery) lend(ctx context.Context, slug string, state apimodel.SourceDelivery) (bool, error) {
	target := credentialTarget{Protocol: state.Protocol.Or("https"), Host: state.Host.Or(""), Path: state.Path.Or("")}
	for attempt := 0; attempt < 3; attempt++ {
		credential, err := fillCredential(ctx, d.options, target)
		if err != nil || credential == nil {
			return false, err
		}
		res, err := d.client.PullSandboxSource(ctx, credential.body(), apiclientgen.PullSandboxSourceParams{ProjectId: d.projectID, SandboxId: d.sandboxID, Slug: slug})
		if err != nil {
			return false, err
		}
		if _, ok := res.(*apimodel.Sandbox); ok {
			credential.settle(ctx, true)
			return true, nil
		}
		if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && problem.StatusCode == http.StatusUnauthorized {
			credential.settle(ctx, false)
			continue
		}
		if problem, ok := res.(*apiclientgen.ErrorModelStatusCode); ok && problem.StatusCode == http.StatusFailedDependency {
			// A binding came to cover the remote since the pool last
			// pulled: the pool used it, not this credential, and it
			// failed. Nothing is fetched here (ADR 26-12-21-520 §4).
			return false, &BoundSourceError{Slug: slug, Reason: displaySafe(problem.Response.Detail.Or(problem.Response.Title.Or("")))}
		}
		return false, nil
	}
	return false, nil
}

// BoundSourceError is a source that a git route binding covers and that the
// pool did not deliver. Reason is the pool's account of the failure, safe to
// display. A credential from this machine is never used for such a source, so
// a retry that names a credential strategy would mislead.
type BoundSourceError struct {
	Slug   string
	Reason string
}

func (e *BoundSourceError) Error() string { return fmt.Sprintf("source %q: %s", e.Slug, e.Reason) }

// ErrNeedsCredentialPolicy is a remote that refused the pool's pull under the
// ask policy, with no frontend to ask: no credential helper has run, and the
// error names the flags and the setting that would let it go ahead.
var ErrNeedsCredentialPolicy = errors.New("needs Git credentials")

// chooseCredentialDelivery is how a remote that refused the pool's anonymous
// pull is answered, by the client's policy (ADR 26-11-04-253 §1): lend a
// credential for the pool's pull, or fetch on this machine and send what it
// fetched. A discobox never lends (§2). Under ask it asks, through the
// frontend; with none, the error wraps ErrNeedsCredentialPolicy. A create's
// delivery and a push's refresh both decide here, so they cannot drift.
func chooseCredentialDelivery(ctx context.Context, options DeliveryOptions, remote, target string) (lend bool, err error) {
	if os.Getenv("DISCOBOX") != "" {
		return false, nil
	}
	switch options.Credentials {
	case GitCredentialsLend:
		return true, nil
	case GitCredentialsLocal:
		return false, nil
	}
	if options.ConfirmCredential == nil {
		return false, fmt.Errorf("%s %w: choose --git-credentials=local or --git-credentials=lend, or set git.credentials in %s", displaySafe(remote), ErrNeedsCredentialPolicy, options.ConfigPath)
	}
	return options.ConfirmCredential(ctx, target)
}

// credentialTarget is what Git's credential helper is asked to fill: the
// remote's protocol, host and path, as the pool's refusal named them.
type credentialTarget struct {
	Protocol, Host, Path string
}

// filledCredential is what the helper answered, kept whole so the same
// answer can be approved or rejected once the remote has judged it.
type filledCredential struct {
	output             string
	username, password string
}

// body is the credential as a pull lends it.
func (c *filledCredential) body() *apimodel.PullSandboxSourceBody {
	return &apimodel.PullSandboxSourceBody{Username: apiclientgen.NewOptString(c.username), Password: apiclientgen.NewOptString(c.password)}
}

// settle tells the helper whether the remote took the credential, so it may
// keep it or drop it, as Git itself would after a fetch.
func (c *filledCredential) settle(ctx context.Context, accepted bool) {
	verb := "reject"
	if accepted {
		verb = "approve"
	}
	_, _ = sandboxgit.Output(ctx, "", []byte(c.output+"\n\n"), nil, "credential", verb)
}

// fillCredential asks this machine's Git credential helper for target. No
// prompt: the consent question is the only UI here. nil, nil is no
// credential to lend — no helper, a declined prompt, an empty password —
// which sends the caller to fetch on this machine instead.
func fillCredential(ctx context.Context, options DeliveryOptions, target credentialTarget) (*filledCredential, error) {
	if strings.IndexFunc(target.Protocol+target.Host+target.Path, unicode.IsControl) >= 0 {
		return nil, fmt.Errorf("invalid Git credential target")
	}
	fields := "protocol=" + target.Protocol + "\nhost=" + target.Host + "\npath=" + target.Path + "\n\n"
	var output string
	var err error
	if options.RunCredential != nil {
		// The frontend restores terminal ownership while Git asks its own helper
		// or terminal. stdout holds a credential and never reaches the display.
		cmd := exec.CommandContext(ctx, "git", "credential", "fill")
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=1")
		cmd.Stdin = strings.NewReader(fields)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		err = options.RunCredential(ctx, cmd)
		output = stdout.String()
	} else {
		output, err = sandboxgit.Output(ctx, "", []byte(fields), sandboxgit.NoPromptEnv, "credential", "fill")
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, nil //nolint:nilerr // No helper/declined Git prompt falls back to client delivery.
	}
	credential := &filledCredential{output: output}
	for _, line := range strings.Split(output, "\n") {
		k, v, ok := strings.Cut(line, "=")
		switch {
		case !ok:
		case k == "username":
			credential.username = v
		case k == "password":
			credential.password = v
		}
	}
	if credential.password == "" {
		return nil, nil
	}
	return credential, nil
}
