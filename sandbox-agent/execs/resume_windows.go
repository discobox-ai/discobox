//go:build windows

package execs

// resumer is never made on Windows: the sandbox runtime is Linux, and a
// terminal there could not tell which process a report names (resume_unix.go).
type resumer struct{ token string }

func newResumer(string, string, *User, RestartCommandRecorder, <-chan struct{}) (*resumer, error) {
	return nil, nil
}

func (*resumer) started(int64) {}
func (*resumer) closing()      {}
func (*resumer) close()        {}
func (*resumer) handle([]byte) {}
