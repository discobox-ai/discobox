package codexcli

import "github.com/discobox-ai/discobox/harness"

type Driver struct{}

func (Driver) ID() string { return "codex-cli" }

func (Driver) Definition() harness.Definition {
	return harness.Definition{
		ID: "codex", Name: "Codex",
		Bundle: harness.BundleRef("discobox-harness-codex"),
	}
}
