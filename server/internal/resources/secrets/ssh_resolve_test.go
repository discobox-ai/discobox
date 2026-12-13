package secrets_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"testing"

	"golang.org/x/crypto/ssh"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/model"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// The swap door answers an SSH authentication only with an SSH key, by its
// SSH identity's sentinel, for a host and port an SSH route of the grant
// allows; and an
// HTTP request never with an SSH key. Every other pairing is denied before
// any value is read.
func TestResolveHoldsAnSSHKeyToSSHAndSSHToAnSSHKey(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)

	key := createSSHKeySecret(ctx, t, svc, "deploy-key", false)
	keyBinding, err := bindSSHKey(ctx, svc, "deploy-key")
	if err != nil {
		t.Fatal(err)
	}
	if !keyBinding.SSHIdentity {
		t.Fatalf("binding = %+v, want an SSH identity", keyBinding)
	}
	token := createBearerSecret(ctx, t, svc)
	tokenBinding := mustBindAs(t, st, &model.SecretBinding{SecretID: token.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: testSandboxID, Use: true, EnvName: "GH_TOKEN"})
	for _, row := range []*model.SandboxSecret{
		{ProjectID: "project-1", SandboxID: testSandboxID, SecretID: key.ID, SSHIdentity: true, Sentinel: "ssh-handle", BindingID: keyBinding.ID},
		{ProjectID: "project-1", SandboxID: testSandboxID, SecretID: token.ID, EnvName: "GH_TOKEN", Sentinel: "token-sentinel", BindingID: tokenBinding.ID},
	} {
		if err := st.CreateSandboxSecret(ctx, row); err != nil {
			t.Fatal(err)
		}
	}

	for _, tc := range []struct {
		name     string
		sentinel string
		host     string
		port     int // an SSH authentication's; zero for HTTP
		approved bool
	}{
		{name: "an SSH key over SSH to a host its route allows", sentinel: "ssh-handle", host: "github.com", port: 22, approved: true},
		{name: "an SSH key over SSH to a host as the remote wrote it", sentinel: "ssh-handle", host: "GitHub.com", port: 22, approved: true},
		{name: "an SSH key over SSH to a host no route allows", sentinel: "ssh-handle", host: "gitlab.com", port: 22},
		{name: "an SSH key over SSH to a port its route does not open", sentinel: "ssh-handle", host: "github.com", port: 2222},
		{name: "an SSH key over HTTP", sentinel: "ssh-handle", host: "github.com"},
		{name: "a token over SSH", sentinel: "token-sentinel", host: "github.com", port: 22},
		{name: "a token over HTTP", sentinel: "token-sentinel", host: "github.com", approved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := svc.ResolveSandboxSecret(ctx, testPoolID, testSandboxID, tc.sentinel, tc.host, tc.port)
			if err != nil {
				t.Fatal(err)
			}
			if approved := resolved.Status == model.SecretRequestStatusApproved; approved != tc.approved || approved != (resolved.Value != nil) {
				t.Fatalf("resolved = %+v, want approved %v", resolved, tc.approved)
			}
			if tc.approved && tc.port != 0 && resolved.BindingID != keyBinding.ID {
				t.Fatalf("resolved binding = %q, want the SSH identity's %q", resolved.BindingID, keyBinding.ID)
			}
		})
	}
}

// A key the pool cannot sign with (one under a passphrase, handed over raw
// only) is never resolved for SSH authentication, even by a sentinel a
// binding made before its value changed holds.
func TestResolveRefusesAnSSHKeyHandedOverRawOnly(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(private, "locked", []byte("passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:     "locked-key",
		Type:     serverapi.CreateSecretBodyTypeSSHKey,
		Value:    serverapi.SecretValue{Token: serverapi.NewOptString(string(pem.EncodeToMemory(block)))},
		Routes:   serverapi.NewOptNilSecretRouteInputArray([]serverapi.SecretRouteInput{{Hosts: []string{"github.com"}, SSH: serverapi.NewOptSecretRouteSSH(serverapi.SecretRouteSSH{})}}),
		AllowRaw: serverapi.NewOptBool(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !secret.SSHRawOnly {
		t.Fatalf("secret = %+v, want it raw only", secret)
	}
	binding := mustBindAs(t, st, &model.SecretBinding{SecretID: secret.ID, TargetKind: model.SecretBindingTargetSandbox, TargetID: testSandboxID, Use: true, SSHIdentity: true})
	if err := st.CreateSandboxSecret(ctx, &model.SandboxSecret{
		ProjectID: "project-1", SandboxID: testSandboxID, SecretID: secret.ID, SSHIdentity: true, Sentinel: "locked-handle", BindingID: binding.ID,
	}); err != nil {
		t.Fatal(err)
	}
	resolved, err := svc.ResolveSandboxSecret(ctx, testPoolID, testSandboxID, "locked-handle", "github.com", 22)
	if err != nil || resolved.Status != model.SecretRequestStatusDenied || resolved.Value != nil {
		t.Fatalf("resolved = %+v, %v, want denied", resolved, err)
	}
}
