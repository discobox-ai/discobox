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
	binding := &model.SecretBinding{Use: true, EnvName: model.SSHBindingPrefix + "fixture"}
	if err := checkRawBinding(binding, secret); err == nil {
		t.Fatal("passphrase-protected key was offered to the signing relay")
	}
	binding.EnvName = "SSH_FIXTURE"
	binding.Raw = sandboxconfig.RawDeliveryFile
	if err := checkRawBinding(binding, secret); err != nil {
		t.Fatalf("raw file refused: %v", err)
	}
}
