package proxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/discobox-ai/discobox/pkg/fsdurable"
	"golang.org/x/crypto/ssh"
)

const sshCAName = "ssh-ca"

// sshCAPaths are where a bundle in dir keeps its SSH CA: the OpenSSH private
// key, and its public half in authorized_keys form.
func sshCAPaths(dir string) (keyPath, publicPath string) {
	key := filepath.Join(dir, sshCAName)
	return key, key + ".pub"
}

// ensureSSHCA creates or loads the pool's SSH CA, the key every host
// certificate the proxy presents to a terminated SSH session is signed with
// (ADR 26-12-12-398 §5). A sandbox trusts its public half as
// "@cert-authority *". Unlike the X.509 CAs it has no validity of its own, so
// it is never reissued: a new one would be refused by every running sandbox
// until its runtime config caught up.
func ensureSSHCA(dir string) (ssh.Signer, error) {
	keyPath, publicPath := sshCAPaths(dir)
	data, err := os.ReadFile(keyPath)
	if errors.Is(err, fs.ErrNotExist) {
		_, key, genErr := ed25519.GenerateKey(rand.Reader)
		if genErr != nil {
			return nil, fmt.Errorf("generate SSH CA key: %w", genErr)
		}
		block, marshalErr := ssh.MarshalPrivateKey(key, "Discobox Proxy SSH CA")
		if marshalErr != nil {
			return nil, fmt.Errorf("encode SSH CA key: %w", marshalErr)
		}
		if err := createKeyFileOnce(keyPath, pem.EncodeToMemory(block)); err != nil {
			return nil, fmt.Errorf("write SSH CA key: %w", err)
		}
		// Another proxy of the pool, starting beside this one in a handover,
		// may have created it first: the key at the path is the one both use.
		data, err = os.ReadFile(keyPath)
	}
	if err != nil {
		return nil, fmt.Errorf("read SSH CA key: %w", err)
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return nil, fmt.Errorf("parse SSH CA key: %w", err)
	}
	public := ssh.MarshalAuthorizedKey(signer.PublicKey())
	if current, err := os.ReadFile(publicPath); err != nil || !bytes.Equal(current, public) {
		if err := fsdurable.WriteFile(publicPath, public, 0o644); err != nil {
			return nil, fmt.Errorf("write SSH CA public key: %w", err)
		}
	}
	return signer, nil
}

// createKeyFileOnce links the key at path only if nothing is there yet:
// another proxy of the pool starting beside this one may have made it first.
func createKeyFileOnce(path string, data []byte) error {
	f, err := fsdurable.Create(path, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Discard() }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.CommitNew(); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return nil
}
