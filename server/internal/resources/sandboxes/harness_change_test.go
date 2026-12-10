package sandboxes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	api "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
)

func TestHarnessChangeRefusalKeepsEffectiveHarness(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	provider := &recordingProvider{}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("docker", provider)
	manager.SetDefault("docker")
	svc.sandboxProviders = manager
	target := bundledConfig(t, svc.store, codexBundle, codexBundleV2)
	oldConfig := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old"}
	if err := svc.store.CreateHarnessConfig(context.Background(), oldConfig); err != nil {
		t.Fatal(err)
	}
	old := oldConfig.ID
	sb := eligibleSandbox(t, st, old, codexBundle, codexBundleV1)
	var err error
	sb.HarnessConfigID = &old
	sb.State = model.SandboxStateReady
	sb.DesiredState = model.DesiredStatePresent
	sb.PendingHarnessChange = &model.SandboxHarnessChange{ID: "change-1", Manifest: sb.SandboxManifest}
	sb.PendingHarnessChange.Manifest.HarnessConfigID = &target.ID
	sb.IncrementGeneration()
	if err := svc.store.UpdateSandbox(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	provider.updateErr = sandbox.ErrHarnessChangeRefused
	_, err = svc.NewSandboxReconciler().Reconcile(context.Background(), SandboxDirtyID(sb.ProjectID, sb.ID))
	if err != nil {
		t.Fatal(err)
	}
	got, err := svc.store.GetSandbox(context.Background(), sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HarnessConfigID == nil || *got.HarnessConfigID != old || got.PendingHarnessChange != nil || got.HarnessChangeError == "" {
		t.Fatalf("refused change altered harness or left proposal: %+v", got)
	}
	// A subsequent reconcile must not reconsider a proposal that was refused.
	provider.updateErr = errors.New("should not reserve again")
	if got.PendingHarnessChange != nil {
		t.Fatal("refused proposal remains eligible")
	}
}

func TestHarnessSelectorValidationAndSameConfigNoOp(t *testing.T) {
	svc, st := newBindingFixture(t)
	target := bundledConfig(t, st, codexBundle, codexBundleV2)
	sb := pinnedSandbox(t, st, target.ID, codexBundle, codexBundleV1)
	for _, config := range []api.SandboxUpdateConfig{
		{Harness: api.NewOptString(" ")},
		{Harness: api.NewOptString("codex"), HarnessConfigId: api.NewOptString(target.ID)},
	} {
		if _, err := svc.prepareHarnessChange(context.Background(), sb, config); err == nil {
			t.Fatalf("accepted malformed selector: %+v", config)
		}
	}
	// Same selection doesn't implicitly upgrade or require stopping a live box.
	change, err := svc.prepareHarnessChange(context.Background(), sb, api.SandboxUpdateConfig{Harness: api.NewOptString("codex")})
	if err != nil || change != nil {
		t.Fatalf("same config is not no-op: %+v %v", change, err)
	}
	_, err = svc.UpdateSandbox(context.Background(), sb.ProjectID, sb.ID, services.UpdateSandboxBody{Config: api.NewOptSandboxUpdateConfig(api.SandboxUpdateConfig{Harness: api.NewOptString(target.ID)})})
	if err != nil {
		t.Fatal(err)
	}
}

func TestHarnessChangeAppliesSameBundleDifferentConfigAndFencesReplacement(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	old := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old", Bundle: codexBundle, BundleDigest: codexBundleV2}
	if err := st.CreateHarnessConfig(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	target := bundledConfig(t, st, codexBundle, codexBundleV2)
	sb := eligibleSandbox(t, st, old.ID, codexBundle, codexBundleV2, func(sb *model.Sandbox) { sb.Prompt = []string{"old task"} })
	provider := &recordingProvider{}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("docker", provider)
	manager.SetDefault("docker")
	svc.sandboxProviders = manager
	updated, err := svc.UpdateSandbox(context.Background(), sb.ProjectID, sb.ID, services.UpdateSandboxBody{Config: api.NewOptSandboxUpdateConfig(api.SandboxUpdateConfig{Harness: api.NewOptString(target.Slug)})})
	if err != nil {
		t.Fatal(err)
	}
	if updated.HarnessConfigID == nil || *updated.HarnessConfigID != target.ID || updated.HarnessChangeID == "" || updated.PendingHarnessChange != nil {
		t.Fatalf("change did not apply: %+v", updated)
	}
	if len(provider.updates) != 1 || provider.updates[0].ReserveHarnessChange != updated.HarnessChangeID {
		t.Fatalf("missing matching runtime fence: %+v", provider.updates)
	}
	if len(updated.Prompt) != 0 {
		t.Fatalf("old prompt would replay into new harness: %v", updated.Prompt)
	}
	if updated.BundleDigest != codexBundleV2 || !updated.Converged() {
		t.Fatalf("replacement did not converge: %+v", updated)
	}
}

// A harness change whose fence finds the pool's agent away stays pending, and
// the engine retries it once the pool is back, so the request answers that,
// naming the pool, rather than a 500.
func TestHarnessChangeWhosePoolIsNotReachableAnswersThatItGoesOn(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	old := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old", Bundle: codexBundle, BundleDigest: codexBundleV2}
	if err := st.CreateHarnessConfig(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	target := bundledConfig(t, st, codexBundle, codexBundleV2)
	sb := eligibleSandbox(t, st, old.ID, codexBundle, codexBundleV2)
	provider := &recordingProvider{updateErr: fmt.Errorf("%w: read: connection reset by peer", sandbox.ErrPoolNotReachable)}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("docker", provider)
	manager.SetDefault("docker")
	svc.sandboxProviders = manager

	_, err := svc.UpdateSandbox(context.Background(), sb.ProjectID, sb.ID, services.UpdateSandboxBody{Config: api.NewOptSandboxUpdateConfig(api.SandboxUpdateConfig{Harness: api.NewOptString(target.Slug)})})
	var status apperrors.StatusError
	if !errors.As(err, &status) || status.Status != http.StatusConflict {
		t.Fatalf("harness change with an unreachable pool = %v, want a 409", err)
	}
	if !strings.Contains(err.Error(), sb.PoolID) || !strings.Contains(err.Error(), "goes on") {
		t.Fatalf("harness change refusal %q does not name pool %s and say it goes on", err, sb.PoolID)
	}
	got, err := svc.store.GetSandbox(context.Background(), sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PendingHarnessChange == nil || got.HarnessChangeError != "" {
		t.Fatalf("an unreachable pool settled the change: pending %+v, error %q", got.PendingHarnessChange, got.HarnessChangeError)
	}
}

func TestPendingHarnessTargetCannotBeDeleted(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	old := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old"}
	if err := st.CreateHarnessConfig(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	target := bundledConfig(t, st, codexBundle, codexBundleV2)
	sb := eligibleSandbox(t, st, old.ID, codexBundle, codexBundleV1)
	sb.PendingHarnessConfigID = &target.ID
	sb.PendingHarnessChange = &model.SandboxHarnessChange{ID: "pending", Manifest: sb.SandboxManifest}
	sb.PendingHarnessChange.Manifest.HarnessConfigID = &target.ID
	if err := svc.store.UpdateSandbox(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteHarnessConfig(context.Background(), sb.ProjectID, target.ID, nil); !errors.Is(err, store.ErrInUse) {
		t.Fatalf("delete pending target: %v", err)
	}
}

// A pool agent older than this server cannot take the reservation: the window
// of an upgrade, where the server restarts first and the pool's agent is
// replaced after it (#523). That is not the pool refusing the change, so the
// proposal stays pending and the reconcile fails for the engine to retry,
// rather than settling the user's change as refused and dropping it.
func TestHarnessChangeWaitsOutAPoolAgentOlderThanTheServer(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	provider := &recordingProvider{}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("docker", provider)
	manager.SetDefault("docker")
	svc.sandboxProviders = manager
	target := bundledConfig(t, svc.store, codexBundle, codexBundleV2)
	oldConfig := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old"}
	if err := svc.store.CreateHarnessConfig(context.Background(), oldConfig); err != nil {
		t.Fatal(err)
	}
	old := oldConfig.ID
	sb := eligibleSandbox(t, st, old, codexBundle, codexBundleV1)
	sb.HarnessConfigID = &old
	sb.State = model.SandboxStateReady
	sb.DesiredState = model.DesiredStatePresent
	sb.PendingHarnessChange = &model.SandboxHarnessChange{ID: "change-1", Manifest: sb.SandboxManifest}
	sb.PendingHarnessChange.Manifest.HarnessConfigID = &target.ID
	sb.IncrementGeneration()
	if err := svc.store.UpdateSandbox(context.Background(), sb); err != nil {
		t.Fatal(err)
	}
	provider.updateErr = sandbox.ErrPoolAgentUnsupported
	if _, err := svc.NewSandboxReconciler().Reconcile(context.Background(), SandboxDirtyID(sb.ProjectID, sb.ID)); !errors.Is(err, sandbox.ErrPoolAgentUnsupported) {
		t.Fatalf("reconcile against an older agent = %v, want ErrPoolAgentUnsupported for the engine to retry", err)
	}
	got, err := svc.store.GetSandbox(context.Background(), sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.PendingHarnessChange == nil || got.PendingHarnessChange.ID != "change-1" || got.HarnessChangeError != "" || got.Converged() {
		t.Fatalf("an older agent settled the change: pending %+v, error %q, observed %d of %d",
			got.PendingHarnessChange, got.HarnessChangeError, got.ObservedGeneration, got.Generation)
	}

	provider.updateErr = nil
	if _, err := svc.NewSandboxReconciler().Reconcile(context.Background(), SandboxDirtyID(sb.ProjectID, sb.ID)); err != nil {
		t.Fatalf("reconcile once the agent is current: %v", err)
	}
	got, err = svc.store.GetSandbox(context.Background(), sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.HarnessConfigID == nil || *got.HarnessConfigID != target.ID || got.PendingHarnessChange != nil {
		t.Fatalf("after the retry the harness is %v with %+v pending; want %s applied", got.HarnessConfigID, got.PendingHarnessChange, target.ID)
	}
}

// A harness change's proposal carries no skills, since it waits in the
// sandbox's row and skills are kept out of it, and applying the change keeps
// the sandbox's own (ADR 26-12-02-624 §1).
func TestHarnessChangeKeepsTheSkillsOutOfItsProposalAndOnTheSandbox(t *testing.T) {
	svc, st := newUpgradeEngineFixture(t)
	old := &model.HarnessConfig{ProjectID: "project-1", Slug: "old", Name: "Old", Bundle: codexBundle, BundleDigest: codexBundleV2}
	if err := st.CreateHarnessConfig(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	target := bundledConfig(t, st, codexBundle, codexBundleV2)
	skills := sandboxconfig.Skills{"a": {Skill: "# a"}}
	sb := eligibleSandbox(t, st, old.ID, codexBundle, codexBundleV2, func(sb *model.Sandbox) { sb.Skills = skills })
	provider := &recordingProvider{}
	manager := sandbox.NewProviderManager(svc.store)
	manager.RegisterProvider("docker", provider)
	manager.SetDefault("docker")
	svc.sandboxProviders = manager

	loaded, err := st.GetSandbox(context.Background(), sb.ProjectID, sb.ID, store.WithSandboxSkills())
	if err != nil {
		t.Fatal(err)
	}
	change, err := svc.prepareHarnessChange(context.Background(), loaded, api.SandboxUpdateConfig{Harness: api.NewOptString(target.Slug)})
	if err != nil || change == nil {
		t.Fatalf("prepare = %+v, %v", change, err)
	}
	if change.Manifest.Skills != nil {
		t.Fatalf("the proposal carries skills %#v; want none", change.Manifest.Skills)
	}

	updated, err := svc.UpdateSandbox(context.Background(), sb.ProjectID, sb.ID, services.UpdateSandboxBody{Config: api.NewOptSandboxUpdateConfig(api.SandboxUpdateConfig{Harness: api.NewOptString(target.Slug)})})
	if err != nil {
		t.Fatal(err)
	}
	if updated.HarnessConfigID == nil || *updated.HarnessConfigID != target.ID || updated.PendingHarnessChange != nil {
		t.Fatalf("change did not apply: %+v", updated)
	}
	if updated.Skills != nil || !reflect.DeepEqual(updated.SkillNames, []string{"a"}) {
		t.Fatalf("update response skills = %#v, names = %v; want names only", updated.Skills, updated.SkillNames)
	}
	stored, err := st.GetSandbox(context.Background(), sb.ProjectID, sb.ID, store.WithSandboxSkills())
	if err != nil {
		t.Fatal(err)
	}
	want := updated.SandboxManifest
	want.Skills = skills
	if !reflect.DeepEqual(stored.Skills, skills) || stored.Fingerprint() != want.Fingerprint() {
		t.Fatalf("stored skills %#v, fingerprint %s; want %#v, %s", stored.Skills, stored.Fingerprint(), skills, want.Fingerprint())
	}
}
