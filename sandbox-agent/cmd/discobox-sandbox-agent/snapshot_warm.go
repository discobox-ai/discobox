package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/discobox-ai/discobox/pkg/agentlayer"
	"github.com/discobox-ai/discobox/pkg/sourcecache"
	"github.com/discobox-ai/discobox/sandbox-agent/boot"
)

func warmSnapshot(ctx context.Context, plan agentlayer.SnapshotPlan) (result error) {
	w := plan.Warm
	if err := boot.PrepareSnapshotAccount(w.Account); err != nil {
		return fmt.Errorf("prepare warm account: %w", err)
	}
	// The checkout is made on the root disk, where the script's in-tree
	// output (node_modules, target/, .direnv) has the disk's room rather than
	// the build's memory, and is removed whole once the script is done
	// (ADR 26-11-23-564 §7 steps 2 and 5): what the image keeps is what the
	// script wrote outside it. Every directory made for it goes too.
	made, err := makeWarmTarget(w.Target, int(*w.Account.UID), int(*w.Account.GID))
	defer func() {
		for _, dir := range made {
			result = errors.Join(result, os.RemoveAll(dir))
		}
	}()
	if err != nil {
		return err
	}
	resolved, err := filepath.EvalSymlinks(w.Target)
	if err != nil || resolved != w.Target {
		return fmt.Errorf("warm target must resolve directly to %s", w.Target)
	}
	run := func(ctx context.Context, command string, args ...string) error {
		//nolint:gosec // Callers use fixed executables and separate, validated arguments.
		cmd := exec.CommandContext(ctx, command, args...)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w", command, err)
		}
		return nil
	}
	origin := (&url.URL{Scheme: "https", Host: sourcecache.PoolOriginsHost,
		Path: "/api/project/" + plan.ProjectID + "/pool/" + plan.PoolID + "/sandboxes/" + plan.ID + "/git-origins/" + agentlayer.WarmSourceSlug + ".git"}).String()
	//nolint:gosec // The plan validates the user and target; the origin is constructed from the build identity.
	clone := exec.CommandContext(ctx, "runuser", "-u", w.Account.Name, "--", "git", "clone", "--no-checkout", "--single-branch", "--no-tags", "--", origin, w.Target)
	clone.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer "+w.OriginToken,
		"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false",
		"GIT_CONFIG_KEY_2=credential.helper", "GIT_CONFIG_VALUE_2=")
	clone.Stdout, clone.Stderr = os.Stderr, os.Stderr
	if err := clone.Run(); err != nil {
		return fmt.Errorf("clone the warm source: %w", err)
	}
	if err := revokeWarmOrigin(ctx, origin, w.OriginToken); err != nil {
		return err
	}
	if err := run(ctx, "runuser", "-u", w.Account.Name, "--", "git", "-C", w.Target, "checkout", "--detach", w.Commit); err != nil {
		return err
	}
	// The transient service owns the script's process group and its working
	// directory. The login shell supplies the same account environment as a box.
	args := []string{"--wait", "--pipe", "--collect", "--quiet", "--uid=" + w.Account.Name, "--working-directory=" + w.Target, "--property=KillMode=control-group"}
	for name := range plan.Env {
		args = append(args, "--setenv="+name)
	}
	args = append(args, "/bin/bash", "-lc", "exec ./.discobox/warm")
	err = run(ctx, "systemd-run", args...)
	if *w.Account.UID != 0 {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		uid := strconv.FormatInt(*w.Account.UID, 10)
		_ = exec.CommandContext(cleanup, "loginctl", "terminate-user", uid).Run()
		//nolint:gosec // uid is a validated numeric id from the warm plan.
		kill := exec.CommandContext(cleanup, "pkill", "-KILL", "-u", uid)
		if stopErr := kill.Run(); stopErr != nil {
			exit := (*exec.ExitError)(nil)
			if !errors.As(stopErr, &exit) || exit.ExitCode() != 1 {
				err = errors.Join(err, stopErr)
			}
		}
	}
	if err != nil {
		return fmt.Errorf("run .discobox/warm: %w", err)
	}
	// Stop containers explicitly before stopping the daemon: live-restore
	// may keep them running across a daemon stop.
	if err := exec.CommandContext(ctx, "systemctl", "is-active", "--quiet", "docker.service").Run(); err == nil {
		ids, err := exec.CommandContext(ctx, "docker", "--host", "unix:///var/run/docker.sock", "ps", "--quiet", "--no-trunc").Output()
		if err != nil {
			return fmt.Errorf("list warm containers: %w", err)
		}
		if running := strings.Fields(string(ids)); len(running) != 0 {
			if err := run(ctx, "docker", append([]string{"--host", "unix:///var/run/docker.sock", "stop", "--"}, running...)...); err != nil {
				return err
			}
		}
		return run(ctx, "systemctl", "stop", "docker.socket", "docker.service")
	}
	return nil
}

func revokeWarmOrigin(ctx context.Context, origin, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, origin, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("revoke the warm source: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("revoke the warm source: HTTP %d", resp.StatusCode)
	}
	return nil
}

// makeWarmTarget makes target, owned by the account, and every missing
// directory above it, and returns the topmost one it made, which removing
// removes the rest. A target that already exists is refused: the image
// would otherwise keep whatever was there.
func makeWarmTarget(target string, uid, gid int) ([]string, error) {
	if _, err := os.Lstat(target); err == nil {
		return nil, fmt.Errorf("warm target %s already exists", target)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	top := target
	for parent := filepath.Dir(top); parent != "/"; parent = filepath.Dir(top) {
		if _, err := os.Lstat(parent); err == nil {
			break
		}
		top = parent
	}
	if err := os.MkdirAll(target, 0o755); err != nil {
		return []string{top}, err
	}
	if err := os.Chown(target, uid, gid); err != nil {
		return []string{top}, err
	}
	return []string{top}, os.Chmod(target, 0o700)
}
