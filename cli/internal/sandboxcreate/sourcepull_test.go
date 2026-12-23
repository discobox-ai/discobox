package sandboxcreate

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"

	apiclientgen "github.com/discobox-ai/discobox/api/gen"
	apimodel "github.com/discobox-ai/discobox/api/model"
)

func TestRemoteDeliveryWaitsForPoolAndUsesLocalPolicy(t *testing.T) {
	root := t.TempDir()
	previous := clientGitCacheRoot
	clientGitCacheRoot = func() (string, error) { return root, nil }
	t.Cleanup(func() { clientGitCacheRoot = previous })
	previousPoll := pinPollInterval
	pinPollInterval = time.Millisecond
	t.Cleanup(func() { pinPollInterval = previousPoll })
	state := func(status string) apimodel.SandboxRuntime {
		return apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStatePending, SourceDeliveries: apiclientgen.NewOptSandboxRuntimeSourceDeliveries(apiclientgen.SandboxRuntimeSourceDeliveries{"primary": {Status: status}})}
	}
	for _, test := range []struct {
		status string
		done   bool
	}{{"delivered", true}, {"needs_credential", false}, {"missing_commit", false}, {"unreachable", false}} {
		t.Run(test.status, func(t *testing.T) {
			c := &awaitClient{runtimes: []apimodel.SandboxRuntime{state("pending"), state(test.status)}}
			var steps []Step
			d := cacheDelivery{options: DeliveryOptions{Credentials: GitCredentialsLocal}, client: c, report: func(step Step) { steps = append(steps, step) }}
			done, err := d.waitForPull(t.Context(), "primary", "https://example.com/repo.git", "1111111111111111111111111111111111111111")
			if err != nil || done != test.done {
				t.Fatalf("done=%v err=%v", done, err)
			}
			if len(steps) == 0 || !strings.HasPrefix(string(steps[0]), "waiting for pool to fetch example.com/repo") {
				t.Fatalf("pool wait not identified: %q", steps)
			}
			if c.reads != 2 {
				t.Fatalf("read %d times, did not wait for pool result", c.reads)
			}
		})
	}
}

func TestCredentialDecisionRequiresPolicyBeforeRunningHelpers(t *testing.T) {
	t.Setenv("DISCOBOX", "")
	previous := clientGitCacheRoot
	root := t.TempDir()
	clientGitCacheRoot = func() (string, error) { return root, nil }
	t.Cleanup(func() { clientGitCacheRoot = previous })
	c := &awaitClient{runtimes: []apimodel.SandboxRuntime{{State: apiclientgen.SandboxRuntimeStatePending, SourceDeliveries: apiclientgen.NewOptSandboxRuntimeSourceDeliveries(apiclientgen.SandboxRuntimeSourceDeliveries{"primary": {Status: "needs_credential"}})}}}
	d := cacheDelivery{client: c, sandboxID: "sbx_retry", options: DeliveryOptions{Credentials: GitCredentialsAsk, ConfigPath: "/custom/client.yaml", RunCredential: func(context.Context, *exec.Cmd) error { t.Fatal("helper invoked without consent"); return nil }}}
	_, err := d.waitForPull(t.Context(), "primary", "https://forge.example/repo.git", "1111111111111111111111111111111111111111")
	for _, want := range []string{"--git-credentials=local", "--git-credentials=lend", "/custom/client.yaml", "sbx_retry", "forge.example"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %s in %v", want, err)
		}
	}
	d.options.ConfirmCredential = func(context.Context, string) (bool, error) { return false, context.Canceled }
	if _, err := d.waitForPull(t.Context(), "primary", "https://forge.example/repo.git", "1111111111111111111111111111111111111111"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel = %v", err)
	}
}

// pullAgainClient is an awaitClient whose pulls are answered in order.
type pullAgainClient struct {
	*awaitClient
	answers []apiclientgen.PullSandboxSourceRes
	bodies  []*apimodel.PullSandboxSourceBody
}

func (c *pullAgainClient) PullSandboxSource(_ context.Context, body *apimodel.PullSandboxSourceBody, _ apiclientgen.PullSandboxSourceParams) (apiclientgen.PullSandboxSourceRes, error) {
	c.bodies = append(c.bodies, body)
	if len(c.answers) == 0 {
		return nil, errors.New("asked to pull more often than expected")
	}
	answer := c.answers[0]
	c.answers = c.answers[1:]
	return answer, nil
}

// A bound source the pool did not deliver gets no credential from this
// machine and is not fetched here: the create reports it with the binding
// named, and a later delivery asks the pool once more with no credential
// (ADR 26-12-21-520 §4).
func TestABoundSourceIsNeitherLentForNorFetchedHere(t *testing.T) {
	t.Setenv("DISCOBOX", "")
	root := t.TempDir()
	previous := clientGitCacheRoot
	clientGitCacheRoot = func() (string, error) { return root, nil }
	t.Cleanup(func() { clientGitCacheRoot = previous })
	bound := func(status string) apimodel.SandboxRuntime {
		return apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStatePending, SourceDeliveries: apiclientgen.NewOptSandboxRuntimeSourceDeliveries(apiclientgen.SandboxRuntimeSourceDeliveries{"primary": {Status: status, Host: apiclientgen.NewOptString("forge.example"), Path: apiclientgen.NewOptString("acme/repo.git"), Bindings: []apiclientgen.SourceBinding{{ID: "sbd_1", Env: []string{"GH_TOKEN"}}}}})}
	}
	noHelper := func(context.Context, *exec.Cmd) error {
		t.Fatal("a credential helper ran for a bound source")
		return nil
	}
	for _, status := range []string{"needs_credential", "unreachable", "missing_commit", "binding_conflict"} {
		c := &pullAgainClient{awaitClient: &awaitClient{runtimes: []apimodel.SandboxRuntime{bound(status)}}}
		d := cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLend, RunCredential: noHelper}, report: func(Step) {}}
		done, err := d.waitForPull(t.Context(), "primary", "https://forge.example/acme/repo.git", "1111111111111111111111111111111111111111")
		if done || !isBoundSourceError(err, "sbd_1 (GH_TOKEN)") {
			t.Fatalf("%s at create: done=%v err=%v; want an error naming the binding", status, done, err)
		}
		if len(c.bodies) != 0 {
			t.Fatalf("%s at create: the pool was asked again", status)
		}
	}

	// A later delivery asks once more, with no credential.
	refused := &apiclientgen.ErrorModelStatusCode{StatusCode: 424, Response: apiclientgen.ErrorModel{Detail: apiclientgen.NewOptString("the pool fetched forge.example/acme/repo.git with the discobox's secret binding sbd_1 (GH_TOKEN), and the remote did not accept its credential")}}
	c := &pullAgainClient{awaitClient: &awaitClient{runtimes: []apimodel.SandboxRuntime{bound("needs_credential")}}, answers: []apiclientgen.PullSandboxSourceRes{refused}}
	d := cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLend, RunCredential: noHelper, AskAgain: true}, report: func(Step) {}}
	if done, err := d.waitForPull(t.Context(), "primary", "https://forge.example/acme/repo.git", "1111111111111111111111111111111111111111"); done || !isBoundSourceError(err, "sbd_1 (GH_TOKEN)") {
		t.Fatalf("asked again and refused: done=%v err=%v", done, err)
	}
	if len(c.bodies) != 1 || c.bodies[0].Password.IsSet() {
		t.Fatalf("asked again with %+v, want one ask with no credential", c.bodies)
	}

	c = &pullAgainClient{awaitClient: &awaitClient{runtimes: []apimodel.SandboxRuntime{bound("unreachable")}}, answers: []apiclientgen.PullSandboxSourceRes{&apimodel.Sandbox{}}}
	d = cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLend, RunCredential: noHelper, AskAgain: true}, report: func(Step) {}}
	if done, err := d.waitForPull(t.Context(), "primary", "https://forge.example/acme/repo.git", "1111111111111111111111111111111111111111"); !done || err != nil {
		t.Fatalf("asked again and delivered: done=%v err=%v", done, err)
	}
}

// A source whose first pull needed a credential, and that a binding has
// covered since, is asked for again before this machine lends for it: the
// pool pulls it with the binding, and a failure is reported, with no lend and
// no fetch here (ADR 26-12-21-520 §4).
func TestALaterDeliveryAsksAgainBeforeItLends(t *testing.T) {
	t.Setenv("DISCOBOX", "")
	root := t.TempDir()
	previous := clientGitCacheRoot
	clientGitCacheRoot = func() (string, error) { return root, nil }
	t.Cleanup(func() { clientGitCacheRoot = previous })
	unbound := apimodel.SandboxRuntime{State: apiclientgen.SandboxRuntimeStatePending, SourceDeliveries: apiclientgen.NewOptSandboxRuntimeSourceDeliveries(apiclientgen.SandboxRuntimeSourceDeliveries{"primary": {Status: "needs_credential", Host: apiclientgen.NewOptString("forge.example"), Path: apiclientgen.NewOptString("acme/repo.git")}})}
	noHelper := func(context.Context, *exec.Cmd) error { t.Fatal("a credential helper ran"); return nil }
	bound := &apiclientgen.ErrorModelStatusCode{StatusCode: 424, Response: apiclientgen.ErrorModel{Detail: apiclientgen.NewOptString("the pool fetched forge.example/acme/repo.git with the discobox's secret binding sbd_1 (GH_TOKEN), and the remote did not accept its credential")}}
	c := &pullAgainClient{awaitClient: &awaitClient{runtimes: []apimodel.SandboxRuntime{unbound}}, answers: []apiclientgen.PullSandboxSourceRes{bound}}
	d := cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLend, RunCredential: noHelper, AskAgain: true}, report: func(Step) {}}
	if done, err := d.waitForPull(t.Context(), "primary", "https://forge.example/acme/repo.git", "1111111111111111111111111111111111111111"); done || !isBoundSourceError(err, "sbd_1 (GH_TOKEN)") {
		t.Fatalf("a binding given since: done=%v err=%v; want an error naming it", done, err)
	}
	if len(c.bodies) != 1 || c.bodies[0].Password.IsSet() {
		t.Fatalf("asked with %+v, want one ask with no credential", c.bodies)
	}

	// Still no binding: the remote refuses the pool again, and the policy
	// decides, here to fetch on this machine.
	refused := &apiclientgen.ErrorModelStatusCode{StatusCode: 401}
	c = &pullAgainClient{awaitClient: &awaitClient{runtimes: []apimodel.SandboxRuntime{unbound}}, answers: []apiclientgen.PullSandboxSourceRes{refused}}
	d = cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLocal, RunCredential: noHelper, AskAgain: true}, report: func(Step) {}}
	if done, err := d.waitForPull(t.Context(), "primary", "https://forge.example/acme/repo.git", "1111111111111111111111111111111111111111"); done || err != nil {
		t.Fatalf("still unbound: done=%v err=%v; want this machine to fetch it", done, err)
	}

	// A lend the pool answers with a failed bound pull fetches nothing here.
	c = &pullAgainClient{awaitClient: &awaitClient{}, answers: []apiclientgen.PullSandboxSourceRes{bound}}
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "credential.helper")
	t.Setenv("GIT_CONFIG_VALUE_0", "!f() { echo username=reader; echo password=secret; }; f")
	d = cacheDelivery{client: c, options: DeliveryOptions{Credentials: GitCredentialsLend}, report: func(Step) {}}
	if delivered, err := d.lend(t.Context(), "primary", unbound.SourceDeliveries.Value["primary"]); delivered || !isBoundSourceError(err, "sbd_1") {
		t.Fatalf("lend answered 424: delivered=%v err=%v; want an error naming the binding", delivered, err)
	}
}

// isBoundSourceError reports whether err is a BoundSourceError whose message
// names want.
func isBoundSourceError(err error, want string) bool {
	var bound *BoundSourceError
	return errors.As(err, &bound) && strings.Contains(err.Error(), want)
}

// The pool's answer to a bound pull reaches the message the person reads,
// which then points at what the answer names, not at the binding.
func TestABoundSourcesAnswerWordsItsFailure(t *testing.T) {
	state := apimodel.SourceDelivery{Status: "unreachable", Host: apiclientgen.NewOptString("forge.example"), Path: apiclientgen.NewOptString("acme/repo.git"), Bindings: []apiclientgen.SourceBinding{{ID: "sbd_1"}}, Answer: apiclientgen.NewOptString("blocked")}
	got := deliveryOf(state).BoundFailure()
	if !strings.Contains(got, "the pool's proxy blocked the fetch") || strings.Contains(got, "fix the binding") {
		t.Fatalf("bound failure = %q, want the proxy's block, with no advice to fix the binding", got)
	}
}
