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

// docker runs the docker command, which must exit with 0, and returns its
// stdout.
func docker(limit time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...) //nolint:gosec // The test's own arguments.
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w: %s", strings.Join(args, " "), errors.Join(err, ctx.Err()), strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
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
