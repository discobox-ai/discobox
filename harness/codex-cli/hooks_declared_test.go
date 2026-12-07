package codexcli

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
	"github.com/discobox-ai/discobox/harness/internal/hooktest"
)

// The bundle label declares the hooks this harness's wiring publishes, which is what
// `wait --until` checks a hook name against (ADR 26-12-01-879 §1).
func TestImageDeclaresTheHooksItsWiringPublishes(t *testing.T) {
	data := harnesstest.Stage(t, ".").Installed(t, "/etc/codex/hooks.json")
	var config struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	// TestImageOwnedHooksPublishEveryCodexLifecycleEvent holds every command
	// to this provider, which is not the image's harness ID ("codex").
	hooktest.MatchesWiring(t, "codex-cli", slices.Collect(maps.Keys(config.Hooks)))
}
