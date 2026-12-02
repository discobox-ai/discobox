package services

import (
	"context"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// titledSandbox builds a running sandbox named "generated-name" whose agent
// status carries the given sessions payload, empty for no report at all.
func titledSandbox(sessions string) *model.Sandbox {
	sandbox := &model.Sandbox{ID: "sbx_abc12345000000p3", ProjectID: "p1", CreatedByUserID: "u1", Name: "generated-name", RuntimeState: model.SandboxRuntimeStateRunning}
	if sessions != "" {
		sandbox.AgentStatus = []byte(`{"sources":[],"observedAt":"2026-08-12T00:00:00Z","sessions":` + sessions + `}`)
	}
	return sandbox
}

// The listing serves the name the sandbox was given as its displayName and
// its meta name, and leaves its handle in config.name.
func TestSandboxToAPIServesTheMetaName(t *testing.T) {
	sandbox := titledSandbox(`[{"terminalId":"exc_1","primary":true,"title":"Commit files","attacherCount":0,"execStatus":"running"}]`)
	name := "  Daily GH Check In "
	sandbox.MetaName = &name
	out, err := SandboxToAPI(context.Background(), sandbox, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	meta, _ := out.Meta.Get()
	if out.DisplayName != "Daily GH Check In" || meta.Name.Or("") != "Daily GH Check In" || out.Config.Name != "generated-name" {
		t.Fatalf("displayName = %q, meta.name = %q, config.name = %q", out.DisplayName, meta.Name.Or(""), out.Config.Name)
	}
	// The description is left out when unset; the tags are sent empty, for a
	// client from before they were optional.
	if tags, sent := meta.Tags.Get(); !sent || len(tags) != 0 || meta.Description.Set {
		t.Fatalf("meta = %+v, want the name, empty tags and no description", meta)
	}
}

func TestSandboxToAPIIncludesCalculatedDisplayName(t *testing.T) {
	sandbox := titledSandbox(`[{"terminalId":"exc_1","primary":true,"title":"fix the reaper","state":"running","attacherCount":0,"execStatus":"running"}]`)
	out, err := SandboxToAPI(context.Background(), sandbox, SandboxUpgradeBasis{})
	if err != nil {
		t.Fatalf("SandboxToAPI: %v", err)
	}
	if out.DisplayName != "fix the reaper" {
		t.Fatalf("displayName = %q, want the primary terminal's title", out.DisplayName)
	}
	if out.Config.Name != "generated-name" {
		t.Fatalf("config.name = %q, want the configured name left alone", out.Config.Name)
	}
}
