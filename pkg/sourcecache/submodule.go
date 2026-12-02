package sourcecache

import (
	"strings"
)

// A local source's checked-out submodules are delivered into its own
// namespace beside it, one ref per submodule (ADR 26-12-01-215 §2): the client
// writes them and the sandbox agent reads them, so both spell them here.
const (
	// SubmoduleRefPrefix is where a delivery puts each submodule's commit, by
	// SubmoduleRef.
	SubmoduleRefPrefix = "refs/submodules/"
	// SubmodulesConsideredRef names the commit whose tree the delivery's
	// submodules were taken from: the branch's commit, or the snapshot's. A
	// client that delivers submodules sets it whenever that tree has one, so
	// a namespace holding it says that a gitlink with no ref under
	// SubmoduleRefPrefix was one the client had not checked out — and one
	// without it, that the client delivered no submodules at all.
	SubmodulesConsideredRef = "refs/discobox/submodules-considered"
)

// SubmoduleRef is the ref a submodule at path is delivered under. path is the
// submodule's path from the source's root, slash-separated, a nested one's
// included; it is escaped into a single ref component, since a nested
// submodule's ref beneath its parent's would be a ref and a directory of refs
// at once, which no repository can hold. Every byte but an ASCII letter, a
// digit, '-', '_' and a '.' git allows where it stands is written %XX, so two
// paths never share a ref.
func SubmoduleRef(path string) string {
	var out strings.Builder
	out.WriteString(SubmoduleRefPrefix)
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			out.WriteByte(c)
		case c == '.' && dotAllowed(path, i):
			out.WriteByte(c)
		default:
			const hex = "0123456789ABCDEF"
			out.WriteByte('%')
			out.WriteByte(hex[c>>4])
			out.WriteByte(hex[c&0x0f])
		}
	}
	return out.String()
}

// dotAllowed reports whether the '.' at path[i] may stand as itself in a ref
// component: not first, not last, not beside another, and not the one that
// would end the component in ".lock" (git check-ref-format).
func dotAllowed(path string, i int) bool {
	if i == 0 || i == len(path)-1 || path[i-1] == '.' || path[i+1] == '.' {
		return false
	}
	return path[i:] != ".lock"
}
