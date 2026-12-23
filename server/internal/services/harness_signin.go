package services

import (
	"fmt"
	"slices"
	"strings"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// HarnessSignIn is whether a harness has the login it needs, for a discobox
// that is delivered some set of variables (ADR 26-12-22-640 §2). It is about
// whether a credential is there, not whether its provider accepts it.
type HarnessSignIn struct {
	Config *model.HarnessConfig
	// Needed is whether the harness needs a login at all.
	Needed bool
	// Unmet are the needs nothing delivered meets, each the variables any one
	// of which would meet it.
	Unmet [][]string
	// ClientSignIn is whether a sign-in from a client can meet an unmet need.
	ClientSignIn bool
}

// SignedOut is whether the harness needs a login it doesn't have.
func (h HarnessSignIn) SignedOut() bool { return len(h.Unmet) > 0 }

// JudgeHarnessSignIn decides whether config's harness has the login it needs
// from the variables delivered to a discobox on it. It is the one place that
// decides this: the sign-in states route and the warning on a create and an
// import all ask it.
//
// Each required secret is a need, and those of one oneOfGroup are one need.
// A bundle with no required secret and some providers needs any one of them.
// One with neither, or one that declares signInOptional, needs nothing.
func JudgeHarnessSignIn(config *model.HarnessConfig, delivered []string) HarnessSignIn {
	out := HarnessSignIn{Config: config}
	needs := harnessSignInNeeds(config)
	out.Needed = len(needs) > 0
	for _, need := range needs {
		if !slices.ContainsFunc(need, func(name string) bool { return deliversLogin(config, name, delivered) }) {
			out.Unmet = append(out.Unmet, need)
		}
	}
	out.ClientSignIn = slices.ContainsFunc(config.Providers, func(p harness.Provider) bool {
		return p.ManualRoutes == "" && (p.SignIn != nil || slices.Contains(p.Types, harness.CredentialToken)) &&
			slices.ContainsFunc(out.Unmet, func(need []string) bool { return slices.Contains(need, p.EnvName) })
	})
	return out
}

func harnessSignInNeeds(config *model.HarnessConfig) [][]string {
	if config.SignInOptional {
		return nil
	}
	var needs [][]string
	groups := map[string]int{}
	for _, secret := range config.Secrets {
		if !secret.Required {
			continue
		}
		if at, ok := groups[secret.OneOfGroup]; ok && secret.OneOfGroup != "" {
			needs[at] = append(needs[at], secret.Name)
			continue
		}
		groups[secret.OneOfGroup] = len(needs)
		needs = append(needs, []string{secret.Name})
	}
	if len(needs) > 0 || len(config.Providers) == 0 {
		return needs
	}
	var either []string
	for _, provider := range config.Providers {
		either = append(either, provider.EnvName)
	}
	return [][]string{either}
}

// deliversLogin is whether delivered holds name, or a numbered account of it
// (NAME_2) when its provider takes several: no other harness reads one.
func deliversLogin(config *model.HarnessConfig, name string, delivered []string) bool {
	numbered := slices.ContainsFunc(config.Providers, func(p harness.Provider) bool {
		return p.EnvName == name && p.MultipleAccounts
	})
	return slices.ContainsFunc(delivered, func(env string) bool {
		return env == name || numbered && harnesscred.NumberedAccount(env, name)
	})
}

// DeliveredVariables are the variables bindings deliver a credential in. A
// binding that hands over the secret's value itself delivers nothing to a
// discobox that may not hold one (store.MayHoldRawValue).
func DeliveredVariables(bindings store.EffectiveBindings, mayHoldRaw bool) []string {
	var out []string
	for _, use := range bindings.Use {
		if use.Binding.Raw == "" || mayHoldRaw {
			out = append(out, use.Binding.EnvName)
		}
	}
	return out
}

// Warning is what a create's or an import's answer says of a harness that is
// signed out (ADR 26-12-22-640 §5), the same words for every reader. The
// sign-in states route serves it too, so a client that has already asked the
// person can tell it from the answer's other warnings.
func (h HarnessSignIn) Warning() string {
	name, slug := PrintableName(h.Config.Name), h.Config.Slug
	out := fmt.Sprintf("Discobox delivers no login to %s in this discobox, and a login made inside it reaches no other discobox. ", name)
	if h.ClientSignIn {
		return out + fmt.Sprintf("A project admin can sign in for every discobox on the harness: run `discobox admin harness login %s` outside any discobox. This discobox uses that login from its next harness launch.", slug)
	}
	needs := make([]string, 0, len(h.Unmet))
	for _, need := range h.Unmet {
		needs = append(needs, strings.Join(need, " or "))
	}
	return out + fmt.Sprintf("A project admin can bind a secret to %s for every discobox on the harness: run `discobox secret bind SECRET --harness %s --as VARIABLE` outside any discobox. This discobox uses it from its next harness launch.",
		strings.Join(needs, ", and to "), slug)
}
