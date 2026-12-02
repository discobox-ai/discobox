package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/discobox-ai/discobox/harness"
)

// Every included harness declares its hooks, so `wait --until` can check a
// hook name against them (ADR 26-12-01-879 §1): one that publishes none
// declares an empty list, as shell does. That the list is the one its wiring
// publishes is each harness's own test (hooktest.MatchesWiring), which reads
// the wiring in that harness's format.
func TestEveryHarnessDeclaresItsHooks(t *testing.T) {
	manifests, err := filepath.Glob(filepath.Join("*", "image.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(manifests) == 0 {
		t.Fatal("no harness has an image.json")
	}
	for _, manifest := range manifests {
		t.Run(filepath.Dir(manifest), func(t *testing.T) {
			raw, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			var metadata harness.ImageMetadata
			if err := json.Unmarshal(raw, &metadata); err != nil {
				t.Fatal(err)
			}
			if metadata.Harness == nil || metadata.Harness.Hooks == nil || metadata.Harness.Hooks.Events == nil {
				t.Fatal("image.json declares no harness.hooks.events; a harness that publishes none declares []")
			}
			if hooks := metadata.Harness.Hooks; len(hooks.Events) > 0 && hooks.Provider == "" {
				t.Fatal("image.json declares hook events and no harness.hooks.provider to look their canonical names up by")
			}
		})
	}
}

// A layer's hook events join those beneath it, as every list of a manifest
// merges (ADR 0086), and its provider wins. A layer that declares nothing
// inherits the declaration, and an empty one is kept as a declaration.
func TestMergeImageMetadataHooks(t *testing.T) {
	base := harness.ImageMetadata{Harness: &harness.Image{Hooks: &harness.ImageHooks{Provider: "claude-code", Events: []string{"Stop"}}}}
	for _, tc := range []struct {
		name string
		base harness.ImageMetadata
		over *harness.ImageHooks
		want *harness.ImageHooks
	}{
		{"absent inherits", base, nil, &harness.ImageHooks{Provider: "claude-code", Events: []string{"Stop"}}},
		{"events join", base, &harness.ImageHooks{Events: []string{"Notification", "Stop"}}, &harness.ImageHooks{Provider: "claude-code", Events: []string{"Stop", "Notification"}}},
		{"provider wins", base, &harness.ImageHooks{Provider: "mine", Events: []string{}}, &harness.ImageHooks{Provider: "mine", Events: []string{"Stop"}}},
		{"empty over nothing is declared", harness.ImageMetadata{}, &harness.ImageHooks{Events: []string{}}, &harness.ImageHooks{Events: []string{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := harness.MergeImageMetadata(tc.base, harness.ImageMetadata{Harness: &harness.Image{Hooks: tc.over}}).Harness.Hooks
			if got == nil || got.Provider != tc.want.Provider || !slices.Equal(got.Events, tc.want.Events) || got.Events == nil {
				t.Fatalf("hooks = %#v, want %#v", got, tc.want)
			}
		})
	}
	encoded, err := json.Marshal(harness.Image{Hooks: &harness.ImageHooks{Events: []string{}}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(encoded), `"hooks":{"events":[]}`) {
		t.Fatalf("an empty hook list is not kept when written out: %s", encoded)
	}
	encoded, err = json.Marshal(harness.Image{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "hooks") {
		t.Fatalf("an undeclared hook list is written out: %s", encoded)
	}
}
