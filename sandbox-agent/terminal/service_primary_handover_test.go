package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/discobox-ai/discobox/sandbox-agent/config"
	"github.com/discobox-ai/discobox/sandbox-agent/execs"
	"github.com/discobox-ai/x/shorttmp"
)

// waitingShimUnits binds a shim that, like the real one, reports starting until
// it is told to start. A unit outlives the agent that started it, so two
// agents in one test share this value.
type waitingShimUnits struct {
	fakeUnits
	mu    sync.Mutex
	shims map[string]*http.Server
	// failStops is how many stops fail before one succeeds.
	failStops int
}

func (f *waitingShimUnits) Start(ctx context.Context, req execs.StartRequest) (execs.StartResult, error) {
	result, err := f.fakeUnits.Start(ctx, req)
	if err != nil {
		return result, err
	}
	ln, err := new(net.ListenConfig).Listen(ctx, "unix", req.SocketPath)
	if err != nil {
		return result, err
	}
	var mu sync.Mutex
	status := map[string]any{"id": req.ID, "status": execs.StatusStarting}
	mux := http.NewServeMux()
	mux.HandleFunc("/start", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		status["status"] = execs.StatusRunning
		status["startedAt"] = time.Now().UTC()
		_ = json.NewEncoder(w).Encode(status)
	})
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(status)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	f.mu.Lock()
	f.shims[req.Unit] = server
	f.mu.Unlock()
	go func() { _ = server.Serve(ln) }()
	return result, nil
}

func (f *waitingShimUnits) Stop(_ context.Context, unit string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failStops > 0 {
		f.failStops--
		return errors.New("stop failed")
	}
	if server, ok := f.shims[unit]; ok {
		delete(f.shims, unit)
		return server.Close()
	}
	return nil
}

func (f *waitingShimUnits) Status(_ context.Context, unit string) (execs.UnitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.shims[unit]; !ok {
		return execs.UnitStatus{Unit: unit, Status: execs.StatusExited}, nil
	}
	return execs.UnitStatus{Unit: unit, Loaded: true, Active: true, Status: execs.StatusRunning}, nil
}

// An agent replaced between creating the primary terminal and starting it
// leaves a starting record, with its shim waiting or already gone. No launch is
// in flight in the new agent, so its boot launch must bring that terminal up.
func TestEnsurePrimaryLaunchesAPrimaryTheLastAgentLeftStarting(t *testing.T) {
	for name, tc := range map[string]struct {
		shimAlive bool
		failStops int
	}{
		"shim waiting":       {shimAlive: true},
		"unit gone":          {},
		"a stop fails first": {shimAlive: true, failStops: 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := shorttmp.Dir(t)
			units := &waitingShimUnits{shims: map[string]*http.Server{}}
			t.Cleanup(func() {
				for _, server := range units.shims {
					_ = server.Close()
				}
			})
			newAgent := func() *Service {
				manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
					WorkingRoot: dir,
					RuntimeDir:  filepath.Join(dir, "rt"),
					Env:         map[string]string{"PATH": "/usr/bin"},
					Units:       units,
				})
				if err != nil {
					t.Fatalf("new exec manager: %v", err)
				}
				svc, err := NewService(ServiceConfig{
					Execs:       manager,
					WorkingRoot: dir,
					RuntimeDir:  filepath.Join(dir, "rt"),
					Harness:     config.Harness{ID: "codex", Command: []string{"codex"}, RelaunchCommand: []string{"codex", "resume"}},
					Units:       units,
					Installer:   &noopInstaller{},
				})
				if err != nil {
					t.Fatalf("new service: %v", err)
				}
				return svc
			}

			// The last agent got as far as creating the terminal.
			created, err := newAgent().Create(ctx, testCaller, CreateRequest{primary: true})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			if !tc.shimAlive {
				if err := units.Stop(ctx, created.Unit); err != nil {
					t.Fatalf("stop unit: %v", err)
				}
			}
			units.failStops = tc.failStops

			next := newAgent()
			if err := next.EnsurePrimary(ctx, nil); err != nil {
				t.Fatalf("EnsurePrimary: %v", err)
			}
			got, ok := next.CurrentPrimary(ctx)
			if !ok || got.ID != created.ID {
				t.Fatalf("primary = %q (found %v), want %q", got.ID, ok, created.ID)
			}
			if got.Status != execs.StatusRunning {
				t.Fatalf("primary status = %q after the new agent's launch, want %q", got.Status, execs.StatusRunning)
			}
		})
	}
}

// The last agent took the boot's wakes into the launch it did not finish, so
// the launch that replaces it carries them.
func TestAPrimaryLeftStartingKeepsItsWakes(t *testing.T) {
	for name, shimAlive := range map[string]bool{"shim waiting": true, "unit gone": false} {
		t.Run(name, func(t *testing.T) { leftPrimaryKeepsItsWakes(t, shimAlive) })
	}
}

func leftPrimaryKeepsItsWakes(t *testing.T, shimAlive bool) {
	ctx := context.Background()
	dir := shorttmp.Dir(t)
	units := &waitingShimUnits{shims: map[string]*http.Server{}}
	t.Cleanup(func() {
		for _, server := range units.shims {
			_ = server.Close()
		}
	})
	newAgent := func() *Service {
		manager, err := execs.NewManagerWithConfig(execs.ManagerConfig{
			WorkingRoot: dir,
			RuntimeDir:  filepath.Join(dir, "rt"),
			Env:         map[string]string{"PATH": "/usr/bin"},
			Units:       units,
		})
		if err != nil {
			t.Fatalf("new exec manager: %v", err)
		}
		svc, err := NewService(ServiceConfig{
			Execs:       manager,
			WorkingRoot: dir,
			RuntimeDir:  filepath.Join(dir, "rt"),
			Harness:     config.Harness{ID: "codex", Command: []string{"codex"}},
			Units:       units,
			Installer:   &noopInstaller{},
		})
		if err != nil {
			t.Fatalf("new service: %v", err)
		}
		return svc
	}
	created, err := newAgent().Create(ctx, testCaller, CreateRequest{primary: true, Env: map[string]string{WakeEnv: "/wake/one"}})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !shimAlive {
		if err := units.Stop(ctx, created.Unit); err != nil {
			t.Fatalf("stop unit: %v", err)
		}
	}

	next := newAgent()
	if err := next.EnsurePrimary(ctx, nil); err != nil {
		t.Fatalf("EnsurePrimary: %v", err)
	}
	got, _ := next.CurrentPrimary(ctx)
	if got.Env[WakeEnv] != "/wake/one" {
		t.Fatalf("relaunch's %s = %q, want the wakes the last agent took", WakeEnv, got.Env[WakeEnv])
	}
}
