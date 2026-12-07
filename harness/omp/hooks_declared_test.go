package omp

import (
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/hooktest"
)

// The bundle label declares the hooks this harness's wiring publishes, which is what
// `wait --until` checks a hook name against (ADR 26-12-01-879 §1).
func TestImageDeclaresTheHooksItsWiringPublishes(t *testing.T) {
	hooktest.MatchesWiring(t, hooktest.ScriptProvider(t, "assets/hook-extension.js"), extensionSet(t, "PUBLISHED_EVENTS"))
}
