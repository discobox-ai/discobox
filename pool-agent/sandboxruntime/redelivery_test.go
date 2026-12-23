package sandboxruntime

import (
	"context"
	"crypto/ed25519"
	"testing"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// runningBox is a sandbox's box that is up and takes the pool's runtime
// config, its agent reached at dial: what a push's delivery, and convergence,
// deliver to.
type runningBox struct {
	boxes
	dial *Dialer
}

func (b *runningBox) GetSandbox(_ context.Context, sandboxID string) (*Sandbox, error) {
	return &Sandbox{ID: "ctr-1", SandboxID: sandboxID, Status: StatusRunning}, nil
}

func (b *runningBox) recordedSandbox(ctx context.Context, sandboxID string) (*Sandbox, error) {
	return b.GetSandbox(ctx, sandboxID)
}

func (b *runningBox) takesRuntimeConfig(context.Context, string) (bool, error) { return true, nil }

func (b *runningBox) SandboxDialer(context.Context, string, int) (*Dialer, error) {
	return b.dial, nil
}

// runningSandbox is sbx_1 up on a pool, its agent the returned intake.
func runningSandbox(t *testing.T) (*DockerSandboxRuntime, *fakeIntake) {
	t.Helper()
	r := runtimeConfigTestRuntime(t)
	public, _ := r.identityKey.Public().(ed25519.PublicKey)
	intake := &fakeIntake{t: t, key: public}
	r.boxes = &runningBox{boxes: r, dial: intakeDialer(t, intake)}
	return r, intake
}

// A push with nothing holding the power lock delivers at once, and the
// document it delivers is decided from what the push recorded: its secret
// environment and the raw secrets it registered with the proxy (ADR
// 26-12-10-861 §§3–4).
func TestAPushWithThePowerLockFreeDeliversWhatItRecorded(t *testing.T) {
	r, intake := runningSandbox(t)
	r.rawSecretsTaken.Store("sbx_1", true)

	if _, err := r.UpdateSandbox(t.Context(), "sbx_1", &workerapimodel.PoolSandboxUpdateRequest{
		Sentinels:  workerclient.NewOptNilStringArray([]string{"sk-new"}),
		RawSecrets: workerclient.NewOptNilPoolSandboxUpdateRequestRawSecrets(workerclient.PoolSandboxUpdateRequestRawSecrets{"sk-raw": {EnvName: "RAW_TOKEN", Delivery: workerclient.RawSentinelDeliveryEnv}}),
		SecretEnv:  workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"GH_TOKEN": "sk-new"}),
	}); err != nil {
		t.Fatal(err)
	}
	intake.mu.Lock()
	defer intake.mu.Unlock()
	if intake.held.SecretEnv["GH_TOKEN"] != "sk-new" || intake.held.RawSecrets["RAW_TOKEN"] != "env" {
		t.Fatalf("the sandbox holds rev %d with secrets %v and raw %v; want the pushed ones", intake.held.Revision, intake.held.SecretEnv, intake.held.RawSecrets)
	}
}

// A push that met a held power lock left the delivery to whoever decides next.
// Once the lock is free, the status poll's convergence, told the revision the
// sandbox still applies, delivers a document carrying the pushed environment.
func TestConvergenceDeliversAPushWhoseDeliveryMetAHeldPowerLock(t *testing.T) {
	r, intake := runningSandbox(t)
	if err := r.deliverRuntimeConfig(t.Context(), "sbx_1", nil); err != nil {
		t.Fatal(err)
	}
	intake.mu.Lock()
	applied, puts := intake.held.Revision, intake.puts
	intake.mu.Unlock()

	release := holdPower(t, r, "sbx_1")
	if _, err := r.UpdateSandbox(t.Context(), "sbx_1", &workerapimodel.PoolSandboxUpdateRequest{
		SecretEnv: workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"GH_TOKEN": "sk-new"}),
	}); err != nil {
		t.Fatal(err)
	}
	intake.mu.Lock()
	if intake.puts != puts {
		t.Fatalf("the push delivered (%d deliveries, was %d) while the power lock was held", intake.puts, puts)
	}
	intake.mu.Unlock()
	release()

	if err := r.ConvergeRuntimeConfig(t.Context(), "sbx_1", applied, Advertised{}); err != nil {
		t.Fatal(err)
	}
	intake.mu.Lock()
	defer intake.mu.Unlock()
	if intake.held.Revision <= applied || intake.held.SecretEnv["GH_TOKEN"] != "sk-new" {
		t.Fatalf("after convergence the sandbox holds rev %d with %v; want past %d with the pushed environment", intake.held.Revision, intake.held.SecretEnv, applied)
	}
}
