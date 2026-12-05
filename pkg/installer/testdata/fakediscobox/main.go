// Command fakediscobox stands in for a released discobox CLI in the installer
// tests. It answers the two things an installer asks of the binary it has just
// put in place: what version it is, and — for --stage — staging the server.
package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/internal/cliinstall"
	"strings"
)

// version is set with -ldflags -X, as a release sets the real one.
var version = ""

func main() {
	if len(os.Args) > 1 && os.Args[1] == cliinstall.Command {
		if err := cliinstall.Run(os.Args[2:], os.Stdout, os.Stderr); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	switch strings.Join(os.Args[1:], " ") {
	case "--version":
		if os.Getenv("DISCOBOX_FAKE_SERVER_UNAVAILABLE") != "" {
			fmt.Fprintln(os.Stderr, "server unavailable")
			os.Exit(1)
		}
		fmt.Printf("discobox version %s\n", version)
	case "version --client":
		if os.Getenv("DISCOBOX_FAKE_VERSION_FAILS") != "" && filepath.Base(filepath.Dir(os.Args[0])) == "bin" {
			os.Exit(1)
		}
		fmt.Printf("discobox version %s\n", version)
	case "wait":
		fmt.Println(version)
		_, _ = io.Copy(io.Discard, os.Stdin)
		fmt.Println(version)
	case "admin server stage":
		// What a cold mirror or a full disk does to the download the real
		// command makes.
		if os.Getenv("DISCOBOX_FAKE_STAGE_FAILS") != "" {
			fmt.Fprintln(os.Stderr, "staging the server failed")
			os.Exit(1)
		}
		fmt.Println("staged the server for " + version)
	default:
		os.Exit(2)
	}
}
