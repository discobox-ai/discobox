//go:build windows

package endpoint

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

// errConnRefused is a refused connection, for ListenerGone. Winsock reports
// it as a code of its own, which syscall.ECONNREFUSED does not match on Windows.
//
// Windows refuses a closed loopback TCP port only after retrying for about two
// seconds, longer than the default probe timeout, so a server gone from an
// http:// endpoint reads as slow and is waited out to the deadline. The local
// default, a named pipe, is reported gone at once (fs.ErrNotExist).
var errConnRefused error = windows.WSAECONNREFUSED

// backlogFull is never so on Windows: a named pipe with no free instance is
// busy, which its dial waits out (see probeEndpoint), and a TCP backlog that
// is full looks like a slow refusal.
func backlogFull(error) bool { return false }

func endProcessHint(pid int) string {
	return fmt.Sprintf("taskkill /PID %d /F, or End task in Task Manager", pid)
}

func unknownLockHolderHint(string) string {
	return "end any other discobox process in Task Manager if it is stuck"
}

// unwritableLockError is the launch lock's failure to open its file at path
// for lack of permission, naming the lock and its directory rather than giving
// a bare "access is denied". Windows has no uid to name; their security
// settings are what to check.
func unwritableLockError(path string, err error) error {
	return fmt.Errorf("the server startup lock %s, or its directory %s, is not writable by this user; check who owns it in its Properties > Security and give this user write access, then try again: %w", path, filepath.Dir(path), err)
}

// setDetachedProcess cuts the launched server loose from the console that
// started it, and gives it one of its own with no window.
//
// This was empty, which was invisible for as long as the autolaunch was
// launching a command that did not exist. A child sharing its parent's console
// is in that console's process group: Ctrl+C in the terminal reaches it, and
// closing the window sends it CTRL_CLOSE_EVENT. A server started in the
// background so it can outlive the command that wanted it must be in neither.
//
// CREATE_NO_WINDOW rather than DETACHED_PROCESS. Both cut the server off from
// the caller's console and differ only in what it has instead: DETACHED_PROCESS
// leaves it with no console at all, CREATE_NO_WINDOW gives it one of its own
// whose window does not exist. That difference is invisible in the server and
// visible in everything it starts, because Windows gives a process that has no
// console a fresh one, window and all, for every console program it runs — and
// the server runs them without meaning to. Resolving a registry credential
// runs whichever docker-credential-*.exe the user's Docker config names, so a
// first start, which inspects one image per built-in harness, put a console
// window on screen for each of them. A child inherits the console it was
// started from, so a windowless one makes all of those windowless too. The
// server's own stdio goes to the launch log either way: the console is for its
// children, not for it.
func setDetachedProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP,
	}
}

func startUserService(context.Context, LaunchOptions, Command, io.Writer) (bool, error) {
	return false, nil
}
