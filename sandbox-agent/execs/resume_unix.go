//go:build !windows

package execs

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/discobox-ai/discobox/pkg/programresume"
)

const (
	// resumeOwnerPoll is how often a terminal checks that the program owning
	// its resume record still runs.
	resumeOwnerPoll = time.Second
	// resumeOwnerGrace is how long a terminal waits, once the owner is gone,
	// before it removes the record: long enough to tell a program that
	// exited from one ended by its terminal closing, which keeps the record
	// for the resume (Program Resume Protocol, "Clearing").
	resumeOwnerGrace = 2 * time.Second
	// resumeAncestry bounds the walk up a reporting process's parents.
	resumeAncestry = 64
)

// resumer is a terminal run's side of the Program Resume Protocol, OSC 7577
// (ADR 26-12-04-219). It holds the run's token, checks each report the
// program writes against it and against the process the report names, keeps
// which process owns the terminal's one record, and removes the record when
// that process exits while the terminal goes on.
type resumer struct {
	execID string
	token  string
	uid    int64
	scope  string
	writer *restartWriter
	// main is the pid of the terminal's own process, zero until it starts;
	// exited closes when it has exited, which is the terminal closing.
	main   atomic.Int64
	exited <-chan struct{}
	// ending is set when the shim is told to stop: the terminal is closing,
	// so an owner it takes with it keeps its record.
	ending atomic.Bool

	mu sync.Mutex
	// owner is the pid whose record the terminal holds from this run, and
	// ownerIdentity the kernel's identity for it; zero for none.
	owner         int
	ownerIdentity string
	// last is when each pid's last accepted report was made: an earlier one
	// from the same pid is ignored.
	last map[int]time.Time

	stop chan struct{}
	done chan struct{}
}

// newResumer returns the resumer of a terminal run as user, nil for one that
// takes no reports: a root terminal neither accepts reports nor resumes.
func newResumer(execID, scope string, user *User, recorder RestartCommandRecorder, exited <-chan struct{}) (*resumer, error) {
	uid := int64(os.Getuid())
	credential, ok, err := userCredential(user)
	if err != nil {
		return nil, err
	}
	if ok {
		uid = int64(credential.Uid)
	}
	if uid == 0 {
		return nil, nil
	}
	token, err := newRestartToken()
	if err != nil {
		return nil, err
	}
	s := &resumer{
		execID: execID,
		token:  token,
		uid:    uid,
		scope:  scope,
		writer: newRestartWriter(execID, recorder),
		exited: exited,
		last:   map[int]time.Time{},
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go s.watch()
	return s, nil
}

// started tells the resumer the terminal's process, which a report's pid is
// checked against.
func (s *resumer) started(pid int64) { s.main.Store(pid) }

// closing says the terminal is being stopped.
func (s *resumer) closing() { s.ending.Store(true) }

// close stops watching and writes what is queued.
func (s *resumer) close() {
	s.closing()
	close(s.stop)
	<-s.done
	s.writer.Close()
}

// handle takes the body of one OSC 7577 report. It runs inside the screen
// emulator, so it reads only /proc and queues what it stores.
func (s *resumer) handle(data []byte) {
	report, verdict, err := programresume.Check(data, s.token, time.Now())
	if verdict == programresume.Ignored {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.last[report.PID]; ok && report.Time.Before(last) {
		return
	}
	// Once the terminal is closing its process may be gone, and a program
	// can no longer be checked against it. The record is kept for the resume
	// then (ADR 26-12-04-219 §1), and only its owner, checked when it first
	// reported, may still change it: a program that reports as it exits
	// (an editor saving its session) is resumed as it left. Every other
	// report is ignored.
	ending := s.terminalEnding()
	if ending && (report.PID == 0 || report.PID != s.owner || !s.ownerAlive()) {
		return
	}
	var owner processInfo
	switch {
	case verdict != programresume.Accepted:
	case ending:
		owner = processInfo{identity: s.ownerIdentity}
	default:
		if owner, err = s.onTerminal(report.PID); err != nil {
			verdict = programresume.Rejected
		}
	}
	if verdict == programresume.Rejected {
		slog.Warn("OSC 7577 report rejected", "execID", s.execID, "pid", report.PID, "error", err)
		if report.PID != 0 && report.PID == s.owner && !ending {
			s.drop("rejected")
		}
		return
	}
	s.last[report.PID] = report.Time
	// A program's record wins over one its descendant reports: a shell
	// wrapper that reports itself keeps its record when what it runs reports.
	if s.owner != 0 && s.owner != report.PID && s.ownerAlive() && s.descends(owner, s.owner) {
		return
	}
	if report.Clear {
		if report.PID == s.owner {
			s.drop("cleared")
		}
		return
	}
	s.owner, s.ownerIdentity = report.PID, owner.identity
	s.writer.Register(&RestartCommand{Argv: report.Argv, Cwd: report.Cwd, UID: s.uid, Scope: s.scope}, "registered")
}

// onTerminal checks that pid is a live process whose controlling terminal is
// this one, so a report cannot name a process elsewhere.
func (s *resumer) onTerminal(pid int) (processInfo, error) {
	main := s.main.Load()
	if main == 0 {
		return processInfo{}, errors.New("the terminal's process is not running")
	}
	info, err := inspectProcess(pid)
	if err != nil || info.exited {
		return processInfo{}, fmt.Errorf("pid %d is not a live process", pid)
	}
	terminal, err := inspectProcess(int(main))
	if err != nil || terminal.terminal == 0 || info.terminal != terminal.terminal {
		return processInfo{}, fmt.Errorf("pid %d is not on this terminal", pid)
	}
	return info, nil
}

// ownerAlive says whether the owner is still the process that reported.
func (s *resumer) ownerAlive() bool {
	info, err := inspectProcess(s.owner)
	return err == nil && !info.exited && info.identity == s.ownerIdentity
}

// descends says whether the process info describes is a descendant of
// ancestor.
func (s *resumer) descends(info processInfo, ancestor int) bool {
	for range resumeAncestry {
		if info.parent == ancestor {
			return true
		}
		if info.parent <= 1 {
			return false
		}
		next, err := inspectProcess(info.parent)
		if err != nil {
			return false
		}
		info = next
	}
	return false
}

// drop removes the record and forgets its owner. Held under mu.
func (s *resumer) drop(reason string) {
	s.owner, s.ownerIdentity = 0, ""
	s.writer.Register(nil, reason)
}

// watch removes the record once its owner has exited while the terminal goes
// on, and forgets the report times of processes that are gone.
func (s *resumer) watch() {
	defer close(s.done)
	ticker := time.NewTicker(resumeOwnerPoll)
	defer ticker.Stop()
	var goneAt time.Time
	for {
		select {
		case <-s.stop:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		for pid := range s.last {
			if info, err := inspectProcess(pid); err != nil || info.exited {
				delete(s.last, pid)
			}
		}
		switch {
		case s.owner == 0 || s.ownerAlive():
			goneAt = time.Time{}
		case goneAt.IsZero():
			goneAt = time.Now()
		case time.Since(goneAt) < resumeOwnerGrace:
		case s.terminalEnding():
			// The terminal closed with its program: the record is what
			// resumes it.
			s.owner, s.ownerIdentity = 0, ""
			goneAt = time.Time{}
		default:
			s.drop("owner exited")
			goneAt = time.Time{}
		}
		s.mu.Unlock()
	}
}

func (s *resumer) terminalEnding() bool {
	if s.ending.Load() {
		return true
	}
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}
