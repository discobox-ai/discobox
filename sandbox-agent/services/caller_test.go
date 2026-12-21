package services

import (
	"context"
	"maps"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// testCaller is who a test's operations are made by, where the test does not
// say otherwise.
var testCaller = execcaller.Caller{Kind: execcaller.KindUser, ID: "user_test"}

// A service the agent brings up is the agent's, named for the service, whether
// at boot or after a reprovision; one somebody starts, stops or restarts is
// theirs, while its exec stays the agent's that created it (ADR 26-12-21-903
// §4).
func TestServicesNameWhoStartedThem(t *testing.T) {
	requireGuestPaths(t)
	root := t.TempDir()
	trail := &execstest.Trail{}
	execManager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: root,
		RuntimeDir:  filepath.Join(shorttmp.Dir(t), "rt"),
		Env:         map[string]string{"PATH": "/usr/bin", "SHELL": "/bin/sh"},
		Units:       execstest.NewUnits(t),
		Audit:       trail,
	})
	if err != nil {
		t.Fatal(err)
	}
	manager, err := NewManager(ManagerConfig{Execs: execManager, Root: root, BuiltinDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	writeService(t, root, "api.sh", "#!/bin/sh\n#---\n# name: API\n#---\ntrue\n", 0o755)
	ctx := context.Background()
	named := func(what string, want map[string]string) {
		t.Helper()
		if got := trail.Callers(); !maps.Equal(got, want) {
			t.Errorf("%s: events named %v, want %v", what, got, want)
		}
	}
	if err := manager.EnsureStarted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	named("boot", map[string]string{"exec.created": "agent:service API", "exec.started": "agent:service API"})
	if _, err := manager.Restart(ctx, testCaller, "api"); err != nil {
		t.Fatal(err)
	}
	user := "user:user_test"
	named("restart", map[string]string{"exec.stop.requested": user, "exec.stopped": user, "exec.relaunched": user, "exec.started": user})
	service, err := manager.Stop(ctx, testCaller, "api")
	if err != nil {
		t.Fatal(err)
	}
	trail.Take()
	if exec, ok := execManager.Get(ctx, service.ExecID); !ok || exec.Caller != execcaller.Agent("service API") {
		t.Errorf("the service's exec is %+v's, want the agent's that created it", exec.Caller)
	}
	manager.setRefused("api", true)
	if err := manager.StartReprovisioned(ctx, nil); err != nil {
		t.Fatal(err)
	}
	named("reprovision", map[string]string{"exec.relaunched": "agent:service API", "exec.started": "agent:service API"})
}
