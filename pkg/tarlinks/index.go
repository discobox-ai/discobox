// Package tarlinks tracks the first archive name for each linked inode.
package tarlinks

import "os"

// Index remembers files with more than one hard link. Remembering every
// regular file would cost a map entry per file in an ordinary workspace.
type Index struct {
	names map[inode]string
}

type inode struct {
	device uint64
	number uint64
}

func NewIndex() *Index {
	return &Index{names: make(map[inode]string)}
}

// Seen records name as an archive entry for a pinned file's inode and returns
// any name already stored for it. Unix obtains identity from info alone.
func (l *Index) Seen(file *os.File, info os.FileInfo, name string) (string, bool) {
	key, linked := linkedInode(file, info)
	if !linked {
		return "", false
	}
	if existing, ok := l.names[key]; ok {
		return existing, true
	}
	l.names[key] = name
	return "", false
}
