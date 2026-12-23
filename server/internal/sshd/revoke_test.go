package sshd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/discobox-ai/discobox/server/internal/model"
)

// testRecheckInterval stands in for the server's 15-second interval, so a
// test that waits on it runs in milliseconds.
const testRecheckInterval = 50 * time.Millisecond

func requireConnectionEnds(t *testing.T, client *ssh.Client, within time.Duration) {
	t.Helper()
	closed := make(chan error, 1)
	go func() { closed <- client.Wait() }()
	select {
	case <-closed:
	case <-time.After(within):
		t.Fatalf("the SSH connection is still open %s after the key that opened it was removed", within)
	}
}

// requireConnectionOpen checks the connection still answers once a re-check
// has had time to end it.
func requireConnectionOpen(t *testing.T, client *ssh.Client) {
	t.Helper()
	time.Sleep(5 * testRecheckInterval)
	if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Fatalf("the SSH connection ended, want it open: %v", err)
	}
}

// requireHeld waits until the server holds n connections. It registers one
// just after the client's dial returns. Once it is already re-checking another
// connection, a re-check asked for before then can miss the new one.
func requireHeld(t *testing.T, h *testHarness, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.grants.mu.Lock()
		held := len(h.grants.held)
		h.grants.mu.Unlock()
		if held == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server holds %d connections, want %d", held, n)
		}
		time.Sleep(time.Millisecond)
	}
}

func createProjectKey(t *testing.T, h *testHarness, projectID string, signer ssh.Signer) *model.SSHKey {
	t.Helper()
	pub := signer.PublicKey()
	key := &model.SSHKey{
		ProjectID:   projectID,
		PublicKey:   string(ssh.MarshalAuthorizedKey(pub)),
		Fingerprint: ssh.FingerprintSHA256(pub),
		CreatedBy:   "user_enrolled",
	}
	if err := h.server.store.CreateSSHKey(context.Background(), key); err != nil {
		t.Fatalf("create ssh key: %v", err)
	}
	return key
}

// Removing a line from authorized_keys ends the sessions that key opened,
// not only its next handshake. Nothing tells the server the file changed:
// the interval is what finds it.
func TestRemovingAFileKeyEndsItsConnection(t *testing.T) {
	t.Parallel()
	h := newTestHarnessRecheckingEvery(t, testRecheckInterval)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if err := os.WriteFile(filepath.Join(h.server.dataDir, authorizedKeysFileName), nil, 0o600); err != nil {
		t.Fatalf("empty authorized_keys: %v", err)
	}
	requireConnectionEnds(t, client, 5*time.Second)
}

// Deleting a project's SSH key ends the sessions that key opened at once:
// the delete asks for a re-check, as the SSH keys service does, and the
// server's own interval is far longer than the wait.
func TestDeletingAProjectKeyEndsItsConnection(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t)
	signer := newTestSigner(t)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")
	key := createProjectKey(t, h, acme, signer)

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if err := h.server.store.DeleteSSHKey(context.Background(), acme, key.ID); err != nil {
		t.Fatalf("delete ssh key: %v", err)
	}
	h.grants.Recheck()
	requireConnectionEnds(t, client, 5*time.Second)
}

// A connection ends when the grant that admitted it is gone, even if another
// grant would still admit its key: a file grant's principal cannot become a
// project grant's on a live connection.
func TestRemovingAFileKeyEndsItsConnectionWhenTheProjectStillHasIt(t *testing.T) {
	t.Parallel()
	h := newTestHarnessRecheckingEvery(t, testRecheckInterval)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")
	createProjectKey(t, h, acme, signer)

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if err := os.WriteFile(filepath.Join(h.server.dataDir, authorizedKeysFileName), nil, 0o600); err != nil {
		t.Fatalf("empty authorized_keys: %v", err)
	}
	requireConnectionEnds(t, client, 5*time.Second)
}

// Removing another key ends nothing: only the connections whose own grant is
// gone end. The harness keeps the server's interval, so no re-check reads
// authorized_keys while the test is rewriting it.
func TestRemovingAnotherKeyKeepsTheConnection(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t)
	fileSigner, projectSigner, otherSigner := newTestSigner(t), newTestSigner(t), newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, fileSigner, otherSigner)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")
	createProjectKey(t, h, acme, projectSigner)
	other := createProjectKey(t, h, acme, otherSigner)

	fileClient, err := h.dial(sandbox.ID, fileSigner)
	if err != nil {
		t.Fatalf("dial with the file key: %v", err)
	}
	defer fileClient.Close()
	projectClient, err := h.dial(sandbox.ID, projectSigner)
	if err != nil {
		t.Fatalf("dial with the project key: %v", err)
	}
	defer projectClient.Close()
	requireHeld(t, h, 2)

	writeAuthorizedKeys(t, h.server.dataDir, fileSigner)
	if err := h.server.store.DeleteSSHKey(context.Background(), acme, other.ID); err != nil {
		t.Fatalf("delete the other ssh key: %v", err)
	}
	h.grants.Recheck()
	requireConnectionOpen(t, fileClient)
	requireConnectionOpen(t, projectClient)
}

// A re-check that cannot answer ends nothing: an unreadable authorized_keys
// says nothing about whether the key is still in it. The harness keeps the
// server's interval, so no re-check finds the file missing before the
// directory replaces it.
func TestUnreadableAuthorizedKeysEndsNothing(t *testing.T) {
	t.Parallel()
	h := newTestHarness(t)
	signer := newTestSigner(t)
	writeAuthorizedKeys(t, h.server.dataDir, signer)
	acme := createRouteFixtureProject(t, h.server.store, "proj_acme00000000", "Acme")
	sandbox := createRouteFixtureSandbox(t, h.server.store, acme, "devbox")

	client, err := h.dial(sandbox.ID, signer)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	// A directory where the file was reads as an error, not as no keys.
	path := filepath.Join(h.server.dataDir, authorizedKeysFileName)
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove authorized_keys: %v", err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatalf("make authorized_keys unreadable: %v", err)
	}
	h.grants.Recheck()
	requireConnectionOpen(t, client)
}
