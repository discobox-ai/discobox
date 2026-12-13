package bridge

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
)

// Socket is a Unix socket a forwarder serves in a directory only its owner
// may enter. The egress bridge serves one for discobox-ssh-proxy, which
// presents the sandbox's SOCKS credential only there (ADR 26-12-12-398 §5):
// unlike the loopback port, a Unix socket's traffic is not seen by a nested
// container that shares the box's network, and unlike a file it can read, a
// container must be handed the directory to reach it.
type Socket struct {
	// Path is the socket; its directory is the one only UID may enter.
	Path string `json:"path"`
	// UID and GID own the directory: the box's user.
	UID int `json:"uid"`
	GID int `json:"gid"`
}

// Listen makes the socket's directory, the owner's alone (0700), and listens
// on the socket in it, in place of one a previous run left. The directory is
// what keeps everyone else out. The socket is given to the owner too, since
// connecting takes write permission on it, with Lchown: the owner could
// replace the name with a link, and a chmod would follow it.
func (s Socket) Listen(ctx context.Context) (net.Listener, error) {
	if s.Path == "" || !filepath.IsAbs(s.Path) {
		return nil, fmt.Errorf("bridge socket %q: not an absolute path", s.Path)
	}
	dir := filepath.Dir(s.Path)
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	// The directory's parent is root's, so its owner cannot swap it for a
	// link; one that is not a directory was never made here.
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("bridge socket directory %s is not a directory", dir)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Lchown(dir, s.UID, s.GID); err != nil {
		return nil, err
	}
	if err := os.Remove(s.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "unix", s.Path)
	if err != nil {
		return nil, err
	}
	if err := os.Lchown(s.Path, s.UID, s.GID); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}
