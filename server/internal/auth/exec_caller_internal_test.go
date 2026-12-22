package auth

import (
	"testing"

	"github.com/discobox-ai/discobox/pkg/execcaller"
)

func TestPrincipalExecCaller(t *testing.T) {
	person := PersonUserID("https://id.example", "ada")
	for _, tc := range []struct {
		name      string
		principal Principal
		want      execcaller.Caller
	}{
		{"the operator", Principal{Type: PrincipalTypeUser, UserID: "user-default"},
			execcaller.Caller{Kind: "user", ID: "user-default", Reason: "exec create"}},
		{"an enrolled peer", Principal{Type: PrincipalTypeUser, UserID: "user-default", IrohPeer: "p1"},
			execcaller.Caller{Kind: "user", ID: "user-default", Credential: "peer:p1", Reason: "exec create"}},
		{"an SSH key", Principal{Type: PrincipalTypeUser, UserID: "user-default", SSHKey: "SHA256:abc"},
			execcaller.Caller{Kind: "user", ID: "user-default", Credential: execcaller.SSHKeyCredential("SHA256:abc"), Reason: "exec create"}},
		{"a person", Principal{Type: PrincipalTypePerson, UserID: person},
			execcaller.Caller{Kind: "person", ID: person, Reason: "exec create"}},
		{"a person's SSH key", Principal{Type: PrincipalTypeUser, UserID: person, SSHKey: "key_1"},
			execcaller.Caller{Kind: "person", ID: person, Credential: execcaller.SSHKeyCredential("key_1"), Reason: "exec create"}},
		{"a workload", Principal{Type: PrincipalTypeWorkload, UserID: "workload:x"},
			execcaller.Caller{Kind: "workload", ID: "workload:x", Reason: "exec create"}},
		{"another box, as itself", Principal{Type: PrincipalTypeSandbox, SandboxID: "sb_2", UserID: "user-default"},
			execcaller.Caller{Kind: "sandbox", ID: "sb_2", User: "user-default", Reason: "exec create"}},
		{"a pool, which has no way in", Principal{Type: PrincipalTypePool, PoolID: "pool-1"}, execcaller.Caller{}},
		{"nobody", Principal{}, execcaller.Caller{}},
	} {
		if got := tc.principal.ExecCaller("exec create"); got != tc.want {
			t.Errorf("%s: %#v, want %#v", tc.name, got, tc.want)
		}
	}
}
