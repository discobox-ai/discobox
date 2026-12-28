package secrets_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	serverapi "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/server/internal/apperrors"
	"github.com/discobox-ai/discobox/server/internal/model"
	resourcesecrets "github.com/discobox-ai/discobox/server/internal/resources/secrets"
	services "github.com/discobox-ai/discobox/server/internal/services"
)

// createSSHKeySecret stores a fresh SSH key, sent over SSH to github.com, that
// allows raw delivery when allowRaw is.
func createSSHKeySecret(ctx context.Context, t *testing.T, svc *resourcesecrets.Service, name string, allowRaw bool) *model.Secret {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, name)
	if err != nil {
		t.Fatal(err)
	}
	secret, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name:     name,
		Type:     serverapi.CreateSecretBodyTypeSSHKey,
		Value:    serverapi.SecretValue{Token: serverapi.NewOptString(string(pem.EncodeToMemory(block)))},
		Routes:   serverapi.NewOptNilSecretRouteInputArray([]serverapi.SecretRouteInput{{Hosts: []string{"github.com"}, SSH: serverapi.NewOptSecretRouteSSH(serverapi.SecretRouteSSH{})}}),
		AllowRaw: serverapi.NewOptBool(allowRaw),
	})
	if err != nil {
		t.Fatalf("create SSH key: %v", err)
	}
	return secret
}

// bindSSHKey binds an SSH key for use on testSandboxID as the CLI does,
// naming a variable it always defaults.
func bindSSHKey(ctx context.Context, svc *resourcesecrets.Service, name string) (*model.SecretBinding, error) {
	return svc.CreateSecretBinding(ctx, "project-1", services.CreateSecretBindingBody{
		Secret: name, TargetKind: serverapi.CreateSecretBindingBodyTargetKindSandbox, Target: serverapi.NewOptString(testSandboxID),
		EnvVar: serverapi.NewOptString("SSH_KEY"),
	})
}

// An SSH identity fills a slot of its own key and delivers no variable (ADR
// 26-12-12-398 §4): one discobox holds two keys at once, each once, and
// nothing names a variable or a marker for either.
func TestTwoSSHIdentitiesHoldOneDiscobox(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)
	createSSHKeySecret(ctx, t, svc, "deploy-key", false)
	createSSHKeySecret(ctx, t, svc, "signing-key", false)
	var made []*model.SecretBinding
	for _, name := range []string{"deploy-key", "signing-key"} {
		binding, err := bindSSHKey(ctx, svc, name)
		if err != nil {
			t.Fatalf("bind %s: %v", name, err)
		}
		if !binding.SSHIdentity || binding.EnvName != "" {
			t.Fatalf("binding of %s = %+v, want an SSH identity naming no variable", name, binding)
		}
		made = append(made, binding)
	}
	if _, err := bindSSHKey(ctx, svc, "deploy-key"); !isStatus(err, http.StatusConflict) {
		t.Fatalf("a second SSH identity of one key = %v, want 409", err)
	}
	if _, err := svc.CreateSecretBinding(ctx, "project-1", services.CreateSecretBindingBody{
		Secret: "signing-key", TargetKind: serverapi.CreateSecretBindingBodyTargetKindSandbox, Target: serverapi.NewOptString(testSandboxID),
		Replaces: serverapi.NewOptString(made[0].ID),
	}); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("an SSH identity replacing a binding = %v, want 400: its slot is its own key's", err)
	}

	sandbox, err := st.GetSandbox(ctx, "project-1", testSandboxID)
	if err != nil {
		t.Fatal(err)
	}
	effective, err := st.ResolveSandboxBindings(ctx, sandbox, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	for _, binding := range made {
		applied, ok := effective.UseFor(model.UseSlot{SSHKey: binding.SecretID})
		if !ok || applied.Binding.ID != binding.ID {
			t.Fatalf("slot of %s = %+v, %v, want its own SSH identity", binding.SecretID, applied.Binding, ok)
		}
	}
	bound, err := svc.ListBoundSecrets(ctx, "project-1", model.SecretBindingTargetSandbox, testSandboxID)
	if err != nil {
		t.Fatal(err)
	}
	identities := 0
	for _, item := range bound {
		if item.Binding.SSHIdentity {
			identities++
			if item.Binding.EnvName != "" {
				t.Fatalf("bound SSH identity names variable %q", item.Binding.EnvName)
			}
		}
	}
	if identities != 2 {
		t.Fatalf("bound = %+v, want both SSH identities", bound)
	}

	// Taking the use away leaves a delegation alone, which is no identity.
	updated, err := svc.UpdateSecretBinding(ctx, "project-1", made[1].ID, services.UpdateSecretBindingBody{
		Use: serverapi.NewOptBool(false), Delegate: serverapi.NewOptBool(true),
	})
	if err != nil || updated.SSHIdentity || updated.EnvName != "" {
		t.Fatalf("use taken away = %+v, %v, want a delegation, no identity", updated, err)
	}
}

// Approving an SSH identity request raw has one naming rule, ShapeUse's: the
// request names no variable, so the key's file is in SSH_KEY_ and its
// secret's ID; approved by sentinel it is an SSH identity naming none.
func TestApprovingAnSSHIdentityRequestNamesItsVariableOneWay(t *testing.T) {
	ctx := testPrincipalContext()
	svc, st := newAgentCredentialService(t)
	secret := createSSHKeySecret(ctx, t, svc, "deploy-key", true)
	ask := func() *model.SecretRequest {
		t.Helper()
		req, err := svc.CreateSandboxCredentialRequest(ctx, testPoolID, services.CreateSandboxCredentialRequestBody{
			SandboxId: testSandboxID, Name: "deploy-key", SshIdentity: serverapi.NewOptBool(true), Hosts: []string{"github.com"},
		})
		if err != nil {
			t.Fatalf("ask: %v", err)
		}
		return req
	}
	approved, err := svc.ApproveSecretRequest(ctx, "project-1", ask().ID, services.ApproveSecretRequestBody{
		SecretId: serverapi.NewOptString(secret.ID), Use: decideRaw(serverapi.SecretRequestPartDecisionRawFile),
	})
	if err != nil {
		t.Fatalf("approve raw: %v", err)
	}
	raw, err := st.SecretBindingByExactID(ctx, "project-1", approved.Use.BindingID)
	if want := "SSH_KEY_" + strings.ToUpper(secret.ID); err != nil || raw.SSHIdentity || raw.Raw != "file" || raw.EnvName != want {
		t.Fatalf("raw approval = %+v, %v, want a raw file in %s", raw, err, want)
	}
	if _, err := svc.DeleteSecretBinding(ctx, "project-1", raw.ID); err != nil {
		t.Fatal(err)
	}
	approved, err = svc.ApproveSecretRequest(ctx, "project-1", ask().ID, approveUse(secret.ID))
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	identity, err := st.SecretBindingByExactID(ctx, "project-1", approved.Use.BindingID)
	if err != nil || !identity.SSHIdentity || identity.EnvName != "" || identity.Raw != "" {
		t.Fatalf("sentinel approval = %+v, %v, want an SSH identity naming no variable", identity, err)
	}
}

// A secret's routes fit its kind, on create and on update: an SSH key is used
// only on SSH routes, and an SSH route by nothing else, so neither is stored
// where no binding could ever use it.
func TestASecretsRoutesFitItsKind(t *testing.T) {
	ctx := testPrincipalContext()
	svc, _ := newAgentCredentialService(t)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(key, "deploy")
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(block))
	httpRoute := serverapi.SecretRouteInput{Hosts: []string{"github.com"}}
	sshRoute := serverapi.SecretRouteInput{Hosts: []string{"github.com"}, SSH: serverapi.NewOptSecretRouteSSH(serverapi.SecretRouteSSH{})}
	routes := func(r ...serverapi.SecretRouteInput) serverapi.OptNilSecretRouteInputArray {
		return serverapi.NewOptNilSecretRouteInputArray(r)
	}
	refused := func(err error, want string) {
		t.Helper()
		var status apperrors.StatusError
		if !errors.As(err, &status) || status.Status != http.StatusBadRequest || !strings.Contains(status.Message, want) {
			t.Fatalf("err = %v, want a 400 saying %q", err, want)
		}
	}

	_, err = svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name: "anywhere-key", Type: serverapi.CreateSecretBodyTypeSSHKey,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString(pemKey)}, Routes: routes(httpRoute),
	})
	refused(err, "an SSH key is used only on SSH routes")
	_, err = svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name: "ssh-token", Type: serverapi.CreateSecretBodyTypeToken,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("tok")}, Routes: routes(sshRoute),
	})
	refused(err, "only an SSH key is used on an SSH route")

	key1, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name: "deploy-key", Type: serverapi.CreateSecretBodyTypeSSHKey,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString(pemKey)}, Routes: routes(sshRoute),
	})
	if err != nil {
		t.Fatalf("an SSH key on an SSH route: %v", err)
	}
	if _, err := svc.UpdateSecret(ctx, "project-1", key1.ID, services.UpdateSecretBody{Routes: routes(httpRoute)}); err == nil {
		t.Fatal("an update gave an SSH key an HTTP route")
	} else {
		refused(err, "an SSH key is used only on SSH routes")
	}
	token, err := svc.CreateSecret(ctx, "project-1", services.CreateSecretBody{
		Name: "api-token", Type: serverapi.CreateSecretBodyTypeToken,
		Value: serverapi.SecretValue{Token: serverapi.NewOptString("tok")}, Routes: routes(httpRoute),
	})
	if err != nil {
		t.Fatalf("a token on an HTTP route: %v", err)
	}
	_, err = svc.UpdateSecret(ctx, "project-1", token.ID, services.UpdateSecretBody{Routes: routes(sshRoute)})
	refused(err, "only an SSH key is used on an SSH route")
}
