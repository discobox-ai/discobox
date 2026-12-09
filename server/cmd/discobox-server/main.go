package main

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/discobox-ai/discobox/pkg/migratedatabase"
	"github.com/discobox-ai/discobox/pkg/teardown"
	"github.com/discobox-ai/discobox/pkg/version"
	"github.com/discobox-ai/discobox/server"
)

func main() {
	// The one thing this binary answers without starting anything. The server
	// is configured by a file and the environment and takes no flags (ADR
	// 0096), but it is now downloaded rather than built alongside whatever
	// starts it (ADR 0099), so "what is this binary" has to be a question a
	// staged file can be asked.
	if len(os.Args) > 1 && slices.Contains([]string{"--version", "-version", "-v"}, os.Args[1]) {
		if len(os.Args) == 3 && os.Args[2] == "--capabilities" {
			fmt.Println(teardown.Capability)
			fmt.Println(migratedatabase.Capability)
			return
		}
		fmt.Println(version.String())
		return
	}

	if len(os.Args) == 2 && os.Args[1] == "manifest" {
		if err := server.PrintReleaseManifest(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// And the images a first run here will want, which the CLI that staged this
	// binary asks for before starting it, so it can download them where the
	// user is watching (ADR 0113 §1). It reads the configuration and starts
	// nothing.
	if len(os.Args) > 1 && os.Args[1] == "images" {
		if err := server.PrintImages(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// And whether the server this configuration describes has started and is
	// serving, for a container runtime's health check (server/Dockerfile): the image has no
	// HTTP client to ask /healthz with. It reads the configuration and starts
	// nothing.
	if len(os.Args) == 2 && os.Args[1] == "health" {
		if err := server.Health(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// Then this: the same binary is also a pool VM, re-executed into a hidden
	// subcommand, and a launcher must do nothing a server does — no database,
	// no listener, no configuration read.
	server.RunVMLauncherIfInvoked()

	ctx, stop := server.ShutdownOnSignal(context.Background())
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "teardown" {
		dryRun := len(os.Args) == 3 && os.Args[2] == "--dry-run"
		if len(os.Args) != 2 && !dryRun {
			fmt.Fprintln(os.Stderr, "usage: discobox-server teardown [--dry-run]")
			os.Exit(1)
		}
		if err := server.Teardown(ctx, dryRun, os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == migratedatabase.Command {
		replace := len(os.Args) == 3 && os.Args[2] == "--replace"
		if len(os.Args) != 2 && !replace {
			fmt.Fprintln(os.Stderr, "usage: "+migratedatabase.TargetEnv+"=postgres://... discobox-server "+migratedatabase.Command+" [--replace]")
			os.Exit(1)
		}
		if err := server.MigrateDatabase(ctx, os.Getenv(migratedatabase.TargetEnv), replace, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := server.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
