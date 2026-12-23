package secretswatch

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/sharedfile"
)

// The metadata written beside the secrets file is read with it, and follows
// it when it changes (ADR 26-12-03-730).
func TestWatchReadsTheSecretMetadataBesideTheSecrets(t *testing.T) {
	dir := t.TempDir()
	secrets := filepath.Join(dir, "secrets.json")
	metadata := filepath.Join(dir, "metadata.json")
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		// The watcher may hold the file mid-read, which refuses a rename on
		// Windows until the read is done: wait that out, as a writer must.
		if err := sharedfile.Retry(func() error { return os.Rename(path+".tmp", path) }, 0); err != nil {
			t.Fatal(err)
		}
	}
	write(metadata, `{"CLAUDE_CODE_OAUTH_TOKEN":{"scopes":["user:inference"]}}`)
	write(secrets, `{"CLAUDE_CODE_OAUTH_TOKEN":"sentinel"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := Watch(ctx, secrets, metadata, func(err error) { t.Error(err) })
	if got := w.Metadata()["CLAUDE_CODE_OAUTH_TOKEN"].Scopes; len(got) != 1 || got[0] != "user:inference" {
		t.Fatalf("metadata = %v", w.Metadata())
	}
	if got := w.Env()["CLAUDE_CODE_OAUTH_TOKEN"]; got != "sentinel" {
		t.Fatalf("env = %v", w.Env())
	}
	// The watch is set up in the background, so a change made before it is
	// in place is seen only by the backstop: write again until it is seen.
	deadline := time.Now().Add(10 * time.Second)
	for w.Metadata()["CLAUDE_CODE_OAUTH_TOKEN"].SubscriptionType != "max" {
		if time.Now().After(deadline) {
			t.Fatalf("metadata did not follow its file: %v", w.Metadata())
		}
		write(metadata, `{"CLAUDE_CODE_OAUTH_TOKEN":{"scopes":["user:inference","user:profile"],"subscriptionType":"max"}}`)
		time.Sleep(100 * time.Millisecond)
	}
	if err := sharedfile.Retry(func() error { return os.Remove(metadata) }, 0); err != nil {
		t.Fatal(err)
	}
	for w.Metadata() != nil {
		if time.Now().After(deadline) {
			t.Fatalf("metadata outlived its file: %v", w.Metadata())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kqueue stats each new entry in the watched directory, and a temp file
// renamed into place is gone by then: that watch error is not a failure.
func TestVanishedEntryIsNotAWatchError(t *testing.T) {
	gone := &fs.PathError{Op: "lstat", Path: "metadata.json.tmp", Err: fs.ErrNotExist}
	if !vanished(fmt.Errorf("kqueue: %w", gone)) {
		t.Fatal("a vanished entry was reported")
	}
	if vanished(fs.ErrPermission) {
		t.Fatal("a permission error was swallowed")
	}
}

// The secrets directory is not there when the agent starts on a machine whose
// /run is empty at boot. The watcher makes it and watches it rather than
// falling back to polling, and reports nothing.
func TestWatchMakesADirectoryThatIsNotThere(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "discobox", "secrets")
	secrets := filepath.Join(dir, "secrets.json")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := Watch(ctx, secrets, filepath.Join(dir, "metadata.json"), func(err error) { t.Error(err) })
	// Let the watch arm, so the write is an event.
	time.Sleep(200 * time.Millisecond)
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	writeSecrets(t, secrets, `{"TOKEN":"sentinel"}`)
	// Well inside the poll interval: only an event is this quick.
	deadline := time.Now().Add(pollInterval / 2)
	for w.Env()["TOKEN"] != "sentinel" {
		if time.Now().After(deadline) {
			t.Fatalf("env = %v", w.Env())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Reload has what the files say by the time it returns, with no event.
func TestReloadReadsTheFilesNow(t *testing.T) {
	secrets := filepath.Join(t.TempDir(), "secrets.json")
	w := &Watcher{path: secrets, metadataPath: secrets + ".metadata"}
	writeSecrets(t, secrets, `{"TOKEN":"sentinel"}`)
	w.Reload()
	if got := w.Env()["TOKEN"]; got != "sentinel" {
		t.Fatalf("env = %v", w.Env())
	}
}

// writeSecrets replaces path as the intake does, by a rename.
func writeSecrets(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path+".tmp", []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sharedfile.Retry(func() error { return os.Rename(path+".tmp", path) }, 0); err != nil {
		t.Fatal(err)
	}
}
