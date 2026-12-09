// Package server exposes the Discobox control-plane server runtime.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/registry"
	"github.com/discobox-ai/discobox/pkg/releasemanifest"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
	"github.com/discobox-ai/discobox/server/providers/guestimage"

	internalserver "github.com/discobox-ai/discobox/server/internal/server"
	"github.com/discobox-ai/discobox/server/providers/discovm"
	"github.com/discobox-ai/discobox/server/providers/libkrun"
)

// Run loads configuration, initializes storage and services, and starts the
// HTTP server.
func Run(ctx context.Context) error {
	return internalserver.Run(ctx)
}

// Teardown plans or removes the local installation's Docker pools without serving.
func Teardown(ctx context.Context, dryRun bool, in io.Reader, out io.Writer) error {
	return internalserver.Teardown(ctx, dryRun, in, out)
}

// MigrateDatabase moves the configured SQLite database into the PostgreSQL
// database at target without serving, and reports what it copied to out.
func MigrateDatabase(ctx context.Context, target string, replace bool, out io.Writer) error {
	return internalserver.MigrateDatabase(ctx, target, replace, out)
}

// ShutdownOnSignal returns a context canceled by SIGINT or SIGTERM, for Run,
// having logged which signal stopped the server. stop unregisters the signals.
func ShutdownOnSignal(parent context.Context) (context.Context, context.CancelFunc) {
	return internalserver.ShutdownOnSignal(parent)
}

// PrintImages writes, one per line, the images a first run on this machine will
// want, for the CLI that staged this binary to stage them before starting it
// (ADR 0113 §1). It reads the configuration and starts nothing.
func PrintImages(w io.Writer) error {
	images, err := internalserver.Images()
	if err != nil {
		return err
	}
	for _, image := range images {
		if _, err := fmt.Fprintln(w, image); err != nil {
			return err
		}
	}
	return nil
}

// Health returns nil when the server this configuration describes has started
// and is serving (ready, or upgrading its pools) on a listener that is not
// iroh, for a container runtime's health check. It reads the configuration
// and starts nothing.
func Health(ctx context.Context) error {
	return internalserver.Health(ctx)
}

// RunVMLauncherIfInvoked runs this process as a pool VM and never returns, or
// returns immediately when it was started for anything else.
//
// libkrun's krun_start_enter consumes the process that calls it, so a microVM
// needs a process of its own. That process is this binary re-executed rather
// than a second artifact to build and ship (ADR 0062 §9), which means the
// launcher argv has to be recognized before this binary parses its own.
//
// This binary alone. The CLI runs the server as a separate program it downloads
// (ADR 0099), so it never hosts a VM and has nothing to recognize — wiring this
// into it would re-add a dependency on the server module that that decision
// removed.
//
// Nothing else may happen first. The launcher must not open a database, bind a
// listener, or read the server's configuration, and being the first call in
// main is what guarantees it does none of them.
func RunVMLauncherIfInvoked() {
	libkrun.RunLauncherIfInvoked()
	discovm.RunShimIfInvoked()
}

// PrintReleaseManifest exports the image set this binary was built against.
// It does not read machine configuration, so a release build exports its own
// artifacts even on a machine configured for a different release.
func PrintReleaseManifest(w io.Writer) error {
	m := releasemanifest.Manifest{Format: 1, Version: version.String(), Images: releasemanifest.Images{
		SandboxBase: dockerworker.DefaultSandboxBaseImage,
		VM:          guestimage.DefaultVMImage, Kernel: libkrun.DefaultKernelImage,
	}, Bundles: releasemanifest.Bundles{
		Platform: harness.PlatformBundleRef(), Agent: harness.AgentBundleRef(), Harnesses: map[string]string{}, PoolAgent: dockerworker.DefaultPoolAgentBundle,
	}}
	for _, definition := range registry.Definitions() {
		m.Bundles.Harnesses[definition.ID] = definition.Bundle
	}
	if err := m.Validate(); err != nil {
		return err
	}
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	return encoder.Encode(m)
}
