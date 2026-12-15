package dockerworker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

func testConsolePool() *model.Pool {
	return &model.Pool{ID: "pool-1", ProjectID: "project-1"}
}

// The console exists to look at the host the way the host sees itself, so every
// namespace is the host's and the host filesystem and Docker socket are both in
// place. A console missing any of these is a console that cannot answer the
// questions it is opened for.
func TestConsoleHostConfigSharesTheHost(t *testing.T) {
	engine := newTestEngine(t, Config{})
	hostConfig := engine.consoleHostConfig()

	if !hostConfig.Privileged {
		t.Fatal("console is not privileged")
	}
	if hostConfig.PidMode != "host" || hostConfig.IpcMode != container.IPCModeHost ||
		hostConfig.UTSMode != "host" || hostConfig.NetworkMode != "host" ||
		hostConfig.CgroupnsMode != container.CgroupnsModeHost {
		t.Fatalf("console namespaces = pid %q ipc %q uts %q net %q cgroup %q",
			hostConfig.PidMode, hostConfig.IpcMode, hostConfig.UTSMode, hostConfig.NetworkMode, hostConfig.CgroupnsMode)
	}

	var hostRoot, socket *mount.Mount
	for i := range hostConfig.Mounts {
		switch hostConfig.Mounts[i].Target {
		case consoleHostRoot:
			hostRoot = &hostConfig.Mounts[i]
		case dockerSocketPath:
			socket = &hostConfig.Mounts[i]
		}
	}
	if hostRoot == nil || hostRoot.Source != "/" || hostRoot.Type != mount.TypeBind {
		t.Fatalf("host root mount = %#v", hostRoot)
	}
	// Propagation stays at the daemon default: a stock host mounts / privately,
	// and asking for rslave there fails the container outright.
	if hostRoot.BindOptions != nil && hostRoot.BindOptions.Propagation != "" {
		t.Fatalf("host root propagation = %q, want the daemon default", hostRoot.BindOptions.Propagation)
	}
	if socket == nil || socket.Source != dockerSocketPath {
		t.Fatalf("docker socket mount = %#v", socket)
	}
}

// The console runs the pool image but not the pool agent: the image's
// entrypoint and healthcheck belong to the agent, and a console that inherited
// them would run an agent instead of the operator's command. It has no
// terminal: the command's stdin is a pipe, closed once, and its output keeps
// stdout and stderr apart.
func TestConsoleConfigRunsTheCommandNotTheAgent(t *testing.T) {
	engine := newTestEngine(t, Config{SandboxBaseImage: "pool-image"})
	config := engine.consoleConfig(&model.SandboxProviderInstance{ID: "provider-1"}, testConsolePool(), "pool-image")

	if config.Image != "pool-image" {
		t.Fatalf("image = %q", config.Image)
	}
	if len(config.Entrypoint) != 0 {
		t.Fatalf("entrypoint = %#v, want cleared", config.Entrypoint)
	}
	if config.Healthcheck == nil || len(config.Healthcheck.Test) != 1 || config.Healthcheck.Test[0] != "NONE" {
		t.Fatalf("healthcheck = %#v", config.Healthcheck)
	}
	if config.Tty || !config.OpenStdin || !config.StdinOnce {
		t.Fatalf("tty = %v, openStdin = %v, stdinOnce = %v", config.Tty, config.OpenStdin, config.StdinOnce)
	}
	if config.WorkingDir != consoleHostRoot {
		t.Fatalf("workingDir = %q", config.WorkingDir)
	}
}

// Pool runtime drift detection reconciles and removes containers labeled as
// pool agents. The console carries the pool's identity but must never carry
// that label, or the watcher would treat an operator's shell as a pool runtime.
func TestConsoleLabelsAreNotPoolAgentLabels(t *testing.T) {
	engine := newTestEngine(t, Config{})
	labels := engine.consoleLabels(&model.SandboxProviderInstance{ID: "provider-1"}, testConsolePool())

	if _, ok := labels[LabelPoolAgent]; ok {
		t.Fatalf("console carries the pool-agent label: %v", labels)
	}
	if labels[LabelPoolConsole] != "true" || labels[agentcontainers.LabelPool] != "pool-1" ||
		labels[agentcontainers.LabelProject] != "project-1" || labels[LabelProviderInstanceID] != "provider-1" {
		t.Fatalf("console labels = %v", labels)
	}
}

// unansweredAttachDaemon is a Docker daemon that creates a console command's
// container, and takes every attach's connection and never answers it.
func unansweredAttachDaemon(t *testing.T, cancel context.CancelFunc) (*client.Client, <-chan error) {
	t.Helper()
	released := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Api-Version", "1.45")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/_ping"):
			w.WriteHeader(http.StatusOK)
		case strings.HasSuffix(path, "/attach"):
			conn, buf, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			stop := context.AfterFunc(t.Context(), func() { _ = conn.Close() })
			defer stop()
			cancel()
			_, err = io.Copy(io.Discard, buf)
			released <- err
		case strings.HasSuffix(path, "/containers/create"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "command-1"})
		case strings.Contains(path, "/images/") && strings.HasSuffix(path, "/json"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "sha256:worker-image"})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)
	cli, err := client.New(client.WithHost("tcp://"+strings.TrimPrefix(server.URL, "http://")), client.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	return cli, released
}

// A daemon that takes a console command's attach and never answers it does
// not hold the command past its context.
func TestConsoleAttachEndsWithItsContextWhenNeverAnswered(t *testing.T) {
	engine := newTestEngine(t, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli, released := unansweredAttachDaemon(t, cancel)
	lease := NewDockerClientLease(cli, DaemonElsewhere, func() {})
	done := make(chan error, 1)
	go func() {
		_, err := engine.runConsoleCommand(ctx, lease, &model.SandboxProviderInstance{ID: "provider-1"}, testConsolePool(), sandbox.ConsoleOptions{Command: []string{"true"}})
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("console attach = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("console attach did not return within 5s")
	}
	select {
	case err := <-released:
		if err != nil {
			t.Errorf("reading attach connection: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("client did not close the attach connection")
	}
}

// A console with neither a command nor a terminal is refused before the
// host's daemon is reached: it would have nothing to run.
func TestOpenConsoleRefusesNoCommand(t *testing.T) {
	engine := newTestEngine(t, Config{})
	if _, err := engine.OpenConsole(t.Context(), nil, testConsolePool(), sandbox.ConsoleOptions{}); err == nil {
		t.Fatal("OpenConsole with no command succeeded")
	}
}

// A signal the attach protocol does not name is refused before anything asks
// the daemon, as the sandbox agent and a vm pool refuse it, rather than
// passed through to whatever the daemon takes.
func TestConsoleSignalRefusesANameTheProtocolDoesNotCarry(t *testing.T) {
	session := &consoleSession{}
	for _, name := range []string{"USR1", "WINCH", "SIGINT", ""} {
		if err := session.Signal(t.Context(), name); err == nil {
			t.Errorf("Signal(%q) = nil, want it refused", name)
		}
	}
}
