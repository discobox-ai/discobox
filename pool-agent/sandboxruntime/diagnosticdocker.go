package sandboxruntime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/client"

	"github.com/discobox-ai/discobox/pkg/sandboxdiagnostic"
)

// describeRecord adds nothing: Docker holds what this runtime knows of a
// container, and is asked with the rest of the provider's view.
func (r *DockerSandboxRuntime) describeRecord(string, *sandboxdiagnostic.Pool) error { return nil }

// recordRefusalDiagnostic keeps nothing: only a machine records what refuses
// every start.
func (r *DockerSandboxRuntime) recordRefusalDiagnostic(string, string) error { return nil }

// describeProvider is Docker's view of the sandbox's container, and the end of
// its log.
func (r *DockerSandboxRuntime) describeProvider(ctx context.Context, sandboxID string) (sandboxdiagnostic.Provider, error) {
	var provider sandboxdiagnostic.Provider
	sb, err := r.GetSandbox(ctx, sandboxID)
	if errors.Is(err, ErrNotFound) {
		return provider, errors.New("Docker has no container of this discobox") //nolint:staticcheck // Docker is a name.
	}
	if err != nil {
		return provider, err
	}
	provider.ID = sb.ID
	inspected, err := r.client.ContainerInspect(ctx, sb.ID, client.ContainerInspectOptions{})
	if err != nil {
		return provider, err
	}
	inspect := inspected.Container
	provider.Name = inspect.Name
	if state := inspect.State; state != nil {
		provider.State = string(state.Status)
		provider.Failure = state.Error
		provider.OOMKilled = &state.OOMKilled
		if !state.Running {
			code := int64(state.ExitCode)
			provider.ExitCode = &code
			if finished, err := time.Parse(time.RFC3339Nano, state.FinishedAt); err == nil && !finished.IsZero() {
				provider.FinishedAt = &finished
			}
		}
	}
	provider.LogTail = r.containerLogTail(ctx, inspect)
	return provider, nil
}

// guestCommands runs commands in the sandbox's container as root.
func (r *DockerSandboxRuntime) guestCommands(ctx context.Context, sandboxID string) (guestCommand, error) {
	sb, err := r.GetSandbox(ctx, sandboxID)
	if err != nil {
		return nil, fmt.Errorf("the discobox cannot be asked: %w", err)
	}
	if sb.Status != StatusRunning {
		return nil, fmt.Errorf("the discobox cannot be asked: it is %s", sb.Status)
	}
	return func(ctx context.Context, argv []string, stdout, stderr io.Writer) (int, error) {
		return r.execInContainer(ctx, sb.ID, argv, stdout, stderr)
	}, nil
}

func (r *DockerSandboxRuntime) execInContainer(ctx context.Context, containerID string, argv []string, stdout, stderr io.Writer) (int, error) {
	created, err := r.client.ExecCreate(ctx, containerID, client.ExecCreateOptions{User: "0", Cmd: argv, AttachStdout: true, AttachStderr: true})
	if err != nil {
		return -1, err
	}
	attached, err := r.client.ExecAttach(ctx, created.ID, client.ExecAttachOptions{})
	if err != nil {
		return -1, err
	}
	defer attached.Close()
	// The stream is a hijacked connection, which the context does not end.
	stop := context.AfterFunc(ctx, attached.Close)
	defer stop()
	if _, err := stdcopy.StdCopy(stdout, stderr, attached.Reader); err != nil {
		if ctx.Err() != nil {
			return -1, ctx.Err()
		}
		return -1, err
	}
	inspected, err := r.client.ExecInspect(ctx, created.ID, client.ExecInspectOptions{})
	if err != nil {
		return -1, err
	}
	return inspected.ExitCode, nil
}
