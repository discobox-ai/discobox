package sourceconverge

import (
	"io/fs"
	"os"

	"github.com/discobox-ai/discobox/sandbox-agent/execs"
)

// fileOwner has no answer on Windows, where the agent runs git as itself.
func fileOwner(fs.FileInfo) (uid, gid int64, ok bool) { return 0, 0, false }

func chownTo(string, *execs.User) error { return nil }

func chownInRoot(*os.Root, string, *execs.User) error { return nil }

// openReport opens a report file; Windows has no FIFO to plant in its place.
func openReport(name string) (*os.File, error) { return os.Open(name) }
