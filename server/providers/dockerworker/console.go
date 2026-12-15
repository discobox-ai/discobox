package dockerworker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pool-agent/agentcontainers"
	"github.com/discobox-ai/discobox/server/internal/model"
	sandbox "github.com/discobox-ai/discobox/server/internal/sandbox"
)

const (
	// consoleHostRoot is where the console sees the pool host's own filesystem.
	// The host is mounted rather than entered so the console keeps its own image
	// — the sandbox base image, which already carries the tools an operator
	// wants and is already on every daemon that hosts a pool.
	consoleHostRoot = "/host"

	// LabelPoolConsole marks a pool host's console container. It is
	// deliberately not LabelPoolAgent: pool runtime drift detection reconciles
	// and removes containers carrying that label, and the console is not a pool
	// runtime.
	LabelPoolConsole = "discobox.pool_console"

	// consoleAgentDir is where a terminal console's container gets the agent
	// copied from the pool's container (placeConsoleAgent): a directory the
	// image has, so the copy needs none made.
	consoleAgentDir = "/tmp"
)

// OpenConsole runs one command in the pool host's administrative console: as
// root in the host's PID, IPC, network, UTS, and cgroup namespaces, with the
// host filesystem at /host and the host's Docker socket in place, over pipes
// with stdout and stderr apart (ADR 26-12-04-307). A terminal is the agent's
// console helper, run as the container's command with the agent copied in
// from the pool's own container (ADR 26-12-11-469 §3).
//
// Each command gets a temporary container of its own, removed when the
// command's stream closes. It runs on the daemon the pool's containers run on,
// reached through the driver's Docker client — which is what makes it useful
// for debugging a backend whose pool agent never came up.
func (e *Engine) OpenConsole(ctx context.Context, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.ConsoleOptions) (sandbox.Stream, error) {
	if pool == nil || strings.TrimSpace(pool.ID) == "" {
		return nil, errors.New("pool is required")
	}
	if len(opts.Command) == 0 && !opts.Terminal {
		return nil, errors.New("a pool console runs a command: none was given")
	}
	lease, err := e.driver.AcquireDockerClient(ctx, pool.ID)
	if err != nil {
		return nil, fmt.Errorf("reach the pool host's Docker daemon: %w", err)
	}
	session, err := e.runConsoleCommand(ctx, lease, provider, pool, opts)
	if err != nil {
		lease.Release()
		return nil, err
	}
	return session, nil
}

func (e *Engine) runConsoleCommand(ctx context.Context, lease *DockerClientLease, provider *model.SandboxProviderInstance, pool *model.Pool, opts sandbox.ConsoleOptions) (*consoleSession, error) {
	cli := lease.Client
	image, err := e.ensureImage(ctx, lease, pool.ID)
	if err != nil {
		return nil, err
	}
	config := e.consoleConfig(provider, pool, image)
	config.Cmd = opts.Command
	poolContainer := ""
	if opts.Terminal {
		if poolContainer, err = consoleAgentSource(ctx, cli, pool.ID); err != nil {
			return nil, err
		}
		config.Cmd = agentlayer.ConsolePTYArgs(consoleAgentDir+"/"+path.Base(agentlayer.AgentPath), opts.Rows, opts.Cols, opts.Command)
	}
	created, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{Config: config, HostConfig: e.consoleHostConfig()})
	if err != nil {
		return nil, fmt.Errorf("create pool console command: %w", err)
	}
	cleanup := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = cli.ContainerRemove(cleanCtx, created.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	}
	if poolContainer != "" {
		if err := placeConsoleAgent(ctx, cli, poolContainer, created.ID); err != nil {
			cleanup()
			return nil, err
		}
	}
	attached, err := cli.ContainerAttach(ctx, created.ID, client.ContainerAttachOptions{Stream: true, Stdin: true, Stdout: true, Stderr: true})
	if err != nil {
		cleanup()
		return nil, err
	}
	if _, err = cli.ContainerStart(ctx, created.ID, client.ContainerStartOptions{}); err != nil {
		attached.Close()
		cleanup()
		return nil, err
	}
	output, outputWriter := io.Pipe()
	stderr, stderrWriter := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(outputWriter, stderrWriter, attached.Reader)
		_ = outputWriter.CloseWithError(err)
		_ = stderrWriter.CloseWithError(err)
	}()
	return &consoleSession{client: cli, lease: lease, containerID: created.ID, attached: attached, output: output, stderr: stderr, cleanup: cleanup}, nil
}

// consoleAgentSource is the pool's container, when it holds the agent its
// provisioning placed: the one a terminal console's helper is copied from. A
// pool with no container, or none with the agent, has no terminal console
// (sandbox.ErrPoolConsoleNoAgent), and a command still runs there.
func consoleAgentSource(ctx context.Context, cli *client.Client, poolID string) (string, error) {
	inspect, err := cli.ContainerInspect(ctx, ContainerName(poolID), client.ContainerInspectOptions{})
	if cerrdefs.IsNotFound(err) {
		return "", fmt.Errorf("pool %s has no container: %w", poolID, sandbox.ErrPoolConsoleNoAgent)
	}
	if err != nil {
		return "", fmt.Errorf("find pool %s's container: %w", poolID, err)
	}
	id := inspect.Container.ID
	stat, err := cli.ContainerStatPath(ctx, id, client.ContainerStatPathOptions{Path: agentlayer.AgentPath})
	if cerrdefs.IsNotFound(err) {
		return "", fmt.Errorf("pool %s's container has no agent: %w", poolID, sandbox.ErrPoolConsoleNoAgent)
	}
	if err != nil {
		return "", fmt.Errorf("find the agent in pool %s's container: %w", poolID, err)
	}
	if !stat.Stat.Mode.IsRegular() {
		return "", fmt.Errorf("pool %s's container's agent is not a file: %w", poolID, sandbox.ErrPoolConsoleNoAgent)
	}
	return id, nil
}

// placeConsoleAgent copies the agent from the pool's container into the
// console's, before it starts, at consoleAgentDir. The daemon resolves the
// agent's current link inside the pool's container, and reads a stopped one's
// filesystem as well as a running one's: a pool whose agent will not stay up
// still has a terminal console.
func placeConsoleAgent(ctx context.Context, cli *client.Client, from, to string) error {
	agent, err := cli.CopyFromContainer(ctx, from, client.CopyFromContainerOptions{SourcePath: agentlayer.AgentPath})
	if err != nil {
		return fmt.Errorf("read the agent from the pool's container: %w", err)
	}
	defer agent.Content.Close()
	if _, err := cli.CopyToContainer(ctx, to, client.CopyToContainerOptions{DestinationPath: consoleAgentDir, Content: agent.Content}); err != nil {
		return fmt.Errorf("place the agent in the pool console's container: %w", err)
	}
	return nil
}

func (e *Engine) consoleConfig(provider *model.SandboxProviderInstance, pool *model.Pool, image string) *container.Config {
	return &container.Config{
		Image:  image,
		Labels: e.consoleLabels(provider, pool),
		// The image's entrypoint is systemd, and a pool's container
		// healthchecks its agent's port; a console runs neither.
		Entrypoint:  []string{},
		Healthcheck: &container.HealthConfig{Test: []string{"NONE"}},
		OpenStdin:   true,
		StdinOnce:   true,
		AttachStdin: true,
		Env: []string{
			"DISCOBOX_POOL_ID=" + pool.ID,
			"DISCOBOX_PROJECT_ID=" + pool.ProjectID,
			"DISCOBOX_HOST_ROOT=" + consoleHostRoot,
		},
		WorkingDir: consoleHostRoot,
	}
}

func (e *Engine) consoleHostConfig() *container.HostConfig {
	socket := cleanAbsPath(e.cfg.DockerSocket)
	if socket == "" {
		socket = dockerSocketPath
	}
	return &container.HostConfig{
		Privileged: true,
		// Every namespace the host has: an operator debugging a backend needs to
		// see the host's processes, its network, and its mounts as the host sees
		// them, not a container's private view of each.
		PidMode:      container.PidMode("host"),
		IpcMode:      container.IPCModeHost,
		UTSMode:      container.UTSMode("host"),
		NetworkMode:  container.NetworkMode("host"),
		CgroupnsMode: container.CgroupnsModeHost,
		CapAdd:       []string{"ALL"},
		SecurityOpt:  []string{"apparmor=unconfined", "seccomp=unconfined", "label=disable"},
		Mounts: []mount.Mount{
			// A recursive bind, at the daemon's default (private) propagation:
			// rslave would show mounts made on the host after the console
			// started, but the daemon refuses it unless / is already shared or
			// slave, which it is not on a stock host or a WSL distro. An
			// operator who needs the host's live mount table has a better tool
			// anyway — the console shares the host PID namespace, so
			// `nsenter -t 1 -a` enters it directly.
			{Type: mount.TypeBind, Source: "/", Target: consoleHostRoot},
			{Type: mount.TypeBind, Source: socket, Target: dockerSocketPath},
		},
		RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyDisabled},
	}
}

func (e *Engine) consoleLabels(provider *model.SandboxProviderInstance, pool *model.Pool) map[string]string {
	labels := make(map[string]string, len(e.cfg.Labels)+6)
	for key, value := range e.cfg.Labels {
		labels[key] = value
	}
	labels[LabelManaged] = "true"
	labels[LabelPoolConsole] = "true"
	labels[agentcontainers.LabelPool] = pool.ID
	labels[agentcontainers.LabelProject] = pool.ProjectID
	if provider != nil {
		labels[LabelProviderInstanceID] = provider.ID
	}
	return labels
}

// removeConsoleContainers removes every console container the pool's host
// still has, by label: a command's whose cleanup never ran (the server died
// mid-command, or the removal failed against the daemon being debugged), and
// the persistent console an earlier release kept running an idle shell, which
// carries the same labels. It is part of pool teardown: no reconcile accounts
// for these containers, and nothing else removes them.
func (e *Engine) removeConsoleContainers(ctx context.Context, cli *client.Client, poolID string) error {
	consoles, err := cli.ContainerList(ctx, client.ContainerListOptions{
		All:     true,
		Filters: make(client.Filters).Add("label", LabelPoolConsole+"=true").Add("label", agentcontainers.LabelPool+"="+poolID),
	})
	if err != nil {
		return err
	}
	for _, console := range consoles.Items {
		if _, err := cli.ContainerRemove(ctx, console.ID, client.ContainerRemoveOptions{Force: true, RemoveVolumes: true}); err != nil && !cerrdefs.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// consoleSession is one console command. It owns the Docker client lease for
// the life of the command, because the hijacked stream is that client's
// connection.
type consoleSession struct {
	client      *client.Client
	lease       *DockerClientLease
	containerID string
	attached    client.ContainerAttachResult
	closeOnce   sync.Once
	output      *io.PipeReader
	stderr      *io.PipeReader
	cleanup     func()
}

func (c *consoleSession) Read(p []byte) (int, error) { return c.output.Read(p) }

func (c *consoleSession) Stderr() io.Reader { return c.stderr }
func (c *consoleSession) CloseWrite() error { return c.attached.CloseWrite() }

func (c *consoleSession) Write(p []byte) (int, error) { return c.attached.Conn.Write(p) }

// consoleSignals is how a console command carries each signal the attach
// protocol names (sandbox-agent/procio's posixDeliveries, ADR 0145 §4): sent
// to the command's process group, so TSTP is carried as STOP, since the
// kernel discards SIGTSTP sent to that group, which is orphaned (its leader's
// parent, the runtime's shim, is in another session).
var consoleSignals = map[string]string{
	"INT":  "INT",
	"TERM": "TERM",
	"KILL": "KILL",
	"HUP":  "HUP",
	"QUIT": "QUIT",
	"CONT": "CONT",
	"TSTP": "STOP",
}

// Signal sends the signal to the command's process group, as a terminal's
// Ctrl-C reaches its foreground group. The runtime starts a container's main
// process as the leader of a session and process group of its own, so the
// group is the command and what it started, and nothing else. ContainerKill
// would reach the leader alone, and a non-interactive bash waiting on a
// pipeline carries on past a SIGINT its children never saw. The kill runs
// in the console container, which shares the host's PID namespace and so
// sees the command's PID as the daemon reports it.
func (c *consoleSession) Signal(ctx context.Context, name string) error {
	signal, ok := consoleSignals[name]
	if !ok {
		return fmt.Errorf("a pool console's command takes no %s signal", name)
	}
	inspect, err := c.client.ContainerInspect(ctx, c.containerID, client.ContainerInspectOptions{})
	if err != nil {
		return err
	}
	state := inspect.Container.State
	if state == nil || !state.Running || state.Pid <= 0 {
		return nil
	}
	code, err := ExecExitCode(ctx, c.client, c.containerID, client.ExecCreateOptions{
		Cmd: []string{"sh", "-c", `kill -s "$0" -- "-$1"`, signal, strconv.Itoa(state.Pid)},
	})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("signal the pool console's command: kill exited %d", code)
	}
	return nil
}

// Wait reports the command's exit code, once its container stops.
func (c *consoleSession) Wait(ctx context.Context) (int, error) {
	result := c.client.ContainerWait(ctx, c.containerID, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case err := <-result.Error:
		return 0, err
	case status := <-result.Result:
		if status.Error != nil && strings.TrimSpace(status.Error.Message) != "" {
			return int(status.StatusCode), errors.New(status.Error.Message)
		}
		return int(status.StatusCode), nil
	}
}

// Close ends the command: its container, still running or not, is removed.
func (c *consoleSession) Close() error {
	c.closeOnce.Do(func() {
		c.attached.Close()
		_ = c.output.Close()
		_ = c.stderr.Close()
		c.cleanup()
		c.lease.Release()
	})
	return nil
}
