package server

import (
	"context"
	"log/slog"
	"os"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	agentstore "github.com/discobox-ai/discobox/sandbox-agent/store"
	"github.com/discobox-ai/discobox/sandbox-agent/terminal"
)

// newRexRuntime is the agent's side of the box's rex-server (ADR
// 26-12-08-817, ADR 26-12-12-338): nil where there is none to have, on a box
// that is not Linux or that has no provisioning to say whether rex is one of
// its features. manager and terminals are made after the runtime they place
// runs on: the manager adopts each launcher into its run's unit, keeps the
// run and knows its records, and the terminal layer says when the box is
// ready to restore into.
func newRexRuntime(cfg Config, store *agentstore.Store, manager func() *execs.Manager, terminals func() *terminal.Service) *rexexec.Runtime {
	if cfg.Provision == nil {
		return nil
	}
	// The path a block's command names is rex's record of it: the stable
	// one, never a layer a later pin sweeps.
	launcher, err := stableAgentPath()
	if err != nil {
		slog.Default().Warn("rex runs disabled: the agent's own path did not resolve", "error", err)
		return nil
	}
	tracker := cfg.Provision
	label := cfg.Identity.SandboxID
	if label == "" {
		label = "discobox"
	}
	config := rexexec.Config{
		Launcher: launcher,
		Label:    label,
		Feature: func() (provisionspec.State, bool) {
			feature, ok := tracker.Feature(rexexec.FeatureName)
			return feature.State, ok
		},
		AwaitFeature: func(ctx context.Context) error {
			return tracker.AwaitFeatures(ctx, []string{rexexec.FeatureName})
		},
		Reprovisioned: tracker.Reprovisioned,
		Adopt: func(ctx context.Context, unit string, pid int) error {
			return manager().AdoptRun(ctx, unit, pid)
		},
		Keep: func(ctx context.Context, spec rexexec.KeeperSpec) error {
			return manager().KeepRun(ctx, spec)
		},
		Record: func(caller execcaller.Caller) rexexec.ClientRecorder {
			return manager().RexClient(caller)
		},
	}
	// A box running across an upgrade keeps the root rex it has until it
	// starts again, and the agent starts none beside it (ADR 26-12-12-338 §7).
	// The unit an earlier release enabled can also come up as a box starts,
	// before it is disabled: a box that has run nothing yet is starting, and
	// the run user's unit stops that rex.
	// systemd keeps a link there for each unit that runs, so asking opens no
	// bus connection while the router is built.
	if _, err := os.Lstat("/run/systemd/units/invocation:" + rexexec.RootUnit); err == nil && execs.RanThisBoot(cfg.RuntimeDir) {
		return rexexec.New(config)
	}
	if store == nil {
		slog.Default().Warn("rex restores nothing: the agent has no database")
		return rexexec.New(config)
	}
	systemd := execs.NewSystemdRunner()
	config.Unit = systemd.RexUnit(rexexec.Unit)
	config.Sessions = store
	config.Prepare = func(ctx context.Context) (rexexec.Plan, error) {
		return prepareRex(ctx, store, systemd, manager(), terminals())
	}
	return rexexec.New(config)
}
