package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/serverstage"
	"github.com/discobox-ai/discobox/pkg/teardown"
)

type uninstallPools struct {
	binary   string
	env      []string
	plan     teardown.Plan
	fallback string
}

func (a *App) planUninstallPools(ctx context.Context, entries []uninstallEntry) uninstallPools {
	r := a.serverResolver(nil)
	plan := uninstallPools{env: append(os.Environ(), r.env...)}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	binary, manifest, err := r.choose(ctx)
	if err == nil && manifest != nil {
		if dir, staged := serverstage.Staged(r.stageRoot, *manifest); staged {
			binary = filepath.Join(dir, manifest.Command)
		}
	}
	if binary == "" {
		plan.fallback = "no usable server binary is available locally"
		return plan
	}

	// Old servers treat unknown arguments as a request to start serving.
	// Their version check is safe and cannot be mistaken for this capability.
	data, err := runUninstallServerCommand(ctx, binary, plan.env, nil, nil, "--version", "--capabilities")
	if err != nil || !slices.Contains(strings.Fields(string(data)), teardown.Capability) {
		plan.fallback = "the available server does not support offline teardown"
		return plan
	}
	data, err = runUninstallServerCommand(ctx, binary, plan.env, nil, nil, "teardown", "--dry-run")
	if err == nil {
		err = json.Unmarshal(data, &plan.plan)
	}
	if err != nil {
		plan.fallback = fmt.Sprintf("could not read the server's pool inventory: %v", err)
		return plan
	}
	if !uninstallDeletesDatabase(entries, plan.plan.Database) {
		plan.fallback = "the server database is outside the files being deleted"
		return plan
	}
	plan.binary = binary
	return plan
}

func uninstallDeletesDatabase(entries []uninstallEntry, database string) bool {
	if !filepath.IsAbs(database) {
		return false
	}
	actual, err := filepath.EvalSymlinks(database)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		info, err := os.Lstat(entry.path)
		if err != nil || entry.hostSkill {
			continue
		}
		path, err := filepath.EvalSymlinks(entry.path)
		if err != nil {
			continue
		}
		if info.IsDir() && pathWithin(path, actual) || info.Mode().IsRegular() && samePathOnDisk(path, actual) {
			return true
		}
	}
	return false
}

func (p uninstallPools) apply(ctx context.Context, out io.Writer, entries []uninstallEntry) error {
	if p.binary == "" {
		return nil
	}
	if !uninstallDeletesDatabase(entries, p.plan.Database) {
		return errors.New("the database is no longer inside the files being deleted")
	}
	data, err := json.Marshal(p.plan)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if slices.ContainsFunc(p.plan.Pools, func(pool teardown.Pool) bool { return pool.Daemon != "" }) {
		fmt.Fprintln(out, "Removing the listed Docker pools...")
	}
	var warnings bytes.Buffer
	response, err := runUninstallServerCommand(ctx, p.binary, p.env, bytes.NewReader(data), &warnings, "teardown")
	if err != nil {
		return err
	}
	if warning := strings.TrimSpace(warnings.String()); warning != "" {
		fmt.Fprintln(out, terminalSafe(warning))
	}
	var result teardown.Result
	if err := json.Unmarshal(response, &result); err != nil {
		return fmt.Errorf("read Docker teardown result: %w", err)
	}
	for _, pool := range result.Removed {
		fmt.Fprintf(out, "Removed Docker pool %q (%s)\n", pool.Name, terminalSafe(pool.ID))
	}
	for _, pool := range result.Left {
		fmt.Fprintf(out, "Left Docker pool %q (%s): daemon %q did not answer.\n", pool.Name, terminalSafe(pool.ID), pool.Daemon)
	}
	if len(result.Left) > 0 {
		writeDockerCleanupHelp(out)
	}
	return nil
}

func runUninstallServerCommand(ctx context.Context, binary string, env []string, in io.Reader, stderr *bytes.Buffer, args ...string) ([]byte, error) {
	//nolint:gosec // The resolver selects the user's server or a verified staged binary.
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	cmd.Stdin = in
	if stderr != nil {
		cmd.Stderr = stderr
	}
	data, err := cmd.Output()
	if err != nil && stderr != nil && stderr.Len() > 0 {
		return nil, fmt.Errorf("%w: %s", err, terminalSafe(strings.TrimSpace(stderr.String())))
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return nil, fmt.Errorf("%w: %s", err, terminalSafe(strings.TrimSpace(string(exit.Stderr))))
	}
	return data, err
}

func writeDockerCleanupHelp(out io.Writer) {
	fmt.Fprintln(out, `      To locate remaining containers and networks on the affected Docker daemon:
        docker ps -a --filter label=discobox.vm.managed=true
        docker ps -a --filter label=discobox.sandbox.managed=true
        docker network ls --filter name=discobox-sbnet-
      These lists include all Discobox servers on that daemon.
      For containers and networks you own, use docker rm -fv CONTAINER
      followed by docker network rm NETWORK. Pool state is under
      /var/lib/discobox on the daemon host.`)
}

func (p uninstallPools) writeRemovals(out io.Writer) {
	if p.binary == "" {
		return
	}
	for _, pool := range p.plan.Pools {
		if pool.Daemon == "" {
			continue
		}
		fmt.Fprintf(out, "\n  Docker pool %q (%s) on %q\n", pool.Name, terminalSafe(pool.ID), pool.Daemon)
		fmt.Fprintf(out, "      its pool, console, box and snapshot-build containers (%d boxes recorded), network, volumes, and daemon-side state\n", pool.Boxes)
	}
}

func (p uninstallPools) writeKept(out io.Writer) {
	fmt.Fprintln(out, "\nDocker resources kept:")
	for _, pool := range p.plan.Pools {
		switch {
		case pool.LocalVM:
		case pool.Daemon != "":
			if p.binary == "" {
				fmt.Fprintf(out, "\n  Kept Docker pool %q (%s) on %q\n", pool.Name, terminalSafe(pool.ID), pool.Daemon)
			}
		default:
			fmt.Fprintf(out, "\n  Remote pool %q (%s, %s). Its host may keep running and incurring costs.\n", pool.Name, terminalSafe(pool.ID), terminalSafe(pool.Provider))
		}
	}
	if p.fallback != "" {
		fmt.Fprintf(out, "\n  Docker pool resources will be kept because %s.\n", terminalSafe(p.fallback))
		writeDockerCleanupHelp(out)
	}
	fmt.Fprintln(out, "\n  Docker images are kept. To remove unused Discobox images, run:\n    docker image prune -a --filter label=io.discobox.reclaimable.v1=true")
}
