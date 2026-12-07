package store_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// A listing answers with the names of a sandbox's skills and leaves their
// content unloaded, and saving a row a listing loaded puts no empty set back
// over them: skills are written by the insert alone (ADR 26-10-09-395 §2).
func TestListingsCarrySkillNamesAndSavesKeepTheSkills(t *testing.T) {
	ctx := context.Background()
	st, _ := newSandboxNameTestStore(t)
	skills := sandboxconfig.Skills{"b": {Skill: "# b"}, "a": {Skill: "# a", Files: []sandboxconfig.SkillFile{{Path: "x", Content: []byte("x")}}}}
	if err := st.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "skilled",
		SandboxManifest: model.SandboxManifest{Skills: skills},
	}); err != nil {
		t.Fatal(err)
	}

	listed, err := st.ListSandboxes(ctx, "project-1", "", nil, "")
	if err != nil || len(listed) != 1 {
		t.Fatalf("ListSandboxes() = %d, %v", len(listed), err)
	}
	if listed[0].Skills != nil {
		t.Fatalf("listed skills = %#v, want them unloaded", listed[0].Skills)
	}
	if !reflect.DeepEqual(listed[0].SkillNames, []string{"a", "b"}) {
		t.Fatalf("listed names = %v, want [a b]", listed[0].SkillNames)
	}

	listed[0].Name = "renamed"
	if err := st.UpdateSandbox(ctx, &listed[0]); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetSandbox(ctx, "project-1", "sb-1", store.WithSandboxSkills())
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "renamed" || !reflect.DeepEqual(got.Skills, skills) || !reflect.DeepEqual(got.SkillNames, []string{"a", "b"}) {
		t.Fatalf("after a save of the listed row: name %q, skills %#v, names %v; want the skills kept", got.Name, got.Skills, got.SkillNames)
	}
}

// Only explicit reads load the skill bodies. A hard delete removes their row.
func TestReadsLoadSkillsOnRequestAndDeleteRemovesThem(t *testing.T) {
	ctx := context.Background()
	st, db := newSandboxNameTestStore(t)
	skills := sandboxconfig.Skills{"a": {Skill: "# a"}}
	for _, sb := range []*model.Sandbox{
		{ID: "sbx-skilled", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "skilled", SandboxManifest: model.SandboxManifest{Skills: skills}},
		{ID: "sbx-plain", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "plain"},
	} {
		if err := st.CreateSandbox(ctx, sb); err != nil {
			t.Fatal(err)
		}
	}
	reads := map[string]func() (*model.Sandbox, error){
		"GetSandbox":            func() (*model.Sandbox, error) { return st.GetSandbox(ctx, "project-1", "sbx-skilled") },
		"GetSandboxByID":        func() (*model.Sandbox, error) { return st.GetSandboxByID(ctx, "sbx-skilled") },
		"GetSandboxByName":      func() (*model.Sandbox, error) { return st.GetSandboxByName(ctx, "project-1", "skilled") },
		"FindSandboxByIDPrefix": func() (*model.Sandbox, error) { return st.FindSandboxByIDPrefix(ctx, "sbx-skilled") },
	}
	for name, read := range reads {
		got, err := read()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Skills != nil || !reflect.DeepEqual(got.SkillNames, []string{"a"}) {
			t.Fatalf("%s skills = %#v, names = %v; want names only", name, got.Skills, got.SkillNames)
		}
	}
	skilled, err := st.GetSandbox(ctx, "project-1", "sbx-skilled", store.WithSandboxSkills())
	if err != nil || !reflect.DeepEqual(skilled.Skills, skills) {
		t.Fatalf("opt-in read = %#v, %v; want skills", skilled, err)
	}
	plain, err := st.GetSandbox(ctx, "project-1", "sbx-plain", store.WithSandboxSkills())
	if err != nil {
		t.Fatal(err)
	}
	if plain.Skills != nil {
		t.Fatalf("a sandbox created without skills reads %#v", plain.Skills)
	}

	countRows := func() int64 {
		t.Helper()
		var n int64
		if err := db.Write.Model(&model.SandboxSkills{}).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countRows(); n != 1 {
		t.Fatalf("sandbox_skills holds %d rows; want 1, for the one sandbox created with skills", n)
	}
	if err := st.DeleteSandbox(ctx, "project-1", "sbx-skilled"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(); n != 0 {
		t.Fatalf("sandbox_skills holds %d rows after the delete; want none", n)
	}
}

// A read of one sandbox leaves its skills' content unloaded too, and answers
// with their names: the skills are fixed at create, and only the create that
// delivers them reads their content. Every other caller (the terminal proxy,
// the harness config poll, a pool's resource report, GET of one sandbox)
// would otherwise copy and decode every skill on every call.
func TestGetSandboxLeavesSkillContentUnloaded(t *testing.T) {
	ctx := context.Background()
	st, _ := newSandboxNameTestStore(t)
	skills := sandboxconfig.Skills{"a": {Skill: "# a", Files: []sandboxconfig.SkillFile{{Path: "x", Content: []byte("x")}}}}
	if err := st.CreateSandbox(ctx, &model.Sandbox{
		ID: "sb-1", ProjectID: "project-1", PoolID: "pool-1", CreatedByUserID: "user-1", Name: "skilled",
		SandboxManifest: model.SandboxManifest{Skills: skills},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetSandbox(ctx, "project-1", "sb-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Skills != nil {
		t.Fatalf("GetSandbox() skills = %#v, want them unloaded", got.Skills)
	}
	if !reflect.DeepEqual(got.SkillNames, []string{"a"}) {
		t.Fatalf("GetSandbox() names = %v, want [a]", got.SkillNames)
	}
}
