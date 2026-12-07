// Package hooktest checks a harness's declared hooks against its wiring
// (ADR 26-12-01-879 §1). Each harness's own test reads its wiring, in that
// harness's format, and hands what it found here.
package hooktest

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/harness/internal/harnesstest"
)

// Declared reads the hooks the built-in’s generated label declares.
func Declared(t testing.TB) harness.ImageHooks {
	t.Helper()
	raw := harnesstest.Stage(t, ".").Label()
	var metadata harness.ImageMetadata
	if err := json.Unmarshal(raw, &metadata); err != nil {
		t.Fatal(err)
	}
	if metadata.Harness == nil || metadata.Harness.Hooks == nil {
		t.Fatal("the label declares no harness.hooks")
	}
	return *metadata.Harness.Hooks
}

// MatchesWiring fails unless the label declares exactly the events the wiring
// publishes, under the provider the wiring publishes them as. The two are one
// fact in two places: an event wired and not declared is refused by `wait
// --until` as a typo, and one declared and not wired is waited on forever.
func MatchesWiring(t testing.TB, provider string, published []string) {
	t.Helper()
	declared := Declared(t)
	if declared.Provider != provider {
		t.Errorf("the label's harness.hooks.provider = %q, want %q, the provider the wiring publishes as", declared.Provider, provider)
	}
	events := slices.Sorted(slices.Values(declared.Events))
	if len(slices.Compact(slices.Clone(events))) != len(events) {
		t.Errorf("harness.hooks.events names an event twice: %v", declared.Events)
	}
	wired := slices.Compact(slices.Sorted(slices.Values(published)))
	for _, event := range wired {
		if !slices.Contains(events, event) {
			t.Errorf("the wiring publishes %s, which the label's harness.hooks.events does not declare", event)
		}
	}
	for _, event := range events {
		if !slices.Contains(wired, event) {
			t.Errorf("the label's harness.hooks.events declares %s, which the wiring does not publish", event)
		}
	}
}

var scriptProvider = regexp.MustCompile(`(?m)^const PROVIDER = "([^"]+)";$`)

// ScriptProvider reads the provider a plugin or extension script publishes
// as, from its `const PROVIDER = "...";`.
func ScriptProvider(t testing.TB, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	match := scriptProvider.FindSubmatch(raw)
	if match == nil {
		t.Fatalf("%s declares no const PROVIDER", path)
	}
	return string(match[1])
}
