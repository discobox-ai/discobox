package claudecode

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/hooktest"
)

// image.json declares the hooks this harness's wiring publishes, which is what
// `wait --until` checks a hook name against (ADR 26-12-01-879 §1).
func TestImageDeclaresTheHooksItsWiringPublishes(t *testing.T) {
	data, err := os.ReadFile("managed-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	var settings struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	// TestManagedSettingsPublishesEverySupportedEvent holds every command to
	// this provider.
	hooktest.MatchesWiring(t, Driver{}.ID(), slices.Collect(maps.Keys(settings.Hooks)))
}
