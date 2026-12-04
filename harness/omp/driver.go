package omp

import "github.com/discobox-ai/discobox/harness"

type Driver struct{}

func (Driver) ID() string { return "omp" }

func (Driver) Definition() harness.Definition {
	return harness.Definition{
		ID: "omp", Name: "omp",
		Bundle: harness.BundleRef("discobox-harness-omp"),
	}
}
