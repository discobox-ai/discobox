package monitors

import (
	"context"
	"log/slog"
	"maps"
	"path/filepath"
	"testing"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/execs/execstest"
	"github.com/discobox-ai/x/shorttmp"
)

// A monitor's runner is the agent's, named for the monitor, from its first
// start to its removal (ADR 26-12-21-903 §4).
func TestMonitorRunnersAreTheAgents(t *testing.T) {
	r, _ := newTestReconciler(t)
	trail := &execstest.Trail{}
	manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
		WorkingRoot: r.Home,
		RuntimeDir:  filepath.Join(shorttmp.Dir(t), "rt"),
		Env:         map[string]string{"PATH": "/usr/bin", "SHELL": "/bin/sh"},
		Units:       execstest.NewUnits(t),
		Audit:       trail,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.Execs = manager
	ctx := context.Background()
	if err := r.start(ctx, Instance{ID: "inst_1", Name: "ci", Monitor: "github-repo"}, execs.Exec{}, false); err != nil {
		t.Fatal(err)
	}
	who := "agent:monitor ci"
	if got, want := trail.Callers(), map[string]string{"exec.created": who, "exec.started": who}; !maps.Equal(got, want) {
		t.Errorf("a start named %v, want %v", got, want)
	}
	running := manager.List(ctx)
	if len(running) != 1 {
		t.Fatalf("%d execs, want the runner", len(running))
	}
	r.remove(ctx, slog.Default(), running[0])
	if got := trail.Callers(); got["exec.deleted"] != who {
		t.Errorf("a removal named %v, want %s", got, who)
	}
}
