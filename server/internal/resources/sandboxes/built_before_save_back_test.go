package sandboxes

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	api "github.com/discobox-ai/discobox/api/gen"

	"github.com/discobox-ai/discobox/pkg/harnesscred"
	"github.com/discobox-ai/discobox/server/internal/metrictest"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/services"
	"github.com/discobox-ai/discobox/server/internal/store"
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

	var report model.SandboxAgentReport
	warning := func(sb *model.Sandbox) string {
		t.Helper()
		basis, err := svc.UpgradeBasis(ctx, "project-1")
		if err != nil {
			t.Fatal(err)
		}
		return services.SandboxSignInWarning(sb, report, basis)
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

	report.Status = model.RawJSON(`{"signIns":true}`)
	if got := warning(box); got != "" {
		t.Fatalf("warning of an agent that honors sign-ins = %q", got)
	}
	report.Status = nil
	noFiles := *box
	noFiles.HarnessConfig = &model.HarnessConfig{ID: config.ID, Name: config.Name, Credentials: &harnesscred.Declaration{}}
	pinnedHere := *box
	pinnedHere.SetAgentPin(model.BundlePin{Reference: agentRef, Digest: agentV1})
	stopped := *box
	stopped.RuntimeState = model.SandboxRuntimeStateStopped
	for name, sb := range map[string]*model.Sandbox{
		"no credential files":       &noFiles,
		"a box this release pinned": &pinnedHere,
		"a box that is not running": &stopped,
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

// A repair or an upgrade a person asks for of a box built before save-back
// was removed is refused with the reason while the release's agent cannot be
// resolved, and nothing is recorded: the harness pin moving alone would
// rebuild it on its older agent. Once the agent resolves, the upgrade moves
// it. A box this release pinned is upgraded as before.
func TestAnAskedRepairOrUpgradeOfABoxBuiltBeforeSaveBackRemovalWaitsForTheAgent(t *testing.T) {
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

	// No release resolved: the agent cannot move.
	if _, err := svc.RepairSandbox(ctx, "project-1", builtBefore.ID); !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("repair with the agent unresolved = %v; want it refused with the reason", err)
	}
	if _, err := svc.UpgradeSandbox(ctx, "project-1", builtBefore.ID, services.UpgradeSandboxBody{}); !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("upgrade with the agent unresolved = %v; want it refused with the reason", err)
	}
	got, err := st.GetSandbox(ctx, "project-1", builtBefore.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Generation != builtBefore.Generation || got.RepairGeneration != builtBefore.RepairGeneration || got.HarnessPin().Digest != codexBundleV1 {
		t.Fatalf("generation %d, repair %d, harness %q; want the box as it was", got.Generation, got.RepairGeneration, got.HarnessPin().Digest)
	}
	if _, err := svc.UpgradeSandbox(ctx, "project-1", pinnedHere.ID, services.UpgradeSandboxBody{}); err != nil {
		t.Fatalf("upgrade of a box this release pinned = %v", err)
	}

	svc.SetReleaseBundles(release(platformNew))
	if _, err := svc.UpgradeSandbox(ctx, "project-1", builtBefore.ID, services.UpgradeSandboxBody{}); err != nil {
		t.Fatalf("upgrade with the agent resolved = %v", err)
	}
	moved, err := st.GetSandbox(ctx, "project-1", builtBefore.ID)
	if err != nil {
		t.Fatal(err)
	}
	if moved.AgentBundleDigest != agentV1 || moved.HarnessPin().Digest != codexBundleV2 || moved.BuiltBeforeSaveBackRemoval() {
		t.Fatalf("agent %q harness %q; want the release's agent and the config's harness", moved.AgentBundleDigest, moved.HarnessPin().Digest)
	}
}

// No build of a box built before save-back was removed runs on its older
// agent, whichever way it reaches ensure (ADR 26-12-18-506 §6): ensure
// re-pins it onto the release's agent and builds that, or is refused while
// the agent cannot be resolved. The stop of a box, as one whose running
// container vanished, reaches it in any project, and new intent, such as a
// harness change or an unarchive, reaches it too. A settled failure is left
// for a use to repair, and a box this release pinned is built as it is.
func TestEnsureNeverBuildsABoxBuiltBeforeSaveBackRemovalOnItsOlderAgent(t *testing.T) {
	for _, tc := range []struct {
		name                string
		manual, resolved    bool
		builtBefore         bool
		intent, failed      bool
		running, sameAgent  bool
		suspended, repair   bool
		automaticRepair     bool
		landedRepair        bool
		wantErr             error
		wantAgent           string
		wantCreates         int
		wantGenerationMoved bool
	}{
		{"its stop, manual, the agent resolved", true, true, true, false, false, false, false, false, false, false, false, nil, agentV1, 0, true},
		{"its stop, automatic, the agent resolved", false, true, true, false, false, false, false, false, false, false, false, nil, agentV1, 0, true},
		{"its stop, the agent unresolved", false, false, true, false, false, false, false, false, false, false, false, errAgentUnresolved, agentOld, 0, false},
		{"new intent, the agent unresolved", true, false, true, true, false, false, false, false, false, false, false, errAgentUnresolved, agentOld, 0, false},
		{"new intent, the agent resolved", true, true, true, true, false, false, false, false, false, false, false, nil, agentV1, 0, true},
		{"a settled failure", true, true, true, false, true, false, false, false, false, false, false, nil, agentOld, 0, false},
		{"a converged running box, as a forced reconcile reaches it", true, true, true, false, false, true, false, false, false, false, false, nil, agentOld, 0, false},
		{"new intent on a box already on the release's agent", true, true, true, true, false, false, true, false, false, false, false, nil, agentV1, 0, true},
		{"a box this release pinned", true, true, false, false, false, false, false, false, false, false, false, nil, agentV1, 1, false},
		{"a converged suspended box", true, true, true, false, false, false, false, true, false, false, false, nil, agentOld, 0, false},
		{"a repair of a box already on the release's agent", true, true, true, true, false, false, true, false, true, false, false, nil, agentV1, 0, true},
		{"an automatic repair of a box already on the release's agent", true, true, true, true, false, false, true, false, false, true, false, nil, agentV1, 0, true},
		{"the stop of a box whose repairs landed long ago", true, true, true, false, false, false, false, false, false, false, true, nil, agentV1, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			svc, st := newUpgradeEngineFixture(t)
			if tc.manual {
				manualProject(t, svc)
			}
			if tc.resolved {
				svc.SetReleaseBundles(release(platformNew))
			}
			config := bundledConfig(t, st, codexBundle, codexBundleV2)
			sb := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
				sb.PinRefresh = model.SandboxPinsUpgradeDue
				if tc.builtBefore {
					sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
					if tc.sameAgent {
						// Pinned before the column, on the digest the
						// release names now, under an older reference.
						sb.AgentBundle, sb.AgentBundleDigest = "example.com/older/discobox-agent:v0", agentV1
						sb.BundleDigest = codexBundleV2
						sb.PlatformBundle, sb.PlatformBundleDigest = platformRef, platformNew
					}
				} else {
					sb.SetAgentPin(model.BundlePin{Reference: agentRef, Digest: agentV1})
				}
				if tc.intent {
					sb.PinRefresh = ""
					sb.Generation = sb.ObservedGeneration + 1
				}
				if tc.running {
					sb.PinRefresh = ""
					sb.RuntimeState = model.SandboxRuntimeStateRunning
				}
				if tc.suspended {
					sb.PinRefresh = ""
					sb.RuntimeState = model.SandboxRuntimeStateSuspended
				}
				if tc.repair {
					sb.RepairGeneration = sb.Generation
				}
				if tc.landedRepair {
					// Repaired, by hand and automatically, at the
					// generation it has since converged on.
					landed := time.Now()
					sb.RepairGeneration = sb.Generation
					sb.AutomaticRepair = &model.AutomaticRepair{Generation: sb.Generation, Trigger: "start", LandedAt: &landed}
				}
				if tc.automaticRepair {
					sb.AutomaticRepair = &model.AutomaticRepair{Generation: sb.Generation, Trigger: "start"}
				}
				if tc.failed {
					sb.PinRefresh = ""
					sb.State = model.SandboxStateFailed
					message := "it failed"
					sb.ErrorMessage = &message
				}
			})
			provider := &retryRecordingProvider{}
			job := &sandboxReconcileJob{SandboxReconciler: svc.NewSandboxReconciler(), service: svc}
			job.provider = provider
			_, err := job.Reconcile(ctx, SandboxDirtyID(sb.ProjectID, sb.ID))
			if (tc.wantErr == nil && err != nil) || (tc.wantErr != nil && !errors.Is(err, tc.wantErr)) {
				t.Fatalf("reconcile = %v, want %v", err, tc.wantErr)
			}
			got, err := st.GetSandbox(ctx, sb.ProjectID, sb.ID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.sameAgent && (got.BuiltBeforeSaveBackRemoval() || got.AgentBundle != agentRef) {
				t.Fatalf("agent %s@%s, built before %v; want the release's reference recorded", got.AgentBundle, got.AgentBundleDigest, got.BuiltBeforeSaveBackRemoval())
			}
			if tc.automaticRepair && (got.AutomaticRepair == nil || got.AutomaticRepair.Generation != got.Generation) {
				t.Fatalf("automatic repair %+v at generation %d; want it carried to the re-pin", got.AutomaticRepair, got.Generation)
			}
			if tc.landedRepair && (got.RepairGeneration != sb.Generation || got.AutomaticRepair == nil || got.AutomaticRepair.Generation != sb.Generation) {
				t.Fatalf("repair generation %d, automatic repair %+v; want the landed repairs left at %d", got.RepairGeneration, got.AutomaticRepair, sb.Generation)
			}
			if tc.repair && got.RepairGeneration != got.Generation {
				t.Fatalf("repair generation %d at generation %d; want the repair carried to the re-pin", got.RepairGeneration, got.Generation)
			}
			if got.AgentBundleDigest != tc.wantAgent || provider.creates != tc.wantCreates || (got.Generation != sb.Generation) != tc.wantGenerationMoved {
				t.Fatalf("agent %q, creates %d, generation %d from %d; want agent %q, creates %d, generation moved %v",
					got.AgentBundleDigest, provider.creates, got.Generation, sb.Generation, tc.wantAgent, tc.wantCreates, tc.wantGenerationMoved)
			}
		})
	}
}

// A harness change of a box built before save-back was removed is refused
// when it is asked for, while the release's agent cannot be resolved: its
// build would be refused, so nothing is recorded and the person is told why.
// Once the agent resolves, the change is proposed.
func TestAHarnessChangeOfABoxBuiltBeforeSaveBackRemovalWaitsForTheAgent(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	current := bundledConfig(t, st, codexBundle, codexBundleV1)
	target := &model.HarnessConfig{ProjectID: "project-1", Slug: "other", Name: "Other", Bundle: codexBundle, BundleDigest: codexBundleV2}
	if err := st.CreateHarnessConfig(ctx, target); err != nil {
		t.Fatal(err)
	}
	sb := eligibleSandbox(t, st, current.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	})
	change := api.SandboxUpdateConfig{Harness: api.NewOptString(target.Slug)}

	if _, err := svc.prepareHarnessChange(ctx, sb, change); !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("harness change with the agent unresolved = %v; want it refused with the reason", err)
	}
	svc.SetReleaseBundles(release(platformNew))
	if proposal, err := svc.prepareHarnessChange(ctx, sb, change); err != nil || proposal == nil {
		t.Fatalf("harness change with the agent resolved = %v, %v; want it proposed", proposal, err)
	}
}

// setRuntimeState records what the pool last reported for the box. Only state
// reports write the runtime state, so the test writes it with SQL.
func setRuntimeState(t *testing.T, st *store.Store, sb *model.Sandbox, state string) {
	t.Helper()
	if err := st.Transaction(context.Background(), func(_ *store.Store, db *gorm.DB) error {
		return db.Exec("UPDATE sandboxes SET runtime_state = ? WHERE id = ?", state, sb.ID).Error
	}); err != nil {
		t.Fatal(err)
	}
}

// A box built before save-back was removed stops while the server can't
// resolve the release's agent, so ensure refuses its build and the engine
// retries it. A start runs the box again before the retry. The retry must
// leave the running box alone: a re-pin onto the current release can
// restart or rebuild a running box on either pool type, which stops the
// person's session.
// The box's next stop then re-pins it.
func TestTheRetryOfARefusedBuildLeavesABoxBuiltBeforeSaveBackRemovalRunning(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	manualProject(t, svc)
	config := bundledConfig(t, st, codexBundle, codexBundleV2)
	sb := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	})
	provider := &retryRecordingProvider{}
	job := &sandboxReconcileJob{SandboxReconciler: svc.NewSandboxReconciler(), service: svc}
	job.provider = provider
	reconcileBox := func() error {
		_, err := job.Reconcile(ctx, SandboxDirtyID(sb.ProjectID, sb.ID))
		return err
	}

	setRuntimeState(t, st, sb, model.SandboxRuntimeStateStopped)
	if err := reconcileBox(); !errors.Is(err, errAgentUnresolved) {
		t.Fatalf("the stop's reconcile = %v, want the build refused while the agent is unresolved", err)
	}

	setRuntimeState(t, st, sb, model.SandboxRuntimeStateRunning)
	svc.SetReleaseBundles(release(platformNew))
	if err := reconcileBox(); err != nil {
		t.Fatalf("the retry = %v, want it to leave the running box alone", err)
	}
	got, err := st.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if provider.creates != 0 || got.AgentBundleDigest != agentOld || got.Generation != sb.Generation {
		t.Fatalf("creates %d, agent %q, generation %d from %d; want the running box left as it is",
			provider.creates, got.AgentBundleDigest, got.Generation, sb.Generation)
	}

	setRuntimeState(t, st, sb, model.SandboxRuntimeStateStopped)
	if err := reconcileBox(); err != nil {
		t.Fatalf("the next stop's reconcile = %v", err)
	}
	got, err = st.GetSandbox(ctx, sb.ProjectID, sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AgentBundleDigest != agentV1 || got.Generation == sb.Generation {
		t.Fatalf("agent %q, generation %d from %d; want the stopped box re-pinned onto the release's agent",
			got.AgentBundleDigest, got.Generation, sb.Generation)
	}
}

// A converged box built before save-back was removed that is parked for its
// client's source push is live, so ensure builds nothing for it. Before the
// push's deadline, the box keeps the timer that ends the wait. After the
// deadline, the box fails with the timeout, as the create path would fail it,
// and is not requeued at a deadline already past.
func TestABoxBuiltBeforeSaveBackRemovalAwaitingItsSourceGivesUpAtItsDeadline(t *testing.T) {
	for _, tc := range []struct {
		name     string
		parkedAt time.Duration
		wantFail bool
	}{
		{"before the deadline", -time.Minute, false},
		{"after the deadline", -sourcePushTimeout - time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			// Installed before the reconciler is built, which takes its
			// histogram from the meter provider then.
			metrics := metrictest.Install(t)
			svc, st := newUpgradeEngineFixture(t)
			svc.SetReleaseBundles(release(platformNew))
			config := bundledConfig(t, st, codexBundle, codexBundleV2)
			sb := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
				sb.PinRefresh = ""
				sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
				sb.State = model.SandboxStateAwaitingSource
				sb.StateChangedAt = time.Now().UTC().Add(tc.parkedAt)
				sb.Source = &model.GitSource{Kind: "git", Delivery: model.GitSourceDeliveryPush}
			})
			stored, err := st.GetSandbox(ctx, sb.ProjectID, sb.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !stored.Converged() || !awaitingSourcePush(stored) || stored.StateChangedAt.IsZero() {
				t.Fatalf("fixture: converged %v, awaiting its push %v, state changed at %v", stored.Converged(), awaitingSourcePush(stored), stored.StateChangedAt)
			}
			provider := &retryRecordingProvider{}
			job := &sandboxReconcileJob{SandboxReconciler: svc.NewSandboxReconciler(), service: svc}
			job.provider = provider
			result, err := job.Reconcile(ctx, SandboxDirtyID(sb.ProjectID, sb.ID))
			got, getErr := st.GetSandbox(ctx, sb.ProjectID, sb.ID)
			if getErr != nil {
				t.Fatal(getErr)
			}
			if provider.creates != 0 || got.AgentBundleDigest != agentOld {
				t.Fatalf("creates %d, agent %q; want no build on the older agent", provider.creates, got.AgentBundleDigest)
			}
			if !tc.wantFail {
				if want := armSourceAwaitTimeout(stored); err != nil || result != want || got.State != model.SandboxStateAwaitingSource {
					t.Fatalf("reconcile = %+v, %v, state %q; want %+v and the box still awaiting its source", result, err, got.State, want)
				}
				return
			}
			// The job settles the failure, so it reports none to the engine.
			message := ""
			if got.ErrorMessage != nil {
				message = *got.ErrorMessage
			}
			if err != nil || got.State != model.SandboxStateFailed || !strings.Contains(message, "waiting for the client to push the source") || !got.Converged() {
				t.Fatalf("reconcile error %v, state %q, error message %q, converged %v; want the box failed with the push timeout",
					err, got.State, message, got.Converged())
			}
			if !got.ProvisioningEnded {
				t.Fatal("provisioning not ended; want the timeout settled as a failed create settles")
			}
			// The box was still at its first create, so its provisioning is
			// measured, as a failed first create is.
			if got, want := metrics.Collect(t, "discobox.sandbox.provision.duration"), map[string]float64{"outcome=failed": 1}; !maps.Equal(got, want) {
				t.Fatalf("recorded %v, want %v", got, want)
			}
		})
	}
}

// The sign-in warning's advice holds: a restart of a running box built before
// save-back was removed is the pool's, in place, and keeps the box's older
// agent, while the start after a stop rebuilds it on the current release
// (TestAStartRepinsABoxBuiltBeforeSaveBackRemovalInAManualProject).
func TestARestartKeepsTheAgentOfABoxBuiltBeforeSaveBackRemoval(t *testing.T) {
	ctx := context.Background()
	svc, st := newUpgradeEngineFixture(t)
	manualProject(t, svc)
	config := bundledConfig(t, st, codexBundle, codexBundleV1)
	sb := eligibleSandbox(t, st, config.ID, codexBundle, codexBundleV1, func(sb *model.Sandbox) {
		sb.RuntimeState = model.SandboxRuntimeStateRunning
		sb.AgentBundle, sb.AgentBundleDigest = agentRef, agentOld
	})
	if _, err := svc.RestartSandbox(ctx, "project-1", sb.ID, services.RestartSandboxBody{}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSandbox(ctx, "project-1", sb.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.AgentBundleDigest != agentOld || got.Generation != sb.Generation || !got.BuiltBeforeSaveBackRemoval() {
		t.Fatalf("after a restart: agent %q at generation %d, want the older agent kept at %d", got.AgentBundleDigest, got.Generation, sb.Generation)
	}
	got.HarnessConfig = config
	config.Credentials = &harnesscred.Declaration{CredentialFiles: []string{".codex/auth.json"}}
	if err := st.CreateSecret(ctx, &model.Secret{ID: "signin", ProjectID: "project-1", Name: "signin", Type: model.SecretTypeToken,
		SignInHarnessConfigID: config.ID, SignInProvider: "openai", EncryptedValue: []byte(`{"token":"t"}`)}); err != nil {
		t.Fatal(err)
	}
	basis, err := svc.UpgradeBasis(ctx, "project-1")
	if err != nil {
		t.Fatal(err)
	}
	if warning := services.SandboxSignInWarning(got, model.SandboxAgentReport{}, basis); !strings.Contains(warning, "stop the discobox and start it again") {
		t.Fatalf("warning = %q, want the stop and start it needs", warning)
	}
}
