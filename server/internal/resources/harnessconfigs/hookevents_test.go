package harnessconfigs

import (
	"context"
	"slices"
	"testing"

	"github.com/discobox-ai/discobox/harness"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// A harness's declared hook list is snapshotted with each event's canonical
// name, and survives the store the way it was declared: a list, an empty list
// (a harness that publishes none), or none at all (ADR 26-12-01-879 §2).
func TestSnapshotKeepsTheDeclaredHookList(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)
	bundles := map[string]string{
		"codex":    "discobox-harness-codex:dev",
		"shell":    "discobox-harness-shell:dev",
		"opencode": "discobox-harness-opencode:dev",
	}
	inspector := &stubInspector{byImage: map[string]imageMetadata{
		bundles["codex"]: {BundleDigest: "sha256:codex", ImageMetadata: harness.ImageMetadata{Harness: &harness.Image{
			ID: "codex", Name: "Codex", RunCommand: []string{"codex"},
			Hooks: &harness.ImageHooks{Provider: "codex-cli", Events: []string{"Stop", "Interrupt"}},
		}}},
		bundles["shell"]: {BundleDigest: "sha256:shell", ImageMetadata: harness.ImageMetadata{Harness: &harness.Image{
			Hooks: &harness.ImageHooks{Events: []string{}},
		}}},
		bundles["opencode"]: {BundleDigest: "sha256:opencode", ImageMetadata: harness.ImageMetadata{Harness: &harness.Image{
			ID: "opencode", Name: "OpenCode", RunCommand: []string{"opencode"},
		}}},
	}}
	svc := &Service{store: st, inspector: inspector, harnesses: bundleReferences(bundles)}
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	for slug, want := range map[string][]model.HarnessHookEvent{
		// Canonical names are looked up by the provider the wiring publishes
		// as, not the harness's ID: codex's are "codex-cli" and "codex".
		// Interrupt has no canonical name (harness.CanonicalHookEvent).
		"codex":    {{Name: "Stop", CanonicalName: "Stop"}, {Name: "Interrupt"}},
		"shell":    {},
		"opencode": nil,
	} {
		got, err := st.GetHarnessConfigBySlug(ctx, "project-1", slug)
		if err != nil {
			t.Fatalf("get %s: %v", slug, err)
		}
		if !sameHookEvents(got.HookEvents, want) {
			t.Errorf("%s hookEvents = %#v, want %#v", slug, got.HookEvents, want)
		}
	}
}

// A built-in snapshotted before the hook list existed, on a bundle that has
// not moved since, is re-snapshotted on the next seed rather than left
// unchecked until its bundle moves. So is one whose canonical names the table
// has since changed.
func TestSeedBuiltInsFillsAHookListItHasNot(t *testing.T) {
	ctx := context.Background()
	st := newTestStore(t)

	const bundle = "discobox-harness-codex:dev-current"
	inspector := &stubInspector{byImage: map[string]imageMetadata{bundle: {BundleDigest: "sha256:same", ImageMetadata: harness.ImageMetadata{
		Harness: &harness.Image{ID: "codex", Name: "Codex", RunCommand: []string{"codex"}, Hooks: &harness.ImageHooks{Provider: "codex-cli", Events: []string{"Stop"}}},
	}}}}
	svc := &Service{store: st, inspector: inspector, harnesses: bundleReferences(map[string]string{"codex": bundle})}
	if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
		t.Fatalf("first seed: %v", err)
	}
	for _, stale := range [][]model.HarnessHookEvent{nil, {{Name: "Stop"}}} {
		config, err := st.GetHarnessConfigBySlug(ctx, "project-1", "codex")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		config.HookEvents = stale
		if err := st.UpdateHarnessConfig(ctx, config); err != nil {
			t.Fatalf("make the hook list stale: %v", err)
		}
		if err := svc.SeedBuiltIns(ctx, "project-1"); err != nil {
			t.Fatalf("seed: %v", err)
		}
		got, err := st.GetHarnessConfigBySlug(ctx, "project-1", "codex")
		if err != nil {
			t.Fatalf("get: %v", err)
		}
		if want := []model.HarnessHookEvent{{Name: "Stop", CanonicalName: "Stop"}}; !slices.Equal(got.HookEvents, want) {
			t.Fatalf("from %#v: hookEvents = %#v, want %#v", stale, got.HookEvents, want)
		}
	}
}
