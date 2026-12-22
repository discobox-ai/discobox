package sandboxconfig

import (
	"bytes"
	"encoding/json"
	"os"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/harness"
)

func TestEffective_SingleWriterFields(t *testing.T) {
	doc := Document{
		Runtime: RuntimeLayer{
			SandboxID: "sbx_1",
			Provider:  Provider{Kind: "discobox-pool", ProjectID: "proj_1"},
			Sources:   []Source{{Slug: "main", Target: "/workspace"}},
			Model:     "claude",
			User:      User{Name: "sandbox"},
			Git:       GitIdentity{UserName: "Ada Lovelace", UserEmail: "ada@example.com"},
		},
		Image: ImageLayer{HarnessID: "h1", HarnessName: "Harness One"},
	}
	cfg, prov := Effective(doc, LegacyAPIVersion)

	if cfg.Git != (GitIdentity{UserName: "Ada Lovelace", UserEmail: "ada@example.com"}) {
		t.Errorf("Git = %+v, want the runtime layer's identity copied through", cfg.Git)
	}

	if cfg.SandboxID != "sbx_1" {
		t.Errorf("SandboxID = %q, want sbx_1", cfg.SandboxID)
	}
	if cfg.Provider.ProjectID != "proj_1" {
		t.Errorf("Provider.ProjectID = %q", cfg.Provider.ProjectID)
	}
	if len(cfg.Sources) != 1 || cfg.Sources[0].Slug != "main" {
		t.Errorf("Sources = %+v", cfg.Sources)
	}
	if cfg.Model != "claude" {
		t.Errorf("Model = %q", cfg.Model)
	}
	if cfg.Harness.ID != "h1" || cfg.Harness.Name != "Harness One" {
		t.Errorf("Harness = %+v", cfg.Harness)
	}
	// Written as the caller chose it for the sandbox's agent.
	if cfg.APIVersion != LegacyAPIVersion {
		t.Errorf("APIVersion = %q, want %q", cfg.APIVersion, LegacyAPIVersion)
	}
	if prov.Runtime.SandboxID != "sbx_1" {
		t.Errorf("provenance runtime not preserved: %+v", prov.Runtime)
	}
	if prov.Project != nil {
		t.Errorf("provenance project should be nil when Document.Project is nil")
	}
}

func TestEffective_RunCommandOverrideGrant(t *testing.T) {
	cases := []struct {
		name    string
		project *ProjectLayer
		want    []string
	}{
		{"no project layer, image wins", nil, []string{"image-cmd"}},
		{"project layer empty command, image wins", &ProjectLayer{}, []string{"image-cmd"}},
		{"project layer sets command, project wins", &ProjectLayer{RunCommand: []string{"project-cmd"}}, []string{"project-cmd"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := Document{
				Image:   ImageLayer{RunCommand: []string{"image-cmd"}},
				Project: tc.project,
			}
			cfg, _ := Effective(doc, APIVersion)
			if !reflect.DeepEqual(cfg.Harness.RunCommand, tc.want) {
				t.Errorf("RunCommand = %v, want %v", cfg.Harness.RunCommand, tc.want)
			}
		})
	}
}

func TestEffective_RelaunchCommandOverrideGrant(t *testing.T) {
	doc := Document{
		Image:   ImageLayer{RelaunchCommand: []string{"image-relaunch"}},
		Project: &ProjectLayer{RelaunchCommand: []string{"project-relaunch"}},
	}
	cfg, _ := Effective(doc, APIVersion)
	if !reflect.DeepEqual(cfg.Harness.RelaunchCommand, []string{"project-relaunch"}) {
		t.Errorf("RelaunchCommand = %v", cfg.Harness.RelaunchCommand)
	}
}

// A document written before configure was removed (ADR 26-11-02-152) still
// carries a harness mode and an image configure command. A box upgraded onto
// an agent from after it reads that document again, so both keys are ignored
// rather than refused.
func TestDocumentFromBeforeConfigureWasRemovedStillDecodes(t *testing.T) {
	var doc Document
	legacy := `{"image":{"runCommand":["claude"],"configCommand":["configure-claude-code"]},"runtime":{"harnessMode":"run"}}`
	if err := json.Unmarshal([]byte(legacy), &doc); err != nil {
		t.Fatalf("decode legacy document: %v", err)
	}
	cfg, _ := Effective(doc, APIVersion)
	if !reflect.DeepEqual(cfg.Harness.RunCommand, []string{"claude"}) {
		t.Errorf("RunCommand = %v, want the legacy document's", cfg.Harness.RunCommand)
	}
}

func TestEffective_EnvAdditiveDefault(t *testing.T) {
	doc := Document{
		Image:   ImageLayer{Env: map[string]string{"A": "image-a", "B": "image-b"}},
		Runtime: RuntimeLayer{Env: map[string]string{"A": "runtime-a", "C": "runtime-c"}},
	}
	cfg, _ := Effective(doc, APIVersion)
	want := map[string]string{"A": "runtime-a", "B": "image-b", "C": "runtime-c"}
	if !reflect.DeepEqual(cfg.Env, want) {
		t.Errorf("Env = %v, want %v", cfg.Env, want)
	}
}

func TestEffective_FilesOverlayByPath(t *testing.T) {
	doc := Document{
		Image: ImageLayer{Files: []File{
			{Path: "/home/user/.a", Content: "image-a"},
			{Path: "/home/user/.b", Content: "image-b"},
		}},
		Runtime: RuntimeLayer{Files: []File{
			{Path: "/home/user/.a", Content: "runtime-a"}, // overlay replaces
			{Path: "/home/user/.c", Content: "runtime-c"}, // new path appends
		}},
		Project: &ProjectLayer{FilesAdd: []File{
			{Path: "/home/user/.d", Content: "project-d"}, // new path, appended
			{Path: "/home/user/.a", Content: "project-a"}, // conflicting path, ignored
		}},
	}
	cfg, _ := Effective(doc, APIVersion)
	want := []File{
		{Path: "/home/user/.a", Content: "runtime-a"},
		{Path: "/home/user/.b", Content: "image-b"},
		{Path: "/home/user/.c", Content: "runtime-c"},
		{Path: "/home/user/.d", Content: "project-d"},
	}
	if !reflect.DeepEqual(cfg.Files, want) {
		t.Errorf("Files = %+v, want %+v", cfg.Files, want)
	}
}

// The runtime layer carries a harness's configured files and then a person's
// overrides of them (ADR 26-11-04-028 §2), so a later runtime entry at a path
// wins over an earlier one.
func TestEffective_LaterRuntimeFileWinsAtAPath(t *testing.T) {
	doc := Document{
		Image: ImageLayer{Files: []File{{Path: ".a", Content: "image"}}},
		Runtime: RuntimeLayer{Files: []File{
			{Path: ".a", Content: "configured"},
			{Path: ".b", Content: "configured-b"},
			{Path: ".a", Content: "override", CreateOnly: true},
		}},
	}
	cfg, _ := Effective(doc, APIVersion)
	want := []File{
		{Path: ".a", Content: "override", CreateOnly: true},
		{Path: ".b", Content: "configured-b"},
	}
	if !reflect.DeepEqual(cfg.Files, want) {
		t.Errorf("Files = %+v, want %+v", cfg.Files, want)
	}
}

func TestEffective_VolumesAreImageOnly(t *testing.T) {
	doc := Document{
		Image: ImageLayer{Volumes: []harness.Volume{{Path: "/data", Volume: harness.VolumeData}}},
	}
	cfg, _ := Effective(doc, APIVersion)
	if len(cfg.Volumes) != 1 || cfg.Volumes[0].Path != "/data" {
		t.Errorf("Volumes = %+v", cfg.Volumes)
	}
}

func TestEffective_WorkingDirectorySubpathIsProjectOnly(t *testing.T) {
	doc := Document{Project: &ProjectLayer{WorkingDirectorySubpath: "sub/dir"}}
	cfg, _ := Effective(doc, APIVersion)
	if cfg.WorkingDirectorySubpath != "sub/dir" {
		t.Errorf("WorkingDirectorySubpath = %q", cfg.WorkingDirectorySubpath)
	}

	docNoProject := Document{}
	cfgNoProject, _ := Effective(docNoProject, APIVersion)
	if cfgNoProject.WorkingDirectorySubpath != "" {
		t.Errorf("WorkingDirectorySubpath = %q, want empty", cfgNoProject.WorkingDirectorySubpath)
	}
}

// A record the release before save-back was removed wrote renders the same
// sandbox.json it rendered then, saveBack and captureBaseline included: a
// machine pool compares the rendered file's digest with the one it recorded,
// and restarts a box whose digest moved onto a file its older agent would
// misread (ADR 26-12-18-506 §6). Both files in testdata were written by that
// release's own code.
func TestARecordFromBeforeSaveBackRemovalRendersTheSameSandboxJSON(t *testing.T) {
	record, err := os.ReadFile("testdata/before-save-back-removal.record.json")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/before-save-back-removal.sandbox.json")
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Bootstrap Document `json:"bootstrap"`
	}
	if err := json.Unmarshal(record, &stored); err != nil {
		t.Fatal(err)
	}
	cfg, prov := Effective(stored.Bootstrap, APIVersion)
	got, err := json.MarshalIndent(&struct {
		Config
		Provenance Provenance `json:"_provenance"`
	}{cfg, prov}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("rendered sandbox.json differs from the earlier release's:\n%s\nwant:\n%s", got, want)
	}
	if len(cfg.Harness.SaveBack) == 0 || len(cfg.Harness.CaptureBaseline) == 0 {
		t.Fatalf("harness = %+v, want saveBack and captureBaseline carried", cfg.Harness)
	}
}
