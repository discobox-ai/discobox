//go:build !linux

package workload

import (
	"context"
	"log/slog"
	"os/exec"
)

// Apply sets nothing: darwin and Windows guests have no system.slice (§4).
func Apply(context.Context, *slog.Logger) Limits { return Limits{} }

// Start is cmd.Start: there is no workload to put the command in.
func Start(_ context.Context, cmd *exec.Cmd, _ func(context.Context, int) error, _ *slog.Logger) error {
	return cmd.Start()
}

// HoldCommand is the agent's subcommand Start holds a program with on Linux.
const HoldCommand = "workload-hold"

// RunHold is never started off Linux.
func RunHold([]string) int { return 2 }

// Protect sets nothing: only Linux has an oom_score_adj (§2).
func Protect(*slog.Logger) {}

// Unprotect has no protected agent to take a score off.
func Unprotect(context.Context) {}
