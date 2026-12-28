package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// A command's Short is how --help tells it apart from the commands listed
// beside it and from its group, so every visible command has one of its own.
func TestCommandDescriptionsAreDistinct(t *testing.T) {
	// Commands known to repeat a Short, each with the issue that tracks it. An
	// empty Short is never allowed.
	allowed := map[string]string{
		"discobox skills set":    "#2624",
		"discobox skills add":    "#2624",
		"discobox skills follow": "#2624",
		"discobox skills sync":   "#2624",
	}
	repeated := map[string]bool{}
	repeats := func(format, short string, cmds ...*cobra.Command) {
		var paths []string
		listed := true
		for _, cmd := range cmds {
			path := cmd.CommandPath()
			paths = append(paths, path)
			repeated[path] = true
			listed = listed && allowed[path] != ""
		}
		if !listed {
			t.Errorf(format, strings.Join(paths, ", "), short)
		}
	}
	// Without the user's own declared tools, whose descriptions are theirs.
	root, _ := newRootCommand(false)
	// --help lists these two, which cobra otherwise adds only on Execute.
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	walkCommands(root, func(cmd *cobra.Command) {
		// --help lists nothing beneath a hidden command.
		for c := cmd; c != nil; c = c.Parent() {
			if c.Hidden {
				return
			}
		}
		if cmd.Short == "" {
			t.Errorf("%s: Short is empty", cmd.CommandPath())
		}
		siblings := map[string][]*cobra.Command{}
		for _, child := range cmd.Commands() {
			if child.Hidden || child.Short == "" {
				continue
			}
			siblings[child.Short] = append(siblings[child.Short], child)
			if child.Short == cmd.Short {
				repeats("%s: share the Short %q with their parent", child.Short, cmd, child)
			}
		}
		for short, same := range siblings {
			if len(same) > 1 {
				repeats("%s: siblings share the Short %q", short, same...)
			}
		}
	})
	var stale []string
	for path, issue := range allowed {
		if !repeated[path] {
			stale = append(stale, path+" ("+issue+")")
		}
	}
	slices.Sort(stale)
	for _, entry := range stale {
		t.Errorf("%s: repeats no Short; remove it from the allow-list", entry)
	}
}
