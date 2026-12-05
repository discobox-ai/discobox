package claudecode

import "github.com/discobox-ai/discobox/harness"

type Driver struct{}

func (Driver) ID() string { return "claude-code" }

func (Driver) Definition() harness.Definition {
	return harness.Definition{
		ID: "claude-code", Name: "Claude Code",
		Bundle: harness.BundleRef("discobox-harness-claude-code"),
	}
}
