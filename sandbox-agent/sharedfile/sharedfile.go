// Package sharedfile is the retry a file operation needs on Windows when
// another handle has the file open — a reader mid-read, a writer mid-replace —
// for the places that share files between processes by renaming them into
// place: the exec runtime records, the monitors' event queue, the primary's
// prompt file, and the files the runtime-config intake writes.
//
// Windows refuses to open, rename or remove a file another handle holds
// without FILE_SHARE_DELETE, and os.Open never asks for it, so an operation
// that lands in that moment fails rather than waits. Everywhere else a rename
// replaces atomically whoever has the file open, and Retry is the call alone.
// Kept in one place so the errors it waits out, and for how long, are decided
// once.
package sharedfile

import (
	"os"
	"time"
)

// SharingTimeout bounds how long Retry waits out another handle holding the
// file. Either side holds it for a moment, so this is only ever reached by
// something holding it open on purpose.
const SharingTimeout = 2 * time.Second

// ReadFile reads a file another process replaces by renaming a new copy over
// it, through Retry: on Windows a read that lands on the rename is refused
// rather than given either copy, or may find the name missing for an
// instant, which is waited out for up to missing.
func ReadFile(path string, missing time.Duration) ([]byte, error) {
	var data []byte
	err := Retry(func() error {
		var err error
		data, err = os.ReadFile(path)
		return err
	}, missing)
	return data, err
}
