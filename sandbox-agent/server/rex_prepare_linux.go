package server

import (
	"context"
	"fmt"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// prepareRex waits for the box to be ready for a terminal and writes what its
// rex unit runs as (ADR 26-12-12-338 §1).
func prepareRex(ctx context.Context, store *agentstore.Store, systemd *execs.SystemdRunner, manager *execs.Manager, terminals *terminal.Service) (rexexec.Plan, error) {
	declared, harnessID, err := terminals.PrepareRestore(ctx)
	if err != nil {
		return rexexec.Plan{}, err
	}
	run, err := manager.ResolveUser(execs.CreateRequest{})
	if err != nil {
		return rexexec.Plan{}, err
	}
	plan, err := rexPlan(run)
	if err != nil {
		return rexexec.Plan{}, err
	}
	// A harness switch drops what the old harness left (ADR 26-12-12-338 §5).
	previous, err := store.RexHarness(ctx)
	if err != nil {
		return rexexec.Plan{}, err
	}
	if previous != "" && previous != harnessID {
		if err := systemd.RexUnit(rexexec.Unit).Discard(ctx); err != nil {
			return rexexec.Plan{}, fmt.Errorf("discard the earlier harness's rex state: %w", err)
		}
	}
	if err := store.SetRexHarness(ctx, harnessID); err != nil {
		return rexexec.Plan{}, err
	}
	err = systemd.PrepareRexUnit(ctx, execs.RexSettings{
		UID: plan.UID, GID: plan.GID, Restore: plan.Restore, Rules: declared.RexRules(),
	})
	return plan, err
}

// rexPlan is what rex runs as for the box's run user, and whether their shell
// can be restored into. Its groups are read from rex once it runs.
func rexPlan(run *execs.User) (rexexec.Plan, error) {
	uid, gid, err := execs.RunIDs(run)
	if err != nil {
		return rexexec.Plan{}, err
	}
	shell, err := execs.ResolveShell(run, nil)
	if err != nil {
		return rexexec.Plan{}, err
	}
	// rex resumes nothing as root.
	return rexexec.Plan{UID: uid, GID: gid, Restore: uid != 0 && execs.RestorableShell(shell)}, nil
}
