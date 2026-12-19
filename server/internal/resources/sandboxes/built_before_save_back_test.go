package sandboxes

import (
	"context"
	"errors"
	"testing"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
)

// agentOld is the agent a release before save-back was removed pinned.
const agentOld = "sha256:9999999999999999999999999999999999999999999999999999999999999999"

func manualProject(t *testing.T, svc *Service) {
	t.Helper()
	ctx := context.Background()
	project, err := svc.store.GetProject(ctx, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	project.SandboxUpgradePolicy = model.SandboxUpgradePolicyManual
	if err := svc.store.UpsertProject(ctx, project); err != nil {
		t.Fatal(err)
	}
}

// A box built before save-back was removed is rebuilt onto the current pins
// at its next start in a project that upgrades by hand (ADR 26-12-18-506 §6).
// One this release pinned keeps its pins there, as ADR 26-12-07-505 says.
func TestAStartRepinsABoxBuiltBeforeSaveBackRemovalInAManualProject(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	manualProject(t, svc)
	config := bundledConfig(t, st, codexBundle, codexBundleV2)
	onOld := func(sb *model.Sandbox) {
		sb.PlatformBundle, sb.PlatformBundleDigest = platformRef, platformOld
	}
	builtBefore := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, onOld, func(sb *model.Sandbox) {
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	})
	pinnedHere := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, onOld, func(sb *model.Sandbox) {
		sb.SetAgentPin(model.BundlePin{Reference: agentRef, Digest: agentV1})
	})
	svc.SetReleaseBundles(release(platformNew))

	for _, sb := range []*model.Sandbox{builtBefore, pinnedHere} {
		stored, err := st.GetSandbox(ctx, "project-1", sb.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.maybeRepinStoppedSandbox(ctx, stored, automaticRepinStart); err != nil {
			t.Fatal(err)
		}
	}

	moved, err := st.GetSandbox(ctx, "project-1", builtBefore.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.AgentBundleDigest != agentV1 || moved.PlatformPin().Digest != platformNew || moved.HarnessPin().Digest != codexBundleV2 ||
		moved.Generation <= builtBefore.Generation || moved.BuiltBeforeSaveBackRemoval() {
		t.Fatalf("box built before: agent %q platform %q harness %q at generation %d, want the current pins past %d",
			moved.AgentBundleDigest, moved.PlatformPin().Digest, moved.HarnessPin().Digest, moved.Generation, builtBefore.Generation)
	}
	kept, err := st.GetSandbox(ctx, "project-1", pinnedHere.ID)
	if err != nil {
		t.Fatal(err)
	}
	if kept.PlatformPin().Digest != platformOld || kept.HarnessPin().Digest != codexBundleV1 || kept.Generation != pinnedHere.Generation {
		t.Fatalf("box pinned by this release: platform %q harness %q at generation %d, want its pins kept",
			kept.PlatformPin().Digest, kept.HarnessPin().Digest, kept.Generation)
	}
}

// A box built before save-back was removed is not rebuilt at a start that
// cannot move its agent, in either kind of project: its older agent cannot
// start on the config the rebuild delivers.
func TestAStartLeavesABoxBuiltBeforeSaveBackRemovalWhileTheAgentIsUnresolved(t *testing.T) {
	for _, manual := range []bool{true, false} {
		t.Run(map[bool]string{true: "manual", false: "automatic"}[manual], func(t *testing.T) {
			ctx := context.Background()
			svc, st := newUpgradeEngineFixture(t)
			if manual {
				manualProject(t, svc)
			}
			config := bundledConfig(t, st, codexBundle, codexBundleV2)
			sb := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
				sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
			})
			stored, err := st.GetSandbox(ctx, "project-1", sb.ID)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.maybeRepinStoppedSandbox(ctx, stored, automaticRepinStart); err != nil {
				t.Fatal(err)
			}
			if _, digest, generation := storedPin(t, st, sb.ID); digest != codexBundleV1 || generation != sb.Generation {
				t.Fatalf("harness %q at generation %d, want the box left as it was", digest, generation)
			}
		})
	}
}

// A running box built before save-back was removed is warned while a sign-in
// can pair its token with the account in the box's saved document: its agent
// does not honor sign-ins, its harness declares credential files, and its
// config holds a sign-in. Each alone is no warning.
func TestABoxBuiltBeforeSaveBackRemovalIsWarnedOfASignIn(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	config := bundledConfig(t, st, codexBundle, codexBundleV1)
	config.Credentials = &harnesscred.Declaration{CredentialFiles: []string{".codex/auth.json"}}
	running := func(sb *model.Sandbox) {
		sb.RuntimeState = model.SandboxRuntimeStateRunning
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	}
	box := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, running)
	box.HarnessConfig = config

	warning := func(sb *model.Sandbox) string {
		t.Helper()
		basis, err := svc.UpgradeBasis(ctx, "project-1")
		if err != nil {
			t.Fatal(err)
		}
		return services.SandboxSignInWarning(sb, basis)
	}
	if got := warning(box); got != "" {
		t.Fatalf("warning with no sign-in = %q", got)
	}
	signIn := &model.Secret{ID: "signin", ProjectID: "project-1", Name: "signin", Type: model.SecretTypeToken,
		SignInHarnessConfigID: config.ID, SignInProvider: "openai", EncryptedValue: []byte(`{"token":"t"}`)}
	if err := st.CreateSecret(ctx, signIn); err != nil {
		t.Fatal(err)
	}
	if got := warning(box); got == "" {
		t.Fatal("no warning while every condition holds")
	}

	honors := *box
	honors.AgentStatus = model.RawJSON(`{"signIns":true}`)
	noFiles := *box
	noFiles.HarnessConfig = &model.HarnessConfig{ID: config.ID, Name: config.Name, Credentials: &harnesscred.Declaration{}}
	pinnedHere := *box
	pinnedHere.SetAgentPin(model.BundlePin{Reference: agentRef, Digest: agentV1})
	stopped := *box
	stopped.RuntimeState = model.SandboxRuntimeStateStopped
	for name, sb := range map[string]*model.Sandbox{
		"an agent that honors sign-ins": &honors,
		"no credential files":           &noFiles,
		"a box this release pinned":     &pinnedHere,
		"a box that is not running":     &stopped,
	} {
		if got := warning(sb); got != "" {
			t.Errorf("%s: warning = %q", name, got)
		}
	}
}

// A box built before save-back was removed that lost its container is
// re-pinned onto the current release, agent included, as it is rebuilt, in a
// project that upgrades by hand too. While the agent cannot be resolved the
// rebuild and the repair are refused with the reason, and nothing is
// recorded. A box this release pinned is rebuilt as it is.
func TestARebuildOfABoxBuiltBeforeSaveBackRemovalMovesItsAgent(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	manualProject(t, svc)
	config := bundledConfig(t, st, codexBundle, codexBundleV2)
	builtBefore := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	})
	pinnedHere := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.SetAgentPin(model.BundlePin{Reference: agentRef, Digest: agentV1})
	})
	read := func(id string) *model.Sandbox {
		t.Helper()
		sb, err := st.GetSandbox(ctx, "project-1", id)
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}

	// No release resolved: the agent cannot move.
	handled, err := svc.repinBuiltBeforeForRebuild(ctx, read(builtBefore.ID))
	if !handled || !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("rebuild with the agent unresolved = %v, %v; want it refused", handled, err)
	}
	if _, err := svc.recordAutomaticRepair(ctx, read(builtBefore.ID), services.SandboxUse{}); !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("repair with the agent unresolved = %v; want it refused with the reason", err)
	}
	if got := read(builtBefore.ID); got.Generation != builtBefore.Generation {
		t.Fatalf("generation %d, want %d: nothing recorded", got.Generation, builtBefore.Generation)
	}

	svc.SetReleaseBundles(release(platformNew))
	if handled, err := svc.repinBuiltBeforeForRebuild(ctx, read(builtBefore.ID)); !handled || err != nil {
		t.Fatalf("rebuild = %v, %v; want it re-pinned", handled, err)
	}
	moved := read(builtBefore.ID)
	if moved.AgentBundleDigest != agentV1 || moved.Generation <= builtBefore.Generation || moved.BuiltBeforeSaveBackRemoval() {
		t.Fatalf("agent %q at generation %d, want the release's agent past %d", moved.AgentBundleDigest, moved.Generation, builtBefore.Generation)
	}
	if handled, err := svc.repinBuiltBeforeForRebuild(ctx, read(pinnedHere.ID)); handled || err != nil {
		t.Fatalf("a box this release pinned = %v, %v; want it rebuilt as it is", handled, err)
	}
}
