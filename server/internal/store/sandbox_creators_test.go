package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/discobox-ai/discobox/server/internal/model"
	"github.com/discobox-ai/discobox/server/internal/store"
)

// peopleProject is a project with a person who is its admin and another who is
// its member.
func peopleProject(t *testing.T, s *store.Store) (_ *store.Store, admin, member string) {
	t.Helper()
	ctx := context.Background()
	admin = model.PersonUserPrefix + "issuer:admin"
	member = model.PersonUserPrefix + "issuer:member"
	if err := s.CreateProject(ctx, &model.Project{ID: "proj-1", Name: "team", OwnerUserID: admin}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSandboxProviderInstance(ctx, &model.SandboxProviderInstance{ID: "sbp-1", ProjectID: "proj-1", Name: "test", Type: "docker"}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreatePool(ctx, &model.Pool{ID: "pool-1", ProjectID: "proj-1", PoolManifest: model.PoolManifest{Name: "test", ProviderInstanceID: "sbp-1"}}); err != nil {
		t.Fatal(err)
	}
	for user, role := range map[string]string{admin: model.ProjectRoleAdmin, member: model.ProjectRoleMember} {
		if _, err := s.SetProjectMember(ctx, "proj-1", user, role); err != nil {
			t.Fatal(err)
		}
	}
	return s, admin, member
}

func creatorBox(t *testing.T, s *store.Store, id, creator, parent string, api bool) *model.Sandbox {
	t.Helper()
	box := &model.Sandbox{ID: id, ProjectID: "proj-1", PoolID: "pool-1", Name: id, CreatedByUserID: creator, DiscoboxAPI: api, DesiredState: model.DesiredStatePresent}
	if parent != "" {
		box.CreatedBySandboxID = &parent
	}
	if err := s.CreateSandbox(context.Background(), box); err != nil {
		t.Fatal(err)
	}
	return box
}

// A raw value goes only where neither the creator nor a leader's creator is
// below admin, and a removed creator's discobox is given no secret at all
// (ADR 26-12-14-049 §3).
func TestWhatADiscoboxsCreatorMayBeGiven(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s, admin, member := peopleProject(t, open(t))
			adminBox := creatorBox(t, s, "sbx-admin", admin, "", true)
			memberBox := creatorBox(t, s, "sbx-member", member, "", true)
			operatorBox := creatorBox(t, s, "sbx-operator", "user-1", "", true)
			ledByMember := creatorBox(t, s, "sbx-led", admin, memberBox.ID, false)

			for name, tc := range map[string]struct {
				box  *model.Sandbox
				want bool
			}{
				"the operator's":               {operatorBox, true},
				"an admin's":                   {adminBox, true},
				"a member's":                   {memberBox, false},
				"an admin's, a member's child": {ledByMember, false},
			} {
				got, err := s.MayHoldRawValue(ctx, tc.box)
				if err != nil {
					t.Fatal(err)
				}
				if got != tc.want {
					t.Errorf("%s: may hold a raw value = %t, want %t", name, got, tc.want)
				}
			}
			if ok, err := s.CreatorMayResolve(ctx, memberBox); err != nil || !ok {
				t.Fatalf("a member's discobox may resolve = %t, %v", ok, err)
			}
			if err := s.RemoveProjectMember(ctx, "proj-1", member); err != nil {
				t.Fatal(err)
			}
			if ok, err := s.CreatorMayResolve(ctx, memberBox); err != nil || ok {
				t.Fatalf("a removed creator's discobox may resolve = %t, %v", ok, err)
			}
		})
	}
}

// A discobox a member leads adopts only what members made, everything beneath
// it included (ADR 26-12-14-049 §3).
func TestAMembersDiscoboxAdoptsOnlyMembersDiscoboxes(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s, admin, member := peopleProject(t, open(t))
			requester := creatorBox(t, s, "sbx-requester", member, "", true)
			theirs := creatorBox(t, s, "sbx-theirs", member, "", true)
			admins := creatorBox(t, s, "sbx-admins", admin, "", true)
			mixed := creatorBox(t, s, "sbx-mixed", member, "", true)
			creatorBox(t, s, "sbx-mixed-child", admin, mixed.ID, false)

			if err := s.CheckAdoption(ctx, "proj-1", requester.ID, theirs.ID); err != nil {
				t.Fatalf("adopt a member's: %v", err)
			}
			for _, child := range []*model.Sandbox{admins, mixed} {
				if err := s.CheckAdoption(ctx, "proj-1", requester.ID, child.ID); err == nil {
					t.Errorf("a member's discobox may adopt %s", child.ID)
				}
			}
		})
	}
}

// Two admins demoting each other at once leave one of them an admin.
func TestAProjectKeepsAnAdmin(t *testing.T) {
	for engine, open := range wakeStores() {
		t.Run(engine, func(t *testing.T) {
			ctx := context.Background()
			s, admin, member := peopleProject(t, open(t))
			if err := s.RemoveProjectMember(ctx, "proj-1", admin); !errors.Is(err, store.ErrLastAdmin) {
				t.Fatalf("remove the last admin: %v", err)
			}
			if _, err := s.SetProjectMember(ctx, "proj-1", member, model.ProjectRoleAdmin); err != nil {
				t.Fatal(err)
			}
			var wg sync.WaitGroup
			failures := make([]error, 2)
			for i, user := range []string{admin, member} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, failures[i] = s.SetProjectMember(ctx, "proj-1", user, model.ProjectRoleView)
				}()
			}
			wg.Wait()
			if (failures[0] == nil) == (failures[1] == nil) {
				t.Fatalf("demotions = %v, %v: want exactly one refused", failures[0], failures[1])
			}
		})
	}
}
