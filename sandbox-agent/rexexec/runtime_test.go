//go:build linux

package rexexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/discobox-ai/x/shorttmp"

	"github.com/discobox-ai/discobox/pkg/provisionspec"
	"github.com/discobox-ai/discobox/pkg/rexrelay"
)

// fakeControl is rex-server's control socket as admission reads it: a
// welcome, and each block's program pid.
// Each request is handed to before, when given, ahead of its answer.
func fakeControl(t *testing.T, child int, before ...func(method string)) *control {
	t.Helper()
	socket := filepath.Join(shorttmp.Dir(t), "rex.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{controlProtocol}})
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		if _, _, err := conn.Read(ctx); err != nil {
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"welcome"}`)); err != nil {
			return
		}
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var request struct {
				ID     string `json:"id"`
				Method string `json:"method"`
			}
			if err := json.Unmarshal(data, &request); err != nil {
				return
			}
			for _, fn := range before {
				fn(request.Method)
			}
			payload := "{}"
			if request.Method == rexrelay.TerminalCreator+".process" {
				payload = fmt.Sprintf(`{"child":{"pid":%d}}`, child)
			}
			answer := fmt.Sprintf(`{"type":"response","id":%q,"payload":%s}`, request.ID, payload)
			if err := conn.Write(ctx, websocket.MessageText, []byte(answer)); err != nil {
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	ctl, err := dialControl(t.Context(), socket, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ctl.close)
	return ctl
}

// launcherConn is the agent's end of a launcher's connection, the launcher
// being this process.
func launcherConn(t *testing.T) net.Conn {
	t.Helper()
	socket := filepath.Join(shorttmp.Dir(t), "launch.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	var dialer net.Dialer
	client, err := dialer.DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	conn, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// A launcher is admitted, and adopted into its run's scope, only when it is
// in rex-server's control group and is the program of the block its launch
// opened: anything else that reaches the socket gets no spec.
func TestAdmitOnlyTheBlocksOwnLauncher(t *testing.T) {
	self := os.Getpid()
	for _, tc := range []struct {
		name    string
		inGroup bool
		child   int
		refused string
	}{
		{name: "rex's launcher", inGroup: true, child: self},
		{name: "outside rex's group", inGroup: false, child: self, refused: "is not rex-server's"},
		{name: "not the block's program", inGroup: true, child: self + 1, refused: "is not the program of block"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				adopted []string
			)
			r := New(Config{
				Socket:     "/run/rex.sock",
				InRexGroup: func(pid int) bool { return tc.inGroup && pid == self },
				Adopt: func(_ context.Context, unit string, pid int) error {
					mu.Lock()
					defer mu.Unlock()
					adopted = append(adopted, unit)
					if pid != self {
						t.Errorf("adopted pid %d", pid)
					}
					return nil
				},
			})
			r.current = &session{ctl: fakeControl(t, tc.child), id: "session-1"}
			p := &pending{spec: LaunchSpec{ExecID: "ex_1", Unit: "discobox-exec-ex_1.scope"}, block: "block-1"}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			spec, _, err := r.admit(ctx, launcherConn(t), p)
			mu.Lock()
			defer mu.Unlock()
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) || len(adopted) != 0 {
					t.Fatalf("admitted: %v, adopted %q", err, adopted)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(adopted) != 1 || adopted[0] != p.spec.Unit {
				t.Fatalf("adopted %q", adopted)
			}
			if spec.RexSocket != "/run/rex.sock" || spec.RexSession != "session-1" || spec.RexBlock != "block-1" {
				t.Fatalf("spec %+v", spec)
			}
		})
	}
}

// A launcher naming an exec nothing is launching is told so and given no
// spec.
func TestLaunchNamingNoPendingExecIsRefused(t *testing.T) {
	r := New(Config{InRexGroup: func(int) bool { return true }})
	agent, launcher := net.Pipe()
	defer launcher.Close()
	done := make(chan struct{})
	go func() {
		r.handleLaunch(t.Context(), agent)
		close(done)
	}()
	if err := WriteLine(launcher, LaunchHello{ExecID: "ex_none"}); err != nil {
		t.Fatal(err)
	}
	var report LaunchReport
	if err := NewLineReader(launcher).Read(&report); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(report.Error, "no launch of exec ex_none") {
		t.Fatalf("report %+v", report)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was kept")
	}
}

// A terminal waits for a rex feature still installing, and no longer than
// FeatureWait, so that a stalled install does not keep the box without one.
func TestAwaitFeatureIsBounded(t *testing.T) {
	runtime := New(Config{
		Feature: func() (provisionspec.State, bool) { return provisionspec.StatePending, true },
		AwaitFeature: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		},
		FeatureWait: 200 * time.Millisecond,
	})
	if err := runtime.AwaitFeature(t.Context()); err != nil {
		t.Fatalf("after the wait: %v", err)
	}
	// A launch asks again: the bound is one, not one a call.
	began := time.Now()
	if err := runtime.AwaitFeature(t.Context()); err != nil || time.Since(began) >= 100*time.Millisecond {
		t.Fatalf("a second wait took %v: %v", time.Since(began), err)
	}
	if runtime.Accepts(t.Context(), 0, 0, nil) {
		t.Error("ready while the feature is pending")
	}
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := runtime.AwaitFeature(ended); !errors.Is(err, context.Canceled) {
		t.Fatalf("the caller's context ended: %v", err)
	}
}

// Who a launcher is, is the kernel's word: a second report says only why the
// program did not start.
func TestALaunchersSecondReportDoesNotNameTheProgram(t *testing.T) {
	socket := filepath.Join(shorttmp.Dir(t), "launch.sock")
	var config net.ListenConfig
	listener, err := config.Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	r := New(Config{
		InRexGroup: func(int) bool { return true },
		Adopt:      func(context.Context, string, int) error { return nil },
	})
	r.current = &session{ctl: fakeControl(t, os.Getpid()), id: "session-1"}
	p := &pending{spec: LaunchSpec{ExecID: "ex_1", Unit: "discobox-exec-ex_1.scope"}, block: "block-1", blockReady: make(chan struct{}), result: make(chan launchResult, 1)}
	close(p.blockReady)
	r.pending["ex_1"] = p
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			r.handleLaunch(t.Context(), conn)
		}
	}()
	var dialer net.Dialer
	conn, err := dialer.DialContext(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := WriteLine(conn, LaunchHello{ExecID: "ex_1"}); err != nil {
		t.Fatal(err)
	}
	var spec LaunchSpec
	if err := NewLineReader(conn).Read(&spec); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := WriteLine(conn, LaunchReport{Started: &LaunchStarted{PID: 1, Identity: "another's"}}); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case result := <-p.result:
		if started := result.report.Started; started != nil {
			t.Fatalf("a second report named the program: %+v", started)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no result")
	}
}

// With no hold, a start made before rex is up still places by who rex turns
// out to run as, its groups included.
func TestATerminalIsPlacedOnceRexsGroupsAreRead(t *testing.T) {
	r := New(Config{
		Unit:    &deadUnit{},
		Feature: func() (provisionspec.State, bool) { return provisionspec.StateReady, true },
	})
	r.release()
	r.planned = Plan{UID: 1000, GID: 1000}
	accepted := make(chan bool, 1)
	go func() { accepted <- r.Accepts(t.Context(), 1000, 1000, []uint32{27}) }()
	time.Sleep(50 * time.Millisecond)
	// As keepUnit does: the groups, then the session.
	r.mu.Lock()
	r.planned.Groups = []uint32{27}
	r.mu.Unlock()
	r.setSession(&session{id: "session-1"})
	if !<-accepted {
		t.Error("a terminal with rex's own groups went to the shim")
	}
}
