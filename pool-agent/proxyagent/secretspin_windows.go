package proxyagent

import (
	"io"
	"os"
)

// pinFile closes f at once: Windows does not let a file held open this way be
// renamed over, which is how SecretsFile is replaced. No pool runs on Windows.
func pinFile(f *os.File) io.Closer {
	_ = f.Close()
	return io.NopCloser(nil)
}
