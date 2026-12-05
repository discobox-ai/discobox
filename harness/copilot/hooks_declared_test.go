package copilot

import (
	"maps"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/hooktest"
)

// image.json declares the hooks this harness's wiring publishes, which is what
// `wait --until` checks a hook name against (ADR 26-12-01-879 §1).
func TestImageDeclaresTheHooksItsWiringPublishes(t *testing.T) {
	// TestPolicyHooksPublishEveryCopilotLifecycleEvent holds every command to
	// this provider.
	hooktest.MatchesWiring(t, Driver{}.ID(), slices.Collect(maps.Keys(readHooks(t).Hooks)))
}
