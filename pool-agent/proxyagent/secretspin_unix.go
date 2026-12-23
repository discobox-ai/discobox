//go:build !windows

package proxyagent

import (
	"io"
	"os"
)

// pinFile keeps f open for as long as its parsed document is held, so the file
// system cannot give its identity to a later version and have that one taken
// for the version already parsed.
func pinFile(f *os.File) io.Closer { return f }
