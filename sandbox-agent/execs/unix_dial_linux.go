package execs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"golang.org/x/sys/unix"
)

// DialUnix opens the socket with the credentials of an exec for user. When
// the user differs from the agent, the child sends back the connected fd so
// the caller can use the stream directly, including its two half-closes.
func DialUnix(ctx context.Context, user *User, path string) (*net.UnixConn, error) {
	attr, err := AgentSysProcAttr(user)
	if err != nil {
		return nil, err
	}
	if attr.Credential == nil {
		return dialUnix(ctx, path)
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer unix.Close(pair[0])
	child := os.NewFile(uintptr(pair[1]), "unix-dial-child")
	defer child.Close()

	//nolint:gosec // Run this agent's own helper with the socket path as an argument.
	cmd := exec.CommandContext(ctx, exe, UnixDialCommand, path)
	cmd.SysProcAttr = attr
	cmd.ExtraFiles = []*os.File{child}
	cmd.Env = []string{}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("unix socket dial helper: %w: %s", err, oneLine(stderr.String()))
	}

	rights := make([]byte, unix.CmsgSpace(4))
	_, n, _, _, err := unix.Recvmsg(pair[0], nil, rights, unix.MSG_DONTWAIT|unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		return nil, fmt.Errorf("receive Unix socket: %w", err)
	}
	messages, err := unix.ParseSocketControlMessage(rights[:n])
	if err != nil {
		return nil, err
	}
	if len(messages) != 1 {
		return nil, errors.New("expected one Unix socket control message")
	}
	fds, err := unix.ParseUnixRights(&messages[0])
	if err != nil {
		return nil, err
	}
	if len(fds) != 1 {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		return nil, errors.New("expected one Unix socket descriptor")
	}
	file := os.NewFile(uintptr(fds[0]), "forwarded-unix-socket")
	defer file.Close()
	conn, err := net.FileConn(file)
	if err != nil {
		return nil, err
	}
	socket, ok := conn.(*net.UnixConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("dial helper did not return a Unix socket")
	}
	return socket, nil
}

// RunUnixDialHelper runs after the kernel has applied the session credential.
func RunUnixDialHelper(path string) error {
	conn, err := dialUnix(context.Background(), path)
	if err != nil {
		return err
	}
	defer conn.Close()
	file, err := conn.File()
	if err != nil {
		return err
	}
	defer file.Close()
	return unix.Sendmsg(3, []byte{0}, unix.UnixRights(int(file.Fd())), nil, 0)
}

// oneLine flattens a command's complaint into something an error can carry.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
