package cli

import (
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// quotedCommand matches a command that help quotes, up to its first argument
// or flag: 'discobox secret bind SECRET --harness HARNESS' is "secret bind".
var quotedCommand = regexp.MustCompile("['\"`]discobox((?:\\s+[a-z][a-z-]*)+)")

// exampleCommand matches a command on a line of an Example, which help writes
// unquoted. Prose in Long can start a line with "discobox", so it is read for
// quoted commands only.
var exampleCommand = regexp.MustCompile(`(?m)^[ \t]*discobox((?:[ \t]+[a-z][a-z-]*)+)`)

// Help sends a reader only to commands that exist.
func TestHelpNamesOnlyCommandsThatExist(t *testing.T) {
	root := NewRootCommand()
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	walkCommands(root, func(cmd *cobra.Command) {
		help := strings.Join([]string{cmd.Short, cmd.Long, cmd.Example}, "\n")
		// Flags lacks the persistent ones until cobra parses a command line.
		usage := func(flag *pflag.Flag) { help += "\n" + flag.Usage }
		cmd.Flags().VisitAll(usage)
		cmd.PersistentFlags().VisitAll(usage)
		matches := quotedCommand.FindAllStringSubmatch(help, -1)
		matches = append(matches, exampleCommand.FindAllStringSubmatch(cmd.Example, -1)...)
		for _, match := range matches {
			words := strings.Fields(match[1])
			at := root
			for _, word := range words {
				// The rest are the command's arguments: `tools` runs a script
				// the reader names, so it takes one beside its subcommands.
				if !at.HasSubCommands() || at.CommandPath() == root.Name()+" tools" {
					break
				}
				var next *cobra.Command
				for _, sub := range at.Commands() {
					if sub.Name() == word || sub.HasAlias(word) {
						next = sub
					}
				}
				if next == nil {
					t.Errorf("%s: help names %q, but %q has no command %q",
						cmd.CommandPath(), "discobox "+strings.Join(words, " "), at.CommandPath(), word)
					break
				}
				at = next
			}
		}
	})
}
