package main

import (
	"context"
	"fmt"
	"os"

	"github.com/discobox-ai/discobox/internal/cliinstall"

	"github.com/discobox-ai/discobox/cli/internal/cli"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == cliinstall.Command {
		if err := cliinstall.Run(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if err := cli.Execute(context.Background()); err != nil {
		if code, ok := cli.ExitCode(err); ok {
			os.Exit(code)
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
