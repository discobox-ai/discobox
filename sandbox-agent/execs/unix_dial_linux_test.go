package execs

import (
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDialUnixUsesExecSupplementaryGroups(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("changing the helper's user and groups requires root")
	}
	dir, err := os.MkdirTemp("/tmp", "discobox-unix-dial-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// Go may put the test executable behind a root-only build directory.
	// Re-run this test from a path the credential-dropped helper can execute.
	if os.Getenv("DISCOBOX_TEST_UNIX_DIAL_STAGED") == "" {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		binary, err := os.ReadFile(exe)
		if err != nil {
			t.Fatal(err)
		}
		staged := filepath.Join(dir, "execs.test")
		if err := os.WriteFile(staged, binary, 0755); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, staged, "-test.run", "^TestDialUnixUsesExecSupplementaryGroups$")
		cmd.Env = append(os.Environ(), "DISCOBOX_TEST_UNIX_DIAL_STAGED=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("run staged test: %v\n%s", err, out)
		}
		return
	}
	path := filepath.Join(dir, "test.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := os.Chown(path, 0, 23456); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0660); err != nil {
		t.Fatal(err)
	}
	id := int64(65534)
	user := &User{UID: &id, GID: &id}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if conn, err := DialUnix(ctx, user, path); err == nil {
		conn.Close()
		t.Fatal("connected without permission")
	} else if !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected kernel permission denial, got %v", err)
	}

	user.AdditionalGroups = []string{"23456"}
	conn, err := DialUnix(ctx, user, path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := listener.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	peer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := peer.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(peer); err != nil || string(got) != "hello" {
		t.Fatalf("peer read = %q, %v", got, err)
	}
}
