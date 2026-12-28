package cli

import (
	"github.com/spf13/cobra"

	"github.com/discobox-ai/discobox/cli/internal/tui"
)

// newConfigureCommand opens the launcher on its harnesses screen. There is no
// setup a harness has to be put through first (ADR 26-11-02-152): this is
// where its default, its files, its sign-ins and its reset live.
//
// It is the launcher's screen rather than a small inline menu of its own —
// same window, same list, same keys — because managing the harnesses and
// running something on one are the same job seen from two ends, and two
// programs with two ideas of what a harness list looks like is one too many.
func (a *App) newConfigureCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "configure",
		Aliases: []string{"config"},
		Short:   "Set the default harness and manage each harness's files and sign-ins",
		Long: `Open the console on its harnesses screen.

Move with up/down, then create a variant of the highlighted standalone harness (c),
make the highlighted harness the project default (s),
read its whole configuration (v), edit one of its files in your editor (f),
sign in to one of its providers from here for every discobox on it (l), or
reset it (r), which signs it out of every provider signed in to from here.

A variant follows its parent's bundle updates with its own account. The create
form asks for its name and slug; sign-ins, bindings and personal files are
not copied.

Every harness can run without any setup here. To give a login to every
discobox on a harness, sign in here (l) or with "discobox admin harness
login", or bind a secret with "discobox secret bind". A login made inside a
discobox is not saved or shared. If you sign in here, that login replaces one
made inside a discobox, except in Copilot.

It is the console's ` + tui.HarnessesKeyName + ` screen: Esc leaves it for the prompt every
discobox starts from, and Ctrl-C quits.`,
		Example: `  discobox configure
  discobox config`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// No --leader here: this command is about the harnesses, and the
			// environment's leader is already resolved on the App for the
			// panes the screen is one Esc away from.
			return a.runConsole(cmd, "", nil, tui.WithHarnesses())
		},
	}
}
