//go:build !windows

package endpoint

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// errConnRefused is a refused connection, for ListenerGone.
var errConnRefused error = syscall.ECONNREFUSED

// backlogFull reports a unix socket dial refused because its listener's
// accept backlog is full: Linux fails a non-blocking connect then with EAGAIN,
// and only a listening socket has a backlog, so a server is there. Only a
// unix socket's EAGAIN means that — a TCP connect's means something else — so
// probeEndpoint asks it of no other scheme. macOS refuses a full backlog with
// ECONNREFUSED instead, the same as a socket whose server has exited, so there
// a server that is not even accepting still reads as absent.
func backlogFull(err error) bool {
	return errors.Is(err, syscall.EAGAIN)
}

func endProcessHint(pid int) string {
	return fmt.Sprintf("kill %d", pid)
}

func unknownLockHolderHint(path string) string {
	return fmt.Sprintf("find what has it open with `fuser -v %s` or `lsof %s`, and end it if it is stuck", path, path)
}

// unwritableLockError is the launch lock's failure to open its file at path
// for lack of permission. It names what this user cannot write, the directory
// or the lock file itself, whose it is, and the command that gives it back,
// rather than a bare "open …: permission denied".
//
// Its usual cause is Docker Desktop's WSL integration recreating a bind source
// that a WSL restart wiped as an empty root-owned directory (#1544); a lock file
// left by a run as root is the other. The CLI never repairs either itself (ADR
// 26-12-02-625 §4): something else made it, and taking it back is the user's
// call.
func unwritableLockError(path string, err error) error {
	const wOK = 0x2 // W_OK, which package syscall does not name
	dir := filepath.Dir(path)
	what, target := "directory", dir
	if syscall.Access(dir, wOK) == nil {
		what, target = "file", path
	}
	self := os.Getuid()
	var stat *syscall.Stat_t
	info, statErr := os.Stat(target)
	if statErr == nil {
		stat, _ = info.Sys().(*syscall.Stat_t)
	}
	if stat == nil {
		return fmt.Errorf("the server startup lock's %s %s is not writable by this user (uid %d): %w", what, target, self, err)
	}
	owner := int(stat.Uid)
	if owner == self {
		return fmt.Errorf("the server startup lock's %s %s is not writable: it is owned by uid %d, this user, without write permission (mode %s); give it back with `chmod u+w %s` and try again: %w",
			what, target, owner, info.Mode().Perm(), target, err)
	}
	name := strconv.Itoa(self)
	if u, lookupErr := user.LookupId(name); lookupErr == nil && u.Username != "" {
		name = u.Username
	}
	fix := fmt.Sprintf("`sudo chown %s %s`", name, target)
	if distro := os.Getenv("WSL_DISTRO_NAME"); distro != "" {
		fix += fmt.Sprintf(", or from Windows `wsl -d %s -u root -- chown %s %s`", distro, name, target)
	}
	return fmt.Errorf("the server startup lock's %s %s is not writable: it is owned by uid %d, not this user (uid %d); give it back with %s and try again: %w",
		what, target, owner, self, fix, err)
}

func setDetachedProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func startUserService(ctx context.Context, opts LaunchOptions, command Command, log io.Writer) (bool, error) {
	if !systemdUserManagerAvailable(ctx) {
		return false, nil
	}
	if missing := groupsAUserUnitWouldLose(ctx); len(missing) > 0 {
		// Declining the manager is otherwise indistinguishable from a machine
		// that has none: the server is simply not a unit here and is on the
		// next box over. The launch log is where an autolaunched server's
		// account of itself already goes, so the decision goes there too,
		// naming the groups that drove it.
		ids := make([]string, 0, len(missing))
		for _, gid := range missing {
			ids = append(ids, strconv.Itoa(gid))
		}
		fmt.Fprintf(log, "starting the server directly rather than as a systemd user unit: the user manager's units do not have group %s, which this process does\n", strings.Join(ids, " "))
		return false, nil
	}
	args := systemdRunArgs(opts, command)
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	// systemd-run copies each variable systemdRunArgs names without a value
	// from its own environment. A later entry wins over the inherited one.
	cmd.Env = append(os.Environ(), opts.Env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		// Said where the launch log already says why a unit was declined,
		// so a systemd-run that refuses the launch (one older than the
		// name-only --setenv=NAME form, say) is not a silent fallback.
		fmt.Fprintf(log, "starting the server directly rather than as a systemd user unit: systemd-run: %v: %s\n", err, strings.TrimSpace(string(out)))
		return false, nil
	}
	return true, nil
}

func systemdUserManagerAvailable(ctx context.Context) bool {
	if _, lookupErr := exec.LookPath("systemd-run"); lookupErr != nil {
		return false
	}
	if _, lookupErr := exec.LookPath("systemctl"); lookupErr != nil {
		return false
	}
	return exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Run() == nil
}

// groupsAUserUnitWouldLose is every group this process holds that a unit
// started by the systemd user manager would not.
//
// A user unit is forked by user@<uid>.service, whose supplementary groups were
// resolved when that manager started and are never refreshed. Someone who joins
// a group afterwards — `usermod -aG docker`, the last step of every Docker
// install — has it in each new shell while the manager, and so every unit it
// starts, does not. The server launched that way then cannot open
// /var/run/docker.sock that the CLI which launched it can, and nothing says so:
// the two processes run as the same user.
//
// A user manager cannot be told to fix this. SupplementaryGroups= is a
// privileged unit setting, so the unit takes the groups it is given. The
// credentials are therefore what decides who starts the server: when systemd
// would drop one, the caller forks the server itself and it inherits the
// caller's.
//
// Asking the manager to run `id` is the only answer that is the unit's own —
// the manager's pid is not addressable and its /proc entry is not a contract.
// It is asked on the caller's deadline and no other: it starts a transient
// unit through the manager startUserService is about to hand the server to —
// and waits it out, which that launch does not — so a budget of its own could
// only decide that a manager too slow to run a unit should be handed the
// server anyway.
//
// Silence is not evidence. A probe that cannot run says nothing about groups,
// and it costs a launch that would have worked, so only a group set that is
// actually missing one of ours diverts the launch.
func groupsAUserUnitWouldLose(ctx context.Context) []int {
	idPath, err := exec.LookPath("id")
	if err != nil {
		return nil
	}
	// --wait --pipe to read the command's own output rather than start a unit
	// and leave, --collect so the transient unit is gone either way.
	out, err := exec.CommandContext(ctx, "systemd-run", "--user", "--quiet", "--collect", "--wait", "--pipe", "--", idPath, "-G").Output()
	if err != nil {
		return nil
	}
	unitGroups := parseGroupIDs(string(out))
	if len(unitGroups) == 0 {
		return nil
	}
	var missing []int
	for _, gid := range processGroupIDs() {
		if !slices.Contains(unitGroups, gid) {
			missing = append(missing, gid)
		}
	}
	return missing
}

// processGroupIDs is every group this process opens a file as: the
// supplementary list plus the effective primary group, which is the one a
// permission check consults and the one a shell entered with `newgrp docker`
// carries the new group in.
func processGroupIDs() []int {
	groups, err := os.Getgroups()
	if err != nil {
		return nil
	}
	return append(groups, os.Getegid())
}

// parseGroupIDs reads the space-separated list `id -G` prints. Output that is
// not that list yields nothing, which the caller reads as no evidence.
func parseGroupIDs(out string) []int {
	fields := strings.Fields(out)
	groups := make([]int, 0, len(fields))
	for _, field := range fields {
		gid, err := strconv.Atoi(field)
		if err != nil {
			return nil
		}
		groups = append(groups, gid)
	}
	return groups
}

func systemdRunArgs(opts LaunchOptions, command Command) []string {
	// The unit appends to the same file the directly-executed child writes, so
	// where a server's output lives does not depend on which of the two ways
	// this machine happened to start it. journald has the same lines, but only
	// for as long as it keeps them and only for someone who knows the unit name.
	args := []string{
		"--user",
		"--collect",
		"--unit=" + userServiceUnitName(opts, command),
		"--property=Description=Discobox local API server",
		"--property=StandardOutput=append:" + opts.logPath(),
		"--property=StandardError=append:" + opts.logPath(),
	}
	// A variable is named, not spelled out: systemd-run takes its value from
	// its own environment, which the launch sets. A value on the command line
	// is readable by every local user in /proc/<pid>/cmdline while
	// systemd-run runs, and some of these are secrets: an encryption
	// provider's token, an OTLP collector's headers. An empty value is the
	// exception, because systemd-run leaves a named variable that is empty
	// unset, and an empty DISCOBOX_CONFIG_FILE means "read no file"; an empty
	// value is no secret.
	for _, entry := range opts.Env {
		name, value, _ := strings.Cut(entry, "=")
		if value == "" {
			args = append(args, "--setenv="+name+"=")
			continue
		}
		args = append(args, "--setenv="+name)
	}
	args = append(args, "--", command.Path)
	args = append(args, command.Args...)
	return args
}
