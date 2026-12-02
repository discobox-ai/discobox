package poolagent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/discobox-ai/discobox/pkg/poolhealth"
)

// hostCheckTimeout bounds one check of the host's disk. A disk that hangs a
// write is as broken as one that refuses it, and a check must never stall
// the status report it is part of.
const hostCheckTimeout = 10 * time.Second

// hostCheckFile is the file a pool's check writes, syncs and removes in each
// directory it checks: its own, since two pools of one project on one Docker
// daemon check the same project data tree.
func hostCheckFile(poolID string) string { return ".discobox-host-check-" + poolID }

// hostCheck reports whether the pool's host can still write its own disk
// (ADR 26-12-01-798 §4). A root filesystem whose journal aborted is left
// mounted read-write in name (ext4's emergency_ro), and statfs says nothing
// of it, so only a real write tells: a small file, written, fsynced and
// removed, in each of dirs on every status report.
//
// It is safe for one reporter's use: a check still running from an earlier
// report is not started again, and reads as failed until it finishes.
type hostCheck struct {
	dirs    []string
	file    string
	timeout time.Duration

	mu sync.Mutex
	// running is closed when the check in flight finishes; nil when none is.
	running chan struct{}
	// result is the last finished check's: nil when the host wrote.
	result error
	// since is when the failure being reported was first seen, zero while
	// the host writes.
	since time.Time
}

// newHostCheck is pool poolID's check of dirs, each once however often it
// is named.
func newHostCheck(poolID string, dirs ...string) *hostCheck {
	seen := map[string]bool{}
	var unique []string
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		unique = append(unique, dir)
	}
	return &hostCheck{dirs: unique, file: hostCheckFile(poolID), timeout: hostCheckTimeout}
}

// condition checks the host and answers the `host` health condition a status
// report carries (ADR 26-11-26-003): ok, or failed with why and since the
// first failing check of this run.
func (c *hostCheck) condition(now time.Time) poolhealth.Condition {
	err := c.check()
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.since = time.Time{}
		return poolhealth.Condition{Type: poolhealth.TypeHost, Status: poolhealth.StatusOK}
	}
	if c.since.IsZero() {
		c.since = now.UTC()
	}
	since := c.since
	return poolhealth.Condition{
		Type:    poolhealth.TypeHost,
		Status:  poolhealth.StatusFailed,
		Message: "the pool's host cannot write its disk: " + err.Error(),
		Since:   &since,
	}
}

// check runs one check, or waits on the one still running, for at most the
// check's timeout, and answers its error: nil when every directory wrote.
func (c *hostCheck) check() error {
	c.mu.Lock()
	done := c.running
	if done == nil {
		done = make(chan struct{})
		c.running = done
		go func() {
			err := c.writeAll()
			c.mu.Lock()
			c.result, c.running = err, nil
			c.mu.Unlock()
			close(done)
		}()
	}
	c.mu.Unlock()
	timer := time.NewTimer(c.timeout)
	defer timer.Stop()
	select {
	case <-done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.result
	case <-timer.C:
		return fmt.Errorf("a write to the host's disk did not finish in %s", c.timeout)
	}
}

// writeAll writes, syncs and removes the check's file in each directory. A
// directory that does not exist yet has nothing to check. A full disk is not
// a broken one: the report's storage figure says it, and a restart frees
// nothing.
func (c *hostCheck) writeAll() error {
	for _, dir := range c.dirs {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := writeCheckFile(filepath.Join(dir, c.file)); err != nil && !diskFull(err) {
			return fmt.Errorf("the host cannot write %s: %w", dir, err)
		}
	}
	return nil
}

func writeCheckFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte("ok\n"))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if rerr := os.Remove(path); err == nil && !errors.Is(rerr, os.ErrNotExist) {
		err = rerr
	}
	return err
}

func diskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}
