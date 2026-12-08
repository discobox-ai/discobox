package docker

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
	"github.com/discobox-ai/discobox/server/providers/dockerworker"
)

const dockerIntegrationEnv = "DISCOBOX_DOCKER_INTEGRATION"

// TestDockerIntegrationPoolConsole covers the console end to end on a real
// daemon: a command runs in the host's namespaces over pipes, with stdout and
// stderr apart and its exit status reported, its container is gone once it is
// closed, a console with no command is refused, and pool teardown removes the
// persistent console an earlier release kept.
//
// It deliberately does not create a pool runtime first. A console must open on
// a host whose pool never came up, which is the case an operator opens one for.
func TestDockerIntegrationPoolConsole(t *testing.T) {
	if os.Getenv(dockerIntegrationEnv) != "1" {
		t.Skipf("set %s=1 to run Docker integration tests", dockerIntegrationEnv)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	image := os.Getenv("DISCOBOX_CONSOLE_TEST_IMAGE")
	if image == "" {
		image = "public.ecr.aws/docker/library/ubuntu:resolute-20261105.1@sha256:d66b366dac61b575bee2aef07e9c26e8070096fbe84a3d4d3eb0da069b5d76db"
	}
	driver, err := NewLocalDriver(ctx, "", defaultAgentPort)
	if err != nil {
		t.Fatalf("new local driver: %v", err)
	}
	t.Cleanup(func() { _ = driver.Close() })
	engine, err := dockerworker.New(dockerworker.Config{ControlPlaneURL: "http://control.example", SandboxBaseImage: image}, driver)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { _ = engine.Close() })

	project := &model.Project{ID: "project-" + uuid.NewString()}
	provider := &model.SandboxProviderInstance{ID: "provider-" + uuid.NewString(), ProjectID: project.ID}
	pool := &model.Pool{ID: "pool-" + uuid.NewString(), ProjectID: project.ID, PoolManifest: model.PoolManifest{Name: "pool", ProviderInstanceID: provider.ID}}

	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		t.Fatalf("new docker client: %v", err)
	}
	t.Cleanup(func() { _ = dockerClient.Close() })
	consoleLabels := map[string]string{dockerworker.LabelPoolConsole: "true", agentcontainers.LabelPool: pool.ID}
	listConsoles := func(ctx context.Context) []string {
		t.Helper()
		list, err := dockerClient.ContainerList(ctx, client.ContainerListOptions{All: true, Filters: make(client.Filters).Add("label", dockerworker.LabelPoolConsole+"=true").Add("label", agentcontainers.LabelPool+"="+pool.ID)})
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, c := range list.Items {
			ids = append(ids, c.ID)
		}
		return ids
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		for _, id := range listConsoles(cleanupCtx) {
			_, _ = dockerClient.ContainerRemove(cleanupCtx, id, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
		}
	})

	if _, err := engine.OpenConsole(ctx, provider, pool, sandbox.ConsoleOptions{}); err == nil {
		t.Fatal("a console with no command opened; there is no interactive shell")
	}

	// The host's PID 1 is in the console's namespace, and its root and Docker
	// socket are in place.
	command, err := engine.OpenConsole(ctx, provider, pool, sandbox.ConsoleOptions{Command: []string{"/bin/bash", "-c", `if test -t 0 || test -t 1; then echo terminal; fi; cat; printf error >&2; test -d /host/etc && test -S /var/run/docker.sock && test "$(readlink /proc/1/ns/pid)" = "$(readlink /proc/self/ns/pid)" || exit 99; exit 37`}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(command, "input\n"); err != nil {
		t.Fatal(err)
	}
	if err := command.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	errorOutput := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(command.Stderr())
		errorOutput <- string(b)
	}()
	output, err := io.ReadAll(command)
	if err != nil {
		t.Fatal(err)
	}
	if stderr := <-errorOutput; string(output) != "input\n" || stderr != "error" {
		t.Fatalf("stdout=%q stderr=%q, want the input back on stdout, error on stderr, and no terminal", output, stderr)
	}
	if code, err := command.Wait(ctx); err != nil || code != 37 {
		t.Fatalf("Wait=%d %v", code, err)
	}
	_ = command.Close()
	if left := listConsoles(ctx); len(left) != 0 {
		t.Fatalf("%d console containers left after the command closed", len(left))
	}

	// With no terminal, Ctrl-C reaches the command as a signal: to its whole
	// process group, as a terminal's would, so a script waiting on a
	// pipeline stops too rather than outliving its children. Bash waiting on
	// a foreground child that ignored nothing carries on past a SIGINT sent
	// to it alone, and would print "after".
	for _, command := range [][]string{{"sleep", "60"}, {"bash", "-c", "sleep 60 | cat; echo after"}} {
		following, err := engine.OpenConsole(ctx, provider, pool, sandbox.ConsoleOptions{Command: command})
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, following.Stderr()) }()
		// Signal the command once it is running, not its container's start.
		time.Sleep(500 * time.Millisecond)
		if err := following.Signal(ctx, "INT"); err != nil {
			t.Fatalf("%q: %v", command, err)
		}
		output, err := io.ReadAll(following)
		if err != nil {
			t.Fatal(err)
		}
		if code, err := following.Wait(ctx); err != nil || code != 130 || len(output) != 0 {
			t.Fatalf("%q: Wait after INT = %d %v, output %q, want 130 and nothing", command, code, err, output)
		}
		_ = following.Close()
	}
	// A name the protocol does not carry is refused, not passed to the daemon.
	unknown, err := engine.OpenConsole(ctx, provider, pool, sandbox.ConsoleOptions{Command: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := unknown.Signal(ctx, "USR1"); err == nil {
		t.Fatal("Signal(USR1) = nil, want it refused")
	}
	_ = unknown.Close()

	// A host upgraded from a release that kept a persistent console still has
	// it, and a command whose cleanup never ran leaves its container; pool
	// teardown removes both, by their labels.
	for _, name := range []string{"discobox-console-" + pool.ID, ""} {
		if _, err := dockerClient.ContainerCreate(ctx, client.ContainerCreateOptions{Name: name, Config: &container.Config{Image: image, Cmd: []string{"sleep", "infinity"}, Labels: consoleLabels}}); err != nil {
			t.Fatalf("create a console container left behind: %v", err)
		}
	}
	if err := engine.RemovePool(ctx, project, provider, pool); err != nil {
		t.Fatalf("remove pool: %v", err)
	}
	if left := listConsoles(ctx); len(left) != 0 {
		t.Fatalf("%d console containers survived pool teardown", len(left))
	}
}
