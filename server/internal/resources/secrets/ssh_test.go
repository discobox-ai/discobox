package secrets

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"testing"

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
