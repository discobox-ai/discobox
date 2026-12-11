package antigravity

import "github.com/discobox-ai/discobox/harness"

type Driver struct{}

func (Driver) ID() string { return "antigravity" }

func (Driver) Definition() harness.Definition {
	return harness.Definition{
		ID:     "antigravity",
		Name:   "Antigravity",
		Bundle: harness.BundleRef("discobox-harness-antigravity"),
	}
}
