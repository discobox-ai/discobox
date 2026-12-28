package sandboxcreate

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apimodel "github.com/discobox-ai/discobox/api/model"
)

// SignInState is whether a harness has the login it needs, as the server
// decides it (ADR 26-12-22-640 §3). The zero value is a server that did not
// say: one from before it could, or a call that failed. Nothing is offered or
// marked on the strength of it.
type SignInState struct {
	State SignInStatus
	// Unmet are the logins the harness needs and lacks, each the variables
	// any one of which would deliver it.
	Unmet [][]string
	// ClientSignIn is whether a sign-in from here can meet one of them, and
	// MaySignIn whether this person may make it.
	ClientSignIn bool
	MaySignIn    bool
	// Warning is what the create of a discobox in this state answers with,
	// word for word.
	Warning string
}

// SignInStatus is the server's answer in one word.
type SignInStatus string

const (
	SignInUnknown   SignInStatus = ""
	SignInDone      SignInStatus = "signedIn"
	SignInMissing   SignInStatus = "signedOut"
	SignInNotNeeded SignInStatus = "notNeeded"
)

// SignedOut is whether the harness needs a login it lacks.
func (s SignInState) SignedOut() bool { return s.State == SignInMissing }

// Label is the state in the words every listing uses, empty when it is not
// known.
func (s SignInState) Label() string {
	switch s.State {
	case SignInDone:
		return "signed in"
	case SignInMissing:
		return "not signed in"
	case SignInNotNeeded:
		return "not needed"
	}
	return ""
}

// Needs is whether a credential in the variable env meets an unmet need.
func (s SignInState) Needs(env string) bool {
	return slices.ContainsFunc(s.Unmet, func(need []string) bool { return slices.Contains(need, env) })
}

// SignInAnswer is what a person answers a SignInQuestion with.
type SignInAnswer string

const (
	AnswerSignIn SignInAnswer = "sign-in"
	AnswerLaunch SignInAnswer = "launch"
	AnswerCancel SignInAnswer = "cancel"
)

// SignInChoice is one answer as a menu offers it.
type SignInChoice struct {
	Answer SignInAnswer
	Label  string
	Detail string
}

// SignInQuestion is what a launch asks before it creates a discobox on a
// harness that is signed out (ADR 26-12-22-640 §4), in the words both
// `discobox run` and the console ask it with. The first choice is the default.
type SignInQuestion struct {
	Title   string
	Body    string
	Choices []SignInChoice
}

// AskToSignIn is the question for the harness called name, whose slug names it
// to a command. Signing in is a choice only where this person can make one
// that meets the need.
func AskToSignIn(name, slug string, state SignInState) SignInQuestion {
	question := SignInQuestion{
		Title: name + " is not signed in",
		Choices: []SignInChoice{
			{Answer: AnswerLaunch, Label: "Launch anyway", Detail: "create the discobox without a login"},
			{Answer: AnswerCancel, Label: "Cancel", Detail: "create nothing"},
		},
	}
	switch {
	case !state.ClientSignIn:
		needs := make([]string, 0, len(state.Unmet))
		for _, need := range state.Unmet {
			needs = append(needs, strings.Join(need, " or "))
		}
		question.Body = fmt.Sprintf("It takes its login from %s, and there is no sign-in for that from here. A project admin can bind a secret to it with `discobox secret bind SECRET --harness %s --as VARIABLE`.",
			strings.Join(needs, ", and from "), slug)
	case !state.MaySignIn:
		question.Body = fmt.Sprintf("Only a project admin can sign in for every discobox on %s. Ask one to run `discobox admin harness login %s`. You can also launch now and log in inside the discobox. That login reaches no other discobox.", name, slug)
	default:
		question.Body = fmt.Sprintf("Sign in now, and every discobox on %s gets the login. A login made inside a discobox reaches no other discobox.", name)
		question.Choices = append([]SignInChoice{{Answer: AnswerSignIn, Label: "Sign in", Detail: "then create the discobox"}}, question.Choices...)
	}
	return question
}

// LaunchVariables names the variables a create gives its discobox a value or
// a credential in: --env, --secret and --bind. They are names alone, for the
// server to count toward the login the harness needs. It opens no --secret
// KEY=@FILE: the create reads that, and a file that is a pipe can be read once.
func LaunchVariables(ctx context.Context, client secretReader, projectID string, envArgs, secretArgs []string, bindings []apimodel.SandboxBindingInput) ([]string, error) {
	var names []string
	for _, arg := range envArgs {
		v, err := parseEnvArg(arg)
		if err != nil {
			return nil, err
		}
		if v.value != "" {
			names = append(names, v.key)
		}
	}
	for _, arg := range secretArgs {
		s, err := parseSecretArg(arg)
		if err != nil {
			return nil, err
		}
		names = append(names, s.key)
	}
	bindings = slices.Clone(bindings)
	if err := NameBindingVariables(ctx, client, projectID, bindings); err != nil {
		return nil, err
	}
	for _, binding := range bindings {
		if name := binding.EnvVar.Or(""); name != "" {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}
