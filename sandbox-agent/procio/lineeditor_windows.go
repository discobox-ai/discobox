//go:build windows

package procio

import "os"

// WaitForLineEditor has nothing to wait for: this package runs no TTY process
// on Windows, so there is no line discipline and nothing echoes twice.
func (p *Process) WaitForLineEditor() bool { return true }

// WaitForLineEditorOn is a no-op, as WaitForLineEditor is.
func WaitForLineEditorOn(*os.File) bool { return true }
