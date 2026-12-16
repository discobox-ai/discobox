// Package filelock takes advisory exclusive locks on files, for resources that
// tolerate exactly one process at a time: a server's data directory, a
// development loop's checkout, the launch of a local server.
//
// The lock is a file lock rather than a PID file because the kernel releases it
// when the holder dies, however it dies. A crashed holder cannot leave a lock
// that blocks every future start.
package filelock

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode"
)

// ErrBusy reports that another process holds the lock. Platform files translate
// their native "would block" error to this.
var ErrBusy = errors.New("lock held by another process")

// recordOffset is where a holder writes its Holder record: one byte past the
// one byte that is locked. A Windows byte-range lock denies every other handle
// reads of its range, so a record under it could not be read by anyone waiting
// on it; a flock covers the whole file and only against other flocks, so the
// offset changes nothing there. Every holder locks byte 0, older ones included.
const recordOffset = 1

// maxRecord bounds how much of a lock file ReadHolder reads.
const maxRecord = 4096

// Lock is a held file lock. Release drops it; so does the process exiting.
type Lock struct {
	file     *os.File
	recorded bool
}

// Holder is what the process holding a lock recorded about itself, so a caller
// that loses the race can say whom it lost to.
type Holder struct {
	PID     int    `json:"pid"`
	Program string `json:"program,omitempty"`
	// Since is when it took the lock.
	Since time.Time `json:"since"`
	// Start is the holder process's own start, as the OS reports it. A record
	// outlives a holder that was killed, and the pid in it can be reused by an
	// unrelated process; one whose start differs is not the holder.
	Start string `json:"start,omitempty"`
}

// TryAcquire takes the lock at path without blocking, creating the file if it
// does not exist, and records this process in it (see Holder) so a caller that
// loses the race can name the holder. It returns ErrBusy when another process
// holds the lock. The directory must already exist.
//
// The lock file can sit in a directory other users can write, such as /tmp, so
// it is never opened through a symlink, and the record is written only into a
// regular file this user owns: a planted file is locked as it is and never
// written to.
func TryAcquire(path string) (*Lock, error) {
	file, err := openLockFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := lockFileNB(file); err != nil {
		_ = file.Close()
		if errors.Is(err, ErrBusy) {
			return nil, ErrBusy
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{file: file, recorded: ownedRegularFile(file) && writeHolder(file)}, nil
}

// Acquire takes the lock at path, waiting for whoever holds it, and creating
// the file if it does not exist. It records no Holder: it is for a lock held
// for a moment, where nobody is told whom they wait for. The directory must
// already exist.
func Acquire(path string) (*Lock, error) {
	file, err := openLockFile(path, os.O_CREATE|os.O_RDWR)
	if err != nil {
		return nil, fmt.Errorf("open lock file: %w", err)
	}
	if err := lockFileWait(file); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return &Lock{file: file}, nil
}

// writeHolder records this process in file. Best effort: the record only feeds
// a waiter's message, so failing to write it must not fail an otherwise good
// lock.
func writeHolder(file *os.File) bool {
	program := ""
	if exe, err := os.Executable(); err == nil {
		program = baseName(exe)
	}
	start, _ := processStart(os.Getpid())
	data, err := json.Marshal(Holder{PID: os.Getpid(), Program: program, Since: time.Now().Truncate(time.Second), Start: start})
	if err != nil {
		return false
	}
	data = append(data, '\n')
	if _, err := file.WriteAt(data, recordOffset); err != nil {
		return false
	}
	_ = file.Truncate(recordOffset + int64(len(data)))
	_ = file.Sync()
	return true
}

// baseName is the last element of an executable's path, by either separator.
func baseName(path string) string {
	return path[strings.LastIndexAny(path, `/\`)+1:]
}

// Release drops the lock, and the record it wrote, so the next caller to wait
// on the file does not name a process that let go.
func (l *Lock) Release() error {
	if l.recorded {
		_ = l.file.Truncate(recordOffset)
	}
	err := unlockFile(l.file)
	if closeErr := l.file.Close(); err == nil {
		err = closeErr
	}
	return err
}

// ReadHolder reads the record of the process holding the lock at path. It
// reads without the lock, so the answer is advisory: a caller must not depend
// on it for anything but a message or how long to wait — never for whether to
// proceed, which only the lock decides. It reports false when there is no record
// to trust: none was written (an older holder, or another program that locked
// the file), the process that wrote it is no longer running, its pid now names
// another process, or the file is not a regular file this user owns, whose
// record anyone could have written.
func ReadHolder(path string) (Holder, bool) {
	file, err := openLockFile(path, os.O_RDONLY)
	if err != nil {
		return Holder{}, false
	}
	defer file.Close()
	if !ownedRegularFile(file) {
		return Holder{}, false
	}
	buf := make([]byte, maxRecord)
	n, err := file.ReadAt(buf, recordOffset)
	if err != nil && !errors.Is(err, io.EOF) {
		return Holder{}, false
	}
	var holder Holder
	if json.Unmarshal(bytes.TrimSpace(buf[:n]), &holder) != nil || holder.PID <= 0 {
		return Holder{}, false
	}
	start, running := processStart(holder.PID)
	if !running || (holder.Start != "" && start != "" && start != holder.Start) {
		return Holder{}, false
	}
	if !plainProgramName(holder.Program) {
		// It is printed to a terminal: a name that is not plainly a file name
		// is dropped rather than shown, and the pid still names the process.
		holder.Program = ""
	}
	return holder, true
}

// plainProgramName reports whether name is short and made only of the letters,
// digits and punctuation an executable's file name has.
func plainProgramName(name string) bool {
	if len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-+ ", r) {
			return false
		}
	}
	return true
}

// TryAcquireFile takes ownership of an already-open file and locks it without
// writing to it. Callers can use os.Root to open a confined, untrusted path.
// The file is closed on failure; Release closes it on success.
func TryAcquireFile(file *os.File) (*Lock, error) {
	if err := lockFileNB(file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return &Lock{file: file}, nil
}
