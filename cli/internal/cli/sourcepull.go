package cli

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"

	"github.com/discobox-ai/discobox/cli/internal/sandboxcreate"
	"github.com/discobox-ai/discobox/cli/internal/sandboxgit"
	"github.com/spf13/cobra"
)

func credentialDeliveryOptions(cmd *cobra.Command, status *statusLine) sandboxcreate.DeliveryOptions {
	policy, path := sandboxcreate.GitCredentialPolicy(cmd.Context())
	options := sandboxcreate.DeliveryOptions{Credentials: policy, ConfigPath: path}
	inline := canAskInline(cmd) && !sandboxgit.Noninteractive(cmd.Context())
	if inline {
		options.RunCredential = inlineGitHandoff(cmd, status)
	}
	// A program driving the command is asked too, but git's own prompts are
	// not relayed to it: lending reads the credential helper alone (ADR
	// 26-12-03-272 §3).
	if inline || machineSessionFrom(cmd.Context()) != nil {
		options.ConfirmCredential = func(_ context.Context, remote string) (bool, error) {
			defer status.suspend()()
			choice, err := pickOne(cmd, terminalSafe(remote)+" needs credentials to pull on the pool.", []pickerItem{{id: "lend", title: sandboxcreate.GitLendLabel, explanation: sandboxcreate.GitLendExplanation}, {id: "push", title: sandboxcreate.GitLocalLabel, explanation: sandboxcreate.GitLocalExplanation}}, pickerOptions{empty: "no choice to make", ambiguous: "choose --git-credentials=lend or --git-credentials=local", kind: "git-credentials"})
			return choice == "lend", err
		}
	}
	return options
}

// inlineGitHandoff runs a git command that may ask on the terminal with the
// status line paused, so git's question and its answer are the only things on
// it. Git asks on /dev/tty; its messages go to the command's stderr unless the
// caller captures them.
func inlineGitHandoff(cmd *cobra.Command, status *statusLine) func(context.Context, *exec.Cmd) error {
	return func(_ context.Context, process *exec.Cmd) error {
		defer status.suspend()()
		if process.Stderr == nil {
			process.Stderr = cmd.ErrOrStderr()
		}
		return process.Run()
	}
}

// An explicit console choice lasts until exit; saved defaults are read again
// at each delivery, so removing saved lending consent takes effect immediately.
type gitCredentialOverrideKey struct{}

func resolveGitCredentials(ctx context.Context) (context.Context, error) {
	cfg, err := loadClientConfig()
	if err != nil {
		return nil, err
	}
	policy := cfg.Git.Credentials
	if override, ok := ctx.Value(gitCredentialOverrideKey{}).(sandboxcreate.GitCredentials); ok {
		policy = override
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	return sandboxcreate.WithGitCredentials(ctx, policy, cfg.Path), nil
}

// sourceRetryCommand is the command that delivers a box's source again after
// err. It names the local credential strategy, except after a source that a
// git route binding covers failed: this machine's credential is never used
// for that source, and the retry only asks the pool again.
func (a *App) sourceRetryCommand(projectID, sandboxID string, err error) string {
	strategy := " --git-credentials=local"
	var bound *sandboxcreate.BoundSourceError
	if errors.As(err, &bound) {
		strategy = ""
	}
	return fmt.Sprintf("%s --server %s --project %s attach%s %s", commandName(), shellQuote(a.serverURL, runtime.GOOS == "windows"), shellQuote(projectID, runtime.GOOS == "windows"), strategy, shellQuote(sandboxID, runtime.GOOS == "windows"))
}
