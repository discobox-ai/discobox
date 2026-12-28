package sandboxes

import (
	"testing"

	"github.com/discobox-ai/discobox/server/internal/auth"
	"github.com/discobox-ai/discobox/server/internal/model"
)

// TestOnlyAUsersCreateIsAMembers: a sandbox a user created is a member's
// create, which may start from a repository warm image; one a sandbox
// principal or an external workload created is not (ADR 26-11-23-564 §2).
func TestOnlyAUsersCreateIsAMembers(t *testing.T) {
	parent := "sbx_parent"
	for _, tc := range []struct {
		name    string
		user    string
		sandbox *string
		member  bool
	}{
		{name: "user", user: "user_1", member: true},
		{name: "sandbox principal", user: "user_1", sandbox: &parent},
		{name: "workload", user: auth.WorkloadUserPrefix + "https://token.actions.example:repo:acme/web"},
		{name: "nobody"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &model.Sandbox{ID: "sbx_1", ProjectID: "proj_1", CreatedByUserID: tc.user, CreatedBySandboxID: tc.sandbox}
			opts, err := (&SandboxReconciler{}).createOptionsFromSandbox(t.Context(), sb)
			if err != nil {
				t.Fatal(err)
			}
			if opts.MemberCreate != tc.member {
				t.Fatalf("MemberCreate = %v, want %v", opts.MemberCreate, tc.member)
			}
		})
	}
}
