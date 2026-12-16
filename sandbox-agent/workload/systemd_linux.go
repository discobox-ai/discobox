//go:build linux

package workload

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	sddbus "github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"

	"github.com/discobox-ai/discobox/sandbox-agent/boxcgroup"
)

const (
	procRoot    = "/proc"
	cgroupMount = "/sys/fs/cgroup"

	// callTimeout bounds each conversation with systemd.
	callTimeout = 10 * time.Second

	// unprotectInterval is how often the agent's group is read for children
	// still holding its -1000. A child that ends sooner was too short to
	// matter to a global out-of-memory kill.
	unprotectInterval = time.Second
)

// Apply sets the box's limits when the agent starts (§4): system.slice's
// MemoryMax to the cap, its MemorySwapMax to 0, and TerminalsSlice's
// MemoryMax. They are runtime properties, so a reboot clears them and the
// next start sets them again from the memory it then sees. It returns the
// limits the kernel holds the slices to: a zero Cap is a workload left
// uncapped, as before, which it logs.
func Apply(ctx context.Context, logger *slog.Logger) Limits {
	if _, ok := ownAgentGroup(); !ok {
		logger.Warn("the workload is not capped: the sandbox agent does not run in its own slice", "slice", AgentSlice)
		return Limits{}
	}
	memory := BoxMemory(cgroupMount, procRoot, boxcgroup.SystemdContainerFile)
	limits := Plan(memory)
	if limits.Cap == 0 {
		logger.Info("the workload is not capped: the box is too small for a reserve", "memoryBytes", memory)
		return Limits{}
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	conn, err := sddbus.NewSystemConnectionContext(ctx)
	if err != nil {
		logger.Warn("systemd did not answer to cap the workload", "error", err)
		return enforced(limits, boxcgroup.BoxCgroupRoot(cgroupMount, procRoot), logger)
	}
	defer conn.Close()
	if err := conn.SetUnitPropertiesContext(ctx, Slice, true,
		sddbus.Property{Name: "MemoryMax", Value: godbus.MakeVariant(uint64(limits.Cap))},
		sddbus.Property{Name: "MemorySwapMax", Value: godbus.MakeVariant(uint64(0))},
	); err != nil {
		logger.Warn("systemd refused the workload's cap", "slice", Slice, "error", err)
	}
	if err := conn.SetUnitPropertiesContext(ctx, TerminalsSlice, true,
		sddbus.Property{Name: "MemoryMax", Value: godbus.MakeVariant(uint64(limits.Terminals))},
	); err != nil {
		logger.Warn("systemd refused the limit on what serves the box's terminals", "slice", TerminalsSlice, "error", err)
	}
	return enforced(limits, boxcgroup.BoxCgroupRoot(cgroupMount, procRoot), logger)
}

// enforced is what the kernel holds the slices to, read back from their
// groups under the box's cgroup root: systemd accepts a limit it cannot write where the memory controller
// is not delegated to it, and an earlier start of the agent in this boot may
// have set one a failed write here left in place.
func enforced(limits Limits, root string, logger *slog.Logger) Limits {
	limits.Cap, _ = readBytes(filepath.Join(root, Slice, "memory.max"))
	limits.Terminals, _ = readBytes(filepath.Join(root, AgentSlice, TerminalsSlice, "memory.max"))
	if limits.Cap == 0 {
		logger.Warn("the workload is not capped: its group has no memory limit", "slice", Slice, "memoryBytes", limits.Memory)
		return limits
	}
	logger.Info("workload capped", "memoryBytes", limits.Memory, "reserveBytes", limits.Reserve, "capBytes", limits.Cap, "terminalsBytes", limits.Terminals)
	return limits
}

// Start starts cmd, which runs the box's code, and puts it in the workload
// with contain before its program runs (§2). An agent in its own slice
// starts its own binary's workload-hold subcommand (RunHold) in the
// program's place, blocked on a pipe; has contain put it in its scope,
// within callTimeout;
// resets its oom_score_adj; and only then lets it exec the program with the
// argv, environment, directory and credentials cmd gave it. Nothing the
// program forks is left in the agent's group, as rex's launcher is adopted
// before its program starts. An exec that fails is Start's error, as
// cmd.Start's would be. A contain that fails is logged and the program runs
// where it is, in the agent's group. Anywhere but in the agent's slice, or
// with no contain, it is cmd.Start.
func Start(ctx context.Context, cmd *exec.Cmd, contain func(context.Context, int) error, logger *slog.Logger) error {
	if _, ok := ownAgentGroup(); !ok || contain == nil || cmd.Err != nil {
		return cmd.Start()
	}
	return startHeld(ctx, cmd, selfExe, contain, logger)
}

// selfExe is the agent's own binary as the kernel holds it: it starts even
// once an upgrade has removed the layer the agent was started from.
const selfExe = "/proc/self/exe"

// startHeld is Start for an agent in its own slice, whose binary is self.
func startHeld(ctx context.Context, cmd *exec.Cmd, self string, contain func(context.Context, int) error, logger *slog.Logger) error {
	holdRead, holdWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer holdWrite.Close()
	reportRead, reportWrite, err := os.Pipe()
	if err != nil {
		_ = holdRead.Close()
		return err
	}
	defer reportRead.Close()
	holdFD := 3 + len(cmd.ExtraFiles)
	program, argv := cmd.Path, cmd.Args
	cmd.Path = self
	cmd.Args = append([]string{self, HoldCommand, strconv.Itoa(holdFD), strconv.Itoa(holdFD + 1), program}, argv...)
	cmd.ExtraFiles = append(cmd.ExtraFiles, holdRead, reportWrite)
	err = cmd.Start()
	_ = holdRead.Close()
	_ = reportWrite.Close()
	if err != nil {
		return err
	}
	pid := cmd.Process.Pid
	containCtx, cancel := context.WithTimeout(ctx, callTimeout)
	err = contain(containCtx, pid)
	cancel()
	if err != nil {
		logger.Warn("command left in the sandbox agent's group, outside the workload's cap", "program", program, "error", err)
	}
	resetScore(pid)
	// The hold reads one byte and execs. Nothing read, because the release
	// failed, and it exits without running the program.
	if _, err := holdWrite.Write([]byte{1}); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return fmt.Errorf("start %s: release its hold: %w", program, err)
	}
	_ = holdWrite.Close()
	// The report pipe closes on a successful exec; a failed one writes its
	// errno first.
	var report [4]byte
	if n, _ := io.ReadFull(reportRead, report[:]); n == len(report) {
		_ = cmd.Wait()
		return &os.PathError{Op: "fork/exec", Path: program, Err: syscall.Errno(binary.LittleEndian.Uint32(report[:]))}
	}
	return nil
}

// HoldCommand is the agent's subcommand Start holds a program with.
const HoldCommand = "workload-hold"

// RunHold is the workload-hold subcommand: with the hold and report descriptors,
// the program's path and its argv, it waits for a byte on hold, then execs
// the program with its own environment unchanged, and on a failed exec
// writes the errno to report. Both descriptors are closed on exec.
func RunHold(args []string) int {
	if len(args) < 4 {
		return 2
	}
	hold, err := strconv.Atoi(args[0])
	if err != nil {
		return 2
	}
	report, err := strconv.Atoi(args[1])
	if err != nil {
		return 2
	}
	syscall.CloseOnExec(hold)
	syscall.CloseOnExec(report)
	var released [1]byte
	if n, _ := syscall.Read(hold, released[:]); n != 1 {
		return 1
	}
	err = syscall.Exec(args[2], args[3:], os.Environ()) //nolint:gosec // G204: the caller's own program and argv, passed through unchanged.
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		errno = syscall.EINVAL
	}
	var out [4]byte
	binary.LittleEndian.PutUint32(out[:], uint32(errno))
	_, _ = syscall.Write(report, out[:])
	return 127
}

// Protect makes the agent never a global out-of-memory kill's choice (§2):
// it sets its own oom_score_adj to -1000, which only root may. It is the
// agent's to set, not its unit's, because the pool places the units beside
// whichever agent the box is pinned to, and an agent from before, which does
// not Unprotect its children, would pass a unit's -1000 to all of them. Call
// it first, before Apply: every child forked after it inherits the score,
// and Unprotect and Start take it off them. Only an agent in its own slice
// protects itself.
func Protect(logger *slog.Logger) {
	if _, ok := ownAgentGroup(); !ok {
		return
	}
	if err := os.WriteFile(filepath.Join(procRoot, "self", "oom_score_adj"), []byte(strconv.Itoa(protectedScore)), 0); err != nil {
		logger.Warn("the sandbox agent could not protect itself from an out-of-memory kill", "error", err)
	}
}

// protectedScore is the oom_score_adj no global out-of-memory kill chooses.
const protectedScore = -1000

// Unprotect takes the agent's oom_score_adj of -1000 off every child of the
// agent until ctx ends (§2): the agent's own short tool calls stay in its
// group, outside the cap, but a global out-of-memory kill may choose them.
// Each child inherits the score at its fork, and nothing in Go's exec runs
// between the fork and the program, so the group is read again each
// unprotectInterval.
func Unprotect(ctx context.Context) {
	group, ok := ownAgentGroup()
	if !ok {
		return
	}
	dir := filepath.Join(cgroupMount, group)
	self := os.Getpid()
	ticker := time.NewTicker(unprotectInterval)
	defer ticker.Stop()
	for {
		resetGroup(dir, self)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ownAgentGroup is the agent's unit's group when this process is the agent
// running in its own slice.
func ownAgentGroup() (string, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, "self", "cgroup"))
	if err != nil {
		return "", false
	}
	return agentGroup(string(data))
}

// resetGroup resets every process in the group at dir but skip.
func resetGroup(dir string, skip int) {
	data, err := os.ReadFile(filepath.Join(dir, "cgroup.procs"))
	if err != nil {
		return
	}
	for _, pid := range parsePIDs(string(data)) {
		if pid != skip {
			resetScore(pid)
		}
	}
}

// resetScore sets a process's oom_score_adj to the kernel's default when it
// is below it: one inherited from the agent. A score its process raised is
// left alone.
func resetScore(pid int) {
	file := filepath.Join(procRoot, strconv.Itoa(pid), "oom_score_adj")
	data, err := os.ReadFile(file)
	if err != nil {
		return
	}
	score, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || score >= 0 {
		return
	}
	_ = os.WriteFile(file, []byte("0"), 0)
}
