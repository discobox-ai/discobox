package upgrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// container is what `docker inspect` says of a container.
type container struct {
	ID    string
	State struct {
		StartedAt string
	}
	Config struct {
		Image string
	}
}

// docker runs the docker command and returns its stdout.
func docker(limit time.Duration, args ...string) (string, error) {
	stdout, _, err := execute(limit, nil, "", "docker", args...)
	return stdout, err
}

// execute runs a command that is not the discobox CLI, which must exit with 0.
// With no env, it has the test's own.
func execute(limit time.Duration, env []string, stdin, name string, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // The test's own arguments.
	var out, errs bytes.Buffer
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = env, strings.NewReader(stdin), &out, &errs, 5*time.Second
	if err = cmd.Run(); err != nil {
		err = fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), errors.Join(err, ctx.Err()), strings.TrimSpace(errs.String()))
	}
	return out.String(), errs.String(), err
}

// findContainer is the one container that the filter finds.
func findContainer(filter string) (container, error) {
	out, err := docker(time.Minute, "ps", "-aq", "--no-trunc", "--filter", filter)
	if err != nil {
		return container{}, err
	}
	ids := strings.Fields(out)
	if len(ids) != 1 {
		return container{}, fmt.Errorf("the containers with %s = %v, want one", filter, ids)
	}
	if out, err = docker(time.Minute, "inspect", ids[0]); err != nil {
		return container{}, err
	}
	var found []container
	if err := json.Unmarshal([]byte(out), &found); err != nil {
		return container{}, fmt.Errorf("docker inspect %s printed %q, want JSON: %w", ids[0], out, err)
	}
	if len(found) != 1 {
		return container{}, fmt.Errorf("docker inspect %s printed %d containers, want one", ids[0], len(found))
	}
	return found[0], nil
}
