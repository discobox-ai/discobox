package execs

import (
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/rexexec"
	"github.com/discobox-ai/x/shorttmp"
)

// The launcher sends a watch the run's end before it returns: its exit takes
// the watch socket with it, and a watch that heard only that reads the end
// late, or never when the agent retires the run first. So the end is in the
// watch's connection by the time finishWatches returns, not a watchSpacing
// after it.
func TestTheLauncherSendsAWatchTheEndBeforeItExits(t *testing.T) {
	dir := shorttmp.Dir(t)
	listener, err := listenRunSocket(filepath.Join(dir, "run.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	// No record at RuntimePath reads as the end recorded (exitRecorded).
	l := &rexLauncher{
		spec:     rexexec.LaunchSpec{RuntimePath: filepath.Join(dir, "missing.json")},
		watchers: map[chan struct{}]struct{}{},
	}
	go l.serveWatch(listener)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", filepath.Join(dir, "run.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	reader := rexexec.NewLineReader(conn)
	var first rexexec.WatchUpdate
	if err := reader.Read(&first); err != nil || first.Exited {
		t.Fatalf("first watch line = %+v, %v", first, err)
	}

	l.mu.Lock()
	l.programDone = true
	l.mu.Unlock()
	l.finishWatches()

	// Already sent: a read that finds nothing at once means it was not.
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Millisecond))
	var last rexexec.WatchUpdate
	if err := reader.Read(&last); err != nil || !last.Exited {
		t.Fatalf("after finishWatches the watch read %+v, %v: the end was not sent before the launcher went on to exit", last, err)
	}
}
