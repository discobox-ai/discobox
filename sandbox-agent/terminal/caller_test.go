package terminal

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// testCaller is who a test's operations are made by, where the test does not
// say otherwise.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}

const (
	byUser  = "user:user_test"
	byAgent = "agent:primary terminal"
)

func newTrailService(t *testing.T, installer Installer) (*Service, *execstest.Trail) {
	t.Helper()
	dir := shorttmp.Dir(t)
	units := execstest.NewUnits(t)
	trail := &execstest.Trail{}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: dir,
		RuntimeDir:  filepath.Join(dir, "rt"),
		Env:         map[string]string{"PATH": "/usr/bin"},
		Units:       units,
		Audit:       trail,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := NewService(ServiceConfig{
		Execs:        execManager,
		WorkingRoot:  dir,
		RuntimeDir:   filepath.Join(dir, "rt"),
		Harness:      config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}},
		Units:        units,
		Installer:    installer,
		PrimaryState: &countingPrimaryState{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return svc, trail
}

func namesAll(t *testing.T, what string, trail *execstest.Trail, want map[string]string) {
	t.Helper()
	if got := trail.Callers(); !maps.Equal(got, want) {
		t.Errorf("%s: events named %v, want %v", what, got, want)
	}
}

// The box's own launch of its primary terminal is the agent's even when a
// person's attach gets there first; once that launch has ended, what an attach
// brings back is the person's, and the terminal stays the agent's that created
// it (ADR 26-12-21-903 §4).
func TestThePrimaryIsTheAgentsUntilItsOwnLaunchHasEnded(t *testing.T) {
	ctx := context.Background()
	svc, trail := newTrailService(t, &noopInstaller{})
	primary, err := svc.ResolvePrimary(ctx, testCaller)
	if err != nil {
		t.Fatal(err)
	}
	namesAll(t, "an attach ahead of the agent's launch", trail, map[string]string{"exec.created": byAgent, "exec.started": byAgent})
	// It ends before the agent gets to it: still the box coming up.
	markExited(t, svc, primary.ID)
	if _, err := svc.Revive(ctx, testCaller, primary.ID); err != nil {
		t.Fatal(err)
	}
	namesAll(t, "a revive ahead of the agent's launch", trail, map[string]string{"exec.relaunched": byAgent, "exec.started": byAgent})
	// The agent's launch finds it running, which ends it.
	if err := svc.EnsurePrimary(ctx, nil); err != nil {
		t.Fatal(err)
	}
	namesAll(t, "the agent's launch of a running primary", trail, map[string]string{})
	markExited(t, svc, primary.ID)
	revived, err := svc.ResolvePrimary(ctx, testCaller)
	if err != nil {
		t.Fatal(err)
	}
	namesAll(t, "an attach that resumes the terminal", trail, map[string]string{"exec.relaunched": byUser, "exec.started": byUser})
	if revived.ID != primary.ID || revived.Caller != primaryLaunch {
		t.Errorf("resumed %s as %+v's, want %s, still the agent's", revived.ID, revived.Caller, primary.ID)
	}
}

// A launch of the agent's that failed has ended too: the next try is whoever's
// attach makes it. A terminal that is not the primary is its caller's from the
// start, and so is removing one that could not be installed.
func TestAFailedPrimaryLaunchEndsTheAgentsTurn(t *testing.T) {
	ctx := context.Background()
	installer := newBlockingInstaller()
	installer.letGo()
	installer.failWith(errors.New("no space left"))
	svc, trail := newTrailService(t, installer)
	if _, err := svc.Create(ctx, testCaller, CreateRequest{}); err == nil {
		t.Fatal("the install did not fail")
	}
	namesAll(t, "another terminal", trail, map[string]string{"exec.created": byUser, "exec.stop.requested": byUser, "exec.deleted": byUser})
	if err := svc.EnsurePrimary(ctx, nil); err == nil {
		t.Fatal("the install did not fail")
	}
	namesAll(t, "the agent's launch", trail, map[string]string{"exec.created": byAgent, "exec.stop.requested": byAgent, "exec.deleted": byAgent})
	installer.failWith(nil)
	if _, err := svc.ResolvePrimary(ctx, testCaller); err != nil {
		t.Fatal(err)
	}
	namesAll(t, "an attach after it failed", trail, map[string]string{"exec.created": byUser, "exec.started": byUser})
}
