package sandboxruntime

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	workerclient "github.com/discobox-ai/discobox/pool-agent/api/gen"
	workerapimodel "github.com/discobox-ai/discobox/pool-agent/api/model"
)

// An egress, sentinel and secret push sent while the sandbox's machine thaws
// or freezes is answered without asking the driver, which may not answer
// then, and reaches the proxy at once.
func TestAPushIsAnsweredWhileTheMachineThawsOrFreezes(t *testing.T) {
	sleep := func(ctx context.Context, r *MachineSandboxRuntime) error {
		_, err := r.PowerDownSandbox(ctx, "sbx_30", PowerDownSleep)
		return err
	}
	use := func(ctx context.Context, r *MachineSandboxRuntime) error {
		return r.EnsureSandboxRunning(ctx, "sbx_30")
	}
	for _, tc := range []struct {
		name string
		// before brings the running sandbox to where during starts from.
		before, during func(context.Context, *MachineSandboxRuntime) error
		// hold makes the driver stop inside during until released.
		hold func(*agentDriver) (reached, held chan struct{})
		// answered is the status the push answers: the one last seen.
		answered Status
	}{
		{name: "a thaw", before: sleep, during: use, answered: StatusSuspended,
			hold: func(d *agentDriver) (chan struct{}, chan struct{}) {
				d.startReached, d.startHeld = make(chan struct{}, 1), make(chan struct{})
				return d.startReached, d.startHeld
			}},
		// The freeze is recorded before the driver is asked.
		{name: "a freeze", during: sleep, answered: StatusSuspended,
			hold: func(d *agentDriver) (chan struct{}, chan struct{}) {
				d.pauseReached, d.pauseHeld = make(chan struct{}, 1), make(chan struct{})
				return d.pauseReached, d.pauseHeld
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := freezeFixture(t, nil, "sbx_30")
			ctx := context.Background()
			r := f.runtime
			if tc.before != nil {
				if err := tc.before(ctx, r); err != nil {
					t.Fatal(err)
				}
			}
			reached, held := tc.hold(f.driver)
			done := make(chan error, 1)
			go func() { done <- tc.during(ctx, r) }()
			select {
			case <-reached:
			case <-time.After(30 * time.Second):
				t.Fatal("the power operation never reached the driver")
			}

			f.driver.stateHangs.Store(true)
			f.driver.instanceHangs.Store(true)
			pushCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			sb, err := r.UpdateSandbox(pushCtx, "sbx_30", &workerapimodel.PoolSandboxUpdateRequest{
				Egress:    workerclient.NewOptEgressPolicy(workerclient.EgressPolicy{DenyByDefault: workerclient.NewOptBool(true), Allow: workerclient.NewOptNilStringArray([]string{"example.com"})}),
				Sentinels: workerclient.NewOptNilStringArray([]string{"sk-sbx_30"}),
				SecretEnv: workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"API_HOST": "sk-sbx_30"}),
			})
			f.driver.stateHangs.Store(false)
			f.driver.instanceHangs.Store(false)
			close(held)
			if opErr := <-done; opErr != nil {
				t.Fatalf("%s: %v", tc.name, opErr)
			}
			if err != nil {
				t.Fatalf("push during %s: %v", tc.name, err)
			}
			if sb.Status != tc.answered {
				t.Fatalf("the push answered %s, want the state last seen, %s", sb.Status, tc.answered)
			}
			data, err := os.ReadFile(r.root.ProxySecretsFile(r.projectID, r.poolID))
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"sk-sbx_30", "example.com", "API_HOST"} {
				if !strings.Contains(string(data), want) {
					t.Fatalf("the proxy's file holds no %s:\n%s", want, data)
				}
			}
		})
	}
}

// A push looks for the pool's machine record rather than the machine, so a
// removal drops that record before it removes the proxy record: a push
// ordered after the removal writes nothing.
func TestAMachineRemovalDropsTheRecordBeforeTheProxyRecord(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_31")
	ctx := context.Background()
	r := f.runtime
	unlock, err := r.lockProxyRecord(ctx, "sbx_31")
	if err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() { removed <- r.DeleteSandbox(ctx, "sbx_31") }()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := r.recordedSandbox(ctx, "sbx_31"); errors.Is(err, ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Error("the removal waits for the proxy record with the machine record still there")
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !r.hostsSandbox("sbx_31") {
		t.Error("the removal finished without taking the proxy-record lock")
	}
	unlock()
	if err := <-removed; err != nil {
		t.Fatalf("delete: %v", err)
	}
}

// A boot whose caller has left holds no power lock while it waits for the
// agent. A push then leaves the delivery to the boot.
func TestAPushDuringABootDeliversNothingItself(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_32")
	ctx := context.Background()
	r := f.runtime
	agent := f.agents.get(t, "sbx_32")
	before := len(agent.revisions())
	boot := r.beginBoot("sbx_32")
	defer r.endBoot("sbx_32", boot, nil)
	if _, err := r.UpdateSandbox(ctx, "sbx_32", &workerapimodel.PoolSandboxUpdateRequest{
		SecretEnv: workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"API_HOST": "sk-sbx_32"}),
	}); err != nil {
		t.Fatal(err)
	}
	if got := len(agent.revisions()); got != before {
		t.Fatalf("runtime-config deliveries = %d, want %d: the boot delivers", got, before)
	}
}

// With nothing holding the power lock, a push reads the box before it
// delivers. A driver or agent that does not answer holds the push for
// pushDeliveryTimeout at most, and convergence delivers what was recorded.
func TestAPushToASilentBoxIsAnsweredWithinItsDeliveryBound(t *testing.T) {
	f, _ := freezeFixture(t, nil, "sbx_33")
	r := f.runtime
	bound := pushDeliveryTimeout
	pushDeliveryTimeout = 200 * time.Millisecond
	t.Cleanup(func() { pushDeliveryTimeout = bound })
	f.driver.instanceHangs.Store(true)
	defer f.driver.instanceHangs.Store(false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, err := r.UpdateSandbox(ctx, "sbx_33", &workerapimodel.PoolSandboxUpdateRequest{
		SecretEnv: workerclient.NewOptNilPoolSandboxUpdateRequestSecretEnv(workerclient.PoolSandboxUpdateRequestSecretEnv{"API_HOST": "sk-sbx_33"}),
	}); err != nil {
		t.Fatalf("push to a box whose driver does not answer: %v", err)
	}
	env, err := r.secretEnvOf("sbx_33", nil)
	if err != nil || env["API_HOST"] != "sk-sbx_33" {
		t.Fatalf("recorded secret environment = %v, %v", env, err)
	}
}
