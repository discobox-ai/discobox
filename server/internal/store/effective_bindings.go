package store

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// EffectiveBinding is one binding that applies at a target, with the
// delegate binding it was handed on under, when it was.
type EffectiveBinding struct {
	Binding model.SecretBinding
	Parent  *model.SecretBinding
	// Level is the index, in the targets resolved, of the one it is on:
	// zero is the narrowest.
	Level int
	// Additions are, on a use binding, the sandbox's live additions of the
	// same secret in its slot, which stack on it (ADR 26-11-03-329 §2),
	// oldest first. With no plain binding in the variable, Binding is the
	// addition that lapses last and Additions are the others.
	Additions []EffectiveBinding
	// NotApplied is, for an entry of EffectiveBindings.Unapplied, why the
	// binding does not apply.
	NotApplied string
}

// EffectiveBindings are what applies at a target (ADR 26-10-27-880 §2): per
// slot (model.UseSlot: a variable, or an SSH identity's key), the sign-in
// that applies at a variable (ADR 26-12-15-359 §3), else the plain use
// binding on the narrowest level that has one, with the additions that stack
// on it (ADR 26-11-03-329 §2), and every delegate
// binding on any level. A binding that has lapsed, or whose parent has gone
// or lapsed, is not there.
type EffectiveBindings struct {
	// Use is one per slot, ordered by slot.
	Use []EffectiveBinding
	// Delegate is narrowest first.
	Delegate []EffectiveBinding
	// Unapplied are the bindings a sign-in beats, and live additions that do not apply, each with why: their
	// variable is delivered by a binding of another secret, or by one that
	// hands over the value itself, which nothing stacks on (ADR 26-11-03-329
	// Deferred). They stand, and apply again should that change within their
	// expiry. With them are the use bindings, plain or added, in a variable
	// the discobox runs on (sandboxconfig.RuntimeEnvVar), stored before one
	// was refused: they never apply, and a delegate one among them is in
	// Delegate as well.
	Unapplied []EffectiveBinding
	// SignIns are the sign-ins that apply (ADR 26-12-15-359 §3), at most one
	// per oneOfGroup. Each is in Use at its variable, whatever narrower
	// binding is there, and the bindings it beats are in Unapplied.
	SignIns []AppliedSignIn
}

// AppliedSignIn is a sign-in that applies at a target, on the harness config
// it was made for.
type AppliedSignIn struct {
	Binding model.SecretBinding
	Secret  model.Secret
	Config  model.HarnessConfig
}

// Displaces reports whether the sign-in displaces envName: another variable
// of its oneOfGroup, or a numbered form of its own variable or theirs. A
// sentinel bound there is still delivered to the box, whose agent withholds
// it; a raw value is not sent at all (sandboxes' withholdDisplacedRaw).
func (a AppliedSignIn) Displaces(envName string) bool {
	return envName != a.Binding.EnvName && a.Config.SignInCovers(a.Binding.EnvName, envName)
}

// displaces names the variables the sign-in displaces, sorted: those its
// config declares, bound or not, and the numbered forms among rows.
func (a AppliedSignIn) displaces(rows []model.SandboxSecret) []string {
	var out []string
	for _, secret := range a.Config.Secrets {
		if a.Displaces(secret.Name) {
			out = append(out, secret.Name)
		}
	}
	for _, row := range rows {
		if a.Displaces(row.EnvName) {
			out = append(out, row.EnvName)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Displaced reports whether a sign-in that applies displaces envName.
func (e EffectiveBindings) Displaced(envName string) bool {
	return slices.ContainsFunc(e.SignIns, func(a AppliedSignIn) bool { return a.Displaces(envName) })
}

// UseFor is the use binding filling slot, if one applies.
func (e EffectiveBindings) UseFor(slot model.UseSlot) (EffectiveBinding, bool) {
	for _, binding := range e.Use {
		if binding.Binding.UseSlot() == slot {
			return binding, true
		}
	}
	return EffectiveBinding{}, false
}

// BindingTargetsAt are the levels that cover a target, narrowest first: a
// sandbox's are SandboxBindingTargets; a harness config is covered by itself
// and its project; a project by itself.
func BindingTargetsAt(projectID, kind, targetID string) []BindingTarget {
	switch kind {
	case model.SecretBindingTargetHarnessConfig:
		return []BindingTarget{{Kind: kind, ID: targetID}, {Kind: model.SecretBindingTargetProject, ID: projectID}}
	case model.SecretBindingTargetProject:
		return []BindingTarget{{Kind: kind, ID: projectID}}
	}
	return nil
}

// ResolveBindings reads what applies at targets, narrowest first, at now.
func (s *Store) ResolveBindings(ctx context.Context, projectID string, targets []BindingTarget, now time.Time) (EffectiveBindings, error) {
	return s.resolveBindings(ctx, projectID, targets, now, true)
}

// resolveBindings reads what applies at targets, or, with signIns false, what
// would were every sign-in that applies signed out.
func (s *Store) resolveBindings(ctx context.Context, projectID string, targets []BindingTarget, now time.Time, signIns bool) (EffectiveBindings, error) {
	bindings, parents, err := s.bindingsAndParents(ctx, projectID, targets)
	if err != nil {
		return EffectiveBindings{}, err
	}
	applied, err := s.appliedSignIns(ctx, projectID, targets, bindings, now)
	if err != nil {
		return EffectiveBindings{}, err
	}
	if !signIns && len(applied) > 0 {
		bindings = slices.DeleteFunc(bindings, func(binding model.SecretBinding) bool {
			return slices.ContainsFunc(applied, func(a AppliedSignIn) bool { return a.Binding.ID == binding.ID })
		})
		applied = nil
	}
	return resolveBindings(bindings, parents, targets, applied, now), nil
}

// ResolveHarnessConfigBindings reads what applies at each of a project's
// harness configs at now, in configs' order: what ResolveBindings answers for
// each one's BindingTargetsAt. It makes the same few reads however many
// configs there are, for a listing that is polled.
func (s *Store) ResolveHarnessConfigBindings(ctx context.Context, projectID string, configs []model.HarnessConfig, now time.Time) ([]EffectiveBindings, error) {
	if len(configs) == 0 {
		return nil, nil
	}
	configIDs := make([]string, 0, len(configs))
	targets := make([]BindingTarget, 0, len(configs)+1)
	for _, config := range configs {
		configIDs = append(configIDs, config.ID)
		targets = append(targets, BindingTarget{Kind: model.SecretBindingTargetHarnessConfig, ID: config.ID})
	}
	targets = append(targets, BindingTarget{Kind: model.SecretBindingTargetProject, ID: projectID})
	bindings, parents, err := s.bindingsAndParents(ctx, projectID, targets)
	if err != nil {
		return nil, err
	}
	secrets, err := s.signInSecrets(ctx, projectID, configIDs)
	if err != nil {
		return nil, err
	}
	out := make([]EffectiveBindings, 0, len(configs))
	for _, config := range configs {
		at := BindingTargetsAt(projectID, model.SecretBindingTargetHarnessConfig, config.ID)
		applied := signInsAmong([]string{config.ID}, configs, secrets, bindings, now)
		out = append(out, resolveBindings(bindings, parents, at, applied, now))
	}
	return out, nil
}

// bindingsAndParents reads the bindings on targets, and by ID the delegate
// bindings they were handed on under.
func (s *Store) bindingsAndParents(ctx context.Context, projectID string, targets []BindingTarget) ([]model.SecretBinding, map[string]model.SecretBinding, error) {
	bindings, err := s.ListBindingsOnTargets(ctx, projectID, targets)
	if err != nil {
		return nil, nil, err
	}
	var parentIDs []string
	for _, binding := range bindings {
		if binding.ParentID != "" {
			parentIDs = append(parentIDs, binding.ParentID)
		}
	}
	parents, err := s.ListBindingsByIDs(ctx, projectID, parentIDs)
	return bindings, parents, err
}

// signInSecrets reads the secrets that sign-ins on the harness configs made.
func (s *Store) signInSecrets(ctx context.Context, projectID string, configIDs []string) ([]model.Secret, error) {
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var secrets []model.Secret
	err = read.Where("project_id = ? AND sign_in_harness_config_id IN ?", projectID, configIDs).Find(&secrets).Error
	return secrets, err
}

// appliedSignIns reads the sign-ins that apply at targets.
func (s *Store) appliedSignIns(ctx context.Context, projectID string, targets []BindingTarget, bindings []model.SecretBinding, now time.Time) ([]AppliedSignIn, error) {
	var configIDs []string
	for _, target := range targets {
		if target.Kind == model.SecretBindingTargetHarnessConfig {
			configIDs = append(configIDs, target.ID)
		}
	}
	if len(configIDs) == 0 {
		return nil, nil
	}
	secrets, err := s.signInSecrets(ctx, projectID, configIDs)
	if err != nil || len(secrets) == 0 {
		return nil, err
	}
	read, err := s.getRead(ctx)
	if err != nil {
		return nil, err
	}
	var configs []model.HarnessConfig
	if err := read.Where("project_id = ? AND id IN ?", projectID, configIDs).Find(&configs).Error; err != nil {
		return nil, err
	}
	return signInsAmong(configIDs, configs, secrets, bindings, now), nil
}

// signInsAmong picks the sign-ins that apply where configIDs, narrowest
// first, are the harness configs. For each oneOfGroup the first config that
// binds any variable of it decides: its sign-in applies when that is what it
// binds there, so a sign-in on an attached config never overrides what the
// box's own binds.
func signInsAmong(configIDs []string, configs []model.HarnessConfig, secrets []model.Secret, bindings []model.SecretBinding, now time.Time) []AppliedSignIn {
	// The variables the configs read so far bind, narrowest config first.
	var bound []string
	var out []AppliedSignIn
	for _, configID := range configIDs {
		at := slices.IndexFunc(configs, func(c model.HarnessConfig) bool { return c.ID == configID })
		var mine []string
		for _, binding := range bindings {
			if binding.TargetKind != model.SecretBindingTargetHarnessConfig || binding.TargetID != configID ||
				!binding.Use || !binding.Live(now) || strings.TrimSpace(binding.EnvName) == "" || sandboxconfig.RuntimeEnvVar(binding.EnvName) {
				continue
			}
			mine = append(mine, binding.EnvName)
			secretAt := slices.IndexFunc(secrets, func(secret model.Secret) bool {
				return secret.ID == binding.SecretID && secret.SignInHarnessConfigID == configID
			})
			if at < 0 || secretAt < 0 {
				continue
			}
			signIn := AppliedSignIn{Binding: binding, Secret: secrets[secretAt], Config: configs[at]}
			decided := slices.ContainsFunc(bound, func(env string) bool { return signIn.Config.SignInCovers(binding.EnvName, env) }) ||
				slices.ContainsFunc(out, func(a AppliedSignIn) bool { return a.Config.SignInCovers(a.Binding.EnvName, binding.EnvName) })
			if !decided {
				out = append(out, signIn)
			}
		}
		bound = append(bound, mine...)
	}
	return out
}

// ResolveSandboxBindings reads what applies to a sandbox at now.
func (s *Store) ResolveSandboxBindings(ctx context.Context, sandbox *model.Sandbox, now time.Time) (EffectiveBindings, error) {
	return s.ResolveBindings(ctx, sandbox.ProjectID, SandboxBindingTargets(sandbox), now)
}

// ResolveSandboxBindingsBeneathSignIns reads what would apply to a sandbox
// were every sign-in that applies signed out: what a write of the sandbox's
// own bindings is judged against, since a sign-in refuses none of them (ADR
// 26-12-15-359 §3).
func (s *Store) ResolveSandboxBindingsBeneathSignIns(ctx context.Context, sandbox *model.Sandbox, now time.Time) (EffectiveBindings, error) {
	return s.resolveBindings(ctx, sandbox.ProjectID, SandboxBindingTargets(sandbox), now, false)
}

// resolveBindings picks what applies from the bindings on targets, given the
// sign-ins that apply there.
func resolveBindings(bindings []model.SecretBinding, parents map[string]model.SecretBinding, targets []BindingTarget, signIns []AppliedSignIn, now time.Time) EffectiveBindings {
	level := func(binding model.SecretBinding) (int, bool) {
		for i, target := range targets {
			if target.Kind == binding.TargetKind && target.ID == binding.TargetID {
				return i, target.UseOnly
			}
		}
		return -1, false
	}
	out := EffectiveBindings{SignIns: signIns}
	use := map[model.UseSlot]EffectiveBinding{}
	additions := map[model.UseSlot][]EffectiveBinding{}
	for _, binding := range bindings {
		at, useOnly := level(binding)
		if at < 0 || !binding.Live(now) {
			continue
		}
		var parent *model.SecretBinding
		if binding.ParentID != "" {
			p, ok := parents[binding.ParentID]
			if !ok || !p.Live(now) {
				continue
			}
			// A raw child stands on its parent passing the value on raw
			// (ADR 26-12-09-907 §3); one whose parent no longer does
			// delivers nothing, as one whose parent lapsed.
			if binding.Raw != "" && !p.PassesOnRaw() {
				continue
			}
			parent = &p
		}
		effective := EffectiveBinding{Binding: binding, Parent: parent, Level: at}
		if binding.Use && sandboxconfig.RuntimeEnvVar(binding.EnvName) {
			// Stored before such a variable was refused (#1545): it stands
			// and is listed, but nothing is delivered in it. What it hands
			// on still is, since a delegation delivers nothing here.
			unapplied := effective
			unapplied.NotApplied = binding.EnvName + " is a variable the discobox runs on, so no credential is delivered in it"
			out.Unapplied = append(out.Unapplied, unapplied)
			if binding.Delegate && !binding.Adds && !useOnly {
				out.Delegate = append(out.Delegate, effective)
			}
			continue
		}
		if signIn, beaten := beatenBySignIn(signIns, binding); beaten {
			unapplied := effective
			unapplied.NotApplied = fmt.Sprintf("%s is delivered by the sign-in on harness config %s, and applies again once that is signed out", binding.EnvName, signIn.Config.Slug)
			out.Unapplied = append(out.Unapplied, unapplied)
			if binding.Delegate && !binding.Adds && !useOnly {
				out.Delegate = append(out.Delegate, effective)
			}
			continue
		}
		if binding.Adds {
			// Only a sandbox holds an addition, and only for use; the writes
			// refuse any other, so one that is not is read as nothing.
			if binding.Use && binding.TargetKind == model.SecretBindingTargetSandbox && fillsSlot(binding) {
				additions[binding.UseSlot()] = append(additions[binding.UseSlot()], effective)
			}
			continue
		}
		if binding.Use && fillsSlot(binding) {
			if current, ok := use[binding.UseSlot()]; !ok || at < current.Level {
				use[binding.UseSlot()] = effective
			}
		}
		if binding.Delegate && !useOnly {
			out.Delegate = append(out.Delegate, effective)
		}
	}
	for slot, added := range additions {
		sortAdditions(added)
		plain, ok := use[slot]
		if !ok {
			// The slot has additions alone: the one that lapses last
			// delivers it, and the others of its secret stack on it.
			last := latestLapsing(added)
			plain = added[last]
			added = append(added[:last:last], added[last+1:]...)
		}
		for _, addition := range added {
			switch {
			case addition.Binding.SecretID != plain.Binding.SecretID:
				addition.NotApplied = slot.EnvName + " is delivered by a binding of another secret"
				out.Unapplied = append(out.Unapplied, addition)
			case plain.Binding.Raw != "":
				addition.NotApplied = slot.EnvName + " is delivered by a binding that hands over the value itself, which nothing stacks on"
				out.Unapplied = append(out.Unapplied, addition)
			default:
				plain.Additions = append(plain.Additions, addition)
			}
		}
		use[slot] = plain
	}
	for _, binding := range use {
		out.Use = append(out.Use, binding)
	}
	sort.Slice(out.Unapplied, func(i, j int) bool { return out.Unapplied[i].Binding.ID < out.Unapplied[j].Binding.ID })
	sort.Slice(out.Use, func(i, j int) bool { return out.Use[i].Binding.UseSlot().Compare(out.Use[j].Binding.UseSlot()) < 0 })
	sort.SliceStable(out.Delegate, func(i, j int) bool { return out.Delegate[i].Level < out.Delegate[j].Level })
	return out
}

// beatenBySignIn is the sign-in that beats binding: a sign-in beats every use
// binding at its variable outside the harness configs, whatever its level or
// delivery (ADR 26-12-15-359 §3). The configs were ordered by signInsAmong.
func beatenBySignIn(signIns []AppliedSignIn, binding model.SecretBinding) (AppliedSignIn, bool) {
	if !binding.Use || binding.TargetKind == model.SecretBindingTargetHarnessConfig {
		return AppliedSignIn{}, false
	}
	for _, signIn := range signIns {
		if signIn.Binding.EnvName == binding.EnvName {
			return signIn, true
		}
	}
	return AppliedSignIn{}, false
}

// fillsSlot reports whether a use binding names the slot it fills: an SSH
// identity, by its key, or a variable. One naming neither is read as
// nothing.
func fillsSlot(binding model.SecretBinding) bool {
	return binding.SSHIdentity || strings.TrimSpace(binding.EnvName) != ""
}

// sortAdditions orders additions oldest first, ties by ID.
func sortAdditions(added []EffectiveBinding) {
	sort.SliceStable(added, func(i, j int) bool {
		a, b := added[i].Binding, added[j].Binding
		if !a.CreatedAt.Equal(b.CreatedAt) {
			return a.CreatedAt.Before(b.CreatedAt)
		}
		return a.ID < b.ID
	})
}

// latestLapsing is the index of the addition that stops authorizing last,
// the first of those that tie: one with no effective expiry outlasts every
// addition with a deadline (ADR 26-11-04-270).
func latestLapsing(added []EffectiveBinding) int {
	best := 0
	for i := 1; i < len(added); i++ {
		a := BindingExpiry(&added[i].Binding, added[i].Parent)
		b := BindingExpiry(&added[best].Binding, added[best].Parent)
		if b != nil && (a == nil || a.After(*b)) {
			best = i
		}
	}
	return best
}

// BindingExpiry is when a binding stops authorizing: its own expiry, or its
// parent's when that comes first. Nil is never.
func BindingExpiry(binding, parent *model.SecretBinding) *time.Time {
	expires := binding.ExpiresAt
	if parent != nil && parent.ExpiresAt != nil && (expires == nil || parent.ExpiresAt.Before(*expires)) {
		expires = parent.ExpiresAt
	}
	return expires
}
