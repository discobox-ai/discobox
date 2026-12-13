//go:build linux

package bridge_test

import (
	"bufio"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/proxy/bridge"
)

// shortDir is a directory short enough for a Unix socket's path.
func shortDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bs")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// The SSH personality's socket is in a directory only its owner may enter,
// and a socket a previous run left is replaced rather than refused: what keeps
// everyone else out is the directory, whatever mode it had before.
func TestSocketListensInADirectoryOnlyItsOwnerEnters(t *testing.T) {
	socket := bridge.Socket{Path: filepath.Join(shortDir(t), "ssh", "socks.sock"), UID: os.Getuid(), GID: os.Getgid()}
	if err := os.Mkdir(filepath.Dir(socket.Path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(socket.Path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := socket.Listen(context.Background())
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer listener.Close()
	info, err := os.Stat(filepath.Dir(socket.Path))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("socket directory mode = %v, want 0700", info.Mode().Perm())
	}
	info, err = os.Lstat(socket.Path)
	if err != nil || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket = %v, %v", info, err)
	}
	// Connecting takes write permission on the socket, so it is its owner's.
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != socket.UID || info.Mode().Perm()&0o200 == 0 {
		t.Fatalf("socket %v is not its owner's to connect to", info)
	}

	link := bridge.Socket{Path: filepath.Join(shortDir(t), "link", "socks.sock")}
	if err := os.Symlink(t.TempDir(), filepath.Dir(link.Path)); err != nil {
		t.Fatal(err)
	}
	if listener, err := link.Listen(context.Background()); err == nil {
		_ = listener.Close()
		t.Fatal("listened in a directory that is a link")
	}
	if _, err := (bridge.Socket{Path: "relative/socks.sock"}).Listen(context.Background()); err == nil {
		t.Fatal("listened on a relative path")
	}
}

// One forwarder serves its loopback port and the SSH personality's socket at
// once, both to the pool, and Close stops both.
func TestForwarderServesItsPortAndASocket(t *testing.T) {
	forwarder := newLifecycleForwarder(t)
	socket := bridge.Socket{Path: filepath.Join(shortDir(t), "ssh", "socks.sock"), UID: os.Getuid(), GID: os.Getgid()}
	listener, err := socket.Listen(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 2)
	go func() { served <- forwarder.ListenAndServe() }()
	var port net.Addr
	for port == nil {
		time.Sleep(10 * time.Millisecond)
		port = forwarder.Addr()
	}
	go func() { served <- forwarder.Serve(listener) }()
	for _, dial := range [][2]string{{"tcp", port.String()}, {"unix", socket.Path}} {
		var dialer net.Dialer
		conn, err := dialer.DialContext(context.Background(), dial[0], dial[1])
		if err != nil {
			t.Fatalf("dial %s: %v", dial[0], err)
		}
		line, err := bufio.NewReader(conn).ReadString('\n')
		_ = conn.Close()
		if err != nil || !strings.HasPrefix(line, "sandbox-1 ") {
			t.Fatalf("over %s the pool answered %q, %v", dial[0], line, err)
		}
	}
	if err := forwarder.Close(); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-served; err != nil {
			t.Fatalf("Serve after Close = %v", err)
		}
	}
}
