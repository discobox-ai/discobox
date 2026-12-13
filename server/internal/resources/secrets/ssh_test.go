package secrets

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"testing"

	apigen "github.com/discobox-ai/discobox/api/gen"
	"github.com/discobox-ai/discobox/pkg/sandboxconfig"
	"github.com/discobox-ai/discobox/server/internal/model"
	"golang.org/x/crypto/ssh"
)

func TestPassphraseProtectedSSHKeyRequiresRawFile(t *testing.T) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "fixture", []byte("fixture"))
	if err != nil {
		t.Fatal(err)
	}
	secret := &model.Secret{Type: model.SecretTypeSSHKey, AllowRaw: true}
	if err := setSSHPublicKey(secret, string(pem.EncodeToMemory(block))); err != nil {
		t.Fatal(err)
	}
	if !secret.SSHRawOnly || secret.PublicKey == "" {
		t.Fatal("missing raw-only marker or public key")
	}
	binding := &model.SecretBinding{SecretID: "fixture", Use: true}
	ShapeUse(binding, secret.Type, "SSH_FIXTURE")
	if !binding.SSHIdentity || binding.EnvName != "" {
		t.Fatalf("an SSH key bound by sentinel is %+v, want an SSH identity naming no variable", binding)
	}
	if err := checkRawBinding(binding, secret); err == nil {
		t.Fatal("passphrase-protected key was offered to the pool to authenticate with")
	}
	binding.Raw = sandboxconfig.RawDeliveryFile
	ShapeUse(binding, secret.Type, "SSH_FIXTURE")
	if binding.SSHIdentity || binding.EnvName != "SSH_FIXTURE" {
		t.Fatalf("a raw-file SSH key is %+v, want it in the variable named", binding)
	}
	if err := checkRawBinding(binding, secret); err != nil {
		t.Fatalf("raw file refused: %v", err)
	}
}

// An SSH key given without the newline its PEM armor ends in, as "$(cat key)"
// gives it, is stored with it: OpenSSH refuses a key file without it, and a
// raw file delivery is that file. Other values are kept byte for byte.
func TestSSHKeyIsStoredWithItsFinalNewline(t *testing.T) {
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nb3Blbg==\n-----END OPENSSH PRIVATE KEY-----"
	got := canonicalSSHKey(model.SecretTypeSSHKey, apigen.SecretValue{Token: apigen.NewOptString(key)})
	if token := got.Token.Or(""); token != key+"\n" {
		t.Fatalf("stored %q, want the key with its final newline", token)
	}
	if again := canonicalSSHKey(model.SecretTypeSSHKey, got); again.Token.Or("") != key+"\n" {
		t.Fatalf("a key that has its newline gained another: %q", again.Token.Or(""))
	}
	if token := canonicalSSHKey(model.SecretTypeToken, apigen.SecretValue{Token: apigen.NewOptString("tok")}).Token.Or(""); token != "tok" {
		t.Fatalf("a token was changed: %q", token)
	}
}
