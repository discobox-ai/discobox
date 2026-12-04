package pi

import "github.com/discobox-ai/discobox/harness"

type Driver struct{}

func (Driver) ID() string { return "pi" }

func (Driver) Definition() harness.Definition {
	return harness.Definition{
		ID: "pi", Name: "pi",
		Bundle: harness.BundleRef("discobox-harness-pi"),
	}
}
