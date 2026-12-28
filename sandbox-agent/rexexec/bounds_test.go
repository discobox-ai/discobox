//go:build linux

package rexexec

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
)

// deadUnit is a rex unit whose server never answers: instance is what systemd
// says is running.
type deadUnit struct {
	instance string

	mu                      sync.Mutex
	kills, stops, discarded int
}

func (u *deadUnit) Start(context.Context) error { return nil }

func (u *deadUnit) Stop(context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.stops++
	return nil
}

func (u *deadUnit) Kill(context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.kills++
	return nil
}

func (u *deadUnit) State(context.Context) (UnitState, error) {
	return UnitState{Instance: u.instance}, nil
}

func (u *deadUnit) Discard(context.Context) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.discarded++
	return nil
}

func (u *deadUnit) counts() (kills, discarded int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.kills, u.discarded
}

type releasedRuns struct{ Runs }

func (releasedRuns) Released(context.Context) {}

// No hold outlasts its bound (ADR 26-12-12-338 §3): a rex that never starts is
// given up, and one an agent restarted over, hung, is killed and then given
// up.
func TestAHoldOnARexThatNeverAnswersEnds(t *testing.T) {
	for _, tc := range []struct {
		name, instance, kept string
		kills                int
		bound                time.Duration
	}{
		{name: "rex never starts", bound: listWait},
		{name: "the kept rex hangs", instance: "kept", kept: "kept", kills: 1, bound: 2 * listWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.kept != "" {
				if err := os.WriteFile(filepath.Join(dir, "instance"), []byte(`{"Instance":"`+tc.kept+`"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			synctest.Test(t, func(t *testing.T) {
				unit := &deadUnit{instance: tc.instance}
				r := New(Config{
					Socket: filepath.Join(dir, "none.sock"), InstancePath: filepath.Join(dir, "instance"),
					Unit: unit, Runs: releasedRuns{},
					Feature: func() (provisionspec.State, bool) { return provisionspec.StateReady, true },
				})
				started := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.keepUnit(t.Context())
				}()
				<-done
				if err := r.AwaitRelease(t.Context()); err != nil {
					t.Fatal(err)
				}
				if waited := time.Since(started); waited < tc.bound || waited > tc.bound+10*time.Second {
					t.Errorf("held for %s, want about %s", waited, tc.bound)
				}
				if kills, discarded := unit.counts(); kills != tc.kills || discarded != 1 {
					t.Errorf("killed %d and discarded %d times, want %d and 1", kills, discarded, tc.kills)
				}
			})
		})
	}
}

// A rex feature that never finishes provisioning holds nothing: its terminals
// run on the shim.
func TestAStalledFeatureHoldsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(Config{
			Unit:    &deadUnit{},
			Feature: func() (provisionspec.State, bool) { return provisionspec.StatePending, true },
			AwaitFeature: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
		})
		started := time.Now()
		if r.Accepts(t.Context(), 1000, 1000, nil) {
			t.Error("a terminal went to a rex that is not provisioned")
		}
		if err := r.AwaitRelease(t.Context()); err != nil {
			t.Fatal(err)
		}
		if waited := time.Since(started); waited > featureWait {
			t.Errorf("waited %s, want no longer than the feature wait", waited)
		}
	})
}

// Who rex runs as is read from its process.
func TestProcessUserIsReadFromProc(t *testing.T) {
	uid, gid, groups, err := processUser(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	mine, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	if int(uid) != os.Getuid() || int(gid) != os.Getgid() || len(groups) != len(mine) {
		t.Errorf("processUser = %d %d %v, want %d %d %v", uid, gid, groups, os.Getuid(), os.Getgid(), mine)
	}
}

// A hold has one bound from its first new instance, which a listing does not
// reset: a rex that lists and crashes on every restore cannot extend it.
func TestAHoldIsBoundedFromItsFirstInstance(t *testing.T) {
	began := time.Now()
	if holdOver(began, began.Add(holdCap-time.Second)) {
		t.Error("a hold inside its bound is over")
	}
	if !holdOver(began, began.Add(holdCap)) {
		t.Error("a hold past its bound is not over")
	}
	if holdOver(time.Time{}, began) {
		t.Error("a hold that has not begun is over")
	}
	if holdCap < listWait+windowWait {
		t.Errorf("the bound %s leaves a restore that listed no time for its window", holdCap)
	}
}
