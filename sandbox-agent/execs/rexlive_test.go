package execs

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/x/shorttmp"
)

// A shell being taken back has its block before its keeper listens. Reading
// the record then must not take the run up: a watch that finds nothing
// listening records an exit, and keeps it.
func TestReadingAStartingRunDoesNotEndIt(t *testing.T) {
	// A unix socket path under t.TempDir is too long for macOS.
	dir := shorttmp.Dir(t)
	rex := rexexec.New(rexexec.Config{InstancePath: filepath.Join(dir, "instance")})
	m := &Manager{rex: rex, rexAttached: map[string]int{}}
	exec := Exec{
		ID: "ex_1", Unit: "discobox-exec-ex_1-g2", Runtime: RuntimeRex, Kept: true,
		Status: StatusStarting, BlockID: "block:1", SocketPath: filepath.Join(dir, "run.sock"),
	}
	m.rexLive(exec)
	// Long enough for a watch that was started to have found no socket.
	time.Sleep(200 * time.Millisecond)

	var config net.ListenConfig
	listener, err := config.Listen(context.Background(), "unix", exec.SocketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	select {
	case <-rex.Done(rexRef(exec)):
		t.Fatal("the run reads as exited, and its program is alive")
	case <-time.After(200 * time.Millisecond):
	}
}
