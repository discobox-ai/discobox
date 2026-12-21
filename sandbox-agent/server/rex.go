package server

import (
	"context"
	"log/slog"
	"net/http"
	"runtime"

	"github.com/discobox-ai/discobox/pkg/execcaller"
	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
)

// newRexRuntime is the agent's side of the box's rex-server (ADR
// 26-12-08-817): nil where there is none to have, on a box that is not
// Linux or that has no provisioning to say whether rex is one of its
// features. manager is the exec manager, which is made after the runtime it
// places runs on: it adopts each launcher into its run's unit and answers
// which blocks still belong to a run.
func newRexRuntime(cfg Config, manager func() *execs.Manager) *rexexec.Runtime {
	if runtime.GOOS != "linux" || cfg.Provision == nil {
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
	return rexexec.New(rexexec.Config{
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
		Claimed: func(unit string) bool { return manager().RexClaims(unit) },
		Record: func(caller execcaller.Caller) rexexec.ClientRecorder {
			return manager().RexClient(caller)
		},
	})
}

// serveRex serves one of the box's Rex routes from rex, or refuses it in a
// box with none.
func serveRex(rex *rexexec.Runtime, serve func(*rexexec.Runtime, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if rex == nil {
			http.Error(w, "Rex is not running in this discobox", http.StatusServiceUnavailable)
			return
		}
		serve(rex, w, r)
	}
}
